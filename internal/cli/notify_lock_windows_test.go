package cli

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// holdInstanceLock holds the lock a running engine holds on runDir, until the
// test ends. The engine locks one byte at 4 GiB, past the pid in the file.
func holdInstanceLock(t *testing.T, runDir string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(runDir, "nearhost.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, &windows.Overlapped{OffsetHigh: 1}); err != nil {
		t.Fatal(err)
	}
}
