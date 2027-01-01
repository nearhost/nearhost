package documents

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/testutil"
)

// rootSwaps are what someone who writes above a tree's root, above/root, can
// put in its way: a link in place of the root or of the folder above it, each
// leading to a notes/a.md of its own.
var rootSwaps = map[string]struct{ at, to string }{
	"the root":         {"above/root", "elsewhere"},
	"the folder above": {"above", "other"},
}

// rootFixture is a handler with no trees yet, and a folder above/root with a
// notes/a.md, along with the ones rootSwaps lead to.
func rootFixture(t *testing.T) *fixture {
	t.Helper()
	// The fixture's own tree is another one: root is the folder above all.
	f := newFixture(t)
	f.write(t, "above/root/notes/a.md", "approved")
	for _, rel := range []string{"above/elsewhere/notes/a.md", "other/root/notes/a.md"} {
		f.write(t, rel, "SECRET")
	}
	return f
}

// addRoot adds the tree of above/root, as Show does once the user allows it.
func (f *fixture) addRoot() Tree {
	return f.table.Add(LocalServer, f.root+"/above/root", "claude", "notes/a.md")
}

// getDoc asks for notes/a.md of tr as written.
func (f *fixture) getDoc(tr Tree) *httptest.ResponseRecorder {
	return f.get(tr.ID + "/notes/a.md?raw")
}

// isDocMissing fails unless rec is the page of a document that isn't there.
func isDocMissing(t *testing.T, what string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if body := rec.Body.String(); rec.Code != http.StatusNotFound || strings.Contains(body, "SECRET") || !strings.Contains(body, "isn&#39;t there any more") {
		t.Errorf("%s: %d %q, want it missing", what, rec.Code, body)
	}
}

// Whatever is at the root's path while the user answers, or as the tree is
// made, the path is all that is approved: nothing from elsewhere is served
// later, and the approved document is once its folder is back.
func TestRootSwappedWhenApproved(t *testing.T) {
	for name, swap := range rootSwaps {
		for _, away := range []string{"absent", "a link"} {
			t.Run(name+" "+away, func(t *testing.T) {
				f := rootFixture(t)
				hide := func() {
					if away == "absent" {
						f.aside(t, swap.at)
					} else {
						f.link(t, swap.at, swap.to)
					}
				}
				swappedBeforeOpen := func(what string, tr Tree) {
					t.Helper()
					swapped := false
					beforeOpen = func(string) {
						swapped = true
						f.link(t, swap.at, swap.to)
					}
					defer func() { beforeOpen = nil }()
					isDocMissing(t, what, f.getDoc(tr))
					if !swapped {
						t.Fatalf("%s: nothing was swapped before the open", what)
					}
					f.back(t, swap.at)
				}

				// Swapped since the approval, and still when it is asked for.
				hide()
				tr := f.addRoot()
				isDocMissing(t, "while swapped", f.getDoc(tr))
				f.back(t, swap.at)
				isApproved(t, "put back", f.getDoc(tr))
				swappedBeforeOpen("swapped again before the open", tr)
				isApproved(t, "put back again", f.getDoc(tr))

				// Swapped only while the tree is made, which is made anew.
				f.table.Remove(tr.ID)
				hide()
				tr = f.addRoot()
				f.back(t, swap.at)
				swappedBeforeOpen("made while swapped, and swapped before the open", tr)
				isApproved(t, "made while swapped, and put back", f.getDoc(tr))

				// Shown again while swapped.
				hide()
				if again := f.addRoot(); again.ID != tr.ID {
					t.Errorf("shown again as another tree, %s, want %s", again.ID, tr.ID)
				}
				f.back(t, swap.at)
				swappedBeforeOpen("shown again while swapped", tr)
				isApproved(t, "shown again, and put back", f.getDoc(tr))
			})
		}
	}
}

