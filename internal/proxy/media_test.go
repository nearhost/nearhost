package proxy

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	docs "github.com/nearhost/nearhost/internal/documents"
)

// serveCollection serves a collection of one image, and a tree of the folder
// it is in, below /d/, as the core does, and returns their IDs.
func serveCollection(t *testing.T) (collection, tree string) {
	t.Helper()
	dir, err := docs.LocalFS{}.RealPath(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.FromSlash(dir), "hero.png"), []byte("png"), 0o644); err != nil {
		t.Fatal(err)
	}
	media := docs.NewCollections(time.Now)
	c := media.Add(docs.Collection{Server: docs.LocalServer, Requester: "claude",
		Files: []docs.MediaFile{{Name: "hero.png", Kind: docs.KindImage, Path: dir + "/hero.png"}}})
	tbl := docs.NewTable(time.Now)
	tr := tbl.Add(docs.LocalServer, dir, "claude", "plan.md")
	t.Cleanup(func() { SetDocuments(nil) })
	SetDocuments(docs.NewHandler(tbl, media, func(context.Context, string) (docs.FS, error) { return docs.LocalFS{}, nil }))
	return c.ID, tr.ID
}

// A collection's link gives a browser on this machine the page cookie, as a
// document's own link does: the app it leads to needs it.
func TestCollectionLinkGivesThePageCookie(t *testing.T) {
	secret := freshSecret(t)
	id, tree := serveCollection(t)
	for _, method := range []string{"GET", "HEAD"} {
		for _, target := range []string{"/d/" + id + "/", "/d/" + id} {
			w := serveHomeRequest(t, pageRequest(method, target))
			if w.Code != http.StatusFound || w.Header().Get("Location") != "/files/m/"+id {
				t.Fatalf("%s %s: %d, Location %q", method, target, w.Code, w.Header().Get("Location"))
			}
			if got := w.Header().Values("Set-Cookie"); len(got) != 1 || got[0] != pageCookieHeader(secret) {
				t.Errorf("%s %s: %d Set-Cookie values, want the page cookie", method, target, len(got))
			}
		}
	}
	for _, target := range []string{
		"/d/AAAAAAAAAAAAAAAAAAAAAA/", "/d/AAAAAAAAAAAAAAAAAAAAAA",
		"/d/" + id + "/1", "/d/" + id + "/2/hero.png", "/d/" + tree, "/d/" + tree + "/",
	} {
		w := serveHomeRequest(t, pageRequest("GET", target))
		if got := w.Header().Values("Set-Cookie"); w.Code < 300 || len(got) != 0 {
			t.Errorf("GET %s: %d with %d Set-Cookie values, want none", target, w.Code, len(got))
		}
	}
	// At localhost the redirect works, and as everywhere there sets nothing.
	w := serveHomeRequest(t, localhostRequest("GET", "/d/"+id+"/"))
	if w.Code != http.StatusFound || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("at localhost: %d with %d Set-Cookie values", w.Code, len(w.Header().Values("Set-Cookie")))
	}
}

// A redirect sets the cookie only when the handler said it is a collection's,
// and that says nothing of any other status.
func TestOnlyAnAllowedRedirectGivesThePageCookie(t *testing.T) {
	freshSecret(t)
	t.Cleanup(func() { SetDocuments(nil) })
	for _, tc := range []struct {
		allow  bool
		status int
		want   int
	}{
		{false, http.StatusFound, 0},
		{false, http.StatusMovedPermanently, 0},
		{true, http.StatusFound, 1},
		{true, http.StatusMovedPermanently, 0},
		{true, http.StatusNotFound, 0},
		{true, http.StatusServiceUnavailable, 0},
	} {
		SetDocuments(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tc.allow {
				w.(interface{ Allow302() }).Allow302()
			}
			w.Header().Set("Location", "/files/m/x")
			w.WriteHeader(tc.status)
		}))
		w := serveHomeRequest(t, pageRequest("GET", "/d/x/"))
		if got := len(w.Header().Values("Set-Cookie")); w.Code != tc.status || got != tc.want {
			t.Errorf("%d, allowed %v: %d with %d Set-Cookie values, want %d", tc.status, tc.allow, w.Code, got, tc.want)
		}
	}
}

// From the network a collection's link needs a paired device, as a document's
// does, and never gives the page cookie.
func TestCollectionLinkFromTheNetwork(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	id, tree := serveCollection(t)
	for _, target := range []string{"/d/" + id + "/", "/d/" + id + "/1/hero.png"} {
		for name, r := range map[string]*http.Request{
			"unpaired":                       netRequest("GET", target, nil),
			"a wrong device":                 withDevice(netRequest("GET", target, nil), "bad"),
			"off loopback at the local host": lanAtPageHost("GET", target),
		} {
			w := serveNet(t, netHome(), r)
			r.URL.Path = "/d/" + tree + "/hero.png"
			want := serveNet(t, netHome(), r)
			if w.Code != want.Code || w.Code != http.StatusForbidden || w.Header().Get("Location") != "" || len(w.Header().Values("Set-Cookie")) != 0 {
				t.Errorf("%s, %s: %d, Location %q, want it refused as a tree is: %d", name, target, w.Code, w.Header().Get("Location"), want.Code)
			}
		}
	}
	w := serveNet(t, netHome(), withDevice(netRequest("GET", "/d/"+id+"/", nil), "good-token"))
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/files/m/"+id || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("paired: %d, Location %q, %d Set-Cookie values; want 302 and no cookie", w.Code, w.Header().Get("Location"), len(w.Header().Values("Set-Cookie")))
	}
}
