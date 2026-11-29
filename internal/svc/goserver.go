package svc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go/http3"
)

// GoAccessLogDir is where the native Go web server writes per-domain access
// and error logs — the "go" counterpart to nginx's /var/log/nginx and
// caddy's /var/log/caddy, read back by the panel's log viewer
// (internal/api/handlers_logs.go). Unlike those, nothing external manages
// this directory, so goLogAppend creates it lazily on first write.
const GoAccessLogDir = "/var/log/aegis"

// GoHandler returns the http.Handler that serves domains routed to the native
// Go web server. It resolves the host from the request, serves static files
// from the document root and proxies PHP through FastCGI to php-fpm.
func (w *WebServer) GoHandler() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(strings.Split(r.Host, ":")[0])
		route, ok := w.GoRoutes()[host]
		if !ok {
			// Not a managed site: 404.
			http.NotFound(rw, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: rw, status: http.StatusOK}
		var out http.ResponseWriter = rec
		// Compress text responses for clients that accept it. Proxied apps and
		// upgraded connections (websockets) are left alone: they manage their own
		// encoding and streaming.
		if route.ProxyTarget == "" && route.Perf.CompressOn() && acceptsGzip(r) && r.Header.Get("Upgrade") == "" {
			gz := newGzipWriter(rec, r)
			defer gz.Close()
			out = gz
		}
		logged := r
		if route.ForwardPrefix != "" {
			logged = forwardLogRequest(route.ForwardPrefix, r) // taken before serving, which may rewrite r
		}
		w.serveGoRoute(out, r, route)
		logAccess(route.Domain, logged, rec.status, rec.size, time.Since(start))
		if phpErr := rec.Header().Get("X-Aegis-Php-Error"); rec.status >= 500 || phpErr != "" {
			msg := phpErr
			if route.ForwardPrefix != "" {
				msg = "" // the app behind the forward doesn't get to write into this log
			}
			if msg == "" {
				msg = fmt.Sprintf("%s %s -> %d", logged.Method, logged.URL.RequestURI(), rec.status)
			}
			logError(route.Domain, msg)
		}
	})
}

// statusRecorder wraps an http.ResponseWriter to capture the status code and
// byte count actually written, for access logging — serveGoRoute's many exit
// paths (http.Error, http.Redirect, http.ServeFile, http.NotFound, the raw
// WriteHeader+Write for PHP/proxy responses) all go through the standard
// ResponseWriter interface, so this needs no special-casing per path.
type statusRecorder struct {
	http.ResponseWriter
	status int
	size   int64
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.size += int64(n)
	return n, err
}

var goLogDirOnce sync.Once

// logAccess appends one combined-log-format-style line to the domain's
// access log. domain empty (shouldn't happen — GoRoutes are always keyed by
// a real hostname) is a no-op rather than logging to a bare ".access.log".
func logAccess(domain string, r *http.Request, status int, size int64, dur time.Duration) {
	if domain == "" {
		return
	}
	line := fmt.Sprintf("%s - - [%s] %q %d %d %q %q %.3f\n",
		remoteIP(r), time.Now().Format("02/Jan/2006:15:04:05 -0700"),
		fmt.Sprintf("%s %s %s", r.Method, r.URL.RequestURI(), r.Proto),
		status, size, r.Referer(), r.UserAgent(), dur.Seconds())
	goLogAppend(domain+".access.log", line)
}

