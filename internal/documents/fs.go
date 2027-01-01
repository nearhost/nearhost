package documents

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// File is an open file. Stat is of the open handle, not of its path.
type File interface {
	io.ReadSeekCloser
	Stat() (fs.FileInfo, error)
}

// FS is the file system of the server a tree is on: the laptop's own, or a
// server's reached over SFTP. A missing file's error satisfies
// errors.Is(err, fs.ErrNotExist).
type FS interface {
	// RealPath returns p with every symlink resolved.
	RealPath(ctx context.Context, p string) (string, error)
	// Stat returns the file information for p, following symlinks.
	Stat(ctx context.Context, p string) (fs.FileInfo, error)
	// Open opens p, a path RealPath returned below root, a tree's resolved
	// root, for reading. It returns the path below root of the file it
	// actually opened, which differs from p's when a folder on the way was
	// swapped for a symlink after p was resolved, so the caller can apply its
	// rules to that. It gives an error wrapping fs.ErrNotExist when the opened
	// file isn't below the path root.
	Open(ctx context.Context, root, p string) (File, string, error)
	// OpenAt opens the one file at p, a path RealPath once returned, for
	// reading. It gives an error wrapping fs.ErrNotExist when the file it
	// opened isn't the one at exactly that path, as when p or a folder above
	// it was swapped for a symlink.
	OpenAt(ctx context.Context, p string) (File, error)
	// Home returns the user's home folder.
	Home(ctx context.Context) (string, error)
}

// ErrNotConnected is wrapped by errors for a server Nearhost isn't connected
// to.
var ErrNotConnected = errors.New("the server isn't connected")

// Opener returns the FS for server. It returns an error wrapping
// ErrNotConnected for a server that isn't connected.
type Opener func(ctx context.Context, server string) (FS, error)

// LocalFS is the laptop's own file system.
type LocalFS struct{}

// RealPath resolves p's symlinks with filepath.EvalSymlinks and returns the
// result in slash form, as the documents package works in slash form. The
// other methods take slash or native form, as Windows' file APIs accept both.
func (LocalFS) RealPath(_ context.Context, p string) (string, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(real), nil
}

// Stat returns os.Stat(p).
func (LocalFS) Stat(_ context.Context, p string) (fs.FileInfo, error) {
	return os.Stat(p)
}

// Open opens p and asks the system for the path of the file it opened, which
// must be below root. As in OpenAt, nothing is remembered from when root was
// approved and no folder is looked at: root is only a path, and what is served
// is what the system says is below it. openedBelowRoot says what this doesn't
// stop.
func (LocalFS) Open(_ context.Context, root, p string) (File, string, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, "", err
	}
	rel, ok := openedBelowRoot(f, root, p)
	if !ok {
		f.Close()
		return nil, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	}
	return f, rel, nil
}

// OpenAt opens p and asks the system for the path of the file it opened, which
// must be p. Nothing is remembered from when p was approved, and no folder is
// looked at, so there is no other moment to swap one in. openedAt says what
// this doesn't stop.
func (LocalFS) OpenAt(_ context.Context, p string) (File, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	if !openedAt(f, p) {
		f.Close()
		return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	}
	return f, nil
}

// openedAt reports whether the open file f is the one at p, by the path the
// system gives for f. A system that can name an open file but fails to is
// refused, as a path too long to give is one way to make it fail. Only where
// there is no such call (open_other.go) does sameFileAt decide, and someone who
// swaps a folder on the way back and forth in a loop can beat that.
//
// On Linux the path is that of the mounts f was opened through, so a program
// running as the user, in a mount namespace of its own, can make the system
// name a file from elsewhere p.
func openedAt(f *os.File, p string) bool {
	if !namesOpenFiles() {
		return sameFileAt(f, p)
	}
	opened, err := openedPath(f)
	if err != nil {
		return false
	}
	if sameOpened(runtime.GOOS, opened, p, caseSensitive(f)) {
		return true
	}
	through, ok := throughDrive(p)
	return ok && sameOpened("windows", opened, through, true)
}

// openedBelowRoot returns the path below root of the open file f, which was
// opened by the path p, a path below root. ok is false when f isn't below root
// by the path the system gives for f. It is openedAt for a file anywhere below
// a folder, and the same holds of it: a system that fails to name f is
// refused, and only one with no call for it leaves sameFileAt to decide.
func openedBelowRoot(f *os.File, root, p string) (rel string, ok bool) {
	if !namesOpenFiles() {
		if !sameFileAt(f, p) {
			return "", false
		}
		return Below(root, filepath.ToSlash(p))
	}
	opened, err := openedPath(f)
	if err != nil {
		return "", false
	}
	if rel, ok := openedBelow(runtime.GOOS, root, opened, caseSensitive(f)); ok {
		return rel, true
	}
	through, ok := throughDrive(root)
	if !ok {
		return "", false
	}
	return openedBelow("windows", through, opened, true)
}

// namesOpenFiles reports whether openedPath is a call this system has.
func namesOpenFiles() bool {
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		return true
	}
	return false
}

