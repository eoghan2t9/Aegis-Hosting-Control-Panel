package svc

// Restricted forwarding: a domain that passes ONE path prefix on to a local port and serves nothing else.
//
// This is for publishing one part of an app that runs on this server (an API another machine calls) without
// publishing the whole app. Compared with a container's reverse proxy it
//   - forwards only paths under the prefix, over HTTPS; everything else is a 404 (certificate challenges are
//     answered from the document root, so issuing and renewing keep working),
//   - removes the address headers a visitor may have made up, so the app behind it sees exactly one
//     X-Forwarded-For entry: the real peer,
//   - keeps the first path segment after the prefix out of the logs (such an API often carries its secret there),
//     together with the query and the referrer.
// It is enforced by the native Go web server only; the other backends refuse to apply such a domain.

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

var forwardPrefixRe = regexp.MustCompile(`^(/[A-Za-z0-9_-]+)+/$`)

// visitorAddressHeaders are headers by which an app may learn who is calling. A visitor can send any of them.
var visitorAddressHeaders = []string{
	"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip", "Cf-Connecting-Ip", "True-Client-Ip",
}

// ValidateForward checks a restricted forward: the target must be a port on this server's loopback address
// that is not one of the panel's own listeners, and the prefix a plain directory such as "/api/".
func ValidateForward(target, prefix, panelAddr string) error {
	host, port, err := net.SplitHostPort(target)
	if err != nil || host != "127.0.0.1" {
		return errors.New("the target must be 127.0.0.1:PORT")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return errors.New("the target port must be between 1 and 65535")
	}
	for _, own := range []string{panelAddr, WebFTPAddr, SuspendedAddr} {
		if _, p, err := net.SplitHostPort(own); err == nil && p == port {
			return fmt.Errorf("port %s belongs to the panel itself", port)
		}
	}
	if !forwardPrefixRe.MatchString(prefix) {
		return errors.New("the path prefix must look like /name/ (letters, digits, - and _)")
	}
	return nil
}

// forwardable reports whether a request path may be passed on: under the prefix, and already in its plain form,
// so that the app behind cannot read it as some other path ("/api/../admin").
func forwardable(prefix, p string) bool {
	if !strings.HasPrefix(p, prefix) || len(p) == len(prefix) || strings.ContainsAny(p, "\\\x00") {
		return false
	}
	return path.Clean(p) == strings.TrimSuffix(p, "/")
}

// forwardLogPath is what may be written to the logs for a request to a restricted forward. Anything that is not
// plainly under the prefix is not written at all: a mistyped address could still carry the secret.
func forwardLogPath(prefix, p string) string {
	if strings.HasPrefix(p, acmePrefix) {
		return acmePrefix + "_token_"
	}
	if !forwardable(prefix, p) {
		return "/_not_forwarded_"
	}
	_, rest, more := strings.Cut(p[len(prefix):], "/")
	if more {
		return prefix + "_hidden_/" + rest
	}
	return prefix + "_hidden_"
}

// forwardLogRequest is a copy of r that is safe to hand to the log writers.
func forwardLogRequest(prefix string, r *http.Request) *http.Request {
	c := r.Clone(r.Context())
	c.URL = &url.URL{Path: forwardLogPath(prefix, r.URL.Path)}
	c.Header.Del("Referer")
	return c
}

func (w *WebServer) serveForward(rw http.ResponseWriter, r *http.Request, route GoRoute) {
	if token, ok := strings.CutPrefix(r.URL.Path, acmePrefix); ok {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || !acmeTokenRe.MatchString(token) {
			http.NotFound(rw, r)
			return
		}
		w.serveDocFile(rw, r, route, filepath.Join(route.Root, ".well-known", "acme-challenge", token))
		return
	}
	if route.ProxyTarget == "" || !forwardable(route.ForwardPrefix, r.URL.Path) {
		http.NotFound(rw, r)
		return
	}
	if r.TLS == nil {
		http.Error(rw, "https required", http.StatusForbidden)
		return
	}
	w.forwardProxyFor(route.ProxyTarget).ServeHTTP(rw, r)
}

func (w *WebServer) forwardProxyFor(target string) *httputil.ReverseProxy {
	key := "forward|" + target
	if p, ok := w.goProxies.Load(key); ok {
		return p.(*httputil.ReverseProxy)
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: target})
	baseDirector := proxy.Director
	proxy.Director = func(req *http.Request) {
		baseDirector(req)
		for _, h := range visitorAddressHeaders {
			req.Header.Del(h) // ReverseProxy then adds X-Forwarded-For with the real peer only
		}
		req.Header.Set("X-Forwarded-Proto", "https")
	}
	proxy.ErrorHandler = func(rw http.ResponseWriter, r *http.Request, err error) {
		http.Error(rw, "upstream error", http.StatusBadGateway)
	}
	actual, _ := w.goProxies.LoadOrStore(key, proxy)
	return actual.(*httputil.ReverseProxy)
}