// logError appends one line to the domain's error log — used for 5xx
// responses and any PHP stderr output surfaced via X-Aegis-Php-Error.
func logError(domain, msg string) {
	if domain == "" {
		return
	}
	goLogAppend(domain+".error.log", fmt.Sprintf("[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), msg))
}

func goLogAppend(name, line string) {
	goLogDirOnce.Do(func() { _ = os.MkdirAll(GoAccessLogDir, 0755) })
	f, err := os.OpenFile(filepath.Join(GoAccessLogDir, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0640)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line)
}

// StartGo starts the native Go site server's HTTP/HTTPS listeners, or does
// nothing if they're already running (safe to call on every boot and on
// every live switch to "go"). panelHandler serves the panel itself under
// Cfg.PanelBase on the same listener (see cmd/aegis's panelHandler()); pass
// nil to skip that (used at boot for the dedicated :8080 panel listener,
// which already serves the panel on its own).
//
// Both ports are bound synchronously before returning, so a conflict (nginx/
// Apache/Caddy — or anything else — already holding :80/:443) is reported
// immediately as an error instead of only surfacing later via errCh, which
// is what let a bad "switch to go" request save a config that crash-looped
// the whole panel on its next restart.
func (w *WebServer) StartGo(panelHandler http.Handler, errCh chan<- error) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.goHTTP != nil {
		return nil // already running
	}

	httpAddr := os.Getenv("AEGIS_GO_HTTP")
	if httpAddr == "" {
		httpAddr = ":80"
	}
	httpsAddr := os.Getenv("AEGIS_GO_HTTPS")
	if httpsAddr == "" {
		httpsAddr = ":443"
	}

	httpLn, err := net.Listen("tcp", httpAddr)
	if err != nil {
		return fmt.Errorf("go web server: %w", err)
	}
	httpsLn, err := net.Listen("tcp", httpsAddr)
	if err != nil {
		_ = httpLn.Close()
		return fmt.Errorf("go web server: %w", err)
	}

	var site http.Handler = w.GoHandler()
	if panelHandler != nil {
		base := w.Cfg.PanelBase
		inner := site
		site = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if base != "" && (r.URL.Path == base || strings.HasPrefix(r.URL.Path, base+"/")) {
				panelHandler.ServeHTTP(rw, r)
				return
			}
			inner.ServeHTTP(rw, r)
		})
	}

	// Header-read and idle timeouts only (slowloris); no Read/WriteTimeout, which
	// would cut off large uploads and downloads on customers' sites.
	httpSrv := &http.Server{Addr: httpAddr, Handler: site, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute}
	slog.Info("go web server listening (http)", "addr", httpAddr)
	go func() {
		if err := httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			trySend(errCh, fmt.Errorf("go http server: %w", err))
		}
	}()

	// HTTP/3 shares the certificates and the handler with HTTPS. Advertising it
	// (Alt-Svc) only starts once the UDP listener is really up.
	tlsConf := &tls.Config{
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			return w.GoTLSCert(hello.ServerName)
		},
		MinVersion: tls.VersionTLS12,
	}
	httpsHandler := site
	var h3 *http3.Server
	if http3Enabled() {
		if altSvc, err := altSvcValue(httpsAddr); err != nil {
			slog.Warn("go http/3 disabled", "err", err)
		} else if h3, err = startHTTP3(httpsAddr, tlsConf, site); err != nil {
			slog.Warn("go http/3 disabled: could not listen on UDP", "addr", httpsAddr, "err", err)
			h3 = nil
		} else {
			httpsHandler = withAltSvc(site, altSvc)
			slog.Info("go web server listening (http/3, quic)", "addr", httpsAddr)
		}
	}

	httpsSrv := &http.Server{
		Addr:              httpsAddr,
		Handler:           httpsHandler,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       2 * time.Minute,
		TLSConfig:         tlsConf,
	}
	slog.Info("go web server listening (https, sni)", "addr", httpsAddr)
	go func() {
		if err := httpsSrv.ServeTLS(httpsLn, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			trySend(errCh, fmt.Errorf("go https server: %w", err))
		}
	}()

	w.goHTTP, w.goHTTPS, w.goH3 = httpSrv, httpsSrv, h3
	return nil
}

// trySend delivers err without blocking when errCh is nil or already full —
// StartGo callers that don't care about post-startup errors (a live
// webserver-switch request, say) can pass nil.
func trySend(errCh chan<- error, err error) {
	if errCh == nil {
		return
	}
	select {
	case errCh <- err:
	default:
	}
}