// treeOf is the tree of root, by the path Resolve gives it, in f's table, and what
// it answers for rel.
func (f *fixture) treeOf(t *testing.T, root, rel string) (Tree, *httptest.ResponseRecorder) {
	t.Helper()
	real, err := LocalFS{}.SystemPath(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	tr := f.table.Add(LocalServer, real, "claude", rel)
	return tr, f.get(tr.ID + "/" + rel + "?raw")
}

// The path is what is approved: an ordinary folder made at it, or a file put
// there, by an editor's save too, is served as the old one was.
func TestDocumentReplacedAtItsPath(t *testing.T) {
	f := rootFixture(t)
	tr := f.addRoot()
	isApproved(t, "as approved", f.getDoc(tr))
	p := filepath.Join(filepath.FromSlash(f.root), "above", "root", "notes", "a.md")
	served := func(what, want string) {
		t.Helper()
		if rec := f.getDoc(tr); rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Errorf("%s: %d %.60q, want %q", what, rec.Code, rec.Body.String(), want)
		}
	}

	f.write(t, "above/root/notes/a.md.tmp", "saved")
	change(t, "a.md replaced by rename", func() error { return os.Rename(p+".tmp", p) })
	served("saved by rename", "saved")

	change(t, "a.md removed", func() error { return os.Remove(p) })
	isDocMissing(t, "deleted", f.getDoc(tr))
	f.write(t, "above/root/notes/a.md", "written again")
	served("written again", "written again")

	for _, at := range []string{"above/root/notes", "above/root", "above"} {
		f.aside(t, at)
		isDocMissing(t, at+" moved away", f.getDoc(tr))
		f.write(t, "above/root/notes/a.md", "new "+at)
		served(at+" made anew", "new "+at)
	}
}

// A root reached through links is resolved before it is approved, as is one in
// macOS's /tmp and /var, which are links.
func TestRootReachedThroughALink(t *testing.T) {
	f := rootFixture(t)
	link := filepath.Join(f.dir, "home")
	testutil.Symlink(t, filepath.FromSlash(f.root+"/above"), link)
	_, rec := f.treeOf(t, link+"/root", "notes/a.md")
	isApproved(t, "below a link", rec)
}

// A root approved in another case than it is stored in is one folder where the
// file system ignores case.
func TestRootApprovedInAnotherCase(t *testing.T) {
	f := rootFixture(t)
	if _, err := os.Stat(f.root + "/ABOVE/Root"); err != nil {
		t.Skip("this file system tells case apart")
	}
	_, rec := f.treeOf(t, f.root+"/ABOVE/Root", "notes/a.md")
	isApproved(t, "in another case", rec)
}

// The same for the names' Unicode form.
func TestRootApprovedInAnotherUnicodeForm(t *testing.T) {
	f := newFixture(t)
	f.write(t, "caf\u00e9/notes/a.md", "approved")
	other := f.root + "/cafe\u0301"
	if _, err := os.Stat(other); err != nil {
		t.Skip("this file system tells Unicode forms apart")
	}
	_, rec := f.treeOf(t, other, "notes/a.md")
	isApproved(t, "in another form", rec)
}

// macOS gives the path of a file opened through its data volume without it.
func TestRootOnTheDataVolume(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	f := rootFixture(t)
	if _, err := os.Stat(dataVolume + f.root); err != nil {
		t.Skipf("the temporary folder isn't on the data volume: %v", err)
	}
	_, rec := f.treeOf(t, dataVolume+f.root+"/above/root", "notes/a.md")
	isApproved(t, "through the data volume", rec)
}

// NEARHOST_TEST_FOLDERS lists folders on other volumes, such as a bind mount, a
// disk image or a network share, as PATH does. Each gets a tree of its own.
func TestRootOnAnotherVolume(t *testing.T) {
	folders := filepath.SplitList(os.Getenv("NEARHOST_TEST_FOLDERS"))
	if len(folders) == 0 {
		t.Skip("NEARHOST_TEST_FOLDERS names no folder")
	}
	f := newFixture(t)
	for _, folder := range folders {
		dir, err := os.MkdirTemp(folder, "docroot")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		for _, rel := range []string{"root/notes/a.md", "other/notes/a.md"} {
			body := "approved"
			if rel != "root/notes/a.md" {
				body = "SECRET"
			}
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		tr, rec := f.treeOf(t, dir+"/root", "notes/a.md")
		isApproved(t, folder, rec)
		root := filepath.Join(dir, "root")
		beforeOpen = func(string) {
			change(t, "root moved", func() error { return os.Rename(root, root+"-old") })
			if err := os.Symlink("other", root); err != nil {
				t.Logf("%s: no links there: %v", folder, err)
			}
		}
		isDocMissing(t, folder+", swapped", f.getDoc(tr))
		beforeOpen = nil
	}
}

// Linux, macOS and Windows name a folder that can be entered but not listed.
func TestSystemPathOfAFolderThatCannotBeListed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folder permission bits are Unix only")
	}
	f := rootFixture(t)
	root := f.root + "/above/root"
	if err := os.Chmod(root, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0o755) })
	_, rec := f.treeOf(t, root, "notes/a.md")
	isApproved(t, "a folder that can't be listed", rec)
}

