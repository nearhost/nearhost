package documents

import (
	"errors"
	"io/fs"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// openedPath returns the path of the open file f, which macOS gives through
// fcntl's F_GETPATH.
func openedPath(f *os.File) (string, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return "", err
	}
	buf := make([]byte, unix.PathMax)
	var errno unix.Errno
	if err := rc.Control(func(fd uintptr) {
		_, _, errno = unix.Syscall(unix.SYS_FCNTL, fd, unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	}); err != nil {
		return "", err
	}
	if errno != 0 {
		return "", errno
	}
	return unix.ByteSliceToString(buf), nil
}

// pcCaseSensitive is fpathconf's _PC_CASE_SENSITIVE, which x/sys/unix doesn't
// name.
const pcCaseSensitive = 11

// caseSensitive reports whether the volume of the open file f tells case
// apart. One that can't say, as some network volumes can't, is taken not to, as
// most don't.
func caseSensitive(f *os.File) bool {
	rc, err := f.SyscallConn()
	if err != nil {
		return false
	}
	sensitive := false
	err = rc.Control(func(fd uintptr) {
		v, err := unix.Fpathconf(int(fd), pcCaseSensitive)
		sensitive = err == nil && v == 1
	})
	return err == nil && sensitive
}

// openToName opens the file or folder at p for openedPath to name. A folder
// that can be entered but not listed is opened to search, and a pipe isn't
// waited for.
func openToName(p string) (*os.File, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrPermission) {
		if d, derr := os.OpenFile(p, unix.O_SEARCH, 0); derr == nil {
			return d, nil
		}
	}
	return f, err
}