// StopGo shuts down the native Go server's listeners, or does nothing if
// they aren't running.
func (w *WebServer) StopGo() {
	w.mu.Lock()
	httpSrv, httpsSrv, h3 := w.goHTTP, w.goHTTPS, w.goH3
	w.goHTTP, w.goHTTPS, w.goH3 = nil, nil, nil
	w.mu.Unlock()
	if httpSrv == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	if httpsSrv != nil {
		_ = httpsSrv.Shutdown(ctx)
	}
	if h3 != nil {
		_ = h3.Shutdown(ctx)
	}
}

// HTTP3Active reports whether the native server is currently serving HTTP/3.
func (w *WebServer) HTTP3Active() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.goH3 != nil
}

// ServePreviewRoute serves one domain's docroot through the panel (static
// files + FastCGI), used by the API's domain-preview endpoint. This is the
// same serving path the native Go web server uses — only the host-based route
// resolution is skipped, because a preview request arrives on the panel's own
// hostname rather than the domain's.
func (w *WebServer) ServePreviewRoute(rw http.ResponseWriter, r *http.Request, route GoRoute) {
	w.serveGoRoute(rw, r, route)
}

// serveDocFile serves one static file from a customer's web root, opened as the
// route's owning account and confined to that account's home (see openDocFile).
// Every failure is the same plain 404, so a customer cannot use the response to
// learn which paths exist elsewhere on the host.
func (w *WebServer) serveDocFile(rw http.ResponseWriter, r *http.Request, route GoRoute, file string) {
	// http.ServeFile redirects ".../index.html" to "./"; keep that behaviour.
	if strings.HasSuffix(r.URL.Path, "/index.html") {
		loc := "./"
		if q := r.URL.RawQuery; q != "" {
			loc += "?" + q
		}
		rw.Header().Set("Location", loc)
		rw.WriteHeader(http.StatusMovedPermanently)
		return
	}
	fh, info, err := openDocFile(route.Owner, file)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			slog.Warn("blocked a static file that resolves outside the owner's home", "domain", route.Domain, "owner", route.Owner)
		}
		http.NotFound(rw, r)
		return
	}
	defer fh.Close()
	if age := route.Perf.StaticMaxAge; age > 0 && rw.Header().Get("Cache-Control") == "" && staticCacheable(info.Name()) {
		rw.Header().Set("Cache-Control", "public, max-age="+strconv.Itoa(age))
	}
	http.ServeContent(rw, r, info.Name(), info.ModTime(), fh)
}

// staticCacheable reports whether a file is an asset browsers should cache
// (images, styles, scripts, fonts, media) as opposed to a document.
func staticCacheable(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".css", ".js", ".mjs", ".map", ".png", ".jpg", ".jpeg", ".gif", ".webp", ".avif", ".svg", ".ico",
		".woff", ".woff2", ".ttf", ".otf", ".eot", ".mp4", ".webm", ".mp3", ".ogg", ".wav", ".pdf":
		return true
	}
	return false
}

