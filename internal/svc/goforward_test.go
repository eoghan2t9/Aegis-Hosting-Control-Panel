package svc

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"aegis/internal/config"
	"aegis/internal/store"
)

// forwardFixture is a restricted forward of /api/ to a local app that records what reached it.
func forwardFixture(t *testing.T) (*WebServer, GoRoute, *[]*http.Request) {
	t.Helper()
	got := &[]*http.Request{}
	app := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		*got = append(*got, r.Clone(context.Background()))
		_, _ = io.WriteString(rw, "from the app")
	}))
	t.Cleanup(app.Close)
	w := &WebServer{goRoutes: map[string]GoRoute{}}
	route := GoRoute{Domain: "api.example.com", Root: t.TempDir(), ProxyTarget: strings.TrimPrefix(app.URL, "http://"), ForwardPrefix: "/api/"}
	return w, route, got
}

func askForward(w *WebServer, route GoRoute, path string, secure bool, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "http://api.example.com/", nil)
	r.URL.Path, r.URL.RawPath = path, ""
	r.RemoteAddr = "203.0.113.9:50000"
	if secure {
		r.TLS = &tls.ConnectionState{}
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	w.serveGoRoute(rec, r, route)
	return rec
}

func TestForwardPassesOnlyItsPrefix(t *testing.T) {
	w, route, got := forwardFixture(t)
	if rec := askForward(w, route, "/api/key/movie", true, nil); rec.Code != 200 || rec.Body.String() != "from the app" {
		t.Fatalf("forwarded request: %d %q", rec.Code, rec.Body.String())
	}
	for _, p := range []string{"/", "/api", "/api/", "/auth/login", "/apix/key", "/API/key", "/api/../auth/login", "/api/key/../../auth/login",
		"/api//key", "/api/./key", "/x/../api/key", "/api/key\\..\\auth", "/.env"} {
		if rec := askForward(w, route, p, true, nil); rec.Code != 404 {
			t.Errorf("%q: got %d, want 404", p, rec.Code)
		}
	}
	if len(*got) != 1 {
		t.Fatalf("the app was reached %d times, want 1", len(*got))
	}
}

func TestForwardNeedsHTTPS(t *testing.T) {
	w, route, got := forwardFixture(t)
	if rec := askForward(w, route, "/api/key/movie", false, nil); rec.Code != http.StatusForbidden || len(*got) != 0 {
		t.Fatalf("plain http: %d, app reached %d times", rec.Code, len(*got))
	}
}

func TestForwardRemovesMadeUpAddresses(t *testing.T) {
	w, route, got := forwardFixture(t)
	fake := map[string]string{}
	for _, h := range visitorAddressHeaders {
		fake[h] = "198.51.100.1"
	}
	fake["X-Forwarded-Proto"] = "http"
	fake["Connection"] = "X-Forwarded-For"
	askForward(w, route, "/api/key/movie", true, fake)
	if len(*got) != 1 {
		t.Fatal("not forwarded")
	}
	h := (*got)[0].Header
	if v := h.Values("X-Forwarded-For"); len(v) != 1 || v[0] != "203.0.113.9" {
		t.Errorf("X-Forwarded-For = %q, want only the real peer", v)
	}
	if h.Get("X-Forwarded-Proto") != "https" {
		t.Errorf("X-Forwarded-Proto = %q", h.Get("X-Forwarded-Proto"))
	}
	for _, name := range visitorAddressHeaders {
		if name != "X-Forwarded-For" && h.Get(name) != "" {
			t.Errorf("%s reached the app: %q", name, h.Get(name))
		}
	}
}

func TestForwardLogsNeverHoldTheSecret(t *testing.T) {
	const secret = "s3cretKEY"
	for path, want := range map[string]string{
		"/api/" + secret + "/movie/library": "/api/_hidden_/movie/library",
		"/api/" + secret:                    "/api/_hidden_",
		"/api//" + secret + "/movie":        "/_not_forwarded_",
		"/API/" + secret:                    "/_not_forwarded_",
		"/" + secret + "/movie":             "/_not_forwarded_",
		"/apl/" + secret:                    "/_not_forwarded_",
		acmePrefix + secret:                 acmePrefix + "_token_",
	} {
		if got := forwardLogPath("/api/", path); got != want {
			t.Errorf("%q logged as %q, want %q", path, got, want)
		}
	}
	r := httptest.NewRequest("GET", "http://api.example.com/api/"+secret+"/movie?token="+secret, nil)
	r.Header.Set("Referer", "https://api.example.com/api/"+secret)
	safe := forwardLogRequest("/api/", r)
	if line := safe.URL.RequestURI() + " " + safe.Referer(); strings.Contains(line, secret) {
		t.Errorf("secret in %q", line)
	}
	if !strings.Contains(r.URL.Path, secret) || r.Referer() == "" {
		t.Error("the original request must not change")
	}
}

