package documents

import (
	"os"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

// linkOpenFile makes p a hard link to the open file f.
func linkOpenFile(t *testing.T, f *os.File, p string) {
	t.Helper()
	if err := unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(int(f.Fd())), unix.AT_FDCWD, p, unix.AT_SYMLINK_FOLLOW); err != nil {
		t.Fatal(err)
	}
}