func (w *WebServer) serveGoRoute(rw http.ResponseWriter, r *http.Request, route GoRoute) {
	if route.ForwardPrefix != "" { // before anything else: such a domain serves nothing but its forward
		w.serveForward(rw, r, route)
		return
	}
	if route.ProxyTarget != "" {
		w.proxyGoRoute(rw, r, route.ProxyTarget)
		return
	}
	root := route.Root
	// path.Clean below always strips a trailing slash, so this has to be
	// captured first — it's the only place that still knows whether the
	// browser-facing request actually had one.
	hadTrailingSlash := strings.HasSuffix(r.URL.Path, "/")
	upath := path.Clean("/" + r.URL.Path)

	// .htaccess interpretation: block sensitive/dot paths, then apply
	// redirects and rewrite rules. A rewritten path swaps into the request.
	if w.htGate(rw, r, upath) {
		return
	}
	if out := htEngine(w.htConfigFor(root, upath), r, root, upath, r.URL.RawQuery); out.Status == 403 || out.Status == 410 {
		http.Error(rw, http.StatusText(out.Status), out.Status)
		return
	} else if out.Redirect != "" {
		http.Redirect(rw, r, out.Redirect, out.Status)
		return
	} else if out.Path != "" {
		upath = path.Clean("/" + out.Path)
		u := *r.URL
		u.Path = upath
		u.RawQuery = out.Query
		// Apache keeps REQUEST_URI as the browser's URL across an internal
		// rewrite; front controllers (index.php routers) rely on it.
		r2 := r.Clone(context.WithValue(r.Context(), origURIKey{}, r.URL.RequestURI()))
		r2.URL = &u
		r = r2
	}

	fsPath := filepath.Join(root, filepath.FromSlash(upath))

	// Guard against traversal outside the docroot.
	rel, err := filepath.Rel(root, fsPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		http.Error(rw, "forbidden", http.StatusForbidden)
		return
	}

	// Stat as the owning account, not as root: root can stat anything, which
	// would let a customer's symlink probe for files elsewhere on the host.
	info, statErr := statAs(route.Owner, fsPath)
	isPHP := strings.HasSuffix(upath, ".php")
	if !isPHP {
		// "AddType application/x-httpd-php .html .htm" — legacy sites use
		// this to have a script literally named e.g. "x.html" execute as
		// PHP instead of being served as static text (which would leak its
		// raw source).
		if ext := strings.TrimPrefix(path.Ext(upath), "."); ext != "" {
			for _, e := range w.htConfigFor(root, upath).PHPExtensions {
				if strings.EqualFold(e, ext) {
					isPHP = true
					break
				}
			}
		}
	}

	// A directory requested without a trailing slash must redirect to add
	// one, exactly like Apache's mod_dir/nginx's default behavior — without
	// it, the browser resolves the served page's own relative links (assets,
	// AJAX calls, logins) against the *parent* directory instead of this
	// one, since "/xciptv4" (no slash) is itself indistinguishable from a
	// file for URL-resolution purposes (RFC 3986).
	//
	// The Location is written directly (not via http.Redirect) as a bare
	// relative segment ("xciptv4/", no leading slash): http.Redirect tries
	// to be helpful by resolving a relative target against r.URL.Path
	// server-side, but handlePreview rewrites r.URL.Path to a docroot-
	// relative value before calling into this same function, which made
	// that resolution produce either a doubled path or one missing the
	// "/api/domains/{id}/preview/" prefix entirely. A truly relative
	// Location header is resolved by the *browser* against whatever URL it
	// actually navigated to, so it's correct in both live-domain and
	// preview contexts without this function needing to know which one
	// it's in.
	if statErr == nil && info.IsDir() && !hadTrailingSlash && !w.htConfigFor(root, upath).DirectorySlashOff {
		loc := path.Base(upath) + "/"
		if r.URL.RawQuery != "" {
			loc += "?" + r.URL.RawQuery
		}
		rw.Header().Set("Location", loc)
		rw.WriteHeader(http.StatusMovedPermanently)
		return
	}

	if statErr == nil && !info.IsDir() && !isPHP {
		// Serve static files directly. Header ops apply before ServeFile
		// runs — safe because ServeFile only ever Set()s a small fixed set
		// of headers it manages itself (Content-Type/ETag/Last-Modified),
		// never the custom ones "Header set/add" is actually used for.
		htApplyHeaders(rw.Header(), w.htConfigFor(root, upath).Headers)
		w.serveDocFile(rw, r, route, fsPath)
		return
	}

	// Directory request: serve the directory index (from .htaccess
	// DirectoryIndex when present, else the usual defaults) when one of the
	// index files exists — before the PHP fallback, so static sites work.
	if statErr == nil && info.IsDir() {
		dirCfg := w.htConfigFor(root, upath)
		idx := dirCfg.DirectoryIndex
		if len(idx) == 0 {
			idx = []string{"index.php", "index.html", "index.htm"}
		}
		nameIsPHP := func(name string) bool {
			if strings.HasSuffix(name, ".php") {
				return true
			}
			ext := strings.TrimPrefix(path.Ext(name), ".")
			for _, e := range dirCfg.PHPExtensions {
				if strings.EqualFold(e, ext) {
					return true
				}
			}
			return false
		}
		for _, name := range idx {
			ip := filepath.Join(fsPath, filepath.FromSlash(path.Clean("/"+name)))
			if st, err := statAs(route.Owner, ip); err == nil && !st.IsDir() {
				if nameIsPHP(name) && route.socketFor(upath) != "" {
					// Let the PHP path below handle it — but point fsPath/info
					// at the index file we just found *in this directory*,
					// not the directory itself. Otherwise the info.IsDir()
					// check below can't tell this apart from a genuinely
					// missing path and falls back to the domain root's
					// index.php instead of this directory's own front
					// controller — silently running the wrong PHP app for
					// every subfolder that has its own index.php.
					fsPath, info = ip, st
					break
				}
				htApplyHeaders(rw.Header(), dirCfg.Headers)
				w.serveDocFile(rw, r, route, ip)
				return
			}
		}
	}

	// PHP or pretty-URL fallback: run through php-fpm.
	if route.socketFor(upath) == "" {
		// No PHP configured: if a static file exists serve it, else 404.
		if statErr == nil && !info.IsDir() {
			htApplyHeaders(rw.Header(), w.htConfigFor(root, upath).Headers)
			w.serveDocFile(rw, r, route, fsPath)
		} else {
			http.NotFound(rw, r)
		}
		return
	}

	scriptFile := fsPath
	if statErr != nil || info.IsDir() {
		// Pretty URLs: hand the URI to index.php.
		scriptFile = filepath.Join(root, "index.php")
	}
	scriptName := "/index.php"
	if rel2, err := filepath.Rel(root, scriptFile); err == nil {
		scriptName = "/" + filepath.ToSlash(rel2)
	}

	htCfg := w.htConfigFor(root, upath)
	if len(htCfg.RequestHeaders) > 0 {
		// fcgiExec turns every r.Header entry into an HTTP_* CGI param
		// (see below), so mutating it here is enough for PHP to see it.
		htApplyHeaders(r.Header, htCfg.RequestHeaders)
	}
	// Page cache: anonymous GETs only (see cacheableRequest). Sites that did not
	// enable it never touch it, and never see the X-Aegis-Cache header.
	cacheState := ""
	var ckey string
	if route.Perf.PageCache {
		if cacheableRequest(r) {
			ckey = cacheKey(r)
			if e := w.pageCache().Get(route.Domain, ckey); e != nil {
				h := rw.Header()
				for k, vals := range e.header {
					for _, v := range vals {
						h.Add(k, v)
					}
				}
				h.Set("X-Aegis-Cache", "HIT")
				h.Set("Age", strconv.Itoa(int(time.Since(e.stored).Seconds())))
				rw.WriteHeader(e.status)
				_, _ = rw.Write(e.body)
				return
			}
			cacheState = "MISS"
		} else {
			cacheState = "BYPASS"
		}
	}
	sock := route.socketFor(scriptName)
	if sock == "" {
		// A pretty URL under a PHP folder that fell through to the domain
		// root's index.php, which the domain itself does not run as PHP.
		http.NotFound(rw, r)
		return
	}
	// Automatic PHP upgrade for a failing sub-folder. While one is being
	// applied, skip the doomed request and show the banner straight away.
	autoPHP := w.AutoPHP != nil && route.PHPAutoSwitch
	var autoFolder string
	var autoMark int64 = -1
	if autoPHP {
		if folder, ver := route.switchFolder(scriptName); folder != "" {
			autoFolder = folder
			if info := w.AutoPHP.Switching(route.Domain, folder); info != nil {
				w.phpSwitchPage(rw, r, info)
				return
			}
			autoMark = w.AutoPHP.Mark(ver)
		}
	}
	status, headers, body, stderr, err := w.fcgiExec(sock, r, scriptFile, scriptName)
	if autoFolder != "" && err == nil && status == http.StatusInternalServerError {
		if info := w.AutoPHP.Failed(route, scriptName, autoMark, body, stderr); info != nil {
			w.phpSwitchPage(rw, r, info)
			return
		}
	}
	if err != nil {
		if stderr != "" {
			// Surface php errors to the server log via headers in dev mode.
			rw.Header().Set("X-Aegis-Php-Error", truncate(stderr, 500))
		}
		http.Error(rw, "upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	for k, vals := range headers {
		for _, v := range vals {
			rw.Header().Add(k, v)
		}
	}
	if stderr != "" {
		rw.Header().Set("X-Aegis-Php-Error", truncate(stderr, 500))
	}
	// Header ops apply last, after PHP's own response headers are already
	// copied in — matching Apache, where mod_headers runs on the generated
	// response rather than before it, so "Header set" can override
	// something the script itself sent and "Header unset" can remove it.
	htApplyHeaders(rw.Header(), htCfg.Headers)
	if ckey != "" && stderr == "" && cacheableResponse(status, rw.Header(), body) {
		ttl := route.Perf.PageCacheTTL
		if ttl <= 0 {
			ttl = DefaultPageCacheTTL
		}
		w.pageCache().Put(route.Domain, ckey, status, rw.Header(), body, time.Duration(ttl)*time.Second)
	}
	if cacheState != "" {
		rw.Header().Set("X-Aegis-Cache", cacheState)
	}
	rw.WriteHeader(status)
	_, _ = rw.Write(body)
}

// proxyGoRoute reverse-proxies a container/app domain's request to target
// (a fixed "127.0.0.1:port" set by svc.Docker) — the native-server equivalent
// of the nginx/Apache/Caddy proxy_pass branches in webserver.go.
func (w *WebServer) proxyGoRoute(rw http.ResponseWriter, r *http.Request, target string) {
	w.reverseProxyFor(target).ServeHTTP(rw, r)
}

// reverseProxyFor returns the cached *httputil.ReverseProxy for target,
// building it once on first use instead of on every request. Its Director
// sets X-Forwarded-Proto from the inbound connection (net/http's
// ReverseProxy already appends X-Forwarded-For itself) — the nginx/Apache/
// Caddy vhosts for the same proxy_target feature set this explicitly, so a
// proxied app behind them can tell it's behind HTTPS; without it, the same
// domain served by the native "go" backend can never tell, which breaks
// secure-cookie/HTTPS-redirect logic that only the go backend was missing.
func (w *WebServer) reverseProxyFor(target string) *httputil.ReverseProxy {
	if p, ok := w.goProxies.Load(target); ok {
		return p.(*httputil.ReverseProxy)
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: target})
	baseDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		baseDirector(req)
		scheme := "http"
		if req.TLS != nil {
			scheme = "https"
		}
		req.Header.Set("X-Forwarded-Proto", scheme)
	}
	proxy.ErrorHandler = func(rw http.ResponseWriter, r *http.Request, err error) {
		http.Error(rw, "upstream error: "+err.Error(), http.StatusBadGateway)
	}
	actual, _ := w.goProxies.LoadOrStore(target, proxy)
	return actual.(*httputil.ReverseProxy)
}

