package documents

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nearhost/nearhost/internal/testutil"
)

// playCSP and drawCSP are the policies a collection's files must carry:
// drawCSP an SVG, and playCSP any other.
const (
	playCSP = "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'"
	drawCSP = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:"
)

// overBothMedia runs test against a handler of an empty table of collections,
// once through LocalFS and once through SFTPFS.
func overBothMedia(t *testing.T, test func(t *testing.T, f *fixture)) {
	for _, over := range []string{"local", "sftp"} {
		t.Run(over, func(t *testing.T) {
			f := newFixture(t)
			if over == "sftp" {
				fsys := volumeFS{SFTPFS(inProcessSFTP(t, f.dir))}
				f.h = NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return fsys, nil })
			}
			test(t, f)
		})
	}
}

// show writes a file at each of rels below the root, holding its own rel, and
// adds a collection of them.
func (f *fixture) show(t *testing.T, rels ...string) Collection {
	t.Helper()
	var files []MediaFile
	for _, rel := range rels {
		f.write(t, rel, rel)
		kind, ok := MediaKindOf(rel)
		if !ok {
			t.Fatalf("%s isn't media", rel)
		}
		files = append(files, MediaFile{Name: path.Base(rel), Kind: kind, Path: f.root + "/" + rel})
	}
	return f.media.Add(Collection{Server: "local", Requester: "claude", Files: files})
}

