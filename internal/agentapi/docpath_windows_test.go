package agentapi

import (
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// fullPath is p as Windows itself resolves it, which is what opening it does
// first. It looks at no disk and contacts no host.
func fullPath(t *testing.T, p string) string {
	t.Helper()
	buf := make([]uint16, 2048)
	n, err := windows.GetFullPathName(windows.StringToUTF16Ptr(p), uint32(len(buf)), &buf[0], nil)
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return windows.UTF16ToString(buf[:n])
}

// Windows resolves every path that is taken to one on a drive, whether it was
// cleaned first or not, and takes those that start with two slashes elsewhere.
func TestWindowsResolvesDriveFormsOnTheDrive(t *testing.T) {
	for v, want := range driveForms {
		want = strings.ReplaceAll(want, "/", `\`)
		if got := fullPath(t, want); got != want {
			t.Errorf("%s resolves to %s", want, got)
		}
		if p, _ := docPath(true, "path", v); fullPath(t, p) != want {
			t.Errorf("%s is taken as %s, which resolves to %s, want %s", v, p, fullPath(t, p), want)
		}
		if got := fullPath(t, v); got != want {
			t.Errorf("%s as sent resolves to %s, want %s", v, got, want)
		}
	}
	if got := fullPath(t, `/\h\s\p.md`); got != `\\h\s\p.md` {
		t.Errorf("a path that names a host resolves to %s", got)
	}
}
