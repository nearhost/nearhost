package cli

import (
	"context"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/tui"
)

// shownShower is a shower whose engine has a page, and that opens no browser.
func shownShower(t *testing.T) *shower {
	t.Helper()
	s := localShower(t)
	s.open = func(string) error { return nil }
	s.eng.Store(engine.New(&config.Config{}, engine.Options{HTTPSPort: 8443, WebPort: 6327}))
	return s
}

// resolveHere resolves the document at p on this machine, sent with root.
func resolveHere(t *testing.T, s *shower, p, root string) agentapi.Resolved {
	t.Helper()
	got, err := s.Resolve(context.Background(), config.LocalServer, p, root)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return got
}

// showHere shows r, as the user's Yes does, and returns a reader of the files
// at paths below its root.
func showHere(t *testing.T, s *shower, r agentapi.Resolved) func(rel string) (int, string) {
	t.Helper()
	url, _, err := s.Show(context.Background(), config.LocalServer, r.Root, r.Doc, "claude-code")
	if err != nil {
		t.Fatal(err)
	}
	return func(rel string) (int, string) { return readHere(s, strings.TrimSuffix(url, r.Doc)+rel+"?raw") }
}

// readHere asks the page's handler for url.
func readHere(s *shower, url string) (int, string) {
	rec := httptest.NewRecorder()
	documents.NewHandler(s.table, s.media, s.pool.Open).ServeHTTP(rec, httptest.NewRequest("GET", url[strings.Index(url, "/d/"):], nil))
	return rec.Code, rec.Body.String()
}

// homeRefused fails unless a document at the top of home, by the path
// spelled, is refused, and one in a folder of it is served from that folder
// though home is the root sent and holds a .git.
func homeRefused(t *testing.T, s *shower, home, spelled string) {
	t.Helper()
	_, err := s.Resolve(context.Background(), config.LocalServer, filepath.Join(spelled, "p.md"), spelled)
	if !errors.Is(err, agentapi.ErrBadDocument) || !strings.Contains(err.Error(), "whole home folder") {
		t.Errorf("home as %s: %v, want it refused", spelled, err)
	}
	got, err := s.Resolve(context.Background(), config.LocalServer, filepath.Join(spelled, "notes", "p.md"), spelled)
	if err != nil || got.Doc != "p.md" || filepath.Base(got.Root) != "notes" {
		t.Errorf("a folder in home as %s: %+v, %v; want the document's folder", spelled, got, err)
	}
	if !t.Failed() {
		t.Logf("%s is refused for home, %s", spelled, home)
	}
}

