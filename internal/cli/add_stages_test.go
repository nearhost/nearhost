package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/transport"
)

func TestLocalFiles(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	for _, d := range []string{"code/blog", "code/shop", "code/.hidden"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "code", "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var f serverFiles = localFiles{}
	if got, err := f.resolve("~/code/blog"); err != nil || got != filepath.Join(home, "code", "blog") {
		t.Errorf("resolve(~/code/blog) = %q, %v", got, err)
	}
	if _, err := f.resolve("~/code/notes.txt"); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Errorf("resolve of a file = %v", err)
	}
	if _, err := f.resolve("~/code/missing"); err == nil || err.Error() != filepath.Join(home, "code", "missing")+" on this machine: no such directory" {
		t.Errorf("resolve of a missing directory = %v", err)
	}
	// Last, as it skips the rest where Windows refuses to make a link.
	testutil.Symlink(t, filepath.Join(home, "code", "blog"), filepath.Join(home, "code", "linked"))
	got, err := f.listDirs(filepath.Join(home, "code"))
	if want := []string{".hidden", "blog", "linked", "shop"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("listDirs = %v, %v; want %v", got, err, want)
	}
}

// sftpOnly is an ssh client whose servers allow SFTP only, served from home.
// The server is this machine's sftp-server, so its paths are this machine's
// folders as serverDir names them.
func sftpOnly(t *testing.T, home string) sshClient {
	t.Helper()
	return sshClient{path: testutil.FakeSSH(t), env: []string{
		"FAKE_SSH_LOG=" + filepath.Join(t.TempDir(), "ssh.log"),
		"FAKE_SSH_SFTP_SERVER=" + testutil.SFTPServer(t),
		"FAKE_SSH_SFTP_HOME=" + home,
	}}
}

