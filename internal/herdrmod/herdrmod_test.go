package herdrmod

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/nearhost/nearhost/internal/report"
)

// panel returns a test panel at version v with the given files, each
// holding its own name and the version.
func panel(v string, names ...string) Panel {
	files := fstest.MapFS{}
	for _, n := range names {
		files[n] = &fstest.MapFile{Data: []byte(n + " " + v), Mode: 0o644}
	}
	return Panel{Files: files, Version: v}
}

// herdrHome returns a Herdr home folder that exists.
func herdrHome(t *testing.T) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "herdr-app")
	if err := os.MkdirAll(filepath.Join(home, "mods"), 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

func modDir(home string) string { return filepath.Join(home, "mods", Name) }

func codeOf(t *testing.T, err error) report.Code {
	t.Helper()
	m, ok := report.As(err)
	if !ok {
		t.Fatalf("error %v carries no code", err)
	}
	return m.Code
}

func loadMarker(t *testing.T, home string) marker {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(modDir(home), markerName))
	if err != nil {
		t.Fatal(err)
	}
	var m marker
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func mustInstall(t *testing.T, home string, p Panel) {
	t.Helper()
	if _, err := Install(home, p, false); err != nil {
		t.Fatal(err)
	}
}

func inspect(t *testing.T, home string) State {
	t.Helper()
	st, err := Inspect(home)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestHomeUsesTheVariable(t *testing.T) {
	dir := t.TempDir()
	getenv := func(k string) string {
		if k == "HERDR_APP_HOME" {
			return dir
		}
		return ""
	}
	if got := Home(getenv, "/home/me"); got != dir {
		t.Fatalf("Home = %q, want %q", got, dir)
	}
}

func TestHomeIgnoresARelativeVariable(t *testing.T) {
	getenv := func(k string) string {
		if k == "HERDR_APP_HOME" {
			return "herdr"
		}
		return ""
	}
	want := filepath.Join("/home/me", ".config", "herdr-app")
	if got := Home(getenv, "/home/me"); got != want {
		t.Fatalf("Home = %q, want %q", got, want)
	}
}

func TestInstallNoHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "herdr-app")
	_, err := Install(home, panel("0.1.0", "main.js"), false)
	if got := codeOf(t, err); got != report.HerdrNoHome {
		t.Fatalf("code = %s, want %s", got, report.HerdrNoHome)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("Install created the Herdr home: %v", err)
	}
}

