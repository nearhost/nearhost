package documents

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/testutil"
)

// pipeRWC joins the two pipe ends the in-process SFTP server talks over.
type pipeRWC struct {
	io.Reader
	io.WriteCloser
}

// serverPath is p as an SFTP server on Windows names it: /C:/proj for C:/proj.
// Other paths are returned as they are.
func serverPath(p string) string {
	if len(p) >= 2 && p[1] == ':' {
		return "/" + p
	}
	return p
}

// volumeFS lets the tests give SFTPFS the C:/proj paths the documents package
// uses. pkg/sftp's server on Windows takes /C:/proj, so volumeFS adds the
// slash going in and takes it off coming out. On other systems no path has a
// volume and it changes nothing.
type volumeFS struct{ FS }

// RealPath is SFTPFS's, with the server's spelling of the volume.
func (v volumeFS) RealPath(ctx context.Context, p string) (string, error) {
	got, err := v.FS.RealPath(ctx, serverPath(p))
	return clientPath(got), err
}

// SystemPath is SFTPFS's, with the server's spelling of the volume.
func (v volumeFS) SystemPath(ctx context.Context, p string) (string, error) {
	got, err := v.FS.SystemPath(ctx, serverPath(p))
	return clientPath(got), err
}

// Stat is SFTPFS's, with the server's spelling of the volume.
func (v volumeFS) Stat(ctx context.Context, p string) (fs.FileInfo, error) {
	return v.FS.Stat(ctx, serverPath(p))
}

// Open is SFTPFS's, with the server's spelling of the volume.
func (v volumeFS) Open(ctx context.Context, root, p string) (File, string, error) {
	return v.FS.Open(ctx, serverPath(root), serverPath(p))
}

// OpenAt is SFTPFS's, with the server's spelling of the volume.
func (v volumeFS) OpenAt(ctx context.Context, p string) (File, error) {
	return v.FS.OpenAt(ctx, serverPath(p))
}

// Home is SFTPFS's, with the volume spelt as the documents package does.
func (v volumeFS) Home(ctx context.Context) (string, error) {
	got, err := v.FS.Home(ctx)
	return clientPath(got), err
}

// clientPath undoes serverPath.
func clientPath(p string) string {
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		return p[1:]
	}
	return p
}

// inProcessSFTP starts pkg/sftp's server over a pipe, with its working
// folder set to dir, and returns a client of it.
func inProcessSFTP(t *testing.T, dir string) *sftp.Client {
	t.Helper()
	client, _ := sftpOver(t, dir, memoryPipe)
	return client
}

// memoryPipe is io.Pipe for sftpOver.
func memoryPipe() (io.Reader, io.WriteCloser) { return io.Pipe() }

// sftpOver is inProcessSFTP over two pipes that pipe makes, one for each
// direction. stop, which the test's end calls too, ends the connection and
// returns the server's report of the files still open on it, "" for none.
func sftpOver(t *testing.T, dir string, pipe func() (io.Reader, io.WriteCloser)) (client *sftp.Client, stop func() string) {
	t.Helper()
	serverReader, clientWriter := pipe()
	clientReader, serverWriter := pipe()
	var left strings.Builder
	server, err := sftp.NewServer(pipeRWC{serverReader, serverWriter},
		sftp.WithServerWorkingDirectory(serverPath(filepath.ToSlash(dir))), sftp.WithDebug(&left))
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = server.Serve()
	}()
	client, err = sftp.NewClientPipe(clientReader, clientWriter)
	if err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceValue(func() string {
		// Server first: client.Close waits on a reader only the server close unblocks.
		server.Close()
		client.Close()
		// Serve closes the files still open before it returns, so that
		// Windows can delete them.
		<-served
		return left.String()
	})
	t.Cleanup(func() { stop() })
	return client, stop
}