func TestValidateForward(t *testing.T) {
	if err := ValidateForward("127.0.0.1:8787", "/api/", "127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][2]string{
		{"0.0.0.0:8787", "/api/"}, {"localhost:8787", "/api/"}, {"10.0.0.5:80", "/api/"}, {"127.0.0.1", "/api/"}, {"127.0.0.1:0", "/api/"},
		{"127.0.0.1:99999", "/api/"}, {"127.0.0.1:08787", "/api/"}, {"127.0.0.1:8080", "/api/"}, {WebFTPAddr, "/api/"}, {SuspendedAddr, "/api/"},
		{"127.0.0.1:8787", "/"}, {"127.0.0.1:8787", ""}, {"127.0.0.1:8787", "/api"}, {"127.0.0.1:8787", "api/"}, {"127.0.0.1:8787", "/a/../"},
		{"127.0.0.1:8787", "/.well-known/"}, {"127.0.0.1:8787", "//"},
	} {
		if ValidateForward(bad[0], bad[1], "127.0.0.1:8080") == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}

// Another web server would pass every path on, so it must refuse the domain.
func TestOtherWebServersRefuseARestrictedForward(t *testing.T) {
	for _, server := range []string{"nginx", "apache", "caddy"} {
		cfg := &config.Config{}
		cfg.WebServer.Server = server
		w := NewWebServer(cfg, nil)
		err := w.Apply(&store.Domain{Domain: "api.example.com", ProxyTarget: "127.0.0.1:8787", ForwardPrefix: "/api/"}, nil, "alice")
		if err == nil || !strings.Contains(err.Error(), "native go web server") {
			t.Errorf("%s: err = %v", server, err)
		}
	}
}

func TestForwardIsStoredAndRoutedAndSuspensionDropsIt(t *testing.T) {
	ctx := context.Background()
	st, err := store.New(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dom := &store.Domain{UserID: 1, Domain: "api.example.com", DocumentRoot: t.TempDir(), WebServer: "go"}
	if err := st.CreateDomain(ctx, dom); err != nil {
		t.Fatal(err)
	}
	if err := st.SetDomainForward(ctx, dom.ID, "127.0.0.1:8787", "/api/"); err != nil {
		t.Fatal(err)
	}
	// An ordinary settings update must not drop the restriction.
	back, err := st.GetDomain(ctx, dom.ID)
	if err != nil {
		t.Fatal(err)
	}
	back.ForwardPrefix, back.ProxyTarget = "", ""
	if err := st.UpdateDomain(ctx, back); err != nil {
		t.Fatal(err)
	}
	if back, _ = st.GetDomain(ctx, dom.ID); back.ForwardPrefix != "/api/" || back.ProxyTarget != "127.0.0.1:8787" {
		t.Fatalf("stored forward: %q %q", back.ForwardPrefix, back.ProxyTarget)
	}
	cfg := &config.Config{}
	cfg.WebServer.Server = "go"
	w := NewWebServer(cfg, nil)
	if err := w.Apply(back, nil, "alice"); err != nil {
		t.Fatal(err)
	}
	if r := w.GoRoutes()["api.example.com"]; r.ForwardPrefix != "/api/" {
		t.Fatalf("route prefix = %q", r.ForwardPrefix)
	}
	w.IsSuspended = func(string) bool { return true }
	if err := w.Apply(back, nil, "alice"); err != nil {
		t.Fatal(err)
	}
	if r := w.GoRoutes()["api.example.com"]; r.ForwardPrefix != "" || r.ProxyTarget != SuspendedAddr {
		t.Fatalf("suspended route: %q %q", r.ForwardPrefix, r.ProxyTarget)
	}
}
