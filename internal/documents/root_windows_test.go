package documents

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/nearhost/nearhost/internal/testutil"
)

// systemPath is p as the user is asked about it.
func systemPath(t *testing.T, p string) string {
	t.Helper()
	got, err := LocalFS{}.SystemPath(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A folder on a drive that stands for another is approved and served by its own
// path, however the drive was made, and nothing once it is swapped for a link.
func TestRootOnASubstDrive(t *testing.T) {
	for name, spell := range map[string]func(t *testing.T, f *fixture) string{
		"as stored":       func(_ *testing.T, f *fixture) string { return f.root + "/above" },
		"in another case": func(_ *testing.T, f *fixture) string { return strings.ToUpper(f.root + "/above") },
		"by short names":  func(t *testing.T, f *fixture) string { return testutil.ShortPath(t, f.root+"/above") },
		"through a link": func(t *testing.T, f *fixture) string {
			link := filepath.Join(filepath.FromSlash(f.dir), "link")
			testutil.Symlink(t, filepath.FromSlash(f.root+"/above"), link)
			return link
		},
		"through another drive": func(t *testing.T, f *fixture) string {
			return testutil.PointedDrive(t, filepath.FromSlash(f.root)) + `\above`
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := rootFixture(t)
			drive := testutil.PointedDrive(t, filepath.FromSlash(spell(t, f)))
			tr, rec := f.treeOf(t, drive+`\root`, "notes/a.md")
			isApproved(t, "a folder on the drive", rec)
			if want := f.root + "/above/root"; tr.Root != want {
				t.Errorf("the root is %s, want the folder's own path, %s", tr.Root, want)
			}
			for what, swap := range rootSwaps {
				beforeOpen = func(string) { f.link(t, swap.at, swap.to) }
				isDocMissing(t, what+" swapped", f.getDoc(tr))
				beforeOpen = nil
				isDocMissing(t, what+" still swapped", f.getDoc(tr))
				f.back(t, swap.at)
				isApproved(t, what+" put back", f.getDoc(tr))
			}
		})
	}
}

// A path by a drive that stands for a folder is never served, whatever it leads
// to: only SystemPath's is.
func TestDriveLetterOfAFolderIsRefused(t *testing.T) {
	f := rootFixture(t)
	drive := testutil.PointedDrive(t, filepath.FromSlash(f.root+"/above"))
	p := drive + "/root/notes/a.md"
	if file, rel, err := (LocalFS{}).Open(context.Background(), drive+"/root", p); err == nil {
		file.Close()
		t.Errorf("Open below %s gave %q, want it refused", drive, rel)
	}
	if file, err := (LocalFS{}).OpenAt(context.Background(), p); err == nil {
		file.Close()
		t.Errorf("OpenAt %s, want it refused", p)
	}
}

// A drive defined straight onto a folder of a device, which subst never does, is
// the folder's own path too.
func TestDriveDefinedOnADevice(t *testing.T) {
	f := rootFixture(t)
	above := filepath.FromSlash(f.root + "/above")
	buf := make([]uint16, windows.MAX_PATH)
	if _, err := windows.QueryDosDevice(windows.StringToUTF16Ptr(filepath.VolumeName(above)), &buf[0], uint32(len(buf))); err != nil {
		t.Fatal(err)
	}
	// A letter that is free, as PointedDrive finds it.
	drive := testutil.PointedDrive(t, above)
	name := windows.StringToUTF16Ptr(drive)
	target := windows.StringToUTF16Ptr(windows.UTF16ToString(buf) + above[len(filepath.VolumeName(above)):])
	if err := windows.DefineDosDevice(windows.DDD_RAW_TARGET_PATH|windows.DDD_NO_BROADCAST_SYSTEM, name, target); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		const flags = windows.DDD_RAW_TARGET_PATH | windows.DDD_REMOVE_DEFINITION | windows.DDD_EXACT_MATCH_ON_REMOVE | windows.DDD_NO_BROADCAST_SYSTEM
		if err := windows.DefineDosDevice(flags, name, target); err != nil {
			t.Error(err)
		}
	})
	letter := f.table.Add(LocalServer, drive+"/root", "claude", "notes/a.md")
	isDocMissing(t, "by the drive's letter", f.getDoc(letter))
	tr, rec := f.treeOf(t, drive+`\root`, "notes/a.md")
	isApproved(t, "on the drive", rec)
	if want := f.root + "/above/root"; tr.Root != want {
		t.Errorf("the root is %s, want %s", tr.Root, want)
	}
}

// A short name is made long.
func TestRootByItsShortName(t *testing.T) {
	f := newFixture(t)
	f.write(t, "a long folder name/notes/a.md", "approved")
	_, rec := f.treeOf(t, testutil.ShortPath(t, f.root+"/a long folder name"), "notes/a.md")
	isApproved(t, "by its short name", rec)
}

