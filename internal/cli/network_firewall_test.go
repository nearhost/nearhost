package cli

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/elevate"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/firewall"
)

const firewallTestExe = `C:\Program Files\nearhost\nearhost.exe`

// fakeFirewall stands in for the running executable and netsh, recording
// each netsh call.
func fakeFirewall(t *testing.T) *[]string {
	t.Helper()
	origElevated, origExe, origRun := isElevated, firewallExecutable, netshRun
	t.Cleanup(func() { isElevated, firewallExecutable, netshRun = origElevated, origExe, origRun })
	isElevated = func() bool { return false } // CI's Windows runner is elevated
	firewallExecutable = func() (string, error) { return firewallTestExe, nil }
	var calls []string
	added := false
	netshRun = func(args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		switch args[2] {
		case "show":
			if !added {
				return []byte("No rules match the specified criteria."), io.ErrUnexpectedEOF
			}
			return []byte("Program:     " + firewallTestExe + "\r\n"), nil
		case "add":
			added = true
		}
		return []byte("Ok."), nil
	}
	return &calls
}

func execFirewallApply(program string) error {
	root := NewRoot()
	root.SetOut(&bytes.Buffer{})
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"network", "firewall", "apply", "--program", program})
	return root.Execute()
}

// The elevated helper adds a rule only for the program that is running: one
// started with another program's path refuses and runs no netsh.
func TestApplyRefusesOtherProgram(t *testing.T) {
	calls := fakeFirewall(t)
	err := execFirewallApply(`C:\evil.exe`)
	if err == nil {
		t.Fatal("apply took another program")
	}
	if code := exitCode(err, io.Discard); code != elevate.HelperRefusedCode {
		t.Errorf("exit code %d, want %d", code, elevate.HelperRefusedCode)
	}
	if len(*calls) != 0 {
		t.Errorf("netsh ran: %q", *calls)
	}
}

// For the running program the helper adds the rule.
func TestApplyAddsRuleForThisProgram(t *testing.T) {
	calls := fakeFirewall(t)
	if err := execFirewallApply(strings.ToLower(firewallTestExe)); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if n := len(*calls); n != 4 || !strings.Contains((*calls)[2], "add rule") {
		t.Errorf("netsh calls = %q, want show, delete, add and show", *calls)
	}
}

// When the rule is in place, `network firewall` asks a running core to
// look for it now, as one that waits would otherwise find it only at its
// next look.
func TestNetworkFirewallNudgesTheCore(t *testing.T) {
	fakeFirewall(t)
	origGOOS, origNudge := firewallGOOS, firewallNudge
	t.Cleanup(func() { firewallGOOS, firewallNudge = origGOOS, origNudge })
	firewallGOOS = "windows"
	nudged := 0
	firewallNudge = func(context.Context) { nudged++ }
	if err := execFirewallApply(firewallTestExe); err != nil {
		t.Fatalf("apply: %v", err)
	}
	root := NewRoot()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"network", "firewall"})
	if err := root.Execute(); err != nil {
		t.Fatalf("network firewall: %v", err)
	}
	if nudged != 1 || !strings.Contains(out.String(), "already in place") {
		t.Errorf("nudged %d times, said %q; want once, already in place", nudged, out.String())
	}
}

// A core's watch asks through the seams that stand for netsh in tests.
func TestFirewallReadyAsksNetsh(t *testing.T) {
	fakeFirewall(t)
	if firewallReady() {
		t.Error("ready without a rule")
	}
	if _, err := netshRun(firewall.AddCommand(firewallTestExe)...); err != nil {
		t.Fatal(err)
	}
	if !firewallReady() {
		t.Error("not ready with the rule")
	}
}

// The core's RecheckFirewall wakes the watch, which then looks at once.
func TestRecheckFirewallWakesTheWatch(t *testing.T) {
	w := makeFirewallWatch(func() bool { return false })
	o := &coreOps{firewall: w}
	if err := o.RecheckFirewall(); err != nil {
		t.Fatal(err)
	}
	if err := o.RecheckFirewall(); err != nil {
		t.Fatal(err)
	}
	if len(w.wake) != 1 {
		t.Errorf("the watch was woken %d times, want once", len(w.wake))
	}
	if err := (&coreOps{}).RecheckFirewall(); err != nil {
		t.Errorf("RecheckFirewall with no watch = %v", err)
	}
}

// fakeNetEngine is the engine as the firewall watch sees it.
type fakeNetEngine struct {
	mu       sync.Mutex
	on       bool
	rechecks int
	done     chan struct{}
	// looked, when set, gets a value each time the state is read, so a test
	// knows the watch has seen a tick through before it changes the state.
	looked chan struct{}
}