// throughDrive returns p, a path on a subst or mapped drive, by where the drive
// leads, as Windows names a file opened on it. ok is false on other systems,
// and where driveRoot can't say.
//
// Whoever can write in a folder on the drive can't change where it leads, but
// a program of the user's own can. So can whoever can write above the folder of
// a server that a mapped drive leads to, by putting another in its place; for a
// subst drive driveRoot refuses that.
func throughDrive(p string) (through string, ok bool) {
	if runtime.GOOS != "windows" {
		return "", false
	}
	vol := filepath.VolumeName(p)
	if vol == "" {
		return "", false
	}
	root := driveRoot(vol)
	return onDrive(root, p[len(vol):]), root != ""
}

// onDrive returns the path rest, from a drive's root down, on the drive whose
// root Windows names root.
func onDrive(root, rest string) string {
	return strings.TrimSuffix(slashed("windows", root), "/") + "/" + strings.TrimLeft(filepath.ToSlash(rest), "/")
}

// dataVolume is where macOS mounts the volume that holds /Users and the like.
// It gives the path of an open file there without it.
const dataVolume = "/System/Volumes/Data"

// sameOpened reports whether opened, the path goos gives for an open file, is
// p, a resolved path. On Linux it must be p exactly, so the " (deleted)" that
// /proc adds for a file since deleted makes it another.
//
// macOS gives the path as stored, where p may have another Unicode form, which
// never counts, and another case, which counts when sensitive is set: the
// file's volume tells case apart, so that is another file.
//
// Windows gives the path as stored too, and so does its RealPath, so there
// only the drive or the share may differ in case. Were case let pass where it
// tells folders apart, a file in "media" would pass for one in "Media" once
// Media was swapped for a link to it.
//
// Windows gives a file opened through a junction or a volume mounted in a
// folder by its resolved path, which isn't p. RealPath gives no such p: it
// fails with ENOTDIR at the junction or the mounted folder.
func sameOpened(goos, opened, p string, sensitive bool) bool {
	switch goos {
	case "windows":
		vol, rest := cutVolume(slashed(goos, opened))
		pvol, prest := cutVolume(strings.ReplaceAll(p, `\`, "/"))
		return strings.EqualFold(vol, pvol) && rest == prest
	case "darwin":
		opened, p = norm.NFC.String(opened), norm.NFC.String(p)
		same := strings.EqualFold
		if sensitive {
			same = func(a, b string) bool { return a == b }
		}
		if same(opened, p) {
			return true
		}
		rest, ok := strings.CutPrefix(p, dataVolume+"/")
		return ok && same(opened, "/"+rest)
	}
	return opened == p
}

// cutVolume splits p, a Windows path in slash form, after its drive, C:, or its
// share, //server/share.
func cutVolume(p string) (vol, rest string) {
	n := min(len("C:"), len(p))
	if share, ok := strings.CutPrefix(p, "//"); ok {
		n = len(p)
		if parts := strings.SplitN(share, "/", 3); len(parts) == 3 {
			n -= len("/" + parts[2])
		}
	}
	return p[:n], p[n:]
}

// openedBelow returns the path below root, a resolved folder, of an open file
// that goos names opened. One of the folders in opened must be root as
// sameOpened compares them, so the spellings it lets pass are the same. ok is
// false when none is, when a segment of the path below starts with ".", or, on
// Linux, when the path ends " (deleted)", which /proc gives for a file deleted
// since it was opened.
func openedBelow(goos, root, opened string, sensitive bool) (rel string, ok bool) {
	if goos == "linux" && strings.HasSuffix(opened, " (deleted)") {
		return "", false
	}
	root, opened = strings.TrimSuffix(slashed(goos, root), "/"), slashed(goos, opened)
	for i := range len(opened) {
		if opened[i] != '/' || !sameOpened(goos, opened[:i], root, sensitive) {
			continue
		}
		rel = opened[i+1:]
		for _, seg := range strings.Split(rel, "/") {
			if seg == "" || strings.HasPrefix(seg, ".") {
				return "", false
			}
		}
		return rel, true
	}
	return "", false
}

// slashed returns p, a path goos gives for an open handle, in slash form:
// on Windows without the \\?\ or \\?\UNC\ prefix GetFinalPathNameByHandle
// adds.
func slashed(goos, p string) string {
	if goos != "windows" {
		return p
	}
	return strings.ReplaceAll(cleanFinalPath(p), `\`, "/")
}

// cleanFinalPath turns the \\?\C:\x or \\?\UNC\srv\share\x that Windows'
// GetFinalPathNameByHandle returns into C:\x or \\srv\share\x. Other paths
// are returned as they are.
func cleanFinalPath(p string) string {
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	return strings.TrimPrefix(p, `\\?\`)
}

// sameFileAt reports whether the open file f is the one at p now: p still
// resolves to itself, and the file there, not following a last symlink, is
// f. It is the check only where the system has no call that names an open file,
// and it can be beaten by a folder on the way that is swapped back and forth
// between its two steps.
func sameFileAt(f *os.File, p string) bool {
	real, err := filepath.EvalSymlinks(p)
	if err != nil || filepath.Clean(real) != filepath.Clean(p) {
		return false
	}
	opened, err := f.Stat()
	if err != nil {
		return false
	}
	at, err := os.Lstat(p)
	return err == nil && os.SameFile(opened, at)
}

// Home returns os.UserHomeDir() in slash form.
func (LocalFS) Home(context.Context) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(home), nil
}
