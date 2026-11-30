package cli

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/discovery"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/pkg/sftp"
)

// remoteHome is the home of the fake server's account.
const remoteHome = "/home/dev"

// fakeServerFiles is a server's files, kept in a folder on this machine: the
// server's path /home/dev/x is root/x.
type fakeServerFiles struct {
	root string

	mu     sync.Mutex
	closed int
}

func (f *fakeServerFiles) local(p string) string {
	rel := strings.TrimPrefix(path.Clean(p), remoteHome)
	return filepath.Join(f.root, filepath.FromSlash(rel))
}

func (f *fakeServerFiles) resolve(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = path.Join(remoteHome, p[1:])
	}
	p = path.Clean(p)
	if !strings.HasPrefix(p+"/", remoteHome+"/") {
		return "", fmt.Errorf("%s on server mini: %w", p, os.ErrNotExist)
	}
	info, err := os.Stat(f.local(p))
	if err != nil {
		return "", fmt.Errorf("%s on server mini: %w", p, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s on server mini: not a directory", p)
	}
	return p, nil
}

func (f *fakeServerFiles) listDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(f.local(dir))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

func (f *fakeServerFiles) reader(dir string) discovery.FileReader {
	return discovery.DirReader{Root: f.local(dir)}
}

func (f *fakeServerFiles) close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

