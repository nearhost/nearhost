package cli

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

// A path through a junction stays as it is when it is resolved, but Windows
// names the opened file by where the junction leads, so its address would only
// answer 404. The agent hears why when it asks.
func TestResolveMediaRefusesAJunctionOnWindows(t *testing.T) {
	target := realDir(t, t.TempDir())
	writeFile(t, filepath.Join(target, "a.png"), "x")
	junction := filepath.Join(realDir(t, t.TempDir()), "j")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Skipf("cannot make a junction: %v %s", err, out)
	}
	s := localShower(t)
	_, err := s.ResolveMedia(context.Background(), config.LocalServer, []string{filepath.Join(junction, "a.png")})
	bad := mediaProblems(t, err)
	if len(bad) != 1 || bad[0].Code != report.AgentNotMedia || !strings.Contains(bad[0].Why, "junction") {
		t.Fatalf("problems %+v", bad)
	}
	if _, err := s.ResolveMedia(context.Background(), config.LocalServer, []string{filepath.Join(target, "a.png")}); err != nil {
		t.Fatalf("by its real path: %v", err)
	}
}
