package documents

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/testutil"
)

// swapBeforeOpen sets beforeOpen, for the test, to swap f's root/notes for a
// symlink to dir/outside once the served path has been checked, as an agent
// that writes in the tree could between the check and the open.
func swapBeforeOpen(t *testing.T, f *fixture) {
	t.Helper()
	outside := filepath.Join(f.dir, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "a.md"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(f.root, "notes")
	beforeOpen = func(string) {
		if err := os.Rename(notes, notes+"-old"); err != nil {
			t.Error(err)
			return
		}
		testutil.Symlink(t, outside, notes)
	}
	t.Cleanup(func() { beforeOpen = nil })
}

func TestSwapBetweenCheckAndOpenIsMissing(t *testing.T) {
	f := newFixture(t)
	f.write(t, "notes/a.md", "# A")
	swapBeforeOpen(t, f)
	rec := f.do(t, "GET", "notes/a.md?raw")
	if rec.Code != 404 || strings.Contains(rec.Body.String(), "SECRET") || !strings.Contains(rec.Body.String(), "isn&#39;t there any more") {
		t.Errorf("swapped before the open: %d %q", rec.Code, rec.Body.String())
	}
}

func TestSwapBetweenCheckAndOpenOverSFTPIsMissing(t *testing.T) {
	f := newFixture(t)
	f.write(t, "notes/a.md", "# A")
	client := inProcessSFTP(t, f.dir)
	remote := NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return volumeFS{SFTPFS(client)}, nil })
	swapBeforeOpen(t, f)
	rec := httptest.NewRecorder()
	remote.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/d/"+f.tree.ID+"/notes/a.md?raw", nil))
	if rec.Code != 404 || strings.Contains(rec.Body.String(), "SECRET") || !strings.Contains(rec.Body.String(), "isn&#39;t there any more") {
		t.Errorf("swapped before the open over SFTP: %d %q", rec.Code, rec.Body.String())
	}
}

// openTree makes dir/notes/a.md and dir/outside/a.md and returns the
// resolved dir and the path of notes/a.md.
func openTree(t *testing.T) (dir, p string) {
	t.Helper()
	dir, err := LocalFS{}.RealPath(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"notes/a.md", "outside/a.md"} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, dir + "/notes/a.md"
}

// swapNotes puts a symlink to dir/outside in place of dir/notes.
func swapNotes(t *testing.T, dir string) {
	t.Helper()
	notes := filepath.Join(dir, "notes")
	if err := os.Rename(notes, notes+"-old"); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, filepath.Join(dir, "outside"), notes)
}

// unswapNotes undoes swapNotes.
func unswapNotes(t *testing.T, dir string) {
	t.Helper()
	if err := unlinkNotes(dir); err != nil {
		t.Fatal(err)
	}
}

// linkNotes is swapNotes for a goroutine that can't end the test. A test calls
// swapNotes first, which skips it where symlinks can't be made.
func linkNotes(dir string) error {
	notes := filepath.Join(dir, "notes")
	if err := os.Rename(notes, notes+"-old"); err != nil {
		return err
	}
	return os.Symlink(filepath.Join(dir, "outside"), notes)
}

// unlinkNotes is unswapNotes for a goroutine that can't end the test.
func unlinkNotes(dir string) error {
	notes := filepath.Join(dir, "notes")
	if err := os.Remove(notes); err != nil {
		return err
	}
	return os.Rename(notes+"-old", notes)
}

