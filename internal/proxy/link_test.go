package proxy

import (
	"net/http"
	"strings"
	"testing"
)

// The link routes are answered at the network host alone, whatever the
// credential, and are the API's unknown paths everywhere else.
func TestLinkRoutes(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	api := setFakeAPI(t)
	var got []string
	SetLink(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(func() { SetLink(nil) })

	w := serveNet(t, netHome(), netRequest("GET", "/api/link/v1/root", nil))
	if w.Code != http.StatusNoContent || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("GET root = %d, headers %v", w.Code, w.Header())
	}
	serveNet(t, netHome(), withBearer(netRequest("POST", "/api/link/v1/unlink", nil), "good-token"))
	if want := "GET /api/link/v1/root, POST /api/link/v1/unlink"; strings.Join(got, ", ") != want {
		t.Errorf("the link was sent %q, want %s", got, want)
	}

	got = nil
	page := netRequest("GET", "/api/link/v1/root", nil)
	page.Host = "nearhost.localhost:7443"
	wantProblem(t, "the page's own host", serveNet(t, netHome(), page), http.StatusUnauthorized, "proxy.api-sign-in")
	wantProblem(t, "a core that is not networked", serveNet(t, &Home{Version: "1.2.3", WebPort: 7443}, netRequest("GET", "/api/link/v1/root", nil)), http.StatusUnauthorized, "proxy.api-sign-in")
	for _, path := range []string{"/api/link/v1", "/api/link/v10/root", "/api/link/root", "/api/%6cink/v1/root"} {
		wantProblem(t, path, serveNet(t, netHome(), netRequest("GET", path, nil)), http.StatusUnauthorized, "proxy.api-sign-in")
	}
	SetLink(nil)
	wantProblem(t, "no link set", serveNet(t, netHome(), netRequest("GET", "/api/link/v1/root", nil)), http.StatusUnauthorized, "proxy.api-sign-in")
	if len(got) != 0 {
		t.Errorf("the link was sent %q", got)
	}
	if calls := api.called(); len(calls) != 0 {
		t.Errorf("the API was sent %q", calls)
	}
}
