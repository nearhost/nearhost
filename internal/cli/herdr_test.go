package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/herdrmod"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

type herdrFixture struct {
	b       herdrBackend
	home    string // Herdr's home folder
	checked []string
}

func testPanel(v string) herdrmod.Panel {
	return herdrmod.Panel{Version: v, Files: fstest.MapFS{
		"mod.json": {Data: []byte(`{"title":"Nearhost"}`)},
		"main.js":  {Data: []byte("// " + v)},
	}}
}

func newHerdrFixture(t *testing.T) *herdrFixture {
	t.Helper()
	configHome(t)
	home := filepath.Join(testutil.TempDir(t, "herdr"), "herdr-app")
	if err := os.MkdirAll(filepath.Join(home, "mods"), 0o755); err != nil {
		t.Fatal(err)
	}
	x := &herdrFixture{home: home}
	x.b = herdrBackend{
		getenv: func(n string) string {
			if n == "HERDR_APP_HOME" {
				return home
			}
			return ""
		},
		home:       "/home/u",
		executable: func() (string, error) { return "/x/nearhost", nil },
		statePath:  config.HerdrPath,
		lookPath:   func(string) (string, error) { return "", errors.New("none") },
		check: func(dir string) (string, error) {
			x.checked = append(x.checked, dir)
			return "", nil
		},
		panel: testPanel("0.1.0"),
	}
	return x
}

func (x *herdrFixture) dir() string { return filepath.Join(x.home, "mods", "nearhost") }

func (x *herdrFixture) run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := executeWithInput(t, "", newHerdrCmd(x.b), append([]string{"herdr"}, args...)...)
	if err != nil {
		out += rendered(err)
	}
	return out, err
}

func TestHerdrInstall(t *testing.T) {
	x := newHerdrFixture(t)
	out, err := x.run(t, "install")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"Installed the Herdr panel 0.1.0 in " + x.dir(),
		"command palette",
		"Nearhost",
		"https://github.com/nearhost/herdr#show-it",
	} {
		if !strings.Contains(flat(out), want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	path, _ := config.HerdrPath()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct{ Home string }
	if err := json.Unmarshal(b, &rec); err != nil || rec.Home != x.home {
		t.Fatalf("herdr.json = %s, %v", b, err)
	}
	if len(x.checked) != 0 {
		t.Errorf("ran a check without herdr-app: %v", x.checked)
	}
}

func TestHerdrInstallRunsCheck(t *testing.T) {
	x := newHerdrFixture(t)
	x.b.lookPath = func(string) (string, error) { return "/usr/bin/herdr-app", nil }
	x.b.check = func(dir string) (string, error) {
		x.checked = append(x.checked, dir)
		return "main.js:3: unknown element\n  \n\ncheck failed\n", errors.New("exit status 1")
	}
	out, err := x.run(t, "install")
	if err != nil {
		t.Fatalf("a failed check failed the install: %v\n%s", err, out)
	}
	if len(x.checked) != 1 || x.checked[0] != x.dir() {
		t.Fatalf("checked %v, want %s", x.checked, x.dir())
	}
	if !strings.Contains(out, "main.js:3: unknown element") || !strings.Contains(out, "Warning") {
		t.Fatalf("output lacks the check's warning:\n%s", out)
	}
	if !strings.Contains(out, "  main.js:3: unknown element\n  check failed\n") {
		t.Fatalf("the check's output isn't quoted without its blank lines:\n%s", out)
	}
}

func TestHerdrInstallForce(t *testing.T) {
	x := newHerdrFixture(t)
	if _, err := x.run(t, "install"); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(x.dir(), "main.js"), []byte("edited"), 0o644)
	out, err := x.run(t, "install")
	if m, ok := report.As(err); !ok || m.Code != report.HerdrChanged {
		t.Fatalf("err %v, out %s", err, out)
	}
	if !strings.Contains(flat(out), "nearhost herdr install --force") {
		t.Errorf("output doesn't suggest --force:\n%s", out)
	}
	if out, err := x.run(t, "install", "--force"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(x.dir(), "main.js")); string(b) != "// 0.1.0" {
		t.Fatalf("main.js = %q", b)
	}
}

func TestHerdrStatus(t *testing.T) {
	status := func(t *testing.T, x *herdrFixture) string {
		t.Helper()
		out, err := x.run(t, "status")
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return flat(out)
	}
	t.Run("missing", func(t *testing.T) {
		x := newHerdrFixture(t)
		if out := status(t, x); !strings.Contains(out, "not installed") {
			t.Fatalf("%s", out)
		}
	})
	t.Run("installed", func(t *testing.T) {
		x := newHerdrFixture(t)
		x.run(t, "install")
		if out := status(t, x); !strings.Contains(out, "0.1.0, up to date") {
			t.Fatalf("%s", out)
		}
		x.b.panel = testPanel("0.2.0")
		if out := status(t, x); !strings.Contains(out, "0.1.0, 0.2.0 comes with this Nearhost: run nearhost herdr install") {
			t.Fatalf("%s", out)
		}
	})
	t.Run("linked", func(t *testing.T) {
		x := newHerdrFixture(t)
		clone := testutil.TempDir(t, "clone")
		if err := os.Symlink(clone, x.dir()); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		if out := status(t, x); !strings.Contains(out, "a linked clone at "+clone) {
			t.Fatalf("%s", out)
		}
	})
	t.Run("changed", func(t *testing.T) {
		x := newHerdrFixture(t)
		x.run(t, "install")
		os.WriteFile(filepath.Join(x.dir(), "main.js"), []byte("edited"), 0o644)
		if out := status(t, x); !strings.Contains(out, "changed by hand: main.js") {
			t.Fatalf("%s", out)
		}
	})
}