// setupCore is a core over a config file that trusts the test registry and
// has the server mini, with a home of its own on this machine and mini's
// files in a folder that the fake opens, counting the opens.
func setupCore(t *testing.T) (o *coreOps, home string, remote *fakeServerFiles, opens *int) {
	t.Helper()
	home = t.TempDir()
	testutil.SetHome(t, home)
	cfgPath, _, presets := trusted(t)
	if err := config.Update(cfgPath, func(cfg *config.Config) error {
		cfg.Servers = append(cfg.Servers, config.Server{Name: "mini", SSHHost: "mini.lan"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	remote = &fakeServerFiles{root: t.TempDir()}
	opens = new(int)
	o = &coreOps{
		path:    cfgPath,
		presets: presets,
		lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host == "app.example.com" {
				return []netip.Addr{netip.MustParseAddr("203.0.113.7")}, nil
			}
			return nil, fmt.Errorf("no such host %s", host)
		},
		openFiles: func(_ context.Context, srv config.Server) (serverFiles, error) {
			if srv.Name != "mini" {
				t.Errorf("opened %s", srv.Name)
			}
			*opens++
			return remote, nil
		},
	}
	t.Cleanup(o.closeFiles)
	return o, home, remote, opens
}

func TestCoreFoldersListsHome(t *testing.T) {
	o, home, _, _ := setupCore(t)
	for _, d := range []string{"code/blog", "code/shop", "notes", ".config", ".hidden/x"} {
		if err := os.MkdirAll(filepath.Join(home, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "readme.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := o.Folders(context.Background(), config.LocalServer, "")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Clean(f.Path) != filepath.Clean(home) || f.Parent != "" || !reflect.DeepEqual(f.Folders, []string{"code", "notes"}) || f.Truncated {
		t.Errorf("Folders(home) = %+v", f)
	}
	f, err = o.Folders(context.Background(), config.LocalServer, filepath.Join(home, "code"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Path != filepath.Join(home, "code") || filepath.Clean(f.Parent) != filepath.Clean(home) || !reflect.DeepEqual(f.Folders, []string{"blog", "shop"}) {
		t.Errorf("Folders(code) = %+v", f)
	}
	if _, err := o.Folders(context.Background(), "nowhere", ""); codeIs(err) != report.ControlNotFound {
		t.Errorf("an unknown server: %v", err)
	}
}

func TestCoreFoldersCapsAThousandEntries(t *testing.T) {
	o, home, _, _ := setupCore(t)
	big := filepath.Join(home, "big")
	for i := range 1000 {
		if err := os.MkdirAll(filepath.Join(big, fmt.Sprintf("d%04d", i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f, err := o.Folders(context.Background(), config.LocalServer, big)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Folders) != 200 || !f.Truncated || f.Folders[0] != "d0000" || f.Folders[199] != "d0199" {
		t.Errorf("%d folders, truncated %v, %q…%q", len(f.Folders), f.Truncated, f.Folders[0], f.Folders[len(f.Folders)-1])
	}
}

func TestCoreFoldersRefusesOutsideHome(t *testing.T) {
	o, home, _, _ := setupCore(t)
	outside := t.TempDir()
	paths := []string{outside, filepath.Join(home, "..")}
	if err := os.Symlink(outside, filepath.Join(home, "out")); err == nil {
		paths = append(paths, filepath.Join(home, "out"))
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	for _, p := range paths {
		_, err := o.Folders(context.Background(), config.LocalServer, p)
		if codeIs(err) != report.SetupFolderOutsideHome {
			t.Errorf("Folders(%q) = %v", p, err)
		}
		if _, err := o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: p}); codeIs(err) != report.SetupFolderOutsideHome {
			t.Errorf("Detect(%q) = %v", p, err)
		}
	}
	if e, _ := report.Lookup(report.SetupFolderOutsideHome); e.Status != 403 {
		t.Errorf("outside home answers %d", e.Status)
	}
}

func TestCoreFoldersUnreadableIsAProblem(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the mode bits do not stop this user reading")
	}
	o, home, _, _ := setupCore(t)
	locked := filepath.Join(home, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	_, err := o.Folders(context.Background(), config.LocalServer, locked)
	m, ok := report.As(err)
	if !ok || m.Code != report.SetupFolderUnreadable {
		t.Fatalf("Folders(locked) = %v", err)
	}
	if e, _ := report.Lookup(m.Code); e.Status >= 500 {
		t.Errorf("an unreadable folder answers %d", e.Status)
	}
	if _, err := o.Folders(context.Background(), config.LocalServer, filepath.Join(home, "missing")); codeIs(err) != report.ControlNotFound {
		t.Errorf("a missing folder: %v", err)
	}
}

func TestCoreFoldersOddNames(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux takes any bytes in a name")
	}
	o, home, _, _ := setupCore(t)
	for _, name := range []string{"line\nbreak", "bad\xffbyte"} {
		if err := os.Mkdir(filepath.Join(home, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f, err := o.Folders(context.Background(), config.LocalServer, "")
	if err != nil {
		t.Fatal(err)
	}
	// The names come as they are; encoding/json makes each byte that is not
	// UTF-8 the replacement character, which the setup tests check.
	if !reflect.DeepEqual(f.Folders, []string{"bad\xffbyte", "line\nbreak"}) {
		t.Errorf("folders %q", f.Folders)
	}
}

func TestCoreFoldersOnAServer(t *testing.T) {
	o, _, remote, opens := setupCore(t)
	for _, d := range []string{"code/blog", "code/.git", "www"} {
		if err := os.MkdirAll(filepath.Join(remote.root, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	f, err := o.Folders(ctx, "mini", "")
	if err != nil {
		t.Fatal(err)
	}
	if f.Path != remoteHome || f.Parent != "" || !reflect.DeepEqual(f.Folders, []string{"code", "www"}) {
		t.Errorf("Folders(mini home) = %+v", f)
	}
	f, err = o.Folders(ctx, "mini", remoteHome+"/code")
	if err != nil {
		t.Fatal(err)
	}
	if f.Path != remoteHome+"/code" || f.Parent != remoteHome || !reflect.DeepEqual(f.Folders, []string{"blog"}) {
		t.Errorf("Folders(mini code) = %+v", f)
	}
	if _, err := o.Folders(ctx, "mini", remoteHome+"/missing"); codeIs(err) != report.ControlNotFound {
		t.Errorf("a missing folder on mini: %v", err)
	}
	if *opens != 1 {
		t.Errorf("opened mini %d times for three requests, want once", *opens)
	}
}

// writeSailCustom copies the sail-custom fixture, a Compose project, into
// dir.
func writeSailCustom(t *testing.T, dir string) {
	t.Helper()
	if err := os.CopyFS(dir, os.DirFS(fixture(t, "sail-custom"))); err != nil {
		t.Fatal(err)
	}
}

// The API's draft and the form's come from the same discovery: for the same
// folder they have the same name, alias, routes and suggested presets.
func TestCoreDetectMatchesTheForm(t *testing.T) {
	o, home, _, _ := setupCore(t)
	enablePresets(t, o.path, "stack")
	dir := filepath.Join(home, "code", "myapp")
	writeSailCustom(t, dir)
	ctx := context.Background()

	d, err := o.Detect(ctx, control.DetectBody{Server: config.LocalServer, Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	u := &localOps{b: uiBackend{presets: o.presets}, path: o.path}
	files, err := u.OpenServer(ctx, config.Server{Name: config.LocalServer})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	form, err := files.Discover(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if d.Name != "myapp" || d.Name != form.Name || d.Alias != form.Alias || d.Path != form.Path || d.Path != dir {
		t.Errorf("draft %q %q %q, form %q %q %q", d.Name, d.Alias, d.Path, form.Name, form.Alias, form.Path)
	}
	if len(form.Routes) == 0 || len(d.Routes) != len(form.Routes) {
		t.Fatalf("draft routes %+v, form routes %+v", d.Routes, form.Routes)
	}
	for i, r := range form.Routes {
		got := d.Routes[i]
		if got.Port != r.Port || got.Role != r.Role || got.Label != r.Label || !reflect.DeepEqual(got.Hosts, append([]string{}, r.Hosts...)) {
			t.Errorf("route %d: draft %+v, form %+v", i, got, r)
		}
	}
	if d.Preset == nil || d.Preset.Name != "stack" || d.Preset.From != "local" {
		t.Errorf("preset %+v, want the enabled stack preset", d.Preset)
	}
	var formOffers, offers []string
	for _, p := range form.Presets {
		formOffers = append(formOffers, p.Name)
	}
	for _, p := range d.SuggestedPresets {
		offers = append(offers, p.Name)
		if p.Registry != testReg.Repo || p.Description == "" {
			t.Errorf("suggested %+v", p)
		}
	}
	if !reflect.DeepEqual(offers, formOffers) {
		t.Errorf("suggested %v, the form %v", offers, formOffers)
	}
	if len(d.Advice) != len(form.Advisories) {
		t.Errorf("advice %+v, the form %+v", d.Advice, form.Advisories)
	}
	if !reflect.DeepEqual(d.Notes, append([]string{}, form.Notes...)) {
		t.Errorf("notes %q, the form %q", d.Notes, form.Notes)
	}
	if d.Nearhostrc.Found || d.NeedsApproval == nil || len(d.NeedsApproval) != 0 || d.RegistryQuestion {
		t.Errorf("nearhostrc %+v, approvals %+v, registry question %v", d.Nearhostrc, d.NeedsApproval, d.RegistryQuestion)
	}
}

func TestCoreDetectListsWhatNeedsApproval(t *testing.T) {
	o, home, _, _ := setupCore(t)
	dir := filepath.Join(home, "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rc := "version: 1\nroutes:\n  - port: 8220\n    hosts: [app.example.com]\n"
	if err := os.WriteFile(filepath.Join(dir, ".nearhostrc"), []byte(rc), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	want := []control.ApprovalItem{{
		Key: "host/8220/app.example.com", Kind: control.ApprovalHost, Host: "app.example.com", Port: 8220,
		Text: "app.example.com on port 8220 (a real domain)", PublicAddress: "203.0.113.7",
	}}
	if !d.Nearhostrc.Found || d.Nearhostrc.Problem != nil || !reflect.DeepEqual(d.NeedsApproval, want) {
		t.Errorf("nearhostrc %+v, approvals %+v", d.Nearhostrc, d.NeedsApproval)
	}

	// Editing a project that already serves the host asks nothing again.
	if err := config.Update(o.path, func(cfg *config.Config) error {
		cfg.Projects = append(cfg.Projects, config.Project{Name: "app", Server: config.LocalServer, Path: dir, Alias: "app.test", Enabled: true,
			Routes: []config.Route{{Port: 8220, Role: config.RoleWeb, Hosts: []string{"app.example.com"}}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d, err = o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: dir, Project: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.NeedsApproval) != 0 {
		t.Errorf("editing app: approvals %+v", d.NeedsApproval)
	}
	if _, err := o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: dir, Project: "gone"}); codeIs(err) != report.ControlNotFound {
		t.Errorf("editing a project not there: %v", err)
	}
}

func TestCoreDetectReportsABadNearhostrc(t *testing.T) {
	o, home, _, _ := setupCore(t)
	dir := filepath.Join(home, "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".nearhostrc"), []byte("version: 9\nroutes: []\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	d, err := o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: dir})
	if err != nil {
		t.Fatal(err)
	}
	if !d.Nearhostrc.Found || d.Nearhostrc.Problem == nil || !strings.Contains(d.Nearhostrc.Problem.Error(), "update Nearhost") {
		t.Errorf("nearhostrc %+v", d.Nearhostrc)
	}
}

func TestCoreDetectAsksAboutTheRegistry(t *testing.T) {
	o, home, _, _ := setupCore(t)
	if err := config.Update(o.path, func(cfg *config.Config) error {
		cfg.Registries = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d, err := o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: home})
	if err != nil {
		t.Fatal(err)
	}
	if !d.RegistryQuestion {
		t.Error("no registry question with no registry trusted")
	}
}

func TestCoreDetectOnAServer(t *testing.T) {
	o, _, remote, opens := setupCore(t)
	writeSailCustom(t, filepath.Join(remote.root, "www", "shop"))
	ctx := context.Background()
	if _, err := o.Folders(ctx, "mini", "~/www"); err != nil {
		t.Fatal(err)
	}
	d, err := o.Detect(ctx, control.DetectBody{Server: "mini", Path: "~/www/shop"})
	if err != nil {
		t.Fatal(err)
	}
	if d.Path != remoteHome+"/www/shop" || d.Name != "shop" || d.Alias != config.AliasFor("shop") || len(d.SuggestedPresets) == 0 {
		t.Errorf("draft %+v", d)
	}
	if *opens != 1 {
		t.Errorf("opened mini %d times, want once for the walk and the detect", *opens)
	}
}

func TestCoreCheckNames(t *testing.T) {
	o, _, _, _ := setupCore(t)
	if err := config.Update(o.path, func(cfg *config.Config) error {
		cfg.Projects = append(cfg.Projects, config.Project{Name: "blog", Server: config.LocalServer, Path: "/x", Alias: "blog.test",
			Routes: []config.Route{{Port: 3000, Role: config.RoleWeb}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := o.CheckNames(control.NamesBody{Name: "blog", Alias: "bad alias"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name == nil || got.Name.Code != report.SetupNameTaken || got.Alias == nil || got.Alias.Code != report.SetupInvalid {
		t.Errorf("a taken name and a bad alias: %+v %+v", got.Name, got.Alias)
	}
	got, err = o.CheckNames(control.NamesBody{Name: "blog", Alias: "blog.test", Project: "blog"})
	if err != nil || got.Name != nil || got.Alias != nil {
		t.Errorf("editing blog keeps its names: %+v %+v %v", got.Name, got.Alias, err)
	}
	if _, err := o.CheckNames(control.NamesBody{Name: "x", Alias: "x.test", Project: "gone"}); codeIs(err) != report.ControlNotFound {
		t.Errorf("editing a project not there: %v", err)
	}
}

func TestCoreAnswersTheRegistryQuestion(t *testing.T) {
	cfgPath, _, b := asking(t, false)
	o := &coreOps{path: cfgPath, presets: b.presets}
	ctx := context.Background()
	if note, err := o.AnswerRegistry(ctx, control.RegistryNotNow); note != "" || err != nil {
		t.Errorf("not now: %q %v", note, err)
	}
	if len(loadSaved(t, cfgPath).Registries) != 0 || loadSaved(t, cfgPath).RegistryPromptOff() {
		t.Error("not now changed the config")
	}
	if note, err := o.AnswerRegistry(ctx, control.RegistryTrust); note != "" || err != nil {
		t.Errorf("trust: %q %v", note, err)
	}
	if _, ok := loadSaved(t, cfgPath).Trusted("nearhost"); !ok {
		t.Error("trust did not trust the official registry")
	}

	cfgPath, _, b = asking(t, false)
	o = &coreOps{path: cfgPath, presets: b.presets}
	if note, err := o.AnswerRegistry(ctx, control.RegistryNever); note != "" || err != nil {
		t.Errorf("never: %q %v", note, err)
	}
	if !loadSaved(t, cfgPath).RegistryPromptOff() {
		t.Error("never did not turn the question off")
	}
}

func TestCoreEnablesSuggestedPresets(t *testing.T) {
	o, _, _, _ := setupCore(t)
	notes, err := o.EnablePresets(context.Background(), []string{"test/stack", "test/missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "test/missing preset was not enabled") {
		t.Errorf("notes = %v", notes)
	}
	if _, ok := loadSaved(t, o.path).Preset("test/stack"); !ok {
		t.Error("test/stack was not enabled")
	}
	notes, err = o.EnablePresets(context.Background(), []string{"test/bundler"})
	if err != nil || notes == nil || len(notes) != 0 {
		t.Errorf("all enabled: notes %#v, %v", notes, err)
	}
}

// droppingFiles is a server's files whose connection has dropped: every
// read fails as a lost SFTP connection does.
type droppingFiles struct{ fakeServerFiles }

func (f *droppingFiles) listDirs(string) ([]string, error) {
	return nil, fmt.Errorf("read dir: %w", sftp.ErrSSHFxConnectionLost)
}

// stallingFiles is a server's files on a half-open connection: a read waits
// until the connection is closed.
type stallingFiles struct {
	fakeServerFiles
	closedCh chan struct{}
	once     sync.Once
}

func (f *stallingFiles) listDirs(string) ([]string, error) {
	<-f.closedCh
	return nil, errors.New("read on a closed connection")
}

func (f *stallingFiles) close() error {
	f.once.Do(func() { close(f.closedCh) })
	return nil
}

// A connection that dropped while the core kept it is replaced: the next
// request answers from a new one, not with a folder that cannot be read.
func TestCoreFoldersConnectsAgainAfterADrop(t *testing.T) {
	o, _, remote, opens := setupCore(t)
	first := true
	o.openFiles = func(context.Context, config.Server) (serverFiles, error) {
		*opens++
		if first {
			first = false
			return &droppingFiles{fakeServerFiles{root: remote.root}}, nil
		}
		return remote, nil
	}
	if err := os.MkdirAll(filepath.Join(remote.root, "www"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := o.Folders(context.Background(), "mini", "")
	if err != nil {
		t.Fatalf("after a drop: %v", err)
	}
	if !reflect.DeepEqual(f.Folders, []string{"www"}) || *opens != 2 {
		t.Errorf("folders %v after %d opens, want [www] after 2", f.Folders, *opens)
	}

	// A server that drops the new connection too cannot be reached.
	o.openFiles = func(context.Context, config.Server) (serverFiles, error) {
		*opens++
		return &droppingFiles{fakeServerFiles{root: remote.root}}, nil
	}
	o.closeFiles()
	o.files, o.filesOnce = newServerFilesCache(0), sync.Once{}
	if _, err := o.Folders(context.Background(), "mini", ""); codeIs(err) != report.SSHUnreachable {
		t.Errorf("dropped twice: %v", err)
	}
}

// A server that stops answering mid-read gives ssh.unreachable once the
// request's time is up, and the next request connects again instead of
// waiting behind it.
func TestCoreFoldersGivesUpOnAStalledServer(t *testing.T) {
	o, _, remote, opens := setupCore(t)
	o.files = newServerFilesCache(50 * time.Millisecond)
	stalled := true
	o.openFiles = func(context.Context, config.Server) (serverFiles, error) {
		*opens++
		if stalled {
			stalled = false
			return &stallingFiles{fakeServerFiles: fakeServerFiles{root: remote.root}, closedCh: make(chan struct{})}, nil
		}
		return remote, nil
	}
	start := time.Now()
	if _, err := o.Folders(context.Background(), "mini", ""); codeIs(err) != report.SSHUnreachable {
		t.Errorf("a stalled server: %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("gave up after %v", time.Since(start))
	}
	if _, err := o.Folders(context.Background(), "mini", ""); err != nil || *opens != 2 {
		t.Errorf("the next request: %v after %d opens", err, *opens)
	}
}
