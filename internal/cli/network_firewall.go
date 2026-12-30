package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/elevate"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/firewall"
	"github.com/nearhost/nearhost/internal/report"
)

// firewallGOOS is the OS `network firewall` acts for; tests replace it.
var firewallGOOS = runtime.GOOS

// firewallExecutable is the running program, the only one the firewall
// rule lets in; tests replace it.
var firewallExecutable = os.Executable

// netshRun runs netsh; tests replace it.
var netshRun firewall.Runner = firewall.Netsh

// firewallNudge asks a running core to look for the rule now; tests
// replace it. A core that isn't running, or is too old to know the route,
// finds the rule at its next look, so its error is not reported.
var firewallNudge = func(ctx context.Context) {
	c, err := dialCore()
	if err != nil {
		return
	}
	_ = c.RecheckFirewall(ctx)
}

// firewallRecheck is how often a networked core that waits for the firewall
// rule looks for it.
const firewallRecheck = 30 * time.Second

// osName is the name people know goos by.
func osName(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "linux":
		return "Linux"
	case "windows":
		return "Windows"
	}
	return goos
}

func newNetworkFirewallCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "firewall",
		Short: "Let other devices reach Nearhost through Windows Firewall",
		Long: "Add a Windows Firewall rule that lets other devices on private networks reach\n" +
			"this Nearhost, so networked mode can listen on the network. Windows asks once\n" +
			"for an administrator's consent. A running, networked Nearhost then listens\n" +
			"on the network. Only Windows needs this.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runNetworkFirewall(cmd)
		},
	}
	var program, input, reportPath string
	apply := &cobra.Command{
		Use:    "apply",
		Hidden: true,
		Args:   cobra.NoArgs,
		Short:  "Add the firewall rule for --program, which must be this program",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runFirewallApply(program, input, reportPath)
		},
	}
	apply.Flags().StringVar(&program, "program", "", "the program the rule lets in: this one")
	apply.Flags().StringVar(&input, "input", "", "unused; the Windows elevator passes it")
	apply.Flags().StringVar(&reportPath, "report", "", "when apply fails, write the error's text to this file")
	cmd.AddCommand(apply)
	return cmd
}

// runNetworkFirewall is `nearhost network firewall`: on Windows it adds the
// rule through the UAC prompt, unless it is there already.
func runNetworkFirewall(cmd *cobra.Command) error {
	out := cmd.OutOrStdout()
	if firewallGOOS != "windows" {
		_, err := fmt.Fprintf(out, "Nothing to do on %s.\n", osName(firewallGOOS))
		return err
	}
	exe, err := firewallExecutable()
	if err != nil {
		return err
	}
	if firewall.ReadyWith(netshRun, exe) {
		firewallNudge(orBackground(cmd.Context()))
		_, err := fmt.Fprintln(out, "The firewall rule is already in place.")
		return err
	}
	e := elevate.System()
	if e.Needed() {
		err = e.Run(orBackground(cmd.Context()), elevate.Command{
			Path: exe, Args: []string{"network", "firewall", "apply", "--program", exe}, Interactive: true,
		})
	} else {
		err = firewall.ApplyWith(netshRun, exe)
	}
	if errors.Is(err, elevate.ErrDeclined) {
		return report.Errorf(report.NetworkFirewall, "The Windows prompt was declined, so the firewall rule wasn't added.").
			Step("Run it again and choose Yes:", "nearhost network firewall").Wrap(err)
	}
	if err != nil {
		return report.Errorf(report.NetworkFirewall, "The firewall rule couldn't be added: %s", err).Wrap(err)
	}
	firewallNudge(orBackground(cmd.Context()))
	_, err = fmt.Fprintln(out, "Added the firewall rule. Once networked mode is on, other devices on private\n"+
		"networks can reach Nearhost.")
	return err
}

