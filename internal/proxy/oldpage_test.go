package proxy

import (
	"net/http"
	"strings"
	"testing"
)

// The server-rendered page's routes are gone: with the app set, they are
// the app's to answer, never a console's.
func TestNoOldPageRoutes(t *testing.T) {
	setTestApp(t)
	secret := freshSecret(t)
	for _, target := range []string{"/events", "/page.js", "/devices", "/preview/x", "/approve/abc", "/change/x"} {
		for _, method := range []string{"GET", "POST"} {
			r := pageRequest(method, target)
			r.AddCookie(&http.Cookie{Name: "__Host-nearhost", Value: secret})
			w := serveHomeRequest(t, r)
			switch {
			case method == "GET" && (w.Code != http.StatusOK || w.Body.String() != appIndex):
				t.Errorf("GET %s: %d %q, want the app's index.html", target, w.Code, w.Body.String())
			case method == "POST" && w.Code != http.StatusMethodNotAllowed:
				t.Errorf("POST %s: %d, want 405", target, w.Code)
			}
		}
	}
	if w := serveHomeRequest(t, pageRequest("GET", "/_app/immutable/page.js")); w.Code != http.StatusNotFound {
		t.Errorf("GET a missing /_app/ file: %d, want 404", w.Code)
	}
}

// The old page's own icon and manifest paths are the app's now, not the
// shell's: with the app set, nothing of the shell answers there.
func TestShellAssetsAreGone(t *testing.T) {
	setTestApp(t)
	for _, target := range []string{"/icon-180.png", "/icon-192.png", "/icon-512.png"} {
		if w := serveHomeRequest(t, pageRequest("GET", target)); w.Body.String() != appIndex {
			t.Errorf("GET %s: %q, want the app's index.html", target, w.Body.String())
		}
	}
}

// With no app set the page hosts behave as with an unbuilt one: there is no
// older page to fall back to.
func TestUnsetAppIsUnbuilt(t *testing.T) {
	SetApp(testApp())
	SetApp(nil)
	for _, target := range []string{"/", "/manifest.webmanifest", "/add/project"} {
		w := serveHome(t, "1.2.3", "GET", target)
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "built without its web app") {
			t.Errorf("GET %s with no app: %d, want the unbuilt page", target, w.Code)
		}
	}
}

// The pair page names the app's manifest and touch icon, which the app
// serves.
func TestPairPageLinksTheAppsIcons(t *testing.T) {
	app := testApp()
	app["icons/apple-touch-icon-180.png"] = app["icons/icon-192.png"]
	t.Cleanup(func() { SetApp(nil) })
	SetApp(app)
	freshSecret(t)
	setFakeDevices(t)
	body := serveNet(t, netHome(), netRequest("GET", "/pair", nil)).Body.String()
	for _, want := range []string{`<link rel="manifest" href="/manifest.webmanifest">`, `<link rel="apple-touch-icon" href="/icons/apple-touch-icon-180.png">`} {
		if !strings.Contains(body, want) {
			t.Errorf("the pair page lacks %s", want)
		}
	}
	for _, target := range []string{"/manifest.webmanifest", "/icons/apple-touch-icon-180.png"} {
		if w := serveNet(t, netHome(), netRequest("GET", target, nil)); w.Code != http.StatusOK || w.Body.String() == appIndex {
			t.Errorf("GET %s: %d, want the app's file", target, w.Code)
		}
	}
}