func TestOpenedPathNamesTheFile(t *testing.T) {
	_, p := openTree(t)
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := openedPath(f)
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
	default:
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("openedPath on %s = %q, %v; want ErrUnsupported", runtime.GOOS, got, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	// macOS and Windows may spell the path in another case.
	if !strings.EqualFold(slashed(runtime.GOOS, got), p) {
		t.Errorf("openedPath = %q, want %q", got, p)
	}
}

func TestSameFileAt(t *testing.T) {
	dir, p := openTree(t)
	open := func() *os.File {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	// Each file is closed once checked: Windows refuses to rename a folder
	// that holds an open file, which would stop the next swap.
	f := open()
	if !sameFileAt(f, p) {
		t.Error("an unchanged file is not the one at its path")
	}
	f.Close()
	// Swapped before the open, and still swapped.
	swapNotes(t, dir)
	f = open()
	if sameFileAt(f, p) {
		t.Error("a file opened through a swapped folder passes")
	}
	f.Close()
	// Swapped before the open, and swapped back before the check. The file
	// is open in dir/outside, so notes can be swapped back with it open.
	f = open()
	defer f.Close()
	unswapNotes(t, dir)
	if sameFileAt(f, p) {
		t.Error("a file opened through a folder swapped back passes")
	}
}

func TestOpenedBelow(t *testing.T) {
	const composed, decomposed = "/Users/Jos\u00e9/p", "/Users/Jose\u0301/p"
	for _, tc := range []struct {
		goos, root, file, want string // want is "" for a file refused
	}{
		{"linux", "/home/u/p", "/home/u/p/notes/a.md", "notes/a.md"},
		{"linux", "/home/u/p", "/home/u/outside/a.md", ""},
		{"linux", "/home/u/p", "/home/u/p2/a.md", ""},
		{"linux", "/home/u/p", "/home/u/p/.git/a.md", ""},
		{"linux", "/home/u/p", "/home/u/P/a.md", ""},
		{"linux", "/home/u/p", "/home/u/p/a.md (deleted)", ""},
		{"linux", "/home/u/p", "/home/u/p", ""},
		{"linux", "/home/u/p", "/home/u/p/", ""},
		{"linux", "/home/u/p", "/srv/home/u/p/a.md", ""},
		{"linux", "/home/u/p", "(unreachable)/home/u/p/a.md", ""},
		{"darwin", "/Users/u/p", "/Users/u/p/a.md (deleted)", "a.md (deleted)"},
		{"darwin", "/Users/u/p", "/Users/u/.ssh/id_ed25519", ""},
		{"darwin", "/Users/u/p", "/Users/u/outside/a.md", ""},
		// The data volume, which the system leaves out.
		{"darwin", "/System/Volumes/Data/Users/u/p", "/Users/u/p/n/a.md", "n/a.md"},
		{"darwin", "/System/Volumes/Data/Users/u/p", "/Users/u/q/a.md", ""},
		{"darwin", "/Users/u/p", "/System/Volumes/Data/Users/u/p/a.md", ""},
		// Case counts only where the volume tells it apart.
		{"darwin", "/Users/u/Proj", "/Users/u/proj/Notes/a.md", "Notes/a.md"},
		{"darwin, case-sensitive", "/Users/u/Proj", "/Users/u/proj/a.md", ""},
		{"darwin, case-sensitive", "/Users/u/Proj", "/Users/u/Proj/a.md", "a.md"},
		// The Unicode form never does, and the path below is as stored.
		{"darwin", composed, decomposed + "/cafe\u0301.md", "cafe\u0301.md"},
		{"darwin, case-sensitive", decomposed, composed + "/a.md", "a.md"},
		{"darwin", composed, "/Users/Jose\u0301/.ssh/id", ""},
		{"linux", composed, decomposed + "/a.md", ""},
		{"windows", "C:/Users/u/p", `\\?\C:\Users\u\p\notes\a.md`, "notes/a.md"},
		{"windows", "c:/Users/u/p", `\\?\C:\Users\u\p\a.md`, "a.md"},
		{"windows", "C:/Users/u/p", `\\?\C:\Users\u\.ssh\a.md`, ""},
		{"windows", "C:/Users/u/p", `\\?\C:\Users\u\outside\a.md`, ""},
		{"windows", "C:/Users/u/Proj", `\\?\C:\Users\u\proj\a.md`, ""},
		{"windows", "C:/Users/u/Proj", `\\?\C:\Users\u\Proj\Notes\a.md`, "Notes/a.md"},
		{"windows", "C:/Users/Jos\u00e9/p", `\\?\C:\Users\José\p\a.md`, "a.md"},
		{"windows", "//srv/share/p", `\\?\UNC\srv\share\p\a.md`, "a.md"},
		{"windows", "//srv/share/p", `\\?\UNC\SRV\Share\p\a.md`, "a.md"},
		{"windows", "//srv/share", `\\?\UNC\srv\share\a.md`, "a.md"},
		{"windows", "//srv/share/p", `\\?\UNC\srv\other\p\a.md`, ""},
		{"windows", "D:", `\\?\D:\a.md`, "a.md"},
		{"windows", "D:/", `\\?\D:\n\a.md`, "n/a.md"},
		// A subst or mapped drive is never what the system says.
		{"windows", "Z:/p", `\\?\D:\work\p\a.md`, ""},
	} {
		goos, _, sensitive := strings.Cut(tc.goos, ", ")
		got, ok := openedBelow(goos, tc.root, tc.file, sensitive)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("openedBelow(%s, %q, %q) = %q, %v; want %q", tc.goos, tc.root, tc.file, got, ok, tc.want)
		}
	}
}

func TestLocalOpenGivesThePathBelowTheRoot(t *testing.T) {
	dir, p := openTree(t)
	r, rel, err := LocalFS{}.Open(context.Background(), dir, p)
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if rel != "notes/a.md" {
		t.Errorf("Open's path below the root = %q, want notes/a.md", rel)
	}
}

func TestLocalOpenRefusesASwappedRoot(t *testing.T) {
	// The root, dir/notes, swapped for a link after it was checked. A
	// folder below the root swapped is TestSwapBetweenCheckAndOpenIsMissing.
	dir, p := openTree(t)
	swapNotes(t, dir)
	if r, rel, err := (LocalFS{}).Open(context.Background(), dir+"/notes", p); !errors.Is(err, fs.ErrNotExist) {
		if r != nil {
			b, _ := io.ReadAll(r)
			r.Close()
			t.Errorf("Open through a swapped folder read %q as %q, %v; want fs.ErrNotExist", b, rel, err)
			return
		}
		t.Errorf("Open through a swapped folder err = %v, want fs.ErrNotExist", err)
	}
}

func TestSFTPOpenRefusesASwappedPath(t *testing.T) {
	dir, p := openTree(t)
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	swapNotes(t, dir)
	if r, _, err := fsys.Open(context.Background(), dir, p); !errors.Is(err, fs.ErrNotExist) {
		if r != nil {
			r.Close()
		}
		t.Errorf("Open over SFTP through a swapped folder err = %v, want fs.ErrNotExist", err)
	}
}

// setSFTPCheckHook sets sftpCheckHook for the test.
func setSFTPCheckHook(t *testing.T, hook func(stage string)) {
	t.Helper()
	sftpCheckHook = hook
	t.Cleanup(func() { sftpCheckHook = nil })
}

func TestSFTPFileGrowingWhileCheckedIsServed(t *testing.T) {
	dir, p := openTree(t)
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	grown := false
	setSFTPCheckHook(t, func(stage string) {
		if stage != "fstat" || grown {
			return
		}
		grown = true
		g, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer g.Close()
		if _, err := g.WriteString(" and more"); err != nil {
			t.Error(err)
		}
	})
	r, _, err := fsys.Open(context.Background(), dir, p)
	if err != nil {
		t.Fatalf("a file written to while it was checked: %v", err)
	}
	defer r.Close()
	if b, err := io.ReadAll(r); err != nil || string(b) != "notes/a.md and more" {
		t.Errorf("read %q, %v", b, err)
	}
}

func TestSFTPFolderSwappedDuringCheckIsMissing(t *testing.T) {
	dir, p := openTree(t)
	// The file in the tree and the one outside look alike to SFTP, so only
	// the second look at the folders can tell.
	same := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, name := range []string{p, filepath.Join(dir, "outside", "a.md")} {
		if err := os.WriteFile(name, []byte("SIXBYT"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, same, same); err != nil {
			t.Fatal(err)
		}
	}
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	// Swapped for the open, back for the walk, swapped again after it.
	swapNotes(t, dir)
	setSFTPCheckHook(t, func(stage string) {
		switch stage {
		case "walk":
			unswapNotes(t, dir)
		case "fstat":
			swapNotes(t, dir)
		}
	})
	if r, _, err := fsys.Open(context.Background(), dir, p); !errors.Is(err, fs.ErrNotExist) {
		if r != nil {
			r.Close()
		}
		t.Errorf("Open over SFTP with a folder swapped during the check err = %v, want fs.ErrNotExist", err)
	}
}

func TestOpenedFileIsJudgedByItsOwnName(t *testing.T) {
	// The last element swapped for a link inside the tree after the
	// checks: the rules apply to the file opened.
	t.Run("hidden", func(t *testing.T) {
		f := newFixtureAt(t, ".ssh")
		f.write(t, "a.md", "# A")
		f.write(t, "id_ed25519", "SECRET")
		a := filepath.Join(f.root, "a.md")
		beforeOpen = func(string) {
			if err := os.Remove(a); err != nil {
				t.Error(err)
				return
			}
			testutil.Symlink(t, "id_ed25519", a)
		}
		t.Cleanup(func() { beforeOpen = nil })
		if rec := f.do(t, "GET", "a.md?raw"); rec.Code != 404 || strings.Contains(rec.Body.String(), "SECRET") {
			t.Errorf("a.md swapped for a link to id_ed25519: %d %q", rec.Code, rec.Body.String())
		}
	})
	t.Run("asset", func(t *testing.T) {
		f := newFixture(t)
		f.write(t, "app.js", "run()")
		f.write(t, "secrets.json", `{"k":1}`)
		js := filepath.Join(f.root, "app.js")
		beforeOpen = func(string) {
			if err := os.Remove(js); err != nil {
				t.Error(err)
				return
			}
			testutil.Symlink(t, "secrets.json", js)
		}
		t.Cleanup(func() { beforeOpen = nil })
		rec := f.do(t, "GET", "app.js")
		if ct := rec.Header().Get("Content-Type"); strings.Contains(ct, "javascript") {
			t.Errorf("app.js swapped for a link to secrets.json served as %q", ct)
		}
		if _, ok := rec.Header()["Access-Control-Allow-Origin"]; ok {
			t.Error("app.js swapped for a link to secrets.json got Access-Control-Allow-Origin")
		}
	})
}

func TestFolderAboveRootSwappedServesNothing(t *testing.T) {
	// The tree's root is dir/a/root. dir/a is swapped for a link to dir/b,
	// which holds a root/ of its own, after the checks: the file opened then
	// isn't below the root's path.
	f := newFixtureAt(t, "a/root")
	f.write(t, "notes/x.md", "# X")
	b := filepath.Join(f.dir, "b", "root", "notes")
	if err := os.MkdirAll(b, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, "x.md"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(f.dir, "a")
	beforeOpen = func(string) {
		if err := os.Rename(a, a+"-old"); err != nil {
			t.Error(err)
			return
		}
		testutil.Symlink(t, filepath.Join(f.dir, "b"), a)
	}
	t.Cleanup(func() { beforeOpen = nil })
	rec := f.do(t, "GET", "notes/x.md?raw")
	if rec.Code != 404 || strings.Contains(rec.Body.String(), "SECRET") || !strings.Contains(rec.Body.String(), "isn&#39;t there any more") {
		t.Errorf("folder above the root swapped: %d %q", rec.Code, rec.Body.String())
	}
}

func TestUnreadableRootStillServes(t *testing.T) {
	// A root the laptop may search but not list can't be opened. Only the
	// file is, so it is no obstacle.
	if runtime.GOOS == "windows" {
		t.Skip("folder permission bits are Unix only")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	dir, err := LocalFS{}.RealPath(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := dir + "/root"
	if err := os.MkdirAll(root+"/notes", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/notes/a.md", []byte("# A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(root, 0o755) })
	tbl := NewTable(time.Now)
	tr := tbl.Add(LocalServer, root, "claude", "notes/a.md")
	h := NewHandler(tbl, NewCollections(time.Now), func(context.Context, string) (FS, error) { return LocalFS{}, nil })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/d/"+tr.ID+"/notes/a.md?raw", nil))
	if rec.Code != 200 || rec.Body.String() != "# A" {
		t.Errorf("a file below an unreadable root: %d %q", rec.Code, rec.Body.String())
	}
}

func TestFileDeletedAfterOpenIsMissing(t *testing.T) {
	// /proc names a file deleted since it was opened "… (deleted)".
	if runtime.GOOS != "linux" {
		t.Skip("only Linux names a deleted file this way")
	}
	dir, p := openTree(t)
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if rel, ok := openedBelowRoot(f, dir, p); ok {
		t.Errorf("a file deleted after the open is %q below the root, want it refused", rel)
	}
}

// touchFolderDuringChecks sets sftpCheckHook to give dir/notes a new
// modification time in the middle of each of the first n checks, as a write
// to the folder does, and returns the number of checks begun. The waits
// between tries are cut short for the test.
func touchFolderDuringChecks(t *testing.T, dir string, n int32) *atomic.Int32 {
	t.Helper()
	pause := openPause
	openPause = time.Microsecond
	t.Cleanup(func() { openPause = pause })
	checks := new(atomic.Int32)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	setSFTPCheckHook(t, func(stage string) {
		switch {
		case stage == "walk":
			checks.Add(1)
		case stage == "fstat" && checks.Load() <= n:
			at = at.Add(time.Minute)
			if err := os.Chtimes(filepath.Join(dir, "notes"), at, at); err != nil {
				t.Error(err)
			}
		}
	})
	return checks
}

func TestSFTPFolderWrittenDuringChecksIsServedOnceItSettles(t *testing.T) {
	dir, p := openTree(t)
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	// Two checks, which was as many as Open once made. The folders above
	// the test's own are on the path too, and other tests write there, so
	// the later tries are left spare.
	const written = 2
	checks := touchFolderDuringChecks(t, dir, written)
	r, rel, err := fsys.Open(context.Background(), dir, p)
	if err != nil {
		t.Fatalf("a folder written to during %d checks: %v", written, err)
	}
	defer r.Close()
	if b, err := io.ReadAll(r); err != nil || string(b) != "notes/a.md" || rel != "notes/a.md" {
		t.Errorf("read %q as %q, %v", b, rel, err)
	}
	if n := checks.Load(); n <= written {
		t.Errorf("%d checks, want more than %d", n, written)
	}
}

func TestSFTPFolderWrittenDuringEveryCheckIsChanging(t *testing.T) {
	dir, p := openTree(t)
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	checks := touchFolderDuringChecks(t, dir, openTries)
	r, _, err := fsys.Open(context.Background(), dir, p)
	if r != nil {
		r.Close()
	}
	if !errors.Is(err, ErrChanging) {
		t.Fatalf("err = %v, want ErrChanging", err)
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Error("ErrChanging reads as a missing file")
	}
	if n := checks.Load(); n != openTries {
		t.Errorf("%d checks, want %d", n, openTries)
	}
	if brokenClient(context.Background(), err) {
		t.Error("a folder that keeps changing dropped the pooled client")
	}
}

// A swap is refused at the first check: only a change in size or time is
// tried again.
func TestSFTPSwappedPathIsCheckedOnce(t *testing.T) {
	dir, p := openTree(t)
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	swapNotes(t, dir)
	checks := 0
	setSFTPCheckHook(t, func(stage string) {
		if stage == "walk" {
			checks++
		}
	})
	r, _, err := fsys.Open(context.Background(), dir, p)
	if r != nil {
		r.Close()
	}
	if !errors.Is(err, fs.ErrNotExist) || checks != 1 {
		t.Errorf("err = %v after %d checks, want fs.ErrNotExist after 1", err, checks)
	}
}

func TestSFTPOpenStopsTryingWhenTheRequestEnds(t *testing.T) {
	dir, p := openTree(t)
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The request ends in the middle of the first check, which also sees
	// the folder change.
	var checks atomic.Int32
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	ended := make(chan struct{})
	setSFTPCheckHook(t, func(stage string) {
		switch stage {
		case "walk":
			checks.Add(1)
		case "fstat":
			if err := os.Chtimes(filepath.Join(dir, "notes"), at, at); err != nil {
				t.Error(err)
			}
			cancel()
		case "end":
			close(ended)
		}
	})
	r, _, err := fsys.Open(ctx, dir, p)
	if r != nil {
		r.Close()
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the request's cancellation", err)
	}
	// Open returns at the cancel; the check it was in ends just after.
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("Open's work went on after the request ended")
	}
	if n := checks.Load(); n != 1 {
		t.Errorf("%d checks, want 1", n)
	}
}

func TestChangingPage(t *testing.T) {
	tbl := NewTable(time.Now)
	tr := tbl.Add("apollo", "/srv/app", "claude", "plan.md")
	h := NewHandler(tbl, NewCollections(time.Now), func(context.Context, string) (FS, error) {
		return fakeFS{err: &fs.PathError{Op: "open", Path: "/srv/app/plan.md", Err: ErrChanging}}, nil
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/d/"+tr.ID+"/plan.md", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("status %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	for _, want := range []string{"folder keeps changing", "/srv/app/plan.md", "apollo", "Reload this page"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("page lacks %q:\n%s", want, rec.Body.String())
		}
	}
	checkHeaders(t, rec, mdCSP)
}

// checkOpened opens p over client and returns what compareOpened, with lstat
// in place of the client's when it is set, gives for it.
func checkOpened(t *testing.T, client *sftp.Client, p string, lstat func(string) (fs.FileInfo, error)) error {
	t.Helper()
	fsys := SFTPFS(client).(sftpFS)
	if lstat != nil {
		fsys.lstat = lstat
	}
	file, err := client.Open(serverPath(p))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, err = fsys.compareOpened(file, serverPath(p))
	return err
}

// pinAbove is lstat with the first answer for each folder above dir, the
// test's own, kept: other tests write in those, which a check would see as
// changing. They are asked for all the same, so a check takes as long.
func pinAbove(dir string, lstat func(string) (fs.FileInfo, error)) func(string) (fs.FileInfo, error) {
	var above sync.Map
	return func(name string) (fs.FileInfo, error) {
		info, err := lstat(name)
		if err == nil && !strings.HasPrefix(name, serverPath(dir)) {
			first, _ := above.LoadOrStore(name, info)
			info = first.(fs.FileInfo)
		}
		return info, err
	}
}

// touch gives name the modification time n minutes after a time in the past.
func touch(t *testing.T, name string, n int) {
	t.Helper()
	at := time.Unix(1796890000, 0).Add(time.Duration(n) * time.Minute)
	if err := os.Chtimes(name, at, at); err != nil {
		t.Error(err)
	}
}

// The changes come just before a chosen look at a folder. A link in place of
// notes is only in the answer: Windows refuses to rename a folder that holds
// an open file, and the one being checked is in notes.
func TestCompareOpenedSeesAFolderChange(t *testing.T) {
	type look struct {
		link       bool // notes is a symlink
		time, over int  // the modification times of notes and the folder above it
	}
	for _, tc := range []struct {
		name  string
		looks [3]look
		want  error
	}{
		{"no change", [3]look{}, nil},
		{"a link from the first look", [3]look{{link: true}, {link: true}, {link: true}}, errMoved},
		{"a link from the second look", [3]look{{}, {link: true}, {link: true}}, errMoved},
		{"a link from the third look", [3]look{{}, {}, {link: true}}, errMoved},
		{"a new time from the second look", [3]look{{}, {time: 1}, {time: 1}}, errChanged},
		{"a new time from the third look", [3]look{{}, {}, {time: 1}}, errChanged},
		{"a new time in the second look only", [3]look{{}, {time: 1}, {}}, errChanged},
		{"a new time above, then a link", [3]look{{}, {over: 1}, {over: 1, link: true}}, errMoved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, p := openTree(t)
			client := inProcessSFTP(t, dir)
			real := pinAbove(dir, SFTPFS(client).(sftpFS).lstat)
			// Each folder is asked for once a look, and a look ends before
			// the next begins, so each has a count of its own.
			var overLooks, notesLooks int
			err := checkOpened(t, client, p, func(name string) (fs.FileInfo, error) {
				switch name {
				case serverPath(dir):
					touch(t, dir, tc.looks[overLooks].over)
					overLooks++
				case serverPath(dir) + "/notes":
					l := tc.looks[notesLooks]
					notesLooks++
					if l.link {
						return fakeInfo{mode: fs.ModeSymlink}, nil
					}
					touch(t, filepath.Join(dir, "notes"), l.time)
				}
				return real(name)
			})
			if err != tc.want {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// Of several elements that fail, the first from the root down decides.
func TestCompareOpenedGivesTheFirstFailure(t *testing.T) {
	dir, p := openTree(t)
	client := inProcessSFTP(t, dir)
	notes, file := serverPath(dir)+"/notes", serverPath(p)
	link := fakeInfo{mode: fs.ModeSymlink}
	regular := fakeInfo{}
	for _, tc := range []struct {
		name    string
		info    fs.FileInfo // what notes is
		err     error       // or its error
		fileErr error
		want    error
	}{
		{"denied, then missing", nil, fs.ErrPermission, fs.ErrNotExist, fs.ErrPermission},
		{"missing, then denied", nil, fs.ErrNotExist, fs.ErrPermission, errMoved},
		{"a link, then denied", link, nil, fs.ErrPermission, errMoved},
		{"a file, then denied", regular, nil, fs.ErrPermission, errMoved},
	} {
		real := SFTPFS(client).(sftpFS).lstat
		err := checkOpened(t, client, p, func(name string) (fs.FileInfo, error) {
			switch name {
			case notes:
				return tc.info, tc.err
			case file:
				return nil, tc.fileErr
			}
			return real(name)
		})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

// lookGate answers the lookups of notes, the folder above it and the file in
// it in an order a test chooses: before runs ahead of the nth lookup of one of
// them, and may wait for others to be answered.
type lookGate struct {
	// held is a lookup the check doesn't make until those that wait for it
	// are answered, which is how it keeps the order from happening.
	held string

	mu       sync.Mutex
	answered map[string]int
	asked    map[string]int
	// missed is set when a lookup went ahead of one it was to follow, so the
	// order was not replayed.
	missed bool
}

// answeredBy waits until the nth lookup of name is answered. It gives up in
// the end, as another check may never ask for it before the lookup that waits.
func (g *lookGate) answeredBy(name string, n int) {
	limit := time.Second
	if name == g.held {
		limit = 100 * time.Millisecond // it is always waited out
	}
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(time.Millisecond) {
		g.mu.Lock()
		done := g.answered[name] >= n
		g.mu.Unlock()
		if done {
			return
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if name != g.held || g.asked[name] > 0 {
		g.missed = true
	}
}

// Swaps timed between the answers of one look: the file outside is opened
// through a link, and looked up through it too, so that it matches itself.
// Answers in these orders got it past a check whose steps were one look at the
// folders and the file, or one at the folders and one at the file.
func TestSwapBetweenAnswersIsRefused(t *testing.T) {
	const above, notes, file = "above", "notes", "file"
	for _, tc := range []struct {
		name string
		held string // see lookGate
		// before and after run around the nth lookup of an element, which
		// gives their error.
		before, after func(g *lookGate, swap func() error, what string, n int) error
	}{
		{
			name: "the file is answered before the folders",
			held: file,
			before: func(g *lookGate, swap func() error, what string, n int) error {
				switch {
				case what == above && n == 1:
					g.answeredBy(file, 1)
					return swap()
				case what == notes && n == 1:
					g.answeredBy(file, 1)
					g.answeredBy(above, 1)
				}
				return nil
			},
		},
		{
			name: "a folder is answered before the one above it",
			before: func(g *lookGate, swap func() error, what string, n int) error {
				switch {
				case what == notes && n == 1:
					return swap()
				case what == above && n == 1:
					g.answeredBy(notes, 1)
				case what == notes && n == 2:
					g.answeredBy(file, 1)
					g.answeredBy(above, 2)
					return swap()
				}
				return nil
			},
			after: func(_ *lookGate, swap func() error, what string, n int) error {
				if what == notes && n == 1 {
					return swap()
				}
				return nil
			},
		},
	} {
		// replay reports whether the answers came in the order.
		replay := func(t *testing.T) bool {
			dir, p := openTree(t)
			client := inProcessSFTP(t, dir)
			real := SFTPFS(client).(sftpFS).lstat
			// Each swap gives the folder above a time of its own, as swaps
			// in different seconds do. No swap renames a folder that holds
			// the open file, which Windows refuses: that is in outside.
			swapNotes(t, dir)
			touch(t, dir, 1)
			swaps, linked := 1, true
			swap := func() error {
				change := linkNotes
				if linked {
					change = unlinkNotes
				}
				if err := change(dir); err != nil {
					t.Errorf("swapping notes: %v", err)
					return err
				}
				linked = !linked
				swaps++
				touch(t, dir, swaps)
				return nil
			}
			whats := map[string]string{serverPath(dir): above, serverPath(dir) + "/notes": notes, serverPath(p): file}
			g := &lookGate{held: tc.held, answered: map[string]int{}, asked: map[string]int{}}
			err := checkOpened(t, client, p, func(name string) (fs.FileInfo, error) {
				what := whats[name]
				if what == "" {
					return real(name)
				}
				g.mu.Lock()
				g.asked[what]++
				n := g.asked[what]
				g.mu.Unlock()
				if err := tc.before(g, swap, what, n); err != nil {
					return nil, err
				}
				info, err := real(name)
				if tc.after != nil {
					if err := tc.after(g, swap, what, n); err != nil {
						return nil, err
					}
				}
				g.mu.Lock()
				g.answered[what] = n
				g.mu.Unlock()
				return info, err
			})
			if !errors.Is(err, errMoved) && !errors.Is(err, errChanged) {
				t.Errorf("err = %v, want the file outside refused", err)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			return !g.missed
		}
		t.Run(tc.name, func(t *testing.T) {
			// A slow machine can miss the order, and then the check was put
			// to a weaker test.
			for range 5 {
				if replay(t) {
					return
				}
			}
			t.Error("the answers never came in the order")
		})
	}
}

func TestDocumentThatShrinksOnceOpenIsChanging(t *testing.T) {
	f := newFixture(t)
	client := inProcessSFTP(t, f.dir)
	f.h = NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return volumeFS{SFTPFS(client)}, nil })
	for _, name := range []string{"plan.md", "page.html"} {
		f.write(t, name, strings.Repeat("words ", 100))
		setSFTPCheckHook(t, func(stage string) {
			if stage == "end" {
				if err := os.Truncate(filepath.Join(f.root, name), 100); err != nil {
					t.Error(err)
				}
			}
		})
		rec := f.askWith(t, WithTheme(context.Background(), Theme{Name: "paper", CSS: []byte("x")}), "GET", name)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "keeps changing") {
			t.Errorf("%s cut short: %d %q, want the page that says it keeps changing", name, rec.Code, rec.Body.String())
		}
	}
}

func TestSameOpened(t *testing.T) {
	const composed, decomposed = "/a/caf\u00e9.png", "/a/cafe\u0301.png"
	for _, tc := range []struct {
		goos, opened, p string
		want            bool
	}{
		{"linux", "/a/hero.png", "/a/hero.png", true},
		{"linux", "/a/hero.png", "/a/Hero.png", false},
		{"linux", "/a/hero.png (deleted)", "/a/hero.png", false},
		{"linux", "/outside/hero.png", "/a/hero.png", false},
		{"linux", decomposed, composed, false},
		{"darwin", "/A/hero.png", "/a/Hero.png", true},
		{"darwin, case-sensitive", "/a/hero.png", "/a/hero.png", true},
		{"darwin, case-sensitive", "/A/hero.png", "/a/hero.png", false},
		{"darwin, case-sensitive", decomposed, composed, true},
		{"darwin, case-sensitive", "/Users/x/hero.png", "/System/Volumes/Data/Users/x/hero.png", true},
		{"darwin, case-sensitive", "/Users/X/hero.png", "/System/Volumes/Data/Users/x/hero.png", false},
		{"darwin", decomposed, composed, true},
		{"darwin", "/a/other.png", "/a/hero.png", false},
		{"darwin", "/Users/x/hero.png", "/System/Volumes/Data/Users/x/hero.png", true},
		{"darwin", "/Users/y/hero.png", "/System/Volumes/Data/Users/x/hero.png", false},
		{"darwin", "/System/Volumes/Data/Users/x/hero.png", "/Users/x/hero.png", false},
		{"windows", `\\?\C:\a\hero.png`, "c:/a/hero.png", true},
		{"windows", `\\?\C:\a\hero.png`, "C:/a/Hero.PNG", false},
		{"windows", `\\?\C:\media\hero.png`, "C:/Media/hero.png", false},
		{"windows", `\\?\C:\outside\hero.png`, "C:/a/hero.png", false},
		{"windows", `\\?\UNC\srv\share\hero.png`, "//srv/share/hero.png", true},
		{"windows", `\\?\UNC\SRV\Share\hero.png`, "//srv/share/hero.png", true},
		{"windows", `\\?\UNC\srv\share\Hero.png`, "//srv/share/hero.png", false},
		{"windows", `\\?\UNC\srv\other\hero.png`, "//srv/share/hero.png", false},
		{"windows", `\\?\D:\work\a\hero.png`, "Z:/a/hero.png", false},
	} {
		goos, _, sensitive := strings.Cut(tc.goos, ", ")
		if got := sameOpened(goos, tc.opened, tc.p, sensitive); got != tc.want {
			t.Errorf("sameOpened(%s, %q, %q) = %v", tc.goos, tc.opened, tc.p, got)
		}
	}
}

// The path decides, not the file: the same file by a link's path is refused.
func TestLocalOpenAt(t *testing.T) {
	dir, p := openTree(t)
	f, err := LocalFS{}.OpenAt(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	swapNotes(t, dir)
	if f, err := (LocalFS{}).OpenAt(context.Background(), p); !errors.Is(err, fs.ErrNotExist) {
		if f != nil {
			f.Close()
		}
		t.Errorf("through a link: err = %v, want fs.ErrNotExist", err)
	}
}

// The name the system gives decides, not the file's identity: a hard link to
// the file at p, opened by its own path, is the same file and isn't at p. A
// check by identity can be beaten by a folder swapped in a loop.
func TestOpenedAtGoesByTheName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux is sure to name a hard link by the path it was opened by")
	}
	dir, p := openTree(t)
	other := dir + "/outside/link.md"
	if err := os.Link(p, other); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(other)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !sameFileAt(f, p) || openedAt(f, p) {
		t.Errorf("sameFileAt %v, openedAt %v; want true, false", sameFileAt(f, p), openedAt(f, p))
	}
	if !openedAt(f, other) {
		t.Error("the link isn't at its own path")
	}
	if rel, ok := openedBelowRoot(f, dir+"/notes", p); ok {
		t.Errorf("the link is %q below notes, want it refused", rel)
	}
	if rel, ok := openedBelowRoot(f, dir, p); !ok || rel != "outside/link.md" {
		t.Errorf("the link below the folder above both = %q, %v; want its own path", rel, ok)
	}
}

// A system that fails to name an open file leaves nothing to go by, though the
// file is the one at its path. Linux names none whose path is over a page long.
func TestFileTheSystemCannotNameIsRefused(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	dir, p := openTree(t)
	deep, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		name := strings.Repeat("d", 250)
		if err := deep.Mkdir(name, 0o755); err != nil {
			t.Fatal(err)
		}
		next, err := deep.OpenRoot(name)
		deep.Close()
		if err != nil {
			t.Fatal(err)
		}
		deep = next
	}
	defer deep.Close()
	f, err := deep.Create("a.md")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	linkOpenFile(t, f, p)
	if got, err := openedPath(f); err == nil {
		t.Fatalf("the system names the file %.60s…, want it to fail", got)
	}
	if !sameFileAt(f, p) {
		t.Fatal("the open file isn't the one at its path")
	}
	if openedAt(f, p) {
		t.Error("openedAt let it pass")
	}
	if rel, ok := openedBelowRoot(f, dir, p); ok {
		t.Errorf("openedBelowRoot let it pass as %q", rel)
	}
}

// macOS serves a file whose path is spelled through its data volume.
func TestLocalOpenAtOnTheDataVolume(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	_, p := openTree(t)
	if _, err := os.Stat(dataVolume + p); err != nil {
		t.Skipf("the temporary folder isn't on the data volume: %v", err)
	}
	f, err := LocalFS{}.OpenAt(context.Background(), dataVolume+p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	opened, err := openedPath(f.(*os.File))
	t.Logf("%s is open as %s, %v", dataVolume+p, opened, err)
}