func TestSFTPFS(t *testing.T) {
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.ToSlash(resolved)
	real := dir + "/real"
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path.Join(real, "p.md"), []byte("# P"), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, "real", path.Join(dir, "link"))
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	ctx := context.Background()

	got, err := fsys.RealPath(ctx, path.Join(dir, "link"))
	if err != nil || got != real {
		t.Errorf("RealPath(link) = %q, %v; want %q", got, err, real)
	}
	got, err = fsys.RealPath(ctx, path.Join(dir, "link", "p.md"))
	if err != nil || got != path.Join(real, "p.md") {
		t.Errorf("RealPath(link/p.md) = %q, %v", got, err)
	}
	if _, err := fsys.RealPath(ctx, path.Join(dir, "link", "nope.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("RealPath(missing) err = %v, want fs.ErrNotExist", err)
	}
	if _, err := fsys.RealPath(ctx, path.Join(dir, "link", "p.md", "x")); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("RealPath(through a file) err = %v, want ENOTDIR", err)
	}
	if _, err := fsys.Stat(ctx, path.Join(dir, "nope.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Stat(missing) err = %v, want fs.ErrNotExist", err)
	}
	if info, err := fsys.Stat(ctx, path.Join(dir, "link")); err != nil || !info.IsDir() {
		t.Errorf("Stat(link) = %v, %v; want the folder it points to", info, err)
	}
	if _, _, err := fsys.Open(ctx, dir, path.Join(dir, "nope.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Open(missing) err = %v, want fs.ErrNotExist", err)
	}
	f, rel, err := fsys.Open(ctx, dir, path.Join(real, "p.md"))
	if err != nil {
		t.Fatal(err)
	}
	if rel != "real/p.md" {
		t.Errorf("Open's path below the root = %q, want real/p.md", rel)
	}
	b, err := io.ReadAll(f)
	f.Close()
	if err != nil || string(b) != "# P" {
		t.Errorf("Open read %q, %v", b, err)
	}
	// Stat is what the check after the open read, so it asks the server
	// nothing: it answers for a file already closed.
	if info, err := f.Stat(); err != nil || info.Size() != 3 {
		t.Errorf("Stat of the opened file = %v, %v; want its 3 bytes", info, err)
	}
	if home, err := fsys.Home(ctx); err != nil || home != dir {
		t.Errorf("Home = %q, %v; want %q", home, err, dir)
	}
}

func TestSFTPFSHonoursCancel(t *testing.T) {
	dir := t.TempDir()
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fsys.Stat(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Errorf("Stat err = %v, want context.Canceled", err)
	}
}

// TestHandlerOverSFTPMatchesLocal serves the same tree through LocalFS and
// through SFTPFS and expects the same answer to every request, so a tree on
// a server behaves like one on the laptop: symlinked roots, escapes, missing
// files and paths through files alike.
func TestHandlerOverSFTPMatchesLocal(t *testing.T) {
	f := newFixture(t)
	f.write(t, "plan.md", "# Plan")
	f.write(t, "site/index.html", "<p>hi</p>")
	f.write(t, "bare/a.md", "a")
	f.write(t, ".env", "SECRET")
	if err := os.Mkdir(filepath.Join(f.dir, "outside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "outside", "x.md"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, "../outside", filepath.Join(f.root, "link"))
	testutil.Symlink(t, "root", filepath.Join(f.dir, "rootlink"))
	client := inProcessSFTP(t, f.dir)
	// A root stored as a symlink resolves elsewhere, so both serve it as
	// gone.
	viaLink := f.table.Add("apollo", path.Join(f.dir, "rootlink"), "claude", "plan.md")
	local := NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return LocalFS{}, nil })
	remote := NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return volumeFS{SFTPFS(client)}, nil })

	for _, id := range []string{f.tree.ID, viaLink.ID} {
		for _, p := range []string{
			"plan.md", "plan.md?raw", "nope.md", "plan.md/x", "nowhere/deeper/x.md",
			"site", "site/", "bare/", "link/x.md", "link/nope.md", "link/x.md/y", ".env",
		} {
			do := func(h http.Handler) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("GET", "/d/"+id+"/"+p, nil))
				return rec
			}
			want, got := do(local), do(remote)
			if got.Code != want.Code || got.Body.String() != want.Body.String() {
				t.Errorf("%s: over SFTP %d %q, locally %d %q", p, got.Code, got.Body.String(), want.Code, want.Body.String())
			}
		}
	}
}