// htGate blocks dotfile paths before anything else is served: .ht* returns
// 403 (Apache's default <Files ".ht*"> semantics — the file may contain
// rewrite rules worth keeping secret), other dotfiles 404. .well-known stays
// reachable for ACME challenges, matching the panel's nginx template.
func (w *WebServer) htGate(rw http.ResponseWriter, r *http.Request, upath string) bool {
	for _, seg := range strings.Split(upath, "/") {
		if !strings.HasPrefix(seg, ".") || seg == "." || seg == "" {
			continue
		}
		if seg == ".well-known" {
			continue
		}
		if strings.HasPrefix(seg, ".ht") {
			http.Error(rw, "forbidden", http.StatusForbidden)
		} else {
			http.NotFound(rw, r)
		}
		return true
	}
	return false
}

// origURIKey carries the pre-rewrite request URI to fcgiExec.
type origURIKey struct{}

// fcgiExec builds FastCGI params from the HTTP request and calls php-fpm.
func (w *WebServer) fcgiExec(socket string, r *http.Request, scriptFile, scriptName string) (int, http.Header, []byte, string, error) {
	var params [][2]string
	add := func(k, v string) { params = append(params, [2]string{k, v}) }
	host := strings.Split(r.Host, ":")[0]
	port := "80"
	if _, p, err := net.SplitHostPort(r.Host); err == nil {
		port = p
	}
	add("GATEWAY_INTERFACE", "CGI/1.1")
	add("SERVER_SOFTWARE", "aegis-go")
	add("SERVER_NAME", host)
	add("SERVER_PORT", port)
	add("SERVER_PROTOCOL", r.Proto)
	add("REQUEST_METHOD", r.Method)
	if orig, ok := r.Context().Value(origURIKey{}).(string); ok {
		add("REQUEST_URI", orig)
		add("REDIRECT_URL", strings.SplitN(orig, "?", 2)[0])
	} else {
		add("REQUEST_URI", r.URL.RequestURI())
	}
	add("SCRIPT_NAME", scriptName)
	add("SCRIPT_FILENAME", scriptFile)
	add("DOCUMENT_ROOT", filepath.Dir(scriptFile))
	add("QUERY_STRING", r.URL.RawQuery)
	add("REMOTE_ADDR", remoteIP(r))
	add("REMOTE_PORT", r.RemoteAddr)
	add("CONTENT_TYPE", r.Header.Get("Content-Type"))
	if r.Body != nil {
		add("CONTENT_LENGTH", strconv.FormatInt(r.ContentLength, 10))
	} else {
		add("CONTENT_LENGTH", "0")
	}
	if r.TLS != nil {
		add("HTTPS", "on")
	}
	for k, vals := range r.Header {
		for _, v := range vals {
			add("HTTP_"+strings.ToUpper(strings.ReplaceAll(k, "-", "_")), v)
		}
	}
	body, _ := io.ReadAll(r.Body)
	res, err := fcgiRequest(socket, 60*time.Second, params, body)
	if err != nil {
		return 0, nil, nil, "", err
	}
	status, headers, respBody := parseCGIResponse(res.Stdout, res.Status)
	return status, headers, respBody, string(res.Stderr), nil
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// GoTLSCert loads the certificate for a hostname from the registered routes
// (used by the SNI listener). A known route with no real certificate yet
// (SSLEnabled false, or a configured one that fails to load) gets a
// lazily-generated self-signed fallback instead of an error — without this,
// tls.Config.GetCertificate returning an error makes Go send a raw
// "internal_error" TLS alert (surfaces in Chrome as
// ERR_SSL_VERSION_OR_CIPHER_MISMATCH) instead of completing the handshake,
// which is exactly what generateCaddy's "tls internal" already avoids for
// the same no-SSL-yet case (see webserver.go). A self-signed cert at least
// lets the connection complete with a normal, clickable "not private"
// warning — important now that browsers and proxies (Cloudflare, HSTS)
// increasingly attempt HTTPS by default even for a plain-HTTP-only site.
// An entirely unknown hostname (not one of our routes at all — scanner
// traffic, mostly) still errors, so this can't be used to force unbounded
// certificate generation.
func (w *WebServer) GoTLSCert(host string) (*tls.Certificate, error) {
	host = strings.ToLower(host)
	route, ok := w.GoRoutes()[host]
	if !ok {
		return nil, fmt.Errorf("no tls route for %s", host)
	}
	if route.SSL {
		if cert, err := loadCert(route.Cert, route.Key); err == nil {
			return cert, nil
		}
	}
	return w.selfSignedFallback(host)
}

func loadCert(certFile, keyFile string) (*tls.Certificate, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &cert, nil
}

// selfSignedFallback returns a self-signed certificate for host, generating
// and caching it on first use (see WebServer.fallbackCerts).
func (w *WebServer) selfSignedFallback(host string) (*tls.Certificate, error) {
	w.mu.Lock()
	if cert, ok := w.fallbackCerts[host]; ok {
		w.mu.Unlock()
		return cert, nil
	}
	w.mu.Unlock()

	cert, err := generateSelfSignedCert(host)
	if err != nil {
		return nil, fmt.Errorf("generate fallback cert for %s: %w", host, err)
	}

	w.mu.Lock()
	if w.fallbackCerts == nil {
		w.fallbackCerts = map[string]*tls.Certificate{}
	}
	w.fallbackCerts[host] = cert
	w.mu.Unlock()
	return cert, nil
}

func generateSelfSignedCert(host string) (*tls.Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host, Organization: []string{"Aegis (self-signed fallback)"}},
		DNSNames:     []string{host},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// phpSwitchPage answers a request that hit a folder whose PHP version is being
// upgraded: a short banner that reloads itself until the change is live.
// Browsers asking for a page get the banner; anything else (XHR, API clients,
// POSTs, which are not replayed) gets a plain 503 with Retry-After. The failed
// request is never re-run on the server, so a POST is not executed twice.
func (w *WebServer) phpSwitchPage(rw http.ResponseWriter, r *http.Request, info *PHPSwitchInfo) {
	h := rw.Header()
	h.Set("Retry-After", "3")
	h.Set("Cache-Control", "no-store")
	wantsPage := (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		strings.Contains(r.Header.Get("Accept"), "text/html")
	if !wantsPage {
		http.Error(rw, "PHP is being updated for this folder, retry in a few seconds", http.StatusServiceUnavailable)
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(http.StatusServiceUnavailable)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = fmt.Fprintf(rw, phpSwitchHTML, html.EscapeString(info.From), html.EscapeString(info.To))
}

// phpSwitchHTML is self-contained: no external assets, no inline event
// handlers, and no information about the server beyond the two version numbers.
const phpSwitchHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="3">
<title>Updating PHP…</title>
<style>
html{color-scheme:light dark}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;font:16px/1.5 system-ui,sans-serif;background:Canvas;color:CanvasText}
.box{max-width:30rem;margin:1rem;padding:1.5rem 1.75rem;border:1px solid color-mix(in srgb,CanvasText 20%%,transparent);border-radius:12px}
h1{font-size:1.15rem;margin:0 0 .5rem}p{margin:.25rem 0;opacity:.85}
.bar{height:4px;margin-top:1rem;border-radius:2px;background:color-mix(in srgb,CanvasText 12%%,transparent);overflow:hidden}
.bar i{display:block;height:100%%;width:40%%;background:#2563eb;animation:s 1.2s ease-in-out infinite}
@keyframes s{0%%{margin-left:-40%%}100%%{margin-left:100%%}}
</style></head><body><div class="box" role="status">
<h1>Updating PHP for this page</h1>
<p>This part of the site needs a newer PHP version than it was running on. It is being switched automatically from PHP %s to PHP %s.</p>
<p>This page will reload by itself in a moment.</p>
<div class="bar"><i></i></div>
</div><script>setTimeout(function(){location.reload()},2500)</script></body></html>`