// runFirewallApply is the hidden `network firewall apply`, which runs as
// administrator. Whoever starts it chooses --program, so it adds a rule
// only for the program that is running, and refuses any other with
// elevate.HelperRefusedCode before netsh runs.
func runFirewallApply(program, input, reportPath string) error {
	var dirs heldDirs
	defer dirs.Close()
	elevated := isElevated()
	if elevated {
		if err := checkElevatedIO(&dirs, input, reportPath); err != nil {
			return report.Errorf(report.NetworkFirewallRefused, "%s", err).ExitCode(elevate.HelperRefusedCode).Wrap(err)
		}
	}
	exe, err := firewallExecutable()
	if err == nil && !firewall.SameProgram(program, exe) {
		m := report.Errorf(report.NetworkFirewallRefused, "The firewall rule is only added for this program, %s.", exe).ExitCode(elevate.HelperRefusedCode)
		err = m
	} else if err == nil {
		err = firewall.ApplyWith(netshRun, exe)
	}
	if err != nil && reportPath != "" {
		if rerr := writeReport(&dirs, reportPath, err.Error()); rerr != nil {
			return errors.Join(err, rerr)
		}
	}
	return err
}

// networkRechecker is the engine, as the firewall watch sees it.
type networkRechecker interface {
	NetworkState() engine.NetworkState
	RecheckNetwork(ctx context.Context) error
}

// firewallWatch is what a core on Windows knows of the firewall rule.
// engineReady is the engine's Firewall option: the answer the watch holds,
// never netsh, which must not run under the engine's locks. run looks for
// the rule while the core is networked and the rule is missing.
type firewallWatch struct {
	ready atomic.Bool
	// check runs netsh: firewallReady.
	check func() bool
	// wake asks run to look at once; nil never does.
	wake chan struct{}
	// publish says that the rule has come; nil says nothing.
	publish func(engine.Event)
}

// makeFirewallWatch is a watch that looks for the rule with check.
func makeFirewallWatch(check func() bool) *firewallWatch {
	return &firewallWatch{check: check, wake: make(chan struct{}, 1)}
}

// firewallReady is firewall.Ready through the seams above, so that a test's core
// asks no real firewall.
func firewallReady() bool {
	exe, err := firewallExecutable()
	return err == nil && firewall.ReadyWith(netshRun, exe)
}

// newFirewallWatch is the core's watch, or nil where no rule is needed. A
// core that starts networked has it look once, at once; one that is not
// runs no netsh until networked mode is turned on.
func newFirewallWatch(networked bool) *firewallWatch {
	if !firewall.Needed {
		return nil
	}
	w := makeFirewallWatch(firewallReady)
	if networked {
		w.ready.Store(w.check())
	}
	return w
}

// nudge asks run to look for the rule at once. It does nothing once the
// rule has been found, or when run is already asked.
func (w *firewallWatch) nudge() {
	if w.wake == nil || w.ready.Load() {
		return
	}
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Ready reports whether the rule was there when last looked for.
func (w *firewallWatch) Ready() bool { return w.ready.Load() }

// engineReady is Ready, for the engine, which asks only while networked: a
// no also wakes run, so the rule is looked for at once, outside the
// engine's locks, when networked mode turns on, not at the next tick.
func (w *firewallWatch) engineReady() bool {
	if w.ready.Load() {
		return true
	}
	w.nudge()
	return false
}

// run looks for the rule at each tick while eng is networked, and when the
// engine has asked, until it is there or ctx ends. When it comes, eng
// applies its network again, so it listens on the network, and run ends:
// once the rule is there it is not looked for again.
func (w *firewallWatch) run(ctx context.Context, eng networkRechecker, tick <-chan time.Time) {
	for !w.ready.Load() {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			if !eng.NetworkState().On {
				continue
			}
		case <-w.wake:
			// The engine asks only while networked, and may not have said
			// so in its state yet.
		}
		if !w.check() {
			continue
		}
		w.ready.Store(true)
		// A nudge may come before networked mode is on: then the rule is
		// noted, and nothing is said until the core listens.
		if eng.RecheckNetwork(ctx) == nil && w.publish != nil && eng.NetworkState().Listening {
			w.publish(engine.Event{Message: "The firewall rule is in place, so other devices can reach Nearhost."})
		}
	}
}
