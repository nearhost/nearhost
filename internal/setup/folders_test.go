package setup

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nearhost/nearhost/internal/report"
)

func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(root, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVisibleFoldersSortsLeavesOutHiddenAndCaps(t *testing.T) {
	got, truncated := VisibleFolders([]string{"zeta", ".git", "alpha", ".cache", "mid"})
	if want := []string{"alpha", "mid", "zeta"}; !reflect.DeepEqual(got, want) || truncated {
		t.Errorf("VisibleFolders = %v, %v; want %v, false", got, truncated, want)
	}
	var many []string
	for i := range FolderLimit + 50 {
		many = append(many, fmt.Sprintf("d%04d", FolderLimit+50-i))
	}
	got, truncated = VisibleFolders(many)
	if len(got) != FolderLimit || !truncated || got[0] != "d0001" {
		t.Errorf("of %d: %d listed, truncated %v, first %q", len(many), len(got), truncated, got[0])
	}
	got, truncated = VisibleFolders(many[:FolderLimit])
	if len(got) != FolderLimit || truncated {
		t.Errorf("exactly %d: %d listed, truncated %v", FolderLimit, len(got), truncated)
	}
	if got, _ := VisibleFolders(nil); got == nil {
		t.Error("no folders is nil, which encodes as null, not []")
	}
}

func TestLocalFolderIsHomeForAnEmptyPath(t *testing.T) {
	home := t.TempDir()
	for _, p := range []string{"", "~"} {
		dir, parent, err := LocalFolder(home, p)
		if err != nil || filepath.Clean(dir) != filepath.Clean(home) || parent != "" {
			t.Errorf("LocalFolder(%q) = %q, %q, %v; want home with no parent", p, dir, parent, err)
		}
	}
	mkdirs(t, home, "code/blog")
	for _, p := range []string{filepath.Join(home, "code", "blog"), "~/code/blog", filepath.Join(home, "code", "x", "..", "blog")} {
		dir, parent, err := LocalFolder(home, p)
		if err != nil || dir != filepath.Join(home, "code", "blog") || parent != filepath.Join(home, "code") {
			t.Errorf("LocalFolder(%q) = %q, %q, %v", p, dir, parent, err)
		}
	}
}

func TestLocalFolderRefusesOutsideHome(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	mkdirs(t, root, "home/code", "elsewhere/secret")
	outside := filepath.Join(root, "elsewhere")
	cases := map[string]string{
		"absolute outside": outside,
		"dot dot":          filepath.Join(home, "..", "elsewhere"),
		"dot dot only":     filepath.Join(home, ".."),
		"missing outside":  filepath.Join(root, "nothing"),
		"tilde dot dot":    "~/../elsewhere",
	}
	if err := os.Symlink(outside, filepath.Join(home, "out")); err == nil {
		cases["symlink out"] = filepath.Join(home, "out")
		cases["below a symlink out"] = filepath.Join(home, "out", "secret")
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := LocalFolder(home, p)
			if codeOf(err) != report.SetupFolderOutsideHome {
				t.Errorf("LocalFolder(%q) = %v, want %s", p, err, report.SetupFolderOutsideHome)
			}
		})
	}
}

func TestLocalFolderFollowsALinkThatStaysInHome(t *testing.T) {
	home := t.TempDir()
	mkdirs(t, home, "code/blog")
	link := filepath.Join(home, "blog")
	if err := os.Symlink(filepath.Join(home, "code", "blog"), link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	dir, parent, err := LocalFolder(home, link)
	if err != nil || dir != link || parent != filepath.Clean(home) {
		t.Errorf("LocalFolder(link) = %q, %q, %v", dir, parent, err)
	}
}

func TestLocalFolderProblems(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LocalFolder(home, filepath.Join(home, "missing")); codeOf(err) != report.ControlNotFound {
		t.Errorf("a missing folder: %v", err)
	}
	if _, _, err := LocalFolder(home, filepath.Join(home, "notes.txt")); codeOf(err) != report.ControlNotFound {
		t.Errorf("a file: %v", err)
	}
	if _, _, err := LocalFolder("", ""); err == nil {
		t.Error("no home was accepted")
	}
}

func TestFolderProblem(t *testing.T) {
	if err := FolderProblem("/x", fs.ErrNotExist); codeOf(err) != report.ControlNotFound {
		t.Errorf("not there: %v", err)
	}
	err := FolderProblem("/x", fs.ErrPermission)
	if codeOf(err) != report.SetupFolderUnreadable || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("not readable: %v", err)
	}
	if e, ok := report.Lookup(report.SetupFolderUnreadable); !ok || e.Status >= 500 {
		t.Errorf("an unreadable folder answers %d, want a 4xx", e.Status)
	}
}

func TestRemoteParent(t *testing.T) {
	for _, tc := range []struct{ home, dir, want string }{
		{"/home/me", "/home/me", ""},
		{"/home/me", "/home/me/code", "/home/me"},
		{"/home/me", "/srv/app", "/srv"},
		{"/home/me", "/", ""},
	} {
		if got := RemoteParent(tc.home, tc.dir); got != tc.want {
			t.Errorf("RemoteParent(%q, %q) = %q, want %q", tc.home, tc.dir, got, tc.want)
		}
	}
}

// A name with a newline, or bytes that are not UTF-8, still makes JSON: the
// newline escaped, and each byte that is not UTF-8 the replacement
// character, as encoding/json writes it.
func TestOddFolderNamesEncodeAsJSON(t *testing.T) {
	names := []string{"line\nbreak", "bad\xffbyte", "tab\there"}
	got, _ := VisibleFolders(names)
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if !utf8.Valid(b) || !strings.Contains(string(b), `line\nbreak`) || !strings.Contains(string(b), `bad�byte`) {
		t.Errorf("encoded %s", b)
	}
	var back []string
	if err := json.Unmarshal(b, &back); err != nil || len(back) != 3 {
		t.Errorf("decoded %q, %v", back, err)
	}
}

// On a Windows server the picker climbs to the drive's root and stops there.
func TestRemoteParentStopsAtTheDrive(t *testing.T) {
	for _, tc := range []struct{ dir, want string }{
		{"/C:/Users", "/C:/"},
		{"/C:/Users/ecs/code", "/C:/Users/ecs"},
		{"/C:/", ""},
		{"/C:", ""},
	} {
		if got := RemoteParent("/C:/Users/ecs", tc.dir); got != tc.want {
			t.Errorf("RemoteParent(%q) = %q, want %q", tc.dir, got, tc.want)
		}
	}
}