// get asks for the raw (already escaped) path below /d/, with the request
// headers in header, given as name and value pairs.
func (f *fixture) get(rawPath string, header ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/d/"+rawPath, nil)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

// change makes a change to the files on disk. Windows changes no file that is
// open, nor a folder with one in it, and a file served over SFTP closes just
// after its response, so it is tried until it works.
func change(t *testing.T, what string, do func() error) {
	t.Helper()
	eventually(t, what, func() bool { return do() == nil })
}

func TestCollectionLinkLeadsToTheApp(t *testing.T) {
	f := newFixture(t)
	c := f.show(t, "hero.png")
	for _, p := range []string{c.ID, c.ID + "/", c.ID + "/?k=1"} {
		for _, method := range []string{"GET", "HEAD"} {
			rec := httptest.NewRecorder()
			f.h.ServeHTTP(rec, httptest.NewRequest(method, "/d/"+p, nil))
			if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/files/m/"+c.ID || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("%s %s: %d, Location %q, Cache-Control %q", method, p, rec.Code, rec.Header().Get("Location"), rec.Header().Get("Cache-Control"))
			}
		}
	}
	f.media.Remove(c.ID)
	for _, p := range []string{c.ID, c.ID + "/", c.ID + "/1/hero.png", "AAAAAAAAAAAAAAAAAAAAAA/"} {
		if rec := f.get(p); rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" {
			t.Errorf("%s, not served: %d, Location %q", p, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// allowingWriter counts the calls of Allow302.
type allowingWriter struct {
	*httptest.ResponseRecorder
	allowed int
}

func (w *allowingWriter) Allow302() { w.allowed++ }

// Only a served collection's own link is said to be one, by GET and HEAD: the
// page gives the browser its cookie for it.
func TestOnlyACollectionsLinkAllowsItsRedirect(t *testing.T) {
	f := newFixture(t)
	f.write(t, "site/index.html", "x")
	c := f.show(t, "hero.png")
	for p, want := range map[string]int{
		c.ID:                      1,
		c.ID + "/":                1,
		c.ID + "/1/hero.png":      0,
		c.ID + "/1":               0,
		c.ID + "/2/hero.png":      0,
		"AAAAAAAAAAAAAAAAAAAAAA/": 0,
		f.tree.ID:                 0,
		f.tree.ID + "/site":       0,
	} {
		for _, method := range []string{"GET", "HEAD"} {
			w := &allowingWriter{ResponseRecorder: httptest.NewRecorder()}
			f.h.ServeHTTP(w, httptest.NewRequest(method, "/d/"+p, nil))
			if w.allowed != want {
				t.Errorf("%s %s: %d, Allow302 called %d times, want %d", method, p, w.Code, w.allowed, want)
			}
		}
	}
}

func TestServesACollectionsFile(t *testing.T) {
	overBothMedia(t, func(t *testing.T, f *fixture) {
		c := f.show(t, "hero.png", "sound.MP3", "clip.mp4", "logo.SVG")
		for _, p := range []string{"/1/hero.png", "/1/hero.png?v=anything", "/1/hero.png?raw&theme=paper"} {
			rec := f.get(c.ID + p)
			if rec.Code != http.StatusOK || rec.Body.String() != "hero.png" {
				t.Fatalf("%s: %d %q", p, rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
				t.Errorf("%s: Content-Type = %q", p, ct)
			}
			checkHeaders(t, rec, playCSP)
			if v, ok := rec.Header()["Access-Control-Allow-Origin"]; ok {
				t.Errorf("%s: Access-Control-Allow-Origin = %q, want none", p, v)
			}
		}
		if rec := f.get(c.ID + "/2/sound.MP3"); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "audio/mpeg" {
			t.Errorf("sound.MP3: %d %q", rec.Code, rec.Header().Get("Content-Type"))
		}
		for p, csp := range map[string]string{"/2/sound.MP3": playCSP, "/3/clip.mp4": playCSP, "/4/logo.SVG": drawCSP} {
			checkHeaders(t, f.get(c.ID+p), csp)
		}
		rec := f.get(c.ID+"/1/hero.png", "Range", "bytes=0-1")
		if rec.Code != http.StatusPartialContent || rec.Body.String() != "he" {
			t.Errorf("a range: %d %q, want 206 and 2 bytes", rec.Code, rec.Body.String())
		}
	})
}

func TestOnlyListedFilesAreServed(t *testing.T) {
	overBothMedia(t, func(t *testing.T, f *fixture) {
		c := f.show(t, "hero.png", "2.png", "3.png", "4.png", "5.png", "6.png")
		f.write(t, "other.png", "SECRET")
		if rec := f.get(c.ID + "/6/6.png"); rec.Code != http.StatusOK {
			t.Fatalf("the last file: %d", rec.Code)
		}
		for _, p := range []string{
			"0/hero.png", "7/hero.png", "-1/hero.png", "+1/hero.png", "01/hero.png", "1.0/hero.png",
			"99999999999999999999/hero.png", "x/hero.png",
			"1", "1/", "1/other.png", "1/2.png", "1/HERO.png", "1/hero.png/", "1/hero.png/x", "1//hero.png",
			"other.png", "hero.png", "1/..%2Fother.png", "1/%2e%2e/other.png",
		} {
			rec := f.get(c.ID + "/" + p)
			if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SECRET") {
				t.Errorf("%s: %d %q, want 404", p, rec.Code, rec.Body.String())
			}
		}
		// A tree beside it answers for its own files alone.
		if rec := f.get(f.tree.ID + "/1/hero.png"); rec.Code != http.StatusNotFound {
			t.Errorf("the collection's file by the tree's ID: %d", rec.Code)
		}
	})
}

func TestFilesOfOneNameAreToldApart(t *testing.T) {
	overBothMedia(t, func(t *testing.T, f *fixture) {
		c := f.show(t, "before/home.png", "after/home.png")
		for p, want := range map[string]string{"/1/home.png": "before/home.png", "/2/home.png": "after/home.png"} {
			if rec := f.get(c.ID + p); rec.Code != http.StatusOK || rec.Body.String() != want {
				t.Errorf("%s: %d %q, want %q", p, rec.Code, rec.Body.String(), want)
			}
		}
	})
}

func TestOddMediaNames(t *testing.T) {
	overBothMedia(t, func(t *testing.T, f *fixture) {
		name := `my #1 café "é" 100%?.png`
		if runtime.GOOS == "windows" {
			// Windows forbids " and ? in a file name.
			name = strings.NewReplacer(`"`, "", "?", "").Replace(name)
		}
		c := f.show(t, name)
		if rec := f.get(c.ID + "/1/" + url.PathEscape(name)); rec.Code != http.StatusOK || rec.Body.String() != name {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body.String())
		}
	})
}

// A hidden folder's file is served, as nothing else in the folder is.
func TestMediaInAHiddenFolder(t *testing.T) {
	overBothMedia(t, func(t *testing.T, f *fixture) {
		c := f.show(t, ".cache/shot.png")
		if rec := f.get(c.ID + "/1/shot.png"); rec.Code != http.StatusOK {
			t.Errorf("a file in a hidden folder: %d", rec.Code)
		}
	})
}

// isMissing fails unless rec is the page for a file that isn't there.
func isMissing(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if body := rec.Body.String(); rec.Code != http.StatusNotFound || !strings.Contains(body, `data-code="documents.missing"`) || strings.Contains(body, "SECRET") {
		t.Errorf("%s: %d %q, want 404 with documents.missing", what, rec.Code, body)
	}
}

func TestMediaChangedAfterApproval(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(t *testing.T, shots, hero string)
		want string // the bytes served, "" for a file that isn't there
	}{
		{"swapped for a link", func(t *testing.T, shots, hero string) {
			change(t, "hero.png removed", func() error { return os.Remove(hero) })
			testutil.Symlink(t, "other.png", hero)
		}, ""},
		{"its folder swapped for a link", func(t *testing.T, shots, hero string) {
			change(t, "shots moved", func() error { return os.Rename(shots, shots+"-old") })
			testutil.Symlink(t, "outside", shots)
		}, ""},
		{"its folder swapped for a link to itself", func(t *testing.T, shots, hero string) {
			change(t, "shots moved", func() error { return os.Rename(shots, shots+"-old") })
			testutil.Symlink(t, "shots-old", shots)
		}, ""},
		{"its folder replaced by a file", func(t *testing.T, shots, hero string) {
			change(t, "shots moved", func() error { return os.Rename(shots, shots+"-old") })
			change(t, "a file at shots", func() error { return os.WriteFile(shots, []byte("SECRET"), 0o644) })
		}, ""},
		{"replaced by a directory", func(t *testing.T, shots, hero string) {
			change(t, "hero.png removed", func() error { return os.Remove(hero) })
			change(t, "a folder at hero.png", func() error { return os.Mkdir(hero, 0o755) })
		}, ""},
		{"deleted", func(t *testing.T, shots, hero string) {
			change(t, "hero.png removed", func() error { return os.Remove(hero) })
		}, ""},
		{"rewritten in place", func(t *testing.T, shots, hero string) {
			change(t, "hero.png written", func() error { return os.WriteFile(hero, []byte("new"), 0o644) })
		}, "new"},
		{"replaced by rename", func(t *testing.T, shots, hero string) {
			change(t, "hero.png.tmp written", func() error { return os.WriteFile(hero+".tmp", []byte("newer"), 0o644) })
			change(t, "hero.png replaced", func() error { return os.Rename(hero+".tmp", hero) })
		}, "newer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overBothMedia(t, func(t *testing.T, f *fixture) {
				c := f.show(t, "shots/hero.png")
				f.write(t, "shots/other.png", "SECRET")
				f.write(t, "outside/hero.png", "SECRET")
				link := c.ID + "/1/hero.png"
				if rec := f.get(link); rec.Code != http.StatusOK || rec.Body.String() != "shots/hero.png" {
					t.Fatalf("as approved: %d %q", rec.Code, rec.Body.String())
				}
				shots := filepath.Join(filepath.FromSlash(f.root), "shots")
				tc.do(t, shots, filepath.Join(shots, "hero.png"))
				rec := f.get(link)
				if tc.want == "" {
					isMissing(t, tc.name, rec)
				} else if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
					t.Errorf("%d %q, want the new bytes", rec.Code, rec.Body.String())
				}
			})
		})
	}
}