func TestInstallFresh(t *testing.T) {
	home := herdrHome(t)
	st, err := Install(home, panel("0.1.0", "main.js", "mod.json", "icons/logo.svg"), false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Kind != Installed || st.Version != "0.1.0" || st.Dir != modDir(home) {
		t.Fatalf("state = %+v", st)
	}
	b, err := os.ReadFile(filepath.Join(modDir(home), "icons", "logo.svg"))
	if err != nil || string(b) != "icons/logo.svg 0.1.0" {
		t.Fatalf("icons/logo.svg = %q, %v", b, err)
	}
	if m := loadMarker(t, home); m.Version != "0.1.0" || len(m.Files) != 3 {
		t.Fatalf("marker = %+v", m)
	}
	if got := inspect(t, home); got.Kind != Installed {
		t.Fatalf("Inspect = %+v", got)
	}
}

func TestInstallUpdates(t *testing.T) {
	home := herdrHome(t)
	mustInstall(t, home, panel("0.1.0", "main.js", "old.js"))
	kit := filepath.Join(modDir(home), "gpui-kit.d.ts")
	if err := os.WriteFile(kit, []byte("// Herdr's"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := Install(home, panel("0.2.0", "main.js", "new.js"), false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Kind != Installed || st.Version != "0.2.0" {
		t.Fatalf("state = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(modDir(home), "old.js")); !os.IsNotExist(err) {
		t.Fatalf("old.js was kept: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(modDir(home), "main.js")); string(b) != "main.js 0.2.0" {
		t.Fatalf("main.js = %q", b)
	}
	if b, err := os.ReadFile(kit); err != nil || string(b) != "// Herdr's" {
		t.Fatalf("gpui-kit.d.ts = %q, %v", b, err)
	}
}

func TestInstallLinked(t *testing.T) {
	home := herdrHome(t)
	clone := t.TempDir()
	if err := os.WriteFile(filepath.Join(clone, "main.js"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(clone, modDir(home)); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	for _, force := range []bool{false, true} {
		_, err := Install(home, panel("0.1.0", "main.js"), force)
		if got := codeOf(t, err); got != report.HerdrLinked {
			t.Fatalf("force=%v: code = %s, want %s", force, got, report.HerdrLinked)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(clone, "main.js")); string(b) != "mine" {
		t.Fatalf("the clone's main.js = %q", b)
	}
	if st := inspect(t, home); st.Kind != Linked {
		t.Fatalf("Inspect = %+v", st)
	}
}

func TestInstallChangedRefuses(t *testing.T) {
	home := herdrHome(t)
	mustInstall(t, home, panel("0.1.0", "main.js", "mod.json"))
	if err := os.WriteFile(filepath.Join(modDir(home), "main.js"), []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := inspect(t, home)
	if st.Kind != Changed || !slices.Equal(st.Changed, []string{"main.js"}) {
		t.Fatalf("Inspect = %+v", st)
	}
	_, err := Install(home, panel("0.2.0", "main.js", "mod.json"), false)
	if got := codeOf(t, err); got != report.HerdrChanged {
		t.Fatalf("code = %s, want %s", got, report.HerdrChanged)
	}
	if !strings.Contains(err.Error(), "main.js") {
		t.Fatalf("error doesn't name main.js: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(modDir(home), "main.js")); string(b) != "edited" {
		t.Fatalf("main.js was replaced without force: %q", b)
	}
	if st, err := Install(home, panel("0.2.0", "main.js", "mod.json"), true); err != nil || st.Kind != Installed {
		t.Fatalf("force: %+v, %v", st, err)
	}
}

func TestInstallForeignRefuses(t *testing.T) {
	home := herdrHome(t)
	if err := os.MkdirAll(modDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir(home), "main.js"), []byte("someone else's"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := inspect(t, home); st.Kind != Foreign {
		t.Fatalf("Inspect = %+v", st)
	}
	_, err := Install(home, panel("0.1.0", "main.js"), false)
	if got := codeOf(t, err); got != report.HerdrForeign {
		t.Fatalf("code = %s, want %s", got, report.HerdrForeign)
	}
	if st, err := Install(home, panel("0.1.0", "main.js"), true); err != nil || st.Kind != Installed {
		t.Fatalf("force: %+v, %v", st, err)
	}
}

func TestHerdrFilesAreNotChanges(t *testing.T) {
	home := herdrHome(t)
	mustInstall(t, home, panel("0.1.0", "main.js"))
	for _, n := range []string{"jsconfig.json", "gpui-kit.d.ts"} {
		if err := os.WriteFile(filepath.Join(modDir(home), n), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if st := inspect(t, home); st.Kind != Installed || len(st.Changed) != 0 {
		t.Fatalf("Inspect = %+v", st)
	}
	mustInstall(t, home, panel("0.2.0", "main.js"))
	for _, n := range []string{"jsconfig.json", "gpui-kit.d.ts"} {
		if _, err := os.Stat(filepath.Join(modDir(home), n)); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
}

func TestMarkerWrittenLast(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a read-only folder doesn't stop writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes into read-only folders")
	}
	home := herdrHome(t)
	mustInstall(t, home, panel("0.1.0", "a.js", "icons/x.svg", "main.js"))
	icons := filepath.Join(modDir(home), "icons")
	if err := os.Chmod(icons, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(icons, 0o755) })

	_, err := Install(home, panel("0.2.0", "a.js", "icons/x.svg", "main.js"), false)
	if got := codeOf(t, err); got != report.HerdrWriteFailed {
		t.Fatalf("code = %s, want %s", got, report.HerdrWriteFailed)
	}
	if m := loadMarker(t, home); m.Version != "0.1.0" {
		t.Fatalf("marker version = %s, want 0.1.0", m.Version)
	}
	filepath.WalkDir(modDir(home), func(p string, d os.DirEntry, err error) error {
		if strings.HasSuffix(p, ".tmp") {
			t.Errorf("left behind: %s", p)
		}
		return nil
	})
	if b, _ := os.ReadFile(filepath.Join(icons, "x.svg")); string(b) != "icons/x.svg 0.1.0" {
		t.Fatalf("icons/x.svg = %q, want the old file whole", b)
	}

	// Once the folder is writable again, installing again without force
	// finishes the job: a.js, already new, doesn't count as changed by hand.
	if err := os.Chmod(icons, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := Install(home, panel("0.2.0", "a.js", "icons/x.svg", "main.js"), false)
	if err != nil || st.Kind != Installed || st.Version != "0.2.0" {
		t.Fatalf("installing again: %+v, %v", st, err)
	}
}

func TestUninstall(t *testing.T) {
	t.Run("installed", func(t *testing.T) {
		home := herdrHome(t)
		mustInstall(t, home, panel("0.1.0", "main.js"))
		if err := Uninstall(home, false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(modDir(home)); !os.IsNotExist(err) {
			t.Fatalf("the panel is still there: %v", err)
		}
	})
	t.Run("changed", func(t *testing.T) {
		home := herdrHome(t)
		mustInstall(t, home, panel("0.1.0", "main.js"))
		os.WriteFile(filepath.Join(modDir(home), "main.js"), []byte("edited"), 0o644)
		err := Uninstall(home, false)
		if got := codeOf(t, err); got != report.HerdrChanged {
			t.Fatalf("code = %s", got)
		}
		if msg := err.Error(); !strings.Contains(msg, "remove") || strings.Contains(msg, "overwrite") || strings.Contains(msg, "replace") {
			t.Fatalf("an uninstall's refusal speaks of installing: %s", msg)
		}
		if err := Uninstall(home, true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("foreign", func(t *testing.T) {
		home := herdrHome(t)
		os.MkdirAll(modDir(home), 0o755)
		if got := codeOf(t, Uninstall(home, false)); got != report.HerdrForeign {
			t.Fatalf("code = %s", got)
		}
		if err := Uninstall(home, true); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(modDir(home)); !os.IsNotExist(err) {
			t.Fatalf("the folder is still there: %v", err)
		}
	})
	t.Run("linked", func(t *testing.T) {
		home := herdrHome(t)
		clone := t.TempDir()
		if err := os.Symlink(clone, modDir(home)); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		for _, force := range []bool{false, true} {
			if got := codeOf(t, Uninstall(home, force)); got != report.HerdrLinked {
				t.Fatalf("force=%v: code = %s", force, got)
			}
		}
		if _, err := os.Lstat(modDir(home)); err != nil {
			t.Fatalf("the link was removed: %v", err)
		}
	})
	t.Run("missing", func(t *testing.T) {
		if err := Uninstall(herdrHome(t), false); err != nil {
			t.Fatal(err)
		}
	})
}

func TestEmbeddedIsThePanel(t *testing.T) {
	p := Embedded()
	if p.Version == "" {
		t.Fatal("no version")
	}
	if _, err := fs.Stat(p.Files, "mod.json"); err != nil {
		t.Fatalf("mod.json: %v", err)
	}
}

// A marker that names files outside the panel's folder is not trusted: the
// folder counts as foreign, and nothing outside it is read or removed.
func TestMarkerNamesStayInTheFolder(t *testing.T) {
	home := herdrHome(t)
	outside := filepath.Join(home, "precious")
	if err := os.WriteFile(outside, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustInstall(t, home, panel("0.1.0", "main.js"))
	m := loadMarker(t, home)
	m.Files["../../precious"] = sum([]byte("keep"))
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(modDir(home), markerName), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if st := inspect(t, home); st.Kind != Foreign {
		t.Fatalf("Inspect = %+v, want Foreign", st)
	}
	if _, err := Install(home, panel("0.2.0", "main.js"), true); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "keep" {
		t.Fatalf("a file outside the panel was touched: %q, %v", b, err)
	}
}

// An install that removed a dropped file and then failed before its marker
// is finished by installing again, without force.
func TestRerunAfterADroppedFileWasRemoved(t *testing.T) {
	home := herdrHome(t)
	mustInstall(t, home, panel("0.1.0", "main.js", "old.js"))
	// As if 0.2.0's install got as far as removing old.js.
	os.WriteFile(filepath.Join(modDir(home), "main.js"), []byte("main.js 0.2.0"), 0o644)
	os.Remove(filepath.Join(modDir(home), "old.js"))
	st, err := Install(home, panel("0.2.0", "main.js"), false)
	if err != nil || st.Kind != Installed || st.Version != "0.2.0" {
		t.Fatalf("installing again: %+v, %v", st, err)
	}
}

// recorded writes a herdr.json naming home and returns its path.
func recorded(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "herdr.json")
	if err := os.WriteFile(path, []byte(`{"home": "`+filepath.ToSlash(home)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCatchUpUpdates(t *testing.T) {
	home := herdrHome(t)
	mustInstall(t, home, panel("0.1.0", "main.js"))
	m := CatchUp(recorded(t, home), panel("0.2.0", "main.js"))
	if m == nil || m.Code != report.HerdrUpdated || m.Title != "Updated the Herdr panel to 0.2.0." {
		t.Fatalf("CatchUp = %v", m)
	}
	if st := inspect(t, home); st.Kind != Installed || st.Version != "0.2.0" {
		t.Fatalf("Inspect = %+v", st)
	}
}

// A core started at login has no HERDR_APP_HOME; the recorded home is used.
func TestCatchUpUsesTheRecordedHome(t *testing.T) {
	t.Setenv("HERDR_APP_HOME", "")
	home := herdrHome(t)
	mustInstall(t, home, panel("0.1.0", "main.js"))
	if m := CatchUp(recorded(t, home), panel("0.2.0", "main.js")); m == nil || m.Code != report.HerdrUpdated {
		t.Fatalf("CatchUp = %v", m)
	}
}

func TestCatchUpSkips(t *testing.T) {
	next := panel("0.2.0", "main.js")
	t.Run("no record", func(t *testing.T) {
		if m := CatchUp(filepath.Join(t.TempDir(), "herdr.json"), next); m != nil {
			t.Fatalf("CatchUp = %v", m)
		}
	})
	t.Run("folder gone", func(t *testing.T) {
		home := herdrHome(t)
		if m := CatchUp(recorded(t, home), next); m != nil {
			t.Fatalf("CatchUp = %v", m)
		}
		if _, err := os.Lstat(modDir(home)); !os.IsNotExist(err) {
			t.Fatalf("CatchUp created a panel: %v", err)
		}
	})
	t.Run("home gone", func(t *testing.T) {
		home := filepath.Join(t.TempDir(), "herdr-app")
		if m := CatchUp(recorded(t, home), next); m != nil {
			t.Fatalf("CatchUp = %v", m)
		}
		if _, err := os.Lstat(home); !os.IsNotExist(err) {
			t.Fatalf("CatchUp created Herdr's home: %v", err)
		}
	})
	t.Run("linked", func(t *testing.T) {
		home := herdrHome(t)
		if err := os.Symlink(t.TempDir(), modDir(home)); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		if m := CatchUp(recorded(t, home), next); m != nil {
			t.Fatalf("CatchUp = %v", m)
		}
	})
	t.Run("foreign", func(t *testing.T) {
		home := herdrHome(t)
		os.MkdirAll(modDir(home), 0o755)
		if m := CatchUp(recorded(t, home), next); m != nil {
			t.Fatalf("CatchUp = %v", m)
		}
		if _, err := os.Stat(filepath.Join(modDir(home), "main.js")); !os.IsNotExist(err) {
			t.Fatalf("CatchUp wrote into a foreign folder: %v", err)
		}
	})
	t.Run("older", func(t *testing.T) {
		// A core from an older binary, such as a stable build beside a
		// beta, leaves a newer panel alone.
		home := herdrHome(t)
		mustInstall(t, home, panel("0.3.0-beta.1", "main.js"))
		if m := CatchUp(recorded(t, home), next); m != nil {
			t.Fatalf("CatchUp = %v", m)
		}
		if st := inspect(t, home); st.Version != "0.3.0-beta.1" {
			t.Fatalf("Inspect = %+v", st)
		}
	})
	t.Run("beta to release", func(t *testing.T) {
		home := herdrHome(t)
		mustInstall(t, home, panel("0.2.0-beta.3", "main.js"))
		if m := CatchUp(recorded(t, home), next); m == nil || m.Code != report.HerdrUpdated {
			t.Fatalf("CatchUp = %v", m)
		}
	})
	t.Run("same version", func(t *testing.T) {
		home := herdrHome(t)
		mustInstall(t, home, panel("0.2.0", "main.js"))
		if m := CatchUp(recorded(t, home), next); m != nil {
			t.Fatalf("CatchUp = %v", m)
		}
	})
	t.Run("changed", func(t *testing.T) {
		home := herdrHome(t)
		mustInstall(t, home, panel("0.1.0", "main.js"))
		os.WriteFile(filepath.Join(modDir(home), "main.js"), []byte("edited"), 0o644)
		m := CatchUp(recorded(t, home), next)
		if m == nil || m.Code != report.HerdrChanged || m.Level != report.Info || m.Title != "The Herdr panel was changed by hand, so it wasn't updated." {
			t.Fatalf("CatchUp = %v", m)
		}
		if b, _ := os.ReadFile(filepath.Join(modDir(home), "main.js")); string(b) != "edited" {
			t.Fatalf("main.js = %q", b)
		}
	})
}

func TestRecordExecutableWritesThePath(t *testing.T) {
	home := herdrHome(t)
	if err := RecordExecutable(home, "/opt/nearhost/bin/nearhost"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(home, "data", "nearhost", "nearhost-path"))
	if err != nil || string(got) != "/opt/nearhost/bin/nearhost\n" {
		t.Fatalf("file = %q, %v", got, err)
	}
}

func TestRecordExecutableReplacesAStalePath(t *testing.T) {
	home := herdrHome(t)
	if err := RecordExecutable(home, "/old/nearhost"); err != nil {
		t.Fatal(err)
	}
	if err := RecordExecutable(home, "/new/nearhost"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(home, "data", "nearhost", "nearhost-path"))
	if string(got) != "/new/nearhost\n" {
		t.Fatalf("file = %q", got)
	}
}
