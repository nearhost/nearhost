package cli

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/nearhost/nearhost/internal/config"
)

// A file below a junction is served by the path the junction leads to. Making
// one needs no privilege, so this never skips.
func TestResolveMediaThroughAJunctionOnWindows(t *testing.T) {
	target := realDir(t, t.TempDir())
	writeFile(t, filepath.Join(target, "a.png"), "x")
	junction := filepath.Join(realDir(t, t.TempDir()), "j")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Fatalf("cannot make a junction: %v %s", err, out)
	}
	s := localShower(t)
	got, err := s.ResolveMedia(context.Background(), config.LocalServer, askedPaths(filepath.Join(junction, "a.png")))
	if want := filepath.ToSlash(filepath.Join(target, "a.png")); err != nil || got[0].Path != want {
		t.Fatalf("%+v, %v; want %s", got, err, want)
	}
}
