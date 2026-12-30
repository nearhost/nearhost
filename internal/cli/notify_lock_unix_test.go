//go:build unix

package cli

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// holdInstanceLock holds the lock a running engine holds on runDir, until the
// test ends.
func holdInstanceLock(t *testing.T, runDir string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(runDir, "nearhost.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
}
