package setup

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/report"
)

// FolderLimit is the most folders one listing gives.
const FolderLimit = 200

// VisibleFolders is names as a folder listing gives them: without the hidden
// ones (those starting with a dot), sorted, and at most FolderLimit of them.
// truncated says whether more were left out than the hidden ones. It is
// never nil, so it encodes as [] when there are none.
func VisibleFolders(names []string) (folders []string, truncated bool) {
	folders = []string{}
	for _, n := range names {
		if !strings.HasPrefix(n, ".") {
			folders = append(folders, n)
		}
	}
	sort.Strings(folders)
	if len(folders) > FolderLimit {
		return folders[:FolderLimit], true
	}
	return folders, false
}

// SavedLocalFolder is dir, the saved folder of a project on the core's
// machine, which an edit of the project keeps: unlike LocalFolder it may be
// outside home, as `nearhost add` lets a project be. It must still be a
// folder.
func SavedLocalFolder(dir string) (string, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return "", FolderProblem(dir, err)
	}
	if !info.IsDir() {
		return "", report.Errorf(report.ControlNotFound, "%s is not a folder", dir)
	}
	return dir, nil
}

// LocalFolder works out the folder p means on the core's machine, whose home
// folder is home, and the folder above it, which is "" at home. "" and "~"
// are home, "~/x" and a relative path are under it. A folder outside home,
// once links are followed, is refused with setup.folder-outside-home, as is
// one that does not exist outside it; one inside it that is missing, or is
// not a folder, is control.not-found.
func LocalFolder(home, p string) (dir, parent string, err error) {
	if home == "" {
		return "", "", report.Errorf(report.Unexpected, "the home folder on this machine is not known")
	}
	home = filepath.Clean(home)
	switch {
	case p == "" || p == "~":
		p = home
	case strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~`+string(filepath.Separator)):
		p = filepath.Join(home, p[2:])
	case !filepath.IsAbs(p):
		p = filepath.Join(home, p)
	}
	dir = filepath.Clean(p)
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		realHome = home
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		// What cannot be followed is judged by where it says it is: a
		// missing folder outside home is outside, not missing.
		if !within(home, dir) && !within(realHome, dir) {
			return "", "", outsideHome(dir)
		}
		return "", "", FolderProblem(dir, err)
	}
	if !within(realHome, real) {
		return "", "", outsideHome(dir)
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", "", FolderProblem(dir, err)
	}
	if !info.IsDir() {
		return "", "", report.Errorf(report.ControlNotFound, "%s is not a folder", dir)
	}
	// A path that reaches home through a link outside it is given as the
	// folder it leads to, so the folder above it is inside home too.
	if !within(home, dir) && !within(realHome, dir) {
		dir = real
	}
	if real == realHome {
		return dir, "", nil
	}
	return dir, filepath.Dir(dir), nil
}

// within reports whether p is base or below it. Both are clean.
func within(base, p string) bool {
	rel, err := filepath.Rel(base, p)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func outsideHome(dir string) error {
	return report.Errorf(report.SetupFolderOutsideHome, "%s is outside the home folder", dir).
		Because("On the machine Nearhost runs on, only folders in the home folder can be listed or added from the app.")
}

// RemoteParent is the folder above dir on a server whose home folder is
// home: "" at home, and at the top of the file system. On a Windows server
// the top is the drive's root (/C:/), above which its SFTP lists only drives.
func RemoteParent(home, dir string) string {
	if dir == home || dir == "/" || dir == "" {
		return ""
	}
	if drive := remotepath.Drive(dir); drive != "" {
		root := "/" + drive
		dir = remotepath.ToSFTP(dir)
		if dir == root {
			return ""
		}
		if parent := path.Dir(dir); parent != root {
			return parent
		}
		return root + "/"
	}
	return path.Dir(dir)
}

// FolderProblem is err, which listing or reading the folder dir gave, as a
// problem the app can show: control.not-found for a folder that is not
// there, setup.folder-unreadable for one that cannot be read. An error that
// already has a code, or the end of the request, is returned as it is.
func FolderProblem(dir string, err error) error {
	if _, ok := report.As(err); ok || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if errors.Is(err, fs.ErrNotExist) {
		return report.Errorf(report.ControlNotFound, "there is no folder %s", dir).Wrap(err)
	}
	return report.Errorf(report.SetupFolderUnreadable, "the folder %s cannot be read", dir).Quote(err.Error()).Wrap(err)
}