// TestHiddenTreeOverSFTPMatchesLocal checks that a tree in a hidden folder on
// a server serves only documents and web assets, as one on the laptop does.
func TestHiddenTreeOverSFTPMatchesLocal(t *testing.T) {
	f := newFixtureAt(t, ".ssh")
	writeHiddenFiles(t, f)
	client := inProcessSFTP(t, f.dir)
	local := NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return LocalFS{}, nil })
	remote := NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return volumeFS{SFTPFS(client)}, nil })
	for _, p := range append(hiddenServed, hiddenRefused...) {
		do := func(h http.Handler) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", "/d/"+f.tree.ID+"/"+p, nil))
			return rec
		}
		want, got := do(local), do(remote)
		if got.Code != want.Code || got.Body.String() != want.Body.String() {
			t.Errorf("%s: over SFTP %d %q, locally %d %q", p, got.Code, got.Body.String(), want.Code, want.Body.String())
		}
		if slices.Contains(hiddenRefused, p) && got.Code != 404 {
			t.Errorf("%s over SFTP: %d, want 404", p, got.Code)
		}
	}
}

// TestSwappedRootOverSFTPServesNothing checks that a tree on a server whose
// root was swapped for a symlink serves nothing from it, as on the laptop.
func TestSwappedRootOverSFTPServesNothing(t *testing.T) {
	f := newFixture(t)
	f.write(t, "notes/a.md", "# A")
	target := filepath.Join(f.dir, ".ssh")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "id_ed25519"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	client := inProcessSFTP(t, f.dir)
	remote := NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return volumeFS{SFTPFS(client)}, nil })
	do := func(p string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		remote.ServeHTTP(rec, httptest.NewRequest("GET", "/d/"+f.tree.ID+"/"+p, nil))
		return rec
	}
	if rec := do("notes/a.md?raw"); rec.Code != 200 || rec.Body.String() != "# A" {
		t.Fatalf("unchanged root over SFTP: %d %q", rec.Code, rec.Body.String())
	}
	// The link is relative, as a link on a Unix server may be, because
	// the test's server is pkg/sftp's on this machine: on Windows its
	// readlink returns an absolute target as C:\…, a spelling no server
	// Nearhost reaches uses and SFTPFS doesn't take as absolute. A
	// relative target reads back the same on every system.
	swapRoot(t, f, filepath.Base(target))
	for _, p := range []string{"id_ed25519", "id_ed25519?raw", "notes/a.md"} {
		if rec := do(p); rec.Code != 404 || !strings.Contains(rec.Body.String(), "isn&#39;t there any more") || strings.Contains(rec.Body.String(), "SECRET") {
			t.Errorf("%s over SFTP after the swap: %d %q", p, rec.Code, rec.Body.String())
		}
	}
}

// linkFS is a fake server tree for evalLinks: dirs and files by path, and
// symlinks by path to their targets.
type linkFS struct {
	dirs, files map[string]bool
	links       map[string]string
}

// fakeInfo is the file information linkFS answers with.
type fakeInfo struct {
	fs.FileInfo
	mode fs.FileMode
}

// Mode is the fake's mode.
func (i fakeInfo) Mode() fs.FileMode { return i.mode }

// IsDir reports whether the fake is a folder.
func (i fakeInfo) IsDir() bool { return i.mode.IsDir() }

// lstat answers for p without following a link.
func (l linkFS) lstat(p string) (fs.FileInfo, error) {
	switch {
	case p == "/" || l.dirs[p]:
		return fakeInfo{mode: fs.ModeDir}, nil
	case l.files[p]:
		return fakeInfo{}, nil
	case l.links[p] != "":
		return fakeInfo{mode: fs.ModeSymlink}, nil
	}
	return nil, fs.ErrNotExist
}

// readlink returns p's target.
func (l linkFS) readlink(p string) (string, error) { return l.links[p], nil }

func TestEvalLinksTrailingSlashOnFile(t *testing.T) {
	l := linkFS{dirs: map[string]bool{"/d": true}, files: map[string]bool{"/d/f": true}}
	if _, err := evalLinks("/d/f/", l.lstat, l.readlink); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("evalLinks(/d/f/) err = %v, want ENOTDIR as filepath.EvalSymlinks gives", err)
	}
	if got, err := evalLinks("/d/", l.lstat, l.readlink); err != nil || got != "/d" {
		t.Errorf("evalLinks(/d/) = %q, %v; want /d", got, err)
	}
}