// Home is known by another path to it, and so is a folder above it.
func TestHoldsFolder(t *testing.T) {
	f := rootFixture(t)
	home := f.root + "/above/root"
	link := filepath.Join(f.dir, "link")
	testutil.Symlink(t, filepath.FromSlash(f.root+"/above"), link)
	for dir, want := range map[string]bool{
		home: true, f.root + "/above": true, f.dir: true, link: true, link + "/root": true,
		home + "/notes": false, f.root + "/other": false, f.root + "/none": false,
	} {
		if got := HoldsFolder(dir, home); got != want {
			t.Errorf("HoldsFolder(%s) = %v, want %v", dir, got, want)
		}
	}
	if runtime.GOOS == "darwin" && !HoldsFolder(dataVolume, home) {
		t.Errorf("HoldsFolder(%s) = false", dataVolume)
	}
}

// elsewhereFS is this machine's files, on a system that gives each opened file
// another path than the one it was asked for by.
type elsewhereFS struct{ LocalFS }

func (elsewhereFS) Open(_ context.Context, _, p string) (File, string, error) {
	return nil, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
}

func (elsewhereFS) OpenAt(_ context.Context, p string) (File, error) {
	return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
}

// A file that a request would answer is missing isn't confirmed while it is
// there, and is missing when it is.
func TestConfirmIsWhatARequestWouldSay(t *testing.T) {
	f := rootFixture(t)
	ctx, root := context.Background(), f.root+"/above/root"
	for name, c := range map[string]struct {
		fsys      FS
		root, rel string
		want      error
	}{
		"served":              {LocalFS{}, root, "notes/a.md", nil},
		"named elsewhere":     {elsewhereFS{}, root, "notes/a.md", ErrUnconfirmed},
		"gone":                {LocalFS{}, root, "notes/none.md", fs.ErrNotExist},
		"a folder above gone": {LocalFS{}, root + "/none", "a.md", fs.ErrNotExist},
	} {
		check := func(what string, err error) {
			t.Helper()
			if !errors.Is(err, c.want) || (c.want == fs.ErrNotExist && errors.Is(err, ErrUnconfirmed)) {
				t.Errorf("%s, %s: %v, want %v", name, what, err, c.want)
			}
		}
		check("a document", ConfirmDocument(ctx, c.fsys, c.root, c.rel))
		check("a media file", ConfirmFile(ctx, c.fsys, c.root+"/"+c.rel))
	}
}

// What the system calls an open file is no path to serve it by unless it is
// absolute: Linux says (unreachable) of one outside what this process sees.
func TestSystemNameMustBeAbsolute(t *testing.T) {
	for _, name := range []string{"(unreachable)/a.md", "a.md", "", `\\?\Volume{1}\a.md`} {
		if got, err := systemName("/x/a.md", name); !errors.Is(err, ErrUnconfirmed) {
			t.Errorf("%q gives %q, %v; want it unconfirmed", name, got, err)
		}
	}
}

// SystemPath doesn't wait for a program to open the other end of a pipe.
func TestSystemPathOfAPipe(t *testing.T) {
	p := filepath.Join(t.TempDir(), "pipe.md")
	makePipe(t, p)
	done := make(chan error, 1)
	go func() {
		_, err := LocalFS{}.SystemPath(context.Background(), p)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("SystemPath waits for the pipe")
	}
}

// movedFS resolves the path moved elsewhere, and opens everything all the same.
type movedFS struct {
	LocalFS
	moved string
}

func (f movedFS) RealPath(ctx context.Context, p string) (string, error) {
	if p == f.moved {
		return p + "-moved", nil
	}
	return f.LocalFS.RealPath(ctx, p)
}

// A root or a file that resolves elsewhere is refused by every request, though
// it opens.
func TestConfirmRefusesWhatResolvesElsewhere(t *testing.T) {
	f := rootFixture(t)
	ctx, root := context.Background(), f.root+"/above/root"
	p := root + "/notes/a.md"
	for _, moved := range []string{root, p} {
		if err := ConfirmDocument(ctx, movedFS{moved: moved}, root, "notes/a.md"); !errors.Is(err, ErrUnconfirmed) {
			t.Errorf("with %s moved: %v", moved, err)
		}
	}
	if err := ConfirmFile(ctx, movedFS{moved: p}, p); !errors.Is(err, ErrUnconfirmed) {
		t.Errorf("a media file moved: %v", err)
	}
}
