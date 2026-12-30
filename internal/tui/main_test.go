package tui

import (
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/nearhost/nearhost/internal/desktop"
)

// TestMain keeps the tests from opening anything on the desktop of whoever runs
// them: one that reaches the real opener fails the run.
func TestMain(m *testing.M) {
	var opened atomic.Int32
	desktop.StandIn(func(url string) error {
		opened.Add(1)
		err := fmt.Errorf("a test tried to open %s on the real desktop: replace openURL, as opens does", url)
		fmt.Fprintln(os.Stderr, "GUARD:", err)
		return err
	})
	code := m.Run()
	if n := opened.Load(); n > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: tests tried to open the real desktop's browser %d times; see GUARD above\n", n)
		code = max(code, 1)
	}
	os.Exit(code)
}
