package documents

import (
	"os"
	"strings"

	"golang.org/x/sys/windows"
)

// fileNameNormalizedDOS is GetFinalPathNameByHandle's flags
// FILE_NAME_NORMALIZED | VOLUME_NAME_DOS, both 0, which x/sys/windows doesn't
// name: the normalized path, on a drive letter where there is one.
const fileNameNormalizedDOS = 0

// openedPath returns the path of the open file f, which Windows gives through
// GetFinalPathNameByHandle in the \\?\C:\x form that cleanFinalPath undoes.
func openedPath(f *os.File) (string, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return "", err
	}
	var p string
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		buf := make([]uint16, windows.MAX_LONG_PATH)
		var n uint32
		n, gerr = windows.GetFinalPathNameByHandle(windows.Handle(fd), &buf[0], uint32(len(buf)), fileNameNormalizedDOS)
		if gerr == nil && n >= uint32(len(buf)) {
			gerr = windows.ERROR_NOT_ENOUGH_MEMORY
		}
		if gerr == nil {
			p = windows.UTF16ToString(buf[:n])
		}
	}); err != nil {
		return "", err
	}
	return p, gerr
}

// driveRoot returns the path Windows gives for the root of vol, a drive such as
// Z: or a share, opened now, and "" when it can't.
//
// A subst drive leads to a folder by its path, which may have been swapped for
// a link since. So that path must be the one Windows gives, but for case and
// short names. A drive made with a path through a link, or on another subst
// drive, is refused with it, as the two look the same.
func driveRoot(vol string) string {
	d, err := os.Open(vol + `\`)
	if err != nil {
		return ""
	}
	defer d.Close()
	root, err := openedPath(d)
	if err != nil || len(vol) != len("Z:") {
		return root
	}
	name, err := windows.UTF16PtrFromString(vol)
	if err != nil {
		return ""
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	if _, err := windows.QueryDosDevice(name, &buf[0], uint32(len(buf))); err != nil {
		return ""
	}
	folder, ok := strings.CutPrefix(windows.UTF16ToString(buf), `\??\`)
	if ok && !strings.EqualFold(withoutSlash(longPath(`\\?\`+folder)), withoutSlash(root)) {
		return ""
	}
	return root
}

// withoutSlash is slashed without a last slash, which Windows gives a drive's
// root alone.
func withoutSlash(p string) string { return strings.TrimSuffix(slashed("windows", p), "/") }

// longPath returns p with its short names, such as RUNNER~1, in full, or p
// when Windows can't say. It follows no links.
func longPath(p string) string {
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(in, &buf[0], uint32(len(buf)))
	if err != nil || n >= uint32(len(buf)) {
		return p
	}
	return windows.UTF16ToString(buf[:n])
}
