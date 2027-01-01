package documents

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/nearhost/nearhost/internal/testutil"
)

// substDrive makes a free drive letter lead to folder until the test ends, and
// returns it, such as Q:.
func substDrive(t *testing.T, folder string) string {
	t.Helper()
	for c := 'Z'; c > 'F'; c-- {
		drive := string(c) + ":"
		if _, err := os.Stat(drive + `\`); err == nil {
			continue
		}
		if out, err := exec.Command("subst", drive, folder).CombinedOutput(); err != nil {
			t.Logf("subst %s: %v %s", drive, err, out)
			continue
		}
		t.Cleanup(func() {
			if out, err := exec.Command("subst", drive, "/D").CombinedOutput(); err != nil {
				t.Errorf("subst %s /D: %v %s", drive, err, out)
			}
		})
		return drive
	}
	t.Skip("no drive letter to use")
	return ""
}

// shortPath is p with the short names Windows has for its folders.
func shortPath(t *testing.T, p string) string {
	t.Helper()
	in, err := windows.UTF16PtrFromString(filepath.FromSlash(p))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil {
		t.Fatal(err)
	}
	return windows.UTF16ToString(buf[:n])
}

// A drive that leads to a folder serves the trees on it, whatever case or short
// names it was made with, and nothing once the folder is swapped for a link.
func TestRootOnASubstDrive(t *testing.T) {
	for name, spell := range map[string]func(t *testing.T, p string) string{
		"as stored":       func(_ *testing.T, p string) string { return p },
		"in another case": func(_ *testing.T, p string) string { return strings.ToUpper(p) },
		"by short names":  shortPath,
	} {
		t.Run(name, func(t *testing.T) {
			f := rootFixture(t)
			f.write(t, "above/a.md", "approved")
			f.write(t, "other/a.md", "SECRET")
			drive := substDrive(t, spell(t, filepath.FromSlash(f.root+"/above")))
			tr, rec := f.treeOf(t, drive+`\root`, "notes/a.md")
			isApproved(t, "a folder on the drive", rec)

			for what, swap := range rootSwaps {
				beforeOpen = func(string) { f.link(t, swap.at, swap.to) }
				isDocMissing(t, what+" swapped", f.getDoc(tr))
				beforeOpen = nil
				if what == "the folder above" {
					isDocMissing(t, what+" still swapped", f.getDoc(tr))
				}
				f.back(t, swap.at)
				isApproved(t, what+" put back", f.getDoc(tr))
			}
		})
	}
}

// A drive made with a path through a link can't be told from one whose folder
// was swapped for a link, so nothing on it is served.
func TestRootOnASubstDriveThroughALink(t *testing.T) {
	f := rootFixture(t)
	link := filepath.Join(filepath.FromSlash(f.dir), "link")
	testutil.Symlink(t, filepath.FromSlash(f.root+"/above"), link)
	_, rec := f.treeOf(t, substDrive(t, link)+`\root`, "notes/a.md")
	isDocMissing(t, "a drive through a link", rec)
}

// A short name is made long as the root is resolved.
func TestRootByItsShortName(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a long folder name/notes/a.md", "approved")
	short := shortPath(t, f.root+"/a long folder name")
	if !strings.Contains(short, "~") {
		t.Skip("this volume has no short names")
	}
	_, rec := f.treeOf(t, short, "notes/a.md")
	isApproved(t, short, rec)
}

// A folder of this machine by its share, \\localhost\C$, which an administrator
// has, and by a drive mapped to the share or to a folder of it.
func TestRootOnAShare(t *testing.T) {
	f := rootFixture(t)
	vol := filepath.VolumeName(f.root)
	share := `\\localhost\` + strings.TrimSuffix(vol, ":") + `$`
	below := filepath.FromSlash(f.root[len(vol):] + "/above/root")
	if _, err := os.Stat(share + below); err != nil {
		t.Skipf("no share to use: %v", err)
	}
	// The handler's paths lose the share's second slash, so no tree is served by
	// a share's own path. Open takes one all the same.
	ctx := context.Background()
	root, err := LocalFS{}.RealPath(ctx, share+below)
	if err != nil {
		t.Fatal(err)
	}
	file, rel, err := LocalFS{}.Open(ctx, root, root+"/notes/a.md")
	if err != nil || rel != "notes/a.md" {
		t.Errorf("Open below %s = %q, %v", root, rel, err)
	}
	if err == nil {
		file.Close()
	}

	for name, target := range map[string]string{"the share": share, "a folder of it": share + filepath.Dir(below)} {
		drive := ""
		for c := 'Z'; c > 'F' && drive == ""; c-- {
			d := string(c) + ":"
			if _, err := os.Stat(d + `\`); err == nil {
				continue
			}
			if out, err := exec.Command("net", "use", d, target, "/persistent:no").CombinedOutput(); err != nil {
				t.Logf("net use %s %s: %v %s", d, target, err, out)
				continue
			}
			drive = d
		}
		if drive == "" {
			t.Errorf("%s: no drive could be mapped", name)
			continue
		}
		rest := below
		if name != "the share" {
			rest = `\root`
		}
		_, rec := f.treeOf(t, drive+rest, "notes/a.md")
		isApproved(t, "a drive mapped to "+name, rec)
		if out, err := exec.Command("net", "use", drive, "/delete", "/y").CombinedOutput(); err != nil {
			t.Errorf("net use %s /delete: %v %s", drive, err, out)
		}
	}
}