func TestEvalLinksFollowsAsManyLinksAsEvalSymlinks(t *testing.T) {
	// filepath.EvalSymlinks, which LocalFS uses, follows up to 255 links.
	// /l0 to /l255 is a chain of 256 links to /f, so /l1 passes 255.
	l := linkFS{files: map[string]bool{"/f": true}, links: map[string]string{}}
	for i := range 256 {
		next := fmt.Sprintf("/l%d", i+1)
		if i == 255 {
			next = "/f"
		}
		l.links[fmt.Sprintf("/l%d", i)] = next
	}
	if got, err := evalLinks("/l1", l.lstat, l.readlink); err != nil || got != "/f" {
		t.Errorf("evalLinks through 255 links = %q, %v; want /f", got, err)
	}
	if _, err := evalLinks("/l0", l.lstat, l.readlink); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("evalLinks through 256 links err = %v, want ELOOP", err)
	}
	l.links["/loop"] = "/loop"
	if _, err := evalLinks("/loop", l.lstat, l.readlink); !errors.Is(err, syscall.ELOOP) {
		t.Errorf("evalLinks(loop) err = %v, want ELOOP", err)
	}
}

func TestWithContextCancelsInFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	started := make(chan struct{})
	discarded := make(chan string, 1)
	errc := make(chan error, 1)
	go func() {
		_, err := withContext(ctx, func() (string, error) {
			close(started)
			<-release
			return "late file", nil
		}, func(v string) { discarded <- v })
		errc <- err
	}()
	<-started
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("withContext did not return when ctx ended mid-call")
	}
	close(release)
	select {
	case v := <-discarded:
		if v != "late file" {
			t.Errorf("discarded %q", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the result that came after cancellation was not discarded")
	}
}

// On a Windows server a walk keeps to its drive: ".." stops at the drive's
// root, a link to a slash path lands on the same drive, and one to a drive
// path, in any form, moves the walk there.
func TestDocumentEvalLinksKeepsTheDrive(t *testing.T) {
	l := linkFS{
		dirs:  map[string]bool{"/C:/Users": true, "/C:/Users/ecs": true, "/C:/x": true, "/D:/y": true},
		files: map[string]bool{"/C:/x/p.md": true, "/D:/y/p.md": true},
		links: map[string]string{
			"/C:/Users/ecs/slash": "/x",
			"/C:/Users/ecs/sftp":  "/C:/x",
			"/C:/Users/ecs/back":  `C:\x`,
			"/C:/Users/ecs/other": `D:\y`,
			"/C:/Users/ecs/rel":   `..\..\x`,
			"/C:/Users/ecs/up":    "../../../../x",
		},
	}
	for in, want := range map[string]string{
		"/C:/Users/../../../x/p.md":   "/C:/x/p.md",
		"/c:/Users/ecs/slash/p.md":    "/C:/x/p.md",
		"/C:/Users/ecs/sftp/p.md":     "/C:/x/p.md",
		"/C:/Users/ecs/back/p.md":     "/C:/x/p.md",
		"/C:/Users/ecs/rel/p.md":      "/C:/x/p.md",
		"/C:/Users/ecs/up/p.md":       "/C:/x/p.md",
		"/C:/Users/ecs/other/p.md":    "/D:/y/p.md",
		"/C:/Users/ecs/other/../y/..": "/D:",
		"/C:/..":                      "/C:",
	} {
		if got, err := evalLinks(in, l.lstat, l.readlink); err != nil || got != want {
			t.Errorf("evalLinks(%s) = %q, %v; want %s", in, got, err, want)
		}
	}
	for _, dest := range []string{"D:y", "D:"} {
		l.links["/C:/Users/ecs/cwd"] = dest
		if got, err := evalLinks("/C:/Users/ecs/cwd/p.md", l.lstat, l.readlink); err == nil {
			t.Errorf("followed a drive-relative link to %s, to %s", dest, got)
		}
	}
}

// statInfo is file information with only what compareAttributes reads.
type statInfo struct {
	mode fs.FileMode
	size int64
}

func (i statInfo) Name() string       { return "plan.md" }
func (i statInfo) Size() int64        { return i.size }
func (i statInfo) Mode() fs.FileMode  { return i.mode }
func (i statInfo) ModTime() time.Time { return time.Unix(1796890010, 0) }
func (i statInfo) IsDir() bool        { return i.mode.IsDir() }
func (i statInfo) Sys() any           { return nil }

// Windows' SFTP server gives an open file's permissions as -rw-rw-rw- and the
// same file's, by path, as -rw-------, as measured on Windows 11's
// OpenSSH_9.5p2: on a drive path only the file's type can be compared.
func TestCompareAttributesOnADriveIgnoresPermissions(t *testing.T) {
	opened := statInfo{mode: 0o666, size: 76}
	byPath := statInfo{mode: 0o600, size: 76}
	if err := compareAttributes(opened, byPath, true); err != nil {
		t.Errorf("drive path: %v, want nil", err)
	}
	if err := compareAttributes(opened, byPath, false); !errors.Is(err, errMoved) {
		t.Errorf("POSIX path: %v, want errMoved", err)
	}
	if err := compareAttributes(opened, statInfo{mode: fs.ModeDir | 0o700, size: 76}, true); !errors.Is(err, errMoved) {
		t.Errorf("drive path, file against folder: %v, want errMoved", err)
	}
	if err := compareAttributes(opened, statInfo{mode: 0o600, size: 77}, true); !errors.Is(err, errChanged) {
		t.Errorf("drive path, other size: %v, want errChanged", err)
	}
}

// resolveLinks must give what evalLinks, which asks for one element at a
// time, gives: the same path, or the same error for the same element.
func TestResolveLinksGivesWhatTheWalkGives(t *testing.T) {
	l := linkFS{
		dirs: map[string]bool{
			"/a": true, "/a/b": true, "/a/b/c": true, "/other": true, "/other/deep": true, "/a/deep": true,
			"/a/shut": true, "/C:/Users": true, "/C:/x": true, "/D:/y": true,
		},
		files: map[string]bool{
			"/a/b/c/f": true, "/a/f": true, "/other/f": true, "/other/deep/f": true, "/C:/x/p.md": true, "/D:/y/p.md": true,
		},
		links: map[string]string{
			"/a/link": "b", "/a/up": "/other/deep", "/a/self": "/a/self", "/a/here": ".", "/a/loop1": "loop2", "/a/loop2": "loop1",
			"/a/dangling": "nowhere", "/a/onward": "onward/c",
			"/C:/Users/slash": "/x", "/C:/Users/other": `D:\y`, "/C:/Users/cwd": "D:y",
		},
	}
	lstat := func(p string) (fs.FileInfo, error) {
		if strings.HasPrefix(p, "/a/shut") {
			return nil, &fs.PathError{Op: "lstat", Path: p, Err: fs.ErrPermission}
		}
		info, err := l.lstat(p)
		if err != nil {
			return nil, &fs.PathError{Op: "lstat", Path: p, Err: err}
		}
		return info, nil
	}
	for _, tc := range []struct {
		p, want string
		err     error
		at      string // the element the error is for, when lstat gives it
	}{
		{p: "/", want: "/"},
		{p: "/a/b/c/f", want: "/a/b/c/f"},
		{p: "//a/./b//c/f", want: "/a/b/c/f"},
		{p: "/a/b/c/", want: "/a/b/c"},
		{p: "/a/gone/c/f", err: fs.ErrNotExist, at: "/a/gone"},
		{p: "/a/f/c/x", err: syscall.ENOTDIR},
		{p: "/a/f/", err: syscall.ENOTDIR},
		{p: "/a/shut/c/f", err: fs.ErrPermission, at: "/a/shut"},
		{p: "/a/link/c/f", want: "/a/b/c/f"},
		{p: "/a/link/gone/f", err: fs.ErrNotExist, at: "/a/b/gone"},
		{p: "/a/here/f", want: "/a/f"},
		{p: "/a/dangling/f", err: fs.ErrNotExist, at: "/a/nowhere"},
		{p: "/a/self/f", err: syscall.ELOOP},
		{p: "/a/loop1/f", err: syscall.ELOOP},
		{p: "/a/onward/f", err: syscall.ELOOP},
		// ".." after a link steps back from where the link leads.
		{p: "/a/up/../f", want: "/other/f"},
		{p: "/a/up/../deep/f", want: "/other/deep/f"},
		{p: "/a/b/../f", want: "/a/f"},
		{p: "/a/gone/../f", err: fs.ErrNotExist, at: "/a/gone"},
		{p: "/../a/f", want: "/a/f"},
		{p: "/c:/x/p.md", want: "/C:/x/p.md"},
		{p: "/C:/../x/p.md", want: "/C:/x/p.md"},
		{p: "/C:/Users/slash/p.md", want: "/C:/x/p.md"},
		{p: "/C:/Users/other/p.md", want: "/D:/y/p.md"},
		{p: "/C:/gone/p.md", err: fs.ErrNotExist, at: "/C:/gone"},
	} {
		got, err := resolveLinks(tc.p, lstat, l.readlink)
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("resolveLinks(%s) = %q, %v; want %q, %v", tc.p, got, err, tc.want, tc.err)
		}
		var pe *fs.PathError
		if tc.at != "" && (!errors.As(err, &pe) || pe.Path != tc.at) {
			t.Errorf("resolveLinks(%s) err = %v, want one for %s", tc.p, err, tc.at)
		}
		walked, walkErr := evalLinks(tc.p, lstat, l.readlink)
		if got != walked || fmt.Sprint(err) != fmt.Sprint(walkErr) {
			t.Errorf("resolveLinks(%s) = %q, %v; evalLinks gives %q, %v", tc.p, got, err, walked, walkErr)
		}
	}
	if _, err := resolveLinks("/C:/Users/cwd/p.md", lstat, l.readlink); err == nil {
		t.Error("followed a drive-relative link")
	}
}

