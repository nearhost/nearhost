package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"

	"github.com/nearhost/nearhost/internal/hostname"
)

// pageRequest is a request for target at Nearhost's page,
// nearhost.localhost, with the port the browser sends.
func pageRequest(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Host = hostname.PageHost + ":6327"
	r.RemoteAddr = "127.0.0.1:1234"
	return r
}

// localhostRequest is pageRequest at localhost, the page's other host.
func localhostRequest(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Host = "localhost:6327"
	r.RemoteAddr = "127.0.0.1:1234"
	return r
}

// serveHome provisions a home page for version and sends it one request.
func serveHome(t *testing.T, version, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	h := &Home{Version: version}
	if err := h.Provision(caddy.Context{}); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	w := httptest.NewRecorder()
	next := caddyhttp.HandlerFunc(func(http.ResponseWriter, *http.Request) error {
		t.Error("the home page passed the request on")
		return nil
	})
	if err := h.ServeHTTP(w, pageRequest(method, path), next); err != nil {
		t.Fatalf("ServeHTTP: %v", err)
	}
	return w
}

func TestHomeRefusesOtherMethods(t *testing.T) {
	setTestApp(t)
	w := serveHome(t, "1.2.3", "POST", "/")
	if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" {
		t.Errorf("POST /: status %d, Allow %q, want 405 allowing GET, HEAD", w.Code, w.Header().Get("Allow"))
	}
}

// pageRequestWith is pageRequest with body.
func pageRequestWith(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.Host = hostname.PageHost + ":6327"
	r.RemoteAddr = "127.0.0.1:1234"
	return r
}