// The same swaps between the checks on the path and the open.
func TestMediaSwappedBeforeTheOpenIsMissing(t *testing.T) {
	for name, swap := range map[string]func(t *testing.T, shots string){
		"the file": func(t *testing.T, shots string) {
			hero := filepath.Join(shots, "hero.png")
			if err := os.Remove(hero); err != nil {
				t.Error(err)
				return
			}
			testutil.Symlink(t, "other.png", hero)
		},
		"its folder": func(t *testing.T, shots string) {
			if err := os.Rename(shots, shots+"-old"); err != nil {
				t.Error(err)
				return
			}
			testutil.Symlink(t, "outside", shots)
		},
	} {
		t.Run(name, func(t *testing.T) {
			overBothMedia(t, func(t *testing.T, f *fixture) {
				c := f.show(t, "shots/hero.png")
				f.write(t, "shots/other.png", "SECRET")
				f.write(t, "outside/hero.png", "SECRET")
				swapped := false
				beforeOpen = func(string) {
					swapped = true
					swap(t, filepath.Join(filepath.FromSlash(f.root), "shots"))
				}
				t.Cleanup(func() { beforeOpen = nil })
				isMissing(t, name, f.get(c.ID+"/1/hero.png"))
				if !swapped {
					t.Error("nothing was swapped before the open")
				}
			})
		})
	}
}