func TestServerFilesOverSFTP(t *testing.T) {
	home := t.TempDir()
	for _, d := range []string{"code/blog", "code/shop"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files, err := openFiles(context.Background(), sftpOnly(t, home), config.Server{Name: "mini", SSHHost: "mini.lan"}, "add the project again")
	if err != nil {
		t.Fatal(err)
	}
	defer files.close()
	real := serverDir(t, home)
	if got, err := files.resolve("~/code/blog"); err != nil || got != path.Join(real, "code", "blog") {
		t.Errorf("resolve = %q, %v", got, err)
	}
	if _, err := files.resolve("~/code/missing"); err == nil || !strings.Contains(err.Error(), "on server mini") {
		t.Errorf("resolve of a missing directory = %v", err)
	}
	if got, err := files.listDirs(path.Join(real, "code")); err != nil || !reflect.DeepEqual(got, []string{"blog", "shop"}) {
		t.Errorf("listDirs = %v, %v", got, err)
	}
	// The app's listing: hidden folders left out, links to folders in.
	// Last, as it skips the rest where Windows refuses to make a link.
	if err := os.MkdirAll(filepath.Join(home, "code", ".cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "code", "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.Symlink(t, filepath.Join(home, "code", "blog"), filepath.Join(home, "code", "linked"))
	testutil.Symlink(t, filepath.Join(home, "code", "notes.txt"), filepath.Join(home, "code", "note-link"))
	got, truncated, err := files.(folderLister).listFolders(path.Join(real, "code"))
	if want := []string{"blog", "linked", "shop"}; err != nil || truncated || !reflect.DeepEqual(got, want) {
		t.Errorf("listFolders = %v, %v, %v; want %v", got, truncated, err, want)
	}
}

func TestDiscoverOnceOffersTheTrustedRegistriesPresets(t *testing.T) {
	cfgPath, _, b := trusted(t)
	cfg := loadSaved(t, cfgPath)
	sources := b.indexes(context.Background(), cfg, cfgPath)
	reader := localFiles{}.reader(fixture(t, "sail-custom"))
	res, _, err := discoverOnce(cfg, cfgPath, reader, sources, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, o := range res.Suggested {
		names = append(names, o.Name)
	}
	if !reflect.DeepEqual(names, []string{"test/stack", "test/bundler"}) && !reflect.DeepEqual(names, []string{"test/bundler", "test/stack"}) {
		t.Errorf("suggested %v", names)
	}
	res, _, err = discoverOnce(cfg, cfgPath, reader, sources, map[string]bool{"test/stack": true, "test/bundler": true})
	if err != nil || len(res.Suggested) != 0 {
		t.Errorf("passed presets offered again: %v, %v", res.Suggested, err)
	}
}

func TestSaveProjectRefusesALoopbackClash(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	web := config.Route{Port: 80, Role: config.RoleWeb}
	lb := config.Route{Port: 5173, Role: config.RoleLoopback}
	cfg := &config.Config{Servers: []config.Server{{Name: "mini", SSHHost: "mini"}}, Projects: []config.Project{
		{Name: "a", Server: "mini", Path: "/a", Alias: "a.test", Enabled: true, Routes: []config.Route{web, lb}},
	}}
	saveConfig(t, cfgPath, cfg)
	b := config.Project{Name: "b", Server: "mini", Path: "/b", Alias: "b.test", Enabled: true, Routes: []config.Route{web, lb}}
	if err := saveProject(cfgPath, b); err == nil || !strings.Contains(err.Error(), "loopback port 5173") {
		t.Fatalf("saveProject = %v", err)
	}
	if _, ok := loadSaved(t, cfgPath).Project("b"); ok {
		t.Error("the clashing project was saved")
	}
	b.Routes = []config.Route{web}
	if err := saveProject(cfgPath, b); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadSaved(t, cfgPath).Project("b"); !ok {
		t.Error("the project was not saved")
	}
}

func TestAddServer(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{Servers: []config.Server{{Name: "mini", SSHHost: "mini"}}})
	for _, srv := range []config.Server{
		{Name: "local", SSHHost: "x"},
		{Name: "mini", SSHHost: "x"},
		{Name: "", SSHHost: "x"},
		{Name: "apollo", SSHHost: "-oProxyCommand=x"},
		{Name: "apollo", SSHHost: "has space"},
	} {
		if err := addServer(cfgPath, srv); err == nil {
			t.Errorf("addServer(%+v) succeeded", srv)
		}
	}
	if err := addServer(cfgPath, config.Server{Name: "apollo", SSHHost: "dev@apollo.lan"}); err != nil {
		t.Fatal(err)
	}
	if srv, ok := loadSaved(t, cfgPath).Server("apollo"); !ok || srv.SSHHost != "dev@apollo.lan" {
		t.Errorf("saved %+v %v", srv, ok)
	}
}

// A path on a server is made absolute against the home directory there and
// tidied, as the add form gives it with completion's trailing slash.
func TestServerFilesCleanPaths(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "code", "blog"), 0o755); err != nil {
		t.Fatal(err)
	}
	files, err := openFiles(context.Background(), sftpOnly(t, home), config.Server{Name: "mini", SSHHost: "mini.lan"}, "add the project again")
	if err != nil {
		t.Fatal(err)
	}
	defer files.close()
	want := path.Join(serverDir(t, home), "code", "blog")
	for _, p := range []string{"~/code/blog/", "code/blog", "code//blog/./", want + "/"} {
		if got, err := files.resolve(p); err != nil || got != want {
			t.Errorf("resolve(%q) = %q, %v; want %q", p, got, err, want)
		}
	}
}

// TestVisibleDirsStatsOnlyWhatItLists: a link is looked up only when it is
// not hidden and the listing is not full yet, and truncated still says
// whether a folder was left out.
func TestVisibleDirsStatsOnlyWhatItLists(t *testing.T) {
	var entries []dirEntry
	for i := range setup.FolderLimit + 50 {
		entries = append(entries, dirEntry{name: fmt.Sprintf("d%04d", i), dir: true})
	}
	for i := range 100 {
		entries = append(entries, dirEntry{name: fmt.Sprintf(".hidden%03d", i), link: true})
		entries = append(entries, dirEntry{name: fmt.Sprintf("z%03d", i), link: true})
	}
	var stats []string
	linkIsDir := func(name string) bool { stats = append(stats, name); return true }
	got, truncated := visibleDirs(entries, linkIsDir)
	if len(got) != setup.FolderLimit || !truncated || got[0] != "d0000" || got[len(got)-1] != fmt.Sprintf("d%04d", setup.FolderLimit-1) {
		t.Errorf("visibleDirs = %d folders from %v, truncated %v", len(got), got[:1], truncated)
	}
	if len(stats) != 0 {
		t.Errorf("looked up %d links (%v...) for a listing already full of folders", len(stats), stats[0])
	}

	// Links that sort among the first: looked up in order until the
	// listing is full. Past it, a link is looked up only to say whether
	// one was left out, and only until one is a folder.
	stats = nil
	entries = []dirEntry{{name: ".git", link: true}, {name: "a", dir: true}}
	for i := range setup.FolderLimit + 5 {
		entries = append(entries, dirEntry{name: fmt.Sprintf("l%04d", i), link: true})
	}
	got, truncated = visibleDirs(entries, func(name string) bool { stats = append(stats, name); return name != "l0199" })
	if len(got) != setup.FolderLimit || !truncated {
		t.Errorf("with links: %d folders, truncated %v", len(got), truncated)
	}
	if want := setup.FolderLimit + 1; len(stats) != want || slices.Contains(stats, ".git") {
		t.Errorf("looked up %d links, want %d; .git looked up: %v", len(stats), want, slices.Contains(stats, ".git"))
	}

	// Nothing left out: not truncated, though links past the cap were
	// looked up to know it.
	stats = nil
	entries = entries[:setup.FolderLimit+1]
	if got, truncated = visibleDirs(entries, func(string) bool { return true }); len(got) != setup.FolderLimit || truncated {
		t.Errorf("exactly the limit: %d folders, truncated %v", len(got), truncated)
	}
	entries = append(entries, dirEntry{name: "zz", link: true})
	if got, truncated = visibleDirs(entries, func(n string) bool { return n != "zz" }); len(got) != setup.FolderLimit || truncated {
		t.Errorf("a link to a file past the limit: %d folders, truncated %v", len(got), truncated)
	}
}

// windowsSFTP is a server's files over an in-memory SFTP server that names
// its folders as a Windows server's does, starting in /C:/Users/ecs, which
// holds proj.
func windowsSFTP(t *testing.T) *sftpFiles {
	t.Helper()
	return memSFTP(t, "/C:/Users/ecs")
}

// memSFTP is a server's files over an in-memory SFTP server whose home, where
// it starts, is home, which holds proj. Its paths are the same whatever
// machine the test runs on.
func memSFTP(t *testing.T, home string) *sftpFiles {
	t.Helper()
	serverReader, clientWriter := io.Pipe()
	clientReader, serverWriter := io.Pipe()
	server := sftp.NewRequestServer(struct {
		io.Reader
		io.WriteCloser
	}{serverReader, serverWriter}, sftp.InMemHandler(), sftp.WithStartDirectory(home))
	go server.Serve()
	client, err := sftp.NewClientPipe(clientReader, clientWriter)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Close()
		client.Close()
	})
	if err := client.MkdirAll(home + "/proj"); err != nil {
		t.Fatal(err)
	}
	return &sftpFiles{client: &transport.SFTP{Client: client}, server: "hera", localHome: "/home/dev"}
}

func TestResolveExpandsTildeOnAWindowsHome(t *testing.T) {
	f := windowsSFTP(t)
	for _, p := range []string{`~\proj`, "~/proj", `C:\Users\ecs\proj`} {
		if got, err := f.resolve(p); err != nil || got != "/C:/Users/ecs/proj" {
			t.Errorf("resolve(%q) = %q, %v; want /C:/Users/ecs/proj", p, got, err)
		}
	}
}

// ~\proj on a server whose home is a POSIX path is refused as relative, as
// it was before Windows servers: there a backslash is part of a name.
// The home is fixed, not this machine's temp folder, which on Windows is on
// a drive.
func TestResolveRefusesTildeBackslashOnAPOSIXHome(t *testing.T) {
	files := memSFTP(t, "/home/dev")
	files.server = "mini"
	if got, err := files.resolve("~/proj"); err != nil || got != "/home/dev/proj" {
		t.Fatalf("resolve(~/proj) = %q, %v; want /home/dev/proj", got, err)
	}
	_, err := files.resolve(`~\proj`)
	if m, ok := report.As(err); !ok || m.Code != report.AddRelativePath {
		t.Errorf(`resolve(~\proj) = %v, want %s`, err, report.AddRelativePath)
	}
}