// homeToSpell makes a home folder with a p.md, a notes/p.md and a .git.
func homeToSpell(t *testing.T) string {
	t.Helper()
	home := filepath.Join(realDir(t, t.TempDir()), "HomeFolder")
	writeFile(t, filepath.Join(home, "p.md"), "# P\n")
	writeFile(t, filepath.Join(home, "notes", "p.md"), "# P\n")
	if err := os.Mkdir(filepath.Join(home, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	testutil.SetHome(t, home)
	return home
}

// The home folder isn't served whole by any path to it, nor is one above it.
func TestHomeIsRefusedInEverySpelling(t *testing.T) {
	s := localShower(t)
	home := homeToSpell(t)
	dir := filepath.Dir(home)
	link := filepath.Join(realDir(t, t.TempDir()), "link")
	testutil.Symlink(t, home, link)
	spellings := []string{home, link, filepath.Join(dir, "HOMEfolder"), filepath.Join("/System/Volumes/Data", home), filepath.Join("/proc/self/root", home)}
	// Folders another path leads to home by, such as a bind mount of the
	// folder the tests' temporary ones are in, as FROM=TO.
	if from, to, ok := strings.Cut(os.Getenv("NEARHOST_TEST_HOME_MOUNT"), "="); ok {
		rel, err := filepath.Rel(from, home)
		if err != nil {
			t.Fatal(err)
		}
		spellings = append(spellings, filepath.Join(to, rel))
	}
	for _, spelled := range spellings {
		if _, err := os.Stat(spelled); err != nil {
			t.Logf("%s isn't home here", spelled)
			continue
		}
		homeRefused(t, s, home, spelled)
		// The same with the home folder's own path in that spelling.
		testutil.SetHome(t, spelled)
		homeRefused(t, s, spelled, home)
		testutil.SetHome(t, home)
	}
}

// The user is asked about the folder itself, whatever path the agent sent, and
// the agent is told of that one too.
func TestPromptShowsTheFolderItself(t *testing.T) {
	repo := gitRepo(t)
	link := filepath.Join(realDir(t, t.TempDir()), "link")
	testutil.Symlink(t, repo, link)
	promptShows(t, link, filepath.ToSlash(realDir(t, repo)))
}

// promptShows asks for docs/p.md in the repository at root, and fails unless
// the prompt and the agent's list name want.
func promptShows(t *testing.T, root, want string) {
	t.Helper()
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run"), HTTPSPort: 8443, WebPort: 6327}
	a, note := serveAgents(withGrants(fakeAgents(home), home), &opts, nil, "", 8443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	var to tui.Proposals
	a.review(reviewer{&to})
	a.attach(engine.New(&config.Config{}, opts))
	a.docs.open = func(string) error { return nil }
	status, out := postDoc(t, a.sock, filepath.Join(root, "docs", "p.md"), root, "")
	if status != 202 {
		t.Fatalf("%d %v", status, out)
	}
	_, _, _, docs, _ := to.Waiting()
	if len(docs) != 1 || docs[0].Root != want || docs[0].Doc != "docs/p.md" {
		t.Fatalf("the prompt is about %+v, want %s", docs, want)
	}
	listed := getJSON(t, a.sock, "/v1/documents")["documents"].([]any)
	if got := listed[0].(map[string]any); got["root"] != want || got["path"] != "docs/p.md" {
		t.Errorf("listed as %v, want root %s", got, want)
	}
	// Asked again by the folder's own path, it is the same request.
	if status, again := postDoc(t, a.sock, want+"/docs/p.md", want, ""); status != 202 || again["id"] != out["id"] {
		t.Errorf("asked by its own path: %d %v, want request %v", status, again, out["id"])
	}
}

// unnamedFS is this machine's files, on a system that can't name them.
type unnamedFS struct{ documents.LocalFS }

func (unnamedFS) SystemPath(context.Context, string) (string, error) {
	return "", documents.ErrUnconfirmed
}

// What can't be confirmed, or read, is refused before the user is asked.
func TestUnservableIsRefusedBeforeThePrompt(t *testing.T) {
	const confirm = "Nearhost can't confirm where this file is. Give its real path."
	if err := unservable("/a/p.md", documents.ErrUnconfirmed); !errors.Is(err, agentapi.ErrUnconfirmed) || err.Error() != confirm {
		t.Errorf("unconfirmed: %v", err)
	}
	_, err := findMedia(context.Background(), unnamedFS{}, true, askedPaths("/a/b.png"))
	if bad := mediaProblems(t, err); len(bad) != 1 || bad[0].Why != "Nearhost can't confirm where b.png is. Give its real path." {
		t.Errorf("media: %+v", bad)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // needs a file this user can't read
	}
	s := localShower(t)
	p := filepath.Join(gitRepo(t), "docs", "p.md")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve(context.Background(), config.LocalServer, p, filepath.Dir(p)); !errors.Is(err, agentapi.ErrBadDocument) || err.Error() != "Nearhost isn't allowed to read "+p {
		t.Errorf("unreadable: %v", err)
	}
}

// aliasFS is this machine's files with the folder real also at alias, which
// the system names real, and which only SystemPath sees through: as a subst
// drive is on Windows, and another case is on macOS.
type aliasFS struct {
	documents.LocalFS
	alias, real, home string
}

func (f aliasFS) SystemPath(ctx context.Context, p string) (string, error) {
	if rest, ok := strings.CutPrefix(p, f.alias); ok {
		p = f.real + rest
	}
	return f.LocalFS.SystemPath(ctx, p)
}

func (f aliasFS) RealPath(ctx context.Context, p string) (string, error) {
	if strings.HasPrefix(p, f.alias) {
		return p, nil
	}
	return f.LocalFS.RealPath(ctx, p)
}

func (f aliasFS) Stat(ctx context.Context, p string) (fs.FileInfo, error) {
	if rest, ok := strings.CutPrefix(p, f.alias); ok {
		p = f.real + rest
	}
	return f.LocalFS.Stat(ctx, p)
}

func (f aliasFS) Home(ctx context.Context) (string, error) {
	if f.home != "" {
		return f.home, nil
	}
	return f.LocalFS.Home(ctx)
}

// The document, the root, home and media all go by the system's path, on every
// system.
func TestResolveGoesByTheSystemsPath(t *testing.T) {
	ctx, s := context.Background(), localShower(t)
	repo := filepath.ToSlash(realDir(t, gitRepo(t)))
	writeFile(t, filepath.Join(repo, "docs", "a.png"), "x")
	fsys := aliasFS{alias: "/alias", real: repo}
	want := agentapi.Resolved{Root: repo, Doc: "docs/p.md"}
	for _, c := range [][2]string{{"/alias/docs/p.md", "/alias"}, {"/alias/docs/p.md", repo}, {repo + "/docs/p.md", "/alias"}} {
		if got, err := s.resolve(ctx, fsys, true, c[0], c[1]); err != nil || got != want {
			t.Errorf("%s in %s: %+v, %v; want %+v", c[0], c[1], got, err, want)
		}
	}
	if got, err := findMedia(ctx, fsys, true, askedPaths("/alias/docs/a.png")); err != nil || got[0].Path != repo+"/docs/a.png" {
		t.Errorf("media: %+v, %v", got, err)
	}
	fsys.home = "/alias/docs"
	if got, err := s.resolve(ctx, fsys, true, repo+"/docs/p.md", repo); !errors.Is(err, agentapi.ErrBadDocument) {
		t.Errorf("home by its alias: %+v, %v; want it refused", got, err)
	}
}

// mountedFS gives every path as the system's own, as a bind mount's is.
type mountedFS struct{ aliasFS }

func (mountedFS) SystemPath(_ context.Context, p string) (string, error) { return p, nil }

// Home is refused at a path of its own that leads to it.
func TestHomeIsKnownByTheFolderItself(t *testing.T) {
	home := homeToSpell(t)
	mount := filepath.Join(realDir(t, t.TempDir()), "mount")
	testutil.Symlink(t, home, mount)
	mount = filepath.ToSlash(mount)
	fsys := mountedFS{aliasFS{alias: "/none", home: filepath.ToSlash(home)}}
	got, err := localShower(t).resolve(context.Background(), fsys, true, mount+"/p.md", mount)
	if !errors.Is(err, agentapi.ErrBadDocument) {
		t.Errorf("%+v, %v; want home refused", got, err)
	}
}

// The drive that holds Windows isn't served whole, though home is on another.
func TestSystemDriveIsNotServedWhole(t *testing.T) {
	s := localShower(t)
	drive := realDir(t, t.TempDir())
	writeFile(t, filepath.Join(drive, "p.md"), "# P\n")
	writeFile(t, filepath.Join(drive, "notes", "p.md"), "# P\n")
	if err := os.Mkdir(filepath.Join(drive, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	s.systemDrive = filepath.ToSlash(drive)
	_, err := s.Resolve(context.Background(), config.LocalServer, filepath.Join(drive, "p.md"), drive)
	if !errors.Is(err, agentapi.ErrBadDocument) || !strings.Contains(err.Error(), "the drive that holds Windows") {
		t.Errorf("at its top: %v, want it refused", err)
	}
	got := resolveHere(t, s, filepath.Join(drive, "notes", "p.md"), drive)
	if want := filepath.ToSlash(drive) + "/notes"; got.Root != want {
		t.Errorf("a folder on it is served from %s, want %s", got.Root, want)
	}
}

// statsFS notes the paths Stat is asked for.
type statsFS struct {
	documents.LocalFS
	asked *[]string
}

func (f statsFS) Stat(ctx context.Context, p string) (fs.FileInfo, error) {
	*f.asked = append(*f.asked, p)
	return f.LocalFS.Stat(ctx, p)
}

// A root of / never has //.git looked for, which on Windows would name a host.
func TestGitIsLookedForInTheRoot(t *testing.T) {
	var asked []string
	p := filepath.ToSlash(realDir(t, gitRepo(t))) + "/docs/p.md"
	if _, err := localShower(t).resolve(context.Background(), statsFS{asked: &asked}, true, p, "/"); err != nil {
		t.Fatal(err)
	}
	for _, p := range asked {
		if strings.HasPrefix(p, "//") {
			t.Errorf("looked for %s", p)
		}
	}
}