// A folder put in the file's place once it was checked is no file, though it
// opens as one.
func TestMediaReplacedByAFolderBeforeTheOpenIsMissing(t *testing.T) {
	overBothMedia(t, func(t *testing.T, f *fixture) {
		c := f.show(t, "hero.png")
		hero := filepath.Join(filepath.FromSlash(f.root), "hero.png")
		beforeOpen = func(string) {
			if err := os.Remove(hero); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(hero, 0o755); err != nil {
				t.Error(err)
			}
		}
		t.Cleanup(func() { beforeOpen = nil })
		isMissing(t, "a folder at hero.png", f.get(c.ID+"/1/hero.png"))
	})
}

// namesOpenFiles skips the test where the system can't name an open file, so
// no folder is kept.
func namesOpenFiles(t *testing.T) {
	t.Helper()
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
	default:
		t.Skip("this system can't name an open file")
	}
}

// handleFS records the folder handle each Open was given.
type handleFS struct {
	LocalFS
	handles *[]string
}

func (h handleFS) Open(ctx context.Context, root, rootHandle, p string) (File, string, error) {
	*h.handles = append(*h.handles, rootHandle)
	return h.LocalFS.Open(ctx, root, rootHandle, p)
}

// A file is bound to the folder it was approved in, which is never read again
// at a request.
func TestMediaIsBoundToItsFolder(t *testing.T) {
	namesOpenFiles(t)
	f := newFixture(t)
	c := f.show(t, "shots/hero.png")
	var handles []string
	f.h = NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return handleFS{handles: &handles}, nil })
	want := rootHandlePath(f.root + "/shots")
	if rec := f.get(c.ID + "/1/hero.png"); rec.Code != http.StatusOK || len(handles) != 1 || handles[0] != want {
		t.Fatalf("as approved: %d, opened with the folders %q, want %q", rec.Code, handles, want)
	}
	f.media.byID[c.ID].Files[0].folder = rootHandlePath(f.root)
	isMissing(t, "approved in another folder", f.get(c.ID+"/1/hero.png"))
}

// A folder that was a symlink when the user answered isn't what the file is
// bound to, whenever the link comes and goes afterwards.
func TestMediaFolderSwappedWhenApproved(t *testing.T) {
	namesOpenFiles(t)
	f := newFixture(t)
	f.write(t, "shots/hero.png", "approved")
	f.write(t, "outside/hero.png", "SECRET")
	shots := filepath.Join(filepath.FromSlash(f.root), "shots")
	link := func() {
		if err := os.Rename(shots, shots+"-old"); err != nil {
			t.Fatal(err)
		}
		testutil.Symlink(t, "outside", shots)
	}
	unlink := func() {
		if err := os.Remove(shots); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(shots+"-old", shots); err != nil {
			t.Fatal(err)
		}
	}
	add := func() Collection {
		return f.media.Add(Collection{Server: LocalServer, Requester: "claude",
			Files: []MediaFile{{Name: "hero.png", Kind: KindImage, Path: f.root + "/shots/hero.png"}}})
	}
	link()
	c := add()
	unlink()
	beforeOpen = func(string) { link() }
	t.Cleanup(func() { beforeOpen = nil })
	isMissing(t, "swapped at the answer and at the open", f.get(c.ID+"/1/hero.png"))
	beforeOpen = nil
	unlink()
	// Shown again with the folder in place, it is served.
	if again := add(); again.ID != c.ID {
		t.Fatalf("shown again: ID %q, want %q", again.ID, c.ID)
	}
	if rec := f.get(c.ID + "/1/hero.png"); rec.Code != http.StatusOK || rec.Body.String() != "approved" {
		t.Errorf("shown again: %d %q", rec.Code, rec.Body.String())
	}
}

// A folder made anew at the same path is the approved one: a build that
// clears its output doesn't end the collection.
func TestMediaInAFolderMadeAnew(t *testing.T) {
	overBothMedia(t, func(t *testing.T, f *fixture) {
		c := f.show(t, "shots/hero.png")
		if err := os.RemoveAll(filepath.Join(filepath.FromSlash(f.root), "shots")); err != nil {
			t.Fatal(err)
		}
		isMissing(t, "its folder deleted", f.get(c.ID+"/1/hero.png"))
		f.write(t, "shots/hero.png", "new")
		if rec := f.get(c.ID + "/1/hero.png"); rec.Code != http.StatusOK || rec.Body.String() != "new" {
			t.Errorf("its folder made anew: %d %q", rec.Code, rec.Body.String())
		}
	})
}