func (f *fakeNetEngine) NetworkState() engine.NetworkState {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.looked != nil {
		f.looked <- struct{}{}
	}
	return engine.NetworkState{On: f.on, Listening: f.on}
}

func (f *fakeNetEngine) RecheckNetwork(context.Context) error {
	f.mu.Lock()
	f.rechecks++
	f.mu.Unlock()
	close(f.done)
	return nil
}

// While the core is networked and the rule is missing, the watch asks for
// it at each tick; when it appears, the engine applies its network again,
// so it listens, and the watch stops asking. While networked mode is off it
// asks nothing.
func TestCoreTurnsListenOnWhenRuleAppears(t *testing.T) {
	var mu sync.Mutex
	answers := []bool{false, true}
	var asked int
	w := &firewallWatch{check: func() bool {
		mu.Lock()
		defer mu.Unlock()
		a := answers[asked]
		asked++
		return a
	}}
	// The watch reads the state at most once a tick, and once more when the
	// rule appears; the buffer keeps it from waiting on the test.
	eng := &fakeNetEngine{done: make(chan struct{}), looked: make(chan struct{}, 4)}
	var published []string
	w.publish = func(ev engine.Event) { published = append(published, ev.Message) }
	tick := make(chan time.Time)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		w.run(context.Background(), eng, tick)
	}()
	// A send returns once the watch has the tick, before it reads the state,
	// so each tick waits for that read: the state must not change under it.
	step := func(what string) {
		t.Helper()
		select {
		case tick <- time.Time{}:
		case <-finished:
			t.Fatalf("the watch stopped before the tick where %s", what)
		case <-time.After(5 * time.Second):
			t.Fatalf("the watch took no tick where %s", what)
		}
		select {
		case <-eng.looked:
		case <-time.After(5 * time.Second):
			t.Fatalf("the watch did not look at the network where %s", what)
		}
	}
	step("networked mode is off") // nothing is asked
	eng.mu.Lock()
	eng.on = true
	eng.mu.Unlock()
	step("the rule is not there yet") // asked: not yet
	if w.Ready() {
		t.Fatal("ready before the rule appeared")
	}
	step("the rule appears") // asked: there
	select {
	case <-eng.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the network was not applied again")
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch went on once the rule was there")
	}
	if !w.Ready() {
		t.Error("not ready once the rule appeared")
	}
	mu.Lock()
	defer mu.Unlock()
	if asked != 2 || eng.rechecks != 1 {
		t.Errorf("asked %d times, rechecked %d times; want 2 and 1", asked, eng.rechecks)
	}
	if !slices.ContainsFunc(published, func(s string) bool { return strings.Contains(s, "firewall") }) {
		t.Errorf("published %q, want a note about the firewall", published)
	}
}

// The watch ends with its context.
func TestFirewallWatchEndsWithContext(t *testing.T) {
	w := &firewallWatch{check: func() bool { return false }}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		w.run(ctx, &fakeNetEngine{on: true, done: make(chan struct{})}, make(chan time.Time))
	}()
	cancel()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch went on after its context ended")
	}
}

// When the engine first asks while networked, which it does as networked
// mode turns on, the watch looks for the rule at once, not at the next tick.
func TestFirewallWatchChecksWhenNetworkTurnsOn(t *testing.T) {
	w := makeFirewallWatch(func() bool { return true })
	eng := &fakeNetEngine{on: true, done: make(chan struct{})}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		w.run(context.Background(), eng, make(chan time.Time)) // never ticks
	}()
	if w.engineReady() {
		t.Fatal("the engine was told ready before the rule was looked for")
	}
	select {
	case <-eng.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the rule was not looked for when the engine asked")
	}
	<-finished
	if !w.Ready() {
		t.Error("not ready once the rule was found")
	}
}

// A nudge before networked mode is on notes the rule, and says nothing:
// the core does not listen on the network yet.
func TestNudgeBeforeNetworkedSaysNothing(t *testing.T) {
	w := makeFirewallWatch(func() bool { return true })
	eng := &fakeNetEngine{done: make(chan struct{})}
	var published []string
	w.publish = func(ev engine.Event) { published = append(published, ev.Message) }
	w.nudge()
	w.run(context.Background(), eng, nil)
	if !w.Ready() || eng.rechecks != 1 {
		t.Errorf("ready %v, rechecks %d; want the rule noted and the network rechecked", w.Ready(), eng.rechecks)
	}
	if len(published) != 0 {
		t.Errorf("published %q while not networked", published)
	}
	w.nudge()
	if len(w.wake) != 0 {
		t.Error("a nudge after the rule was found woke the watch")
	}
}
