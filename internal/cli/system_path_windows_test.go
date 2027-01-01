package cli

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/testutil"
)

// twoFolders are the folders a drive is pointed at in turn, in dir: each has a
// docs/p.md and an a.png with its own name in it, and two has an other.md.
func twoFolders(t *testing.T, dir string) (one, two string) {
	t.Helper()
	for _, name := range []string{"one", "two"} {
		writeFile(t, filepath.Join(dir, name, "docs", "p.md"), name)
		writeFile(t, filepath.Join(dir, name, "a.png"), name)
		if err := os.Mkdir(filepath.Join(dir, name, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "two", "docs", "other.md"), "two")
	return filepath.Join(dir, "one"), filepath.Join(dir, "two")
}

// pointedElsewhere approves one by drive, a path on a drive letter, and points the drive at two before
// it is shown and after: what was approved is served, and nothing of two.
func pointedElsewhere(t *testing.T, drive, one, two string, point func(folder string)) {
	t.Helper()
	s := shownShower(t)
	ctx := context.Background()
	doc := resolveHere(t, s, drive+`\docs\p.md`, drive+`\docs`)
	media, err := s.ResolveMedia(ctx, config.LocalServer, askedPaths(drive+`\a.png`))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.ToSlash(one) + "/docs"; !strings.EqualFold(doc.Root, want) {
		t.Errorf("asked about %s, want %s", doc.Root, want)
	}
	if want := filepath.ToSlash(one) + "/a.png"; !strings.EqualFold(media[0].Path, want) {
		t.Errorf("asked about %s, want %s", media[0].Path, want)
	}

	point(two) // between the prompt and the answer
	read := showHere(t, s, doc)
	id := s.media.Add(documents.Collection{Server: config.LocalServer, Requester: "claude-code", Files: media}).ID
	check := func(when string) {
		t.Helper()
		if code, body := read("p.md"); code != 200 || body != "one" {
			t.Errorf("%s: the document is %d %.60q, want the approved one", when, code, body)
		}
		if code, _ := read("other.md"); code != 404 {
			t.Errorf("%s: a file of the other folder alone: %d, want 404", when, code)
		}
		if code, body := readHere(s, documents.MediaURL("", id)+"1/a.png"); code != 200 || body != "one" {
			t.Errorf("%s: the picture is %d %.60q, want the approved one", when, code, body)
		}
	}
	check("pointed elsewhere before Show")
	point(one)
	check("pointed back")
	point(two)
	check("pointed elsewhere after Show")

	// Asked for now, the drive is the other folder, which wasn't approved.
	again := resolveHere(t, s, drive+`\docs\p.md`, drive+`\docs`)
	if _, served := s.Served(config.LocalServer, again.Root); served || again.Root == doc.Root {
		t.Errorf("the drive's new folder, %s, passes for the approved one", again.Root)
	}
}

func TestSubstDrivePointedElsewhere(t *testing.T) {
	one, two := twoFolders(t, realDir(t, t.TempDir()))
	drive := testutil.PointedDrive(t, one)
	pointedElsewhere(t, drive, one, two, func(folder string) { testutil.PointDrive(t, drive, folder) })
}

// The drive is mapped to the top of a share, as most are, and then leads to a
// folder laid out the same.
func TestMappedDrivePointedElsewhere(t *testing.T) {
	one, _ := twoFolders(t, testutil.ShareFolder(t))
	share := filepath.VolumeName(one)
	below := strings.TrimPrefix(one, share)
	elsewhere := realDir(t, t.TempDir())
	_, two := twoFolders(t, filepath.Dir(filepath.Join(elsewhere, below)))
	if err := os.RemoveAll(filepath.Join(elsewhere, below)); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(two, filepath.Join(elsewhere, below)); err != nil {
		t.Fatal(err)
	}
	drive := testutil.PointedDrive(t, share)
	pointedElsewhere(t, drive+below, one, two, func(folder string) {
		if folder == one {
			testutil.PointDrive(t, drive, share)
		} else {
			testutil.PointDrive(t, drive, elsewhere)
		}
	})
}

func TestHomeIsRefusedInEverySpellingOnWindows(t *testing.T) {
	s := localShower(t)
	home := homeToSpell(t)
	drive := testutil.PointedDrive(t, home)
	above := testutil.PointedDrive(t, filepath.Dir(home))
	for _, spelled := range []string{drive + `\`, above + `\HomeFolder`, above + `\homefolder`, strings.ToUpper(home), testutil.ShortPath(t, home)} {
		homeRefused(t, s, home, spelled)
	}
}

// A drive that stands for a hidden folder is a hidden folder.
func TestDriveOfAHiddenFolderIsHidden(t *testing.T) {
	s := shownShower(t)
	dir := filepath.Join(realDir(t, t.TempDir()), ".keys")
	writeFile(t, filepath.Join(dir, "p.md"), "# P\n")
	writeFile(t, filepath.Join(dir, "id_ed25519"), "SECRET")
	drive := testutil.PointedDrive(t, dir)
	got := resolveHere(t, s, drive+`\p.md`, drive+`\`)
	if !documents.InHiddenFolder(got.Root) {
		t.Errorf("the root is %s, want the hidden folder", got.Root)
	}
	if code, body := showHere(t, s, got)("id_ed25519"); code != 404 || strings.Contains(body, "SECRET") {
		t.Errorf("a key in it: %d %q", code, body)
	}
}

func TestPromptShowsTheDrivesFolder(t *testing.T) {
	repo := gitRepo(t)
	promptShows(t, testutil.PointedDrive(t, repo)+`\`, filepath.ToSlash(realDir(t, repo)))
}

// lockedFS fails to open every file as Windows does one that is locked.
type lockedFS struct{ documents.LocalFS }

func (lockedFS) SystemPath(_ context.Context, p string) (string, error) {
	return "", &fs.PathError{Op: "open", Path: p, Err: windows.ERROR_SHARING_VIOLATION}
}

// A file another program has locked is said to be so.
func TestLockedFileIsSaidToBeInUse(t *testing.T) {
	s, dir := localShower(t), realDir(t, t.TempDir())
	inUse := func(t *testing.T, fsys documents.FS) {
		t.Helper()
		ctx, p := context.Background(), filepath.ToSlash(dir)+"/p.md"
		_, err := s.resolve(ctx, fsys, true, p, filepath.ToSlash(dir))
		if !errors.Is(err, agentapi.ErrBadDocument) || err.Error() != p+" is in use by another program. Close it there, or ask again later" {
			t.Errorf("the document: %v", err)
		}
		_, err = findMedia(ctx, fsys, true, askedPaths(filepath.ToSlash(dir)+"/a.png"))
		if bad := mediaProblems(t, err); len(bad) != 1 || bad[0].Why != "a.png is in use by another program. Close it there, or ask again later." {
			t.Errorf("the picture: %+v", bad)
		}
	}
	inUse(t, lockedFS{})

	for _, name := range []string{"p.md", "a.png"} {
		p := filepath.Join(dir, name)
		writeFile(t, p, "x")
		h, err := windows.CreateFile(windows.StringToUTF16Ptr(p), windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(h)
		if f, err := os.Open(p); err == nil {
			f.Close()
			t.Skip("an administrator with the backup privilege opens locked files")
		}
	}
	inUse(t, documents.LocalFS{})
}
