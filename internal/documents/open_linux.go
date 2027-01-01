package documents

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// openedPath returns the path of the open file f, which Linux gives as the
// target of /proc/self/fd/N.
func openedPath(f *os.File) (string, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return "", err
	}
	var p string
	var lerr error
	if err := rc.Control(func(fd uintptr) {
		p, lerr = os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10))
	}); err != nil {
		return "", err
	}
	return p, lerr
}

// openToName opens the file or folder at p for openedPath to name. It takes no
// right to read it: a folder may be one that can be entered but not listed.
func openToName(p string) (*os.File, error) { return os.OpenFile(p, unix.O_PATH, 0) }
