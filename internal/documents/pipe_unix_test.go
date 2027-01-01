//go:build unix

package documents

import (
	"syscall"
	"testing"
)

func makePipe(t *testing.T, p string) {
	t.Helper()
	if err := syscall.Mkfifo(p, 0o644); err != nil {
		t.Fatal(err)
	}
}
