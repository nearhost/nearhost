package testutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// PointedDrive makes a free drive letter lead to folder until the test ends, and
// returns it, such as Q:. See PointDrive.
func PointedDrive(t testing.TB, folder string) string {
	t.Helper()
	for c := 'Z'; c > 'F'; c-- {
		drive := string(c) + ":"
		if _, err := os.Stat(drive + `\`); err == nil {
			continue
		}
		if err := lead(drive, folder); err != nil {
			t.Logf("%s: %v", drive, err)
			continue
		}
		t.Cleanup(func() {
			if err := free(drive); err != nil {
				t.Errorf("%s: %v", drive, err)
			}
		})
		return drive
	}
	t.Fatal("no drive letter to use")
	return ""
}

// PointDrive makes drive, PointedDrive's, lead to folder instead: as subst does
// for one on this machine, and mapped as net use does for a share,
// \\server\share.
func PointDrive(t testing.TB, drive, folder string) {
	t.Helper()
	if err := free(drive); err != nil {
		t.Fatal(err)
	}
	if err := lead(drive, folder); err != nil {
		t.Fatal(err)
	}
}

func lead(drive, folder string) error {
	if strings.HasPrefix(folder, `\\`) {
		return mapDrive(drive, folder)
	}
	return output(exec.Command("subst", drive, folder))
}

func free(drive string) error {
	if unmapDrive(drive) == nil {
		return nil
	}
	return output(exec.Command("subst", drive, "/D"))
}

// Windows' own calls for it, as `net use` with /persistent changes what the
// user's later connections do, and without it may have the drive remembered.
var (
	mpr              = windows.NewLazySystemDLL("mpr.dll")
	addConnection    = mpr.NewProc("WNetAddConnection2W")
	cancelConnection = mpr.NewProc("WNetCancelConnection2W")
)

// netResource is NETRESOURCEW.
type netResource struct {
	scope, kind, displayType, usage  uint32
	local, remote, comment, provider *uint16
}

func mapDrive(drive, folder string) error {
	const disk, temporary = 1, 4 // RESOURCETYPE_DISK, CONNECT_TEMPORARY
	local, err := windows.UTF16PtrFromString(drive)
	if err != nil {
		return err
	}
	remote, err := windows.UTF16PtrFromString(folder)
	if err != nil {
		return err
	}
	r := netResource{kind: disk, local: local, remote: remote}
	if code, _, _ := addConnection.Call(uintptr(unsafe.Pointer(&r)), 0, 0, temporary); code != 0 {
		return windows.Errno(code)
	}
	return nil
}

func unmapDrive(drive string) error {
	local, err := windows.UTF16PtrFromString(drive)
	if err != nil {
		return err
	}
	if code, _, _ := cancelConnection.Call(uintptr(unsafe.Pointer(local)), 0, 1); code != 0 {
		return windows.Errno(code)
	}
	return nil
}

// ShareFolder makes a folder on a share for the test and returns its path,
// \\server\share\…. NEARHOST_TEST_SHARE names one to make it in. Without it a
// CI runner, whose account has this machine's C$ share, uses that, and any
// other machine skips the test.
func ShareFolder(t testing.TB) string {
	t.Helper()
	share := os.Getenv("NEARHOST_TEST_SHARE")
	if share == "" && os.Getenv("CI") != "" {
		temp := LongPath(t, t.TempDir())
		share = `\\localhost\` + strings.Replace(temp, ":", "$", 1)
	}
	if share == "" {
		t.Skip("NEARHOST_TEST_SHARE names no folder on a share")
	}
	dir, err := os.MkdirTemp(share, "docroot")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// ShortPath is p by the short names Windows has for its folders, or a skip
// where it has none.
func ShortPath(t testing.TB, p string) string {
	t.Helper()
	in, err := windows.UTF16PtrFromString(filepath.FromSlash(p))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil {
		t.Fatal(err)
	}
	short := windows.UTF16ToString(buf[:n])
	if !strings.Contains(short, "~") {
		t.Skip("this volume has no short names")
	}
	return short
}

// commandError is a command that failed, with what it printed.
type commandError struct {
	error
	args, out string
}

func (e commandError) Error() string { return e.args + ": " + e.error.Error() + " " + e.out }

// output runs cmd, and gives what it printed in its error.
func output(cmd *exec.Cmd) error {
	if out, err := cmd.CombinedOutput(); err != nil {
		return commandError{err, strings.Join(cmd.Args, " "), string(out)}
	}
	return nil
}