// A folder on a share is served by the share's path.
func TestRootOnAShare(t *testing.T) {
	share := testutil.ShareFolder(t)
	f := newFixture(t)
	for rel, body := range map[string]string{"root/notes/a.md": "approved", "root/notes/index.html": "index"} {
		p := filepath.Join(share, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tr, rec := f.treeOf(t, share+`\root`, "notes/a.md")
	isApproved(t, "by the share's path", rec)
	t.Logf("%s is %s", share, tr.Root)
	if !isShare(tr.Root) {
		t.Errorf("the root is %s, want a share's path", tr.Root)
	}
	if rec := f.get(tr.ID + "/notes/"); rec.Code != 200 || rec.Body.String() != "index" {
		t.Errorf("a folder's index.html: %d %q", rec.Code, rec.Body.String())
	}
	isDocMissing(t, "a file that isn't there", f.get(tr.ID+"/notes/none.md"))
	top := filepath.ToSlash(filepath.VolumeName(share))
	if got, err := (LocalFS{}).RealPath(context.Background(), top); err != nil || cleanPath(got) != top || cleanPath(systemPath(t, top)) != top {
		t.Errorf("the share's top, %s, resolves to %s, %v, and is %s", top, got, err, systemPath(t, top))
	}
}

// Media goes by the same paths.
func TestMediaOnASubstDrive(t *testing.T) {
	f := newFixture(t)
	c := f.show(t, "one/hero.png")
	f.write(t, "two/hero.png", "SECRET")
	drive := testutil.PointedDrive(t, filepath.FromSlash(f.root+"/one"))
	add := func(p string) string {
		return f.media.Add(Collection{Server: LocalServer, Requester: "claude", Files: []MediaFile{{Name: "hero.png", Kind: KindImage, Path: p}}}).ID
	}
	if p := systemPath(t, drive+"/hero.png"); p != c.Files[0].Path {
		t.Errorf("on the drive it is %s, want %s", p, c.Files[0].Path)
	}
	letter := add(drive + "/hero.png")
	isMissing(t, "by the drive's letter", f.get(letter+"/1/hero.png"))
	testutil.PointDrive(t, drive, filepath.FromSlash(f.root+"/two"))
	isMissing(t, "by the drive's letter, pointed elsewhere", f.get(letter+"/1/hero.png"))
}

// A tree at the top of a drive is served. Its root is C:, which is also how
// Windows writes the folder this process is in on C.
func TestConfirmAtADrivesRoot(t *testing.T) {
	system := systemPath(t, os.Getenv("SystemRoot")+`\win.ini`)
	drive, rel := system[:2], system[3:]
	if err := ConfirmDocument(context.Background(), LocalFS{}, cleanPath(drive+"/"), rel); err != nil {
		t.Errorf("%s below %s: %v", rel, drive, err)
	}
}

// A drive mapped to the top of a share, as most are, gives way to another
// folder laid out the same: what was approved is still what is served.
func TestMappedDriveThenPointedElsewhere(t *testing.T) {
	share := filepath.Join(testutil.ShareFolder(t), "notes")
	vol := filepath.VolumeName(share)
	f := newFixture(t)
	below := strings.TrimPrefix(share, vol)
	for dir, body := range map[string]string{share: "approved", filepath.Join(filepath.FromSlash(f.root), below): "SECRET"} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	drive := testutil.PointedDrive(t, vol)
	tr, rec := f.treeOf(t, drive+below, "a.md")
	isApproved(t, "on the mapped drive", rec)
	if !isShare(tr.Root) {
		t.Errorf("the root is %s, want the share's path", tr.Root)
	}
	letter := f.table.Add(LocalServer, filepath.ToSlash(drive+below), "claude", "a.md")
	isDocMissing(t, "by the drive's letter", f.get(letter.ID+"/a.md?raw"))

	testutil.PointDrive(t, drive, filepath.FromSlash(f.root))
	if body, err := os.ReadFile(drive + below + `\a.md`); err != nil || string(body) != "SECRET" {
		t.Fatalf("the drive leads to %q, %v, want the other folder", body, err)
	}
	isApproved(t, "with the drive pointed elsewhere", f.get(tr.ID+"/a.md?raw"))
	isDocMissing(t, "by the drive's letter, pointed elsewhere", f.get(letter.ID+"/a.md?raw"))
}

// The drive that holds Windows is the one Windows itself names.
func TestSystemDrive(t *testing.T) {
	want := filepath.VolumeName(os.Getenv("SystemRoot")) + "/"
	got := SystemDrive()
	if !strings.EqualFold(got, want) {
		t.Fatalf("SystemDrive() = %q, want %q", got, want)
	}
	if !SameFolder(cleanPath(got), got) || SameFolder(got+"Windows", got) {
		t.Errorf("SameFolder doesn't tell %s from the folders on it", got)
	}
}