// An answer from before a link was followed is of a path looked up too early
// to stand for a second visit: the walk asks again.
func TestResolveLinksAsksAgainAfterALink(t *testing.T) {
	l := linkFS{dirs: map[string]bool{"/a": true, "/a/b": true}, files: map[string]bool{"/a/b/f": true}, links: map[string]string{"/a/back": "/a/b"}}
	var mu sync.Mutex
	asked := map[string]int{}
	lstat := func(p string) (fs.FileInfo, error) {
		mu.Lock()
		defer mu.Unlock()
		asked[p]++
		return l.lstat(p)
	}
	if got, err := resolveLinks("/a/back/f", lstat, l.readlink); err != nil || got != "/a/b/f" {
		t.Fatalf("resolveLinks = %q, %v", got, err)
	}
	if asked["/a"] != 2 || asked["/a/b"] != 1 || asked["/a/b/f"] != 1 {
		t.Errorf("asked for %v, want /a twice and what the link leads to once", asked)
	}
}

// The same results through a real client and server.
func TestSFTPRealPathErrors(t *testing.T) {
	dir, _ := openTree(t)
	fsys := volumeFS{SFTPFS(inProcessSFTP(t, dir))}
	testutil.Symlink(t, "notes", filepath.Join(dir, "link"))
	testutil.Symlink(t, "round", filepath.Join(dir, "round"))
	for _, tc := range []struct {
		rel, want string
		err       error
	}{
		{"link/a.md", "notes/a.md", nil},
		{"link/../outside/a.md", "outside/a.md", nil},
		{"gone/deeper/a.md", "", fs.ErrNotExist},
		{"notes/a.md/deeper/a.md", "", syscall.ENOTDIR},
		{"round/a.md", "", syscall.ELOOP},
	} {
		want := ""
		if tc.want != "" {
			want = dir + "/" + tc.want
		}
		if got, err := fsys.RealPath(context.Background(), dir+"/"+tc.rel); got != want || !errors.Is(err, tc.err) {
			t.Errorf("RealPath(%s) = %q, %v; want %q, %v", tc.rel, got, err, want, tc.err)
		}
	}
}

func TestLookUpAsksForAFewAtOnce(t *testing.T) {
	names := make([]string, 3*maxLookups+5)
	for i := range names {
		names[i] = fmt.Sprintf("/%d", i)
	}
	var mu sync.Mutex
	now, most := 0, 0
	full := make(chan struct{})
	answers := lookUp(names, func(name string) (fs.FileInfo, error) {
		mu.Lock()
		now++
		if most = max(most, now); now == maxLookups {
			select {
			case <-full:
			default:
				close(full)
			}
		}
		mu.Unlock()
		// The first ones wait until as many as may are asked for.
		select {
		case <-full:
		case <-time.After(5 * time.Second):
		}
		mu.Lock()
		now--
		mu.Unlock()
		return nil, errors.New(name)
	})
	if most != maxLookups {
		t.Errorf("%d lookups at once, want %d", most, maxLookups)
	}
	for i, a := range answers {
		if a.err == nil || a.err.Error() != names[i] {
			t.Fatalf("answer %d is %v, want the one for %s", i, a.err, names[i])
		}
	}
}