// A file approved as Shots/Hero.png and stored as shots/hero.png is one file
// where the file system ignores case.
func TestMediaApprovedInAnotherCase(t *testing.T) {
	f := newFixture(t)
	f.write(t, "shots/hero.png", "hero")
	real, err := LocalFS{}.RealPath(context.Background(), f.root+"/Shots/Hero.png")
	if err != nil {
		t.Skip("this file system tells case apart")
	}
	c := f.media.Add(Collection{Server: LocalServer, Requester: "claude",
		Files: []MediaFile{{Name: "Hero.png", Kind: KindImage, Path: real}}})
	if rec := f.get(c.ID + "/1/Hero.png"); rec.Code != http.StatusOK || rec.Body.String() != "hero" {
		t.Errorf("%s: %d %q", real, rec.Code, rec.Body.String())
	}
}

func TestSameName(t *testing.T) {
	const composed, decomposed = "caf\u00e9.png", "cafe\u0301.png"
	for _, tc := range []struct {
		goos, opened, name string
		want               bool
	}{
		{"linux", "hero.png", "hero.png", true},
		{"linux", "hero.png", "Hero.png", false},
		{"linux", decomposed, composed, false},
		{"darwin", "hero.png", "Hero.png", true},
		{"darwin", decomposed, composed, true},
		{"darwin", "other.png", "hero.png", false},
		{"windows", "hero.png", "Hero.PNG", true},
		{"windows", decomposed, composed, false},
		{"windows", "other.png", "hero.png", false},
	} {
		if got := sameName(tc.goos, tc.opened, tc.name); got != tc.want {
			t.Errorf("sameName(%s, %q, %q) = %v", tc.goos, tc.opened, tc.name, got)
		}
	}
}

// elsewhereFS says of every file it opens that it was at rel below the root.
type elsewhereFS struct {
	LocalFS
	rel string
}

func (e elsewhereFS) Open(ctx context.Context, root, rootHandle, p string) (File, string, error) {
	f, _, err := e.LocalFS.Open(ctx, root, rootHandle, p)
	return f, e.rel, err
}

// Open's answer about the file it opened counts, not the path asked for: a
// file beside the approved one is in the same folder, and is refused.
func TestMediaOpenedElsewhereIsMissing(t *testing.T) {
	f := newFixture(t)
	c := f.show(t, "hero.png")
	for rel, want := range map[string]int{"hero.png": 200, "other.png": 404, "sub/hero.png": 404, "id_ed25519": 404} {
		f.h = NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return elsewhereFS{rel: rel}, nil })
		if rec := f.get(c.ID + "/1/hero.png"); rec.Code != want {
			t.Errorf("opened at %s: %d, want %d", rel, rec.Code, want)
		}
	}
}

// The table holds only media, but a file is judged again when it is served.
func TestCollectionServesOnlyMedia(t *testing.T) {
	f := newFixture(t)
	f.write(t, "id_ed25519", "SECRET")
	f.write(t, "page.html", "SECRET")
	for _, name := range []string{"id_ed25519", "page.html"} {
		c := f.media.Add(Collection{Server: "local", Requester: "claude",
			Files: []MediaFile{{Name: "hero.png", Kind: KindImage, Path: f.root + "/" + name}}})
		isMissing(t, name, f.get(c.ID+"/1/hero.png"))
	}
}

func TestMediaOfAServerNotConnected(t *testing.T) {
	f := newFixture(t)
	c := f.show(t, "hero.png")
	for name, open := range map[string]Opener{
		"no connection": func(context.Context, string) (FS, error) { return nil, fmt.Errorf("local: %w", ErrNotConnected) },
		"a lost connection": func(context.Context, string) (FS, error) {
			return fakeFS{err: fmt.Errorf("sftp: %w", ErrNotConnected)}, nil
		},
	} {
		f.h = NewHandler(f.table, f.media, open)
		rec := f.get(c.ID + "/1/hero.png")
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `data-code="documents.not-connected"`) {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Body.String())
		}
		// Its link still leads to the app, which says so there.
		if rec := f.get(c.ID + "/"); rec.Code != http.StatusFound {
			t.Errorf("%s: the collection's link: %d", name, rec.Code)
		}
	}
}