func TestHerdrUninstall(t *testing.T) {
	x := newHerdrFixture(t)
	if _, err := x.run(t, "install"); err != nil {
		t.Fatal(err)
	}
	out, err := x.run(t, "uninstall")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Lstat(x.dir()); !os.IsNotExist(err) {
		t.Fatalf("the panel is still there: %v", err)
	}
	path, _ := config.HerdrPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("herdr.json is still there: %v", err)
	}
	if _, err := os.Stat(x.pathFile()); !os.IsNotExist(err) {
		t.Fatalf("nearhost-path is still there: %v", err)
	}
}

// Uninstall and status use the recorded home, not the environment's.
func TestHerdrUsesTheRecordedHome(t *testing.T) {
	x := newHerdrFixture(t)
	if _, err := x.run(t, "install"); err != nil {
		t.Fatal(err)
	}
	x.b.getenv = func(string) string { return "" }
	if out, _ := x.run(t, "status"); !strings.Contains(flat(out), "0.1.0, up to date") {
		t.Fatalf("status: %s", out)
	}
	if out, err := x.run(t, "uninstall"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Lstat(x.dir()); !os.IsNotExist(err) {
		t.Fatalf("the panel is still there: %v", err)
	}
}

func (x *herdrFixture) pathFile() string {
	return filepath.Join(x.home, "data", "nearhost", "nearhost-path")
}

func TestHerdrInstallRecordsTheExecutable(t *testing.T) {
	x := newHerdrFixture(t)
	if out, err := x.run(t, "install"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got, err := os.ReadFile(x.pathFile())
	if err != nil || string(got) != "/x/nearhost\n" {
		t.Fatalf("file = %q, %v", got, err)
	}
}

func TestHerdrCatchUpRecordsTheExecutableEveryStart(t *testing.T) {
	x := newHerdrFixture(t)
	if out, err := x.run(t, "install"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	exe := "/moved/nearhost"
	catchUp := herdrCatchUp(config.HerdrPath, func() (string, error) { return exe, nil }, testPanel("0.1.0"))
	if m := catchUp(); m != nil {
		t.Fatalf("catch-up said %v", m)
	}
	got, _ := os.ReadFile(x.pathFile())
	if string(got) != "/moved/nearhost\n" {
		t.Fatalf("file = %q", got)
	}
	// A failure to find the executable is a warning, not a stop.
	failing := herdrCatchUp(config.HerdrPath, func() (string, error) { return "", errors.New("gone") }, testPanel("0.1.0"))
	if m := failing(); m == nil || m.Level != report.Warning {
		t.Fatalf("catch-up said %v", m)
	}
}

func noEnv(string) string { return "" }

// A Homebrew nearhost seen through its Caskroom folder is recorded as the
// link Homebrew keeps for every version.
func TestStableExecutableMapsTheCaskroom(t *testing.T) {
	exe := func() (string, error) { return "/opt/homebrew/Caskroom/nearhost/0.21.0/nearhost", nil }
	notFound := func(string) (string, error) { return "", errors.New("none") }
	got, err := stableExecutable(exe, "darwin", noEnv, notFound)
	if err != nil || got != "/opt/homebrew/bin/nearhost" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// pnpm's store path carries the version, so the shim on PATH is recorded.
func TestStableExecutableUsesPnpmsShim(t *testing.T) {
	const store = "/home/u/.local/share/pnpm/global/5/.pnpm/@nearhost+cli-linux-x64@0.21.0/node_modules/@nearhost/cli-linux-x64/bin/nearhost"
	exe := func() (string, error) { return store, nil }
	shim := func(string) (string, error) { return "/home/u/.local/share/pnpm/nearhost", nil }
	got, err := stableExecutable(exe, "linux", noEnv, shim)
	if err != nil || got != "/home/u/.local/share/pnpm/nearhost" {
		t.Fatalf("got %q, %v", got, err)
	}
	// With no shim on PATH, the running path is all there is.
	notFound := func(string) (string, error) { return "", errors.New("none") }
	if got, _ := stableExecutable(exe, "linux", noEnv, notFound); got != store {
		t.Fatalf("got %q", got)
	}
}

// Any other path is recorded as it is, and a symlink is not resolved: the
// link is the name that stays when an upgrade moves what it leads to.
func TestStableExecutableKeepsTheLink(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "0.21.0", "nearhost")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "nearhost")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	exe := func() (string, error) { return link, nil }
	notFound := func(string) (string, error) { return "", errors.New("none") }
	got, err := stableExecutable(exe, runtime.GOOS, noEnv, notFound)
	if err != nil || got != link {
		t.Fatalf("got %q, %v; want %q", got, err, link)
	}
	if got, _ := stableExecutable(func() (string, error) { return "/usr/local/bin/nearhost", nil }, "linux", noEnv, notFound); got != "/usr/local/bin/nearhost" {
		t.Fatalf("plain path: got %q", got)
	}
}

func TestStableExecutableReturnsTheError(t *testing.T) {
	boom := errors.New("boom")
	if _, err := stableExecutable(func() (string, error) { return "", boom }, "linux", noEnv, nil); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
}
