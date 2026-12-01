package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var shellPaths = []struct{ path, contentType string }{
	{"/sw.js", "text/javascript; charset=utf-8"},
}

// localRequest is a loopback request for host.
func localRequest(method, host, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Host = host + ":7443"
	r.RemoteAddr = "127.0.0.1:1"
	return r
}

func TestShellAtEveryPageHost(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	h := netHome()
	reqs := map[string]func(p string) *http.Request{
		"nearhost.localhost": func(p string) *http.Request { return localRequest("GET", "nearhost.localhost", p) },
		"localhost":          func(p string) *http.Request { return localRequest("GET", "localhost", p) },
		"network":            func(p string) *http.Request { return netRequest("GET", p, nil) },
	}
	for name, mk := range reqs {
		for _, sp := range shellPaths {
			w := serveNet(t, h, mk(sp.path))
			if w.Code != http.StatusOK {
				t.Errorf("%s %s: %d", name, sp.path, w.Code)
			}
			if got := w.Header().Get("Content-Type"); got != sp.contentType {
				t.Errorf("%s %s: Content-Type %q, want %q", name, sp.path, got, sp.contentType)
			}
			if c := w.Header().Values("Set-Cookie"); len(c) > 0 {
				t.Errorf("%s %s sets cookies: %v", name, sp.path, c)
			}
			if w.Header().Get("Cache-Control") != "no-cache" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Errorf("%s %s: headers %v", name, sp.path, w.Header())
			}
		}
	}
}

func TestShellNeedsNoCookie(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	for _, sp := range shellPaths {
		w := serveNet(t, netHome(), netRequest("GET", sp.path, nil))
		if w.Code != http.StatusOK {
			t.Errorf("%s unpaired: %d", sp.path, w.Code)
		}
		if len(w.Header().Values("Set-Cookie")) > 0 {
			t.Errorf("%s sets a cookie", sp.path)
		}
		for _, v := range w.Header().Values("Vary") {
			if strings.Contains(strings.ToLower(v), "cookie") {
				t.Errorf("%s varies on %q", sp.path, v)
			}
		}
	}
}

func TestShellMethods(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	for _, sp := range shellPaths {
		w := serveNet(t, netHome(), netRequest("POST", sp.path, nil))
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("POST %s: %d Allow %q", sp.path, w.Code, w.Header().Get("Allow"))
		}
		w = serveNet(t, netHome(), netRequest("HEAD", sp.path, nil))
		if w.Code != http.StatusOK || w.Body.Len() != 0 {
			t.Errorf("HEAD %s: %d with %d bytes", sp.path, w.Code, w.Body.Len())
		}
	}
}

func TestShellNotAtOtherHosts(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	r := netRequest("GET", "/sw.js", nil)
	r.Host = "web.test"
	w := serveNet(t, netHome(), r)
	if w.Code == http.StatusOK && strings.Contains(w.Body.String(), "nearhost-shell") {
		t.Error("the worker is served at another host")
	}
}

// The page's own worker is retired: /sw.js is a worker that takes over at
// once from the old one a browser still has, deletes the old one's caches
// and answers nothing. It never unregisters, as the registration at / is
// the web app's too, and the offline page it fell back to is gone.
func TestRetiredWorker(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	body := serveNet(t, netHome(), netRequest("GET", "/sw.js", nil)).Body.String()
	for _, want := range []string{"skipWaiting()", "'activate'", "'nearhost-shell-'", "caches.delete"} {
		if !strings.Contains(body, want) {
			t.Errorf("the retired worker lacks %q:\n%s", want, body)
		}
	}
	for _, bad := range []string{"'fetch'", "respondWith", "unregister", "/offline.html"} {
		if strings.Contains(body, bad) {
			t.Errorf("the retired worker has %q:\n%s", bad, body)
		}
	}
}

// Nothing registers the retired worker again, which would take the
// registration from the web app's.
func TestPairPageRegistersNoWorker(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	pair := serveNet(t, netHome(), netRequest("GET", "/pair", nil)).Body.String()
	if strings.Contains(pair, "serviceWorker") || strings.Contains(string(pairJS), "serviceWorker") {
		t.Error("the pair page registers a worker")
	}
}

func TestCSPAllowsManifest(t *testing.T) {
	for name, csp := range map[string]string{"home": homeCSP, "form": formCSP} {
		for _, want := range []string{"manifest-src 'self'", "worker-src 'self'", "frame-ancestors 'none'", "img-src 'self' data:"} {
			if !strings.Contains(csp, want) {
				t.Errorf("%s CSP lacks %q: %s", name, want, csp)
			}
		}
	}
}
