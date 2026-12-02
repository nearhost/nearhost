package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/transport"
)

// passthroughHarness is an engine with a connected server "apollo" and a
// fixed clock.
func passthroughHarness(t *testing.T, projects ...config.Project) (*harness, time.Time) {
	t.Helper()
	cfg := &config.Config{
		Servers:  []config.Server{{Name: "apollo", SSHHost: "apollo"}},
		Projects: projects,
	}
	h := newHarness(t, cfg)
	at := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
	h.eng.now = func() time.Time { return at }
	sess, err := h.eng.ensureSession(cfg.Servers[0])
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitUntil(t, 5*time.Second, func() bool { return sess.Status() == transport.StatusConnected }, "apollo connected")
	return h, at
}

func passthroughSpec(remote int) PassthroughSpec {
	return PassthroughSpec{ID: "p1", Server: "apollo", Requester: "claude-code", Session: "1a2b3c4d5e6f", Label: "web", Remote: remote}
}

// openOnSamePort opens a passthrough whose local port is its remote one, and
// returns the port. A port FreePort found free can be taken by another test
// before the passthrough claims it, and the passthrough then takes another
// local port: that is tried again with a new port.
func openOnSamePort(t *testing.T, h *harness) int {
	t.Helper()
	for try := 0; try < 5; try++ {
		port := testutil.FreePort(t)
		got, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
		if err != nil {
			t.Fatal(err)
		}
		if got.Local == port {
			return port
		}
		if err := h.eng.ClosePassthrough(bg, got.ID, "the port was taken"); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("no passthrough got its own port in 5 tries")
	return 0
}

func TestOpenPassthroughSamePort(t *testing.T) {
	h, at := passthroughHarness(t)
	port := testutil.FreePort(t)
	got, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
	if err != nil {
		t.Fatal(err)
	}
	if got.Local != port {
		t.Fatalf("Local = %d, want %d", got.Local, port)
	}
	if want := fmt.Sprintf("-L 127.0.0.1:%d:localhost:%d", port, port); !strings.Contains(h.log(), want) {
		t.Fatalf("no %q in ssh log:\n%s", want, h.log())
	}
	list := h.eng.Passthroughs("apollo")
	if len(list) != 1 || list[0] != got || !list[0].Opened.Equal(at) || list[0].Requester != "claude-code" || list[0].Remote != port {
		t.Fatalf("Passthroughs = %+v, opened %+v", list, got)
	}
	if len(h.eng.Passthroughs("")) != 1 || len(h.eng.Passthroughs("other")) != 0 {
		t.Fatal("filtering by server is wrong")
	}
}

func TestOpenPassthroughFallsBack(t *testing.T) {
	h, _ := passthroughHarness(t)
	port := testutil.FreePort(t)
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
	if err != nil {
		t.Fatal(err)
	}
	if got.Local == port || got.Local == 0 || got.Remote != port {
		t.Fatalf("got %+v", got)
	}
	if want := fmt.Sprintf("-L 127.0.0.1:%d:localhost:%d", got.Local, port); !strings.Contains(h.log(), want) {
		t.Fatalf("no %q in ssh log:\n%s", want, h.log())
	}
	if h.eng.PortFree(port) {
		t.Fatal("PortFree is true for a port something listens on")
	}
}

func TestOpenPassthroughNotConnected(t *testing.T) {
	cfg := &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo"}}}
	h := newHarness(t, cfg)
	port := testutil.FreePort(t)
	_, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
	if !errors.Is(err, ErrNotConnected) || !strings.Contains(err.Error(), "Nearhost isn't connected to apollo") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(h.log(), "-L ") {
		t.Fatalf("something was forwarded:\n%s", h.log())
	}
	if !h.eng.PortFree(port) || len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("a port is claimed")
	}
}

func TestOpenPassthroughLocalRefused(t *testing.T) {
	h, _ := passthroughHarness(t)
	spec := passthroughSpec(testutil.FreePort(t))
	spec.Server = config.LocalServer
	if _, err := h.eng.OpenPassthrough(bg, spec); err == nil {
		t.Fatal("local server accepted")
	}
	if strings.Contains(h.log(), "-L ") {
		t.Fatalf("something was forwarded:\n%s", h.log())
	}
}

func TestClosePassthrough(t *testing.T) {
	h, _ := passthroughHarness(t)
	events, cancel := h.eng.bus.Subscribe(16)
	defer cancel()
	port := testutil.FreePort(t)
	if _, err := h.eng.OpenPassthrough(bg, passthroughSpec(port)); err != nil {
		t.Fatal(err)
	}
	if h.eng.PortFree(port) {
		t.Fatal("port free while open")
	}
	if err := h.eng.ClosePassthrough(bg, "p1", "the agent finished"); err != nil {
		t.Fatal(err)
	}
	if want := spec(port, port); !slices.Contains(h.cancelled("apollo"), want) {
		t.Fatalf("no cancel of %s; cancels %q", want, h.cancelled("apollo"))
	}
	if !h.eng.PortFree(port) || len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("port still held")
	}
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("::1", strconv.Itoa(port)), time.Second); err == nil {
		c.Close()
		t.Fatal("[::1] relay still open")
	}
	want := fmt.Sprintf("closed port %d for claude-code: the agent finished", port)
	found := false
	for len(events) > 0 {
		if ev := <-events; ev.Server == "apollo" && ev.Message == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("no event %q", want)
	}
	if err := h.eng.ClosePassthrough(bg, "nope", "x"); err != nil {
		t.Fatalf("unknown id: %v", err)
	}
}

// A passthrough opened before a project's loopback route was configured may
// hold the route's port.
func TestProjectLoopbackNamesPassthrough(t *testing.T) {
	h, _ := passthroughHarness(t)
	port := openOnSamePort(t, h)
	cfg := h.eng.Config()
	// Disabled, so Apply does not start it on a goroutine of its own: while
	// that start ran, the start below would find the project busy and
	// return nil.
	p := remoteProject("one", "apollo", port)
	p.Enabled = false
	cfg.Projects = []config.Project{p}
	if err := h.eng.Apply(bg, cfg); err != nil {
		t.Fatal(err)
	}
	err := h.eng.StartProject(bg, "one")
	if err == nil || !strings.Contains(err.Error(), "already forwarded for a passthrough for claude-code on apollo (session 1a2b3c4d)") {
		t.Fatalf("err = %v", err)
	}
}

func TestOpenPublishesEvent(t *testing.T) {
	h, _ := passthroughHarness(t)
	events, cancel := h.eng.bus.Subscribe(16)
	defer cancel()
	port := testutil.FreePort(t)
	got, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("opened port %d for claude-code on laptop port %d", port, got.Local)
	for len(events) > 0 {
		if ev := <-events; ev.Server == "apollo" && ev.Message == want {
			return
		}
	}
	t.Fatalf("no event %q", want)
}

// holdOpen makes the next open of id wait in the engine after it has claimed
// its port. It returns a channel that closes when the open has got there and
// a function that lets it go on.
func holdOpen(h *harness) (reached <-chan struct{}, release func()) {
	in, out := make(chan struct{}), make(chan struct{})
	h.eng.beforeForward = func(string) {
		close(in)
		<-out
	}
	return in, func() { close(out) }
}

func TestOpenPassthroughDuplicateIDLeavesFirstAlone(t *testing.T) {
	h, _ := passthroughHarness(t)
	port := testutil.FreePort(t)
	first, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.eng.OpenPassthrough(bg, passthroughSpec(port)); err == nil {
		t.Fatal("duplicate id accepted")
	}
	if h.eng.PortFree(first.Local) {
		t.Fatal("the first passthrough lost its port")
	}
	h.eng.mu.Lock()
	_, relay := h.eng.relays[first.Local]
	h.eng.mu.Unlock()
	if !relay {
		t.Fatal("the first passthrough lost its relay")
	}
	if got := h.eng.Passthroughs(""); len(got) != 1 || got[0] != first {
		t.Fatalf("Passthroughs = %+v", got)
	}
}

func TestClosePassthroughDuringOpen(t *testing.T) {
	h, _ := passthroughHarness(t)
	reached, release := holdOpen(h)
	port := testutil.FreePort(t)
	done := make(chan error, 1)
	go func() {
		_, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
		done <- err
	}()
	<-reached
	if len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("an opening passthrough is listed")
	}
	if err := h.eng.ClosePassthrough(bg, "p1", "done"); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "closed while it opened") {
		t.Fatalf("open err = %v", err)
	}
	if !h.eng.PortFree(port) || len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("a port or record is still held")
	}
	if got := h.forwards("apollo"); len(got) != 0 {
		t.Fatalf("forwards = %v", got)
	}
}

// The same on a networked core: the closed passthrough's site is not in
// the sites the proxy is given.
func TestClosePassthroughDuringOpenOnANetworkedCore(t *testing.T) {
	// Networked, so the passthrough has a name the proxy is given.
	cfg := &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo"}}, Network: networkSection("ca")}
	h := buildHarness(t, cfg, nil)
	if err := h.eng.Start(bg); err != nil {
		t.Fatal(err)
	}
	var appliedMu sync.Mutex
	var applied []proxy.Site
	refreshes := 0
	refresh := h.eng.refreshSites
	h.eng.refreshSites = func(sites []proxy.Site) error {
		appliedMu.Lock()
		applied = slices.Clone(sites)
		refreshes++
		appliedMu.Unlock()
		return refresh(sites)
	}
	sess, err := h.eng.ensureSession(cfg.Servers[0])
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitUntil(t, 5*time.Second, func() bool { return sess.Status() == transport.StatusConnected }, "apollo connected")
	reached, release := holdOpen(h)
	port := testutil.FreePort(t)
	done := make(chan error, 1)
	go func() {
		_, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
		done <- err
	}()
	<-reached
	if len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("an opening passthrough is listed")
	}
	if err := h.eng.ClosePassthrough(bg, "p1", "done"); err != nil {
		t.Fatal(err)
	}
	release()
	if err := <-done; err == nil || !strings.Contains(err.Error(), "closed while it opened") {
		t.Fatalf("open err = %v", err)
	}
	if !h.eng.PortFree(port) || len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("a port or record is still held")
	}
	if got := h.forwards("apollo"); len(got) != 0 {
		t.Fatalf("forwards = %v", got)
	}
	// Nothing in the close or the failed open gives the proxy the sites, so
	// give them now, as the next open or close would.
	h.eng.reapplySites()
	host := fmt.Sprintf("p%d-apollo.%s", port, testDomain)
	appliedMu.Lock()
	defer appliedMu.Unlock()
	if refreshes == 0 {
		t.Fatal("the sites were never given to the proxy, so the check below proves nothing")
	}
	for _, s := range applied {
		if slices.Contains(s.Hosts, host) || IsPassthroughSite(s) {
			t.Fatalf("the proxy still has the closed passthrough's site: %+v", s)
		}
	}
}

// A proxy line tagged with a passthrough's site alias is dropped: it is not
// a project's, and nothing shows a passthrough's log.
func TestPassthroughAccessLinesAreNotProjectEvents(t *testing.T) {
	h, _ := passthroughHarness(t)
	events, unsubscribe := h.eng.Events().Subscribe(256)
	defer unsubscribe()
	alias := passthroughSiteAlias + "p1"
	h.eng.proxyLog(alias, "GET / 200")
	h.eng.proxyLog("", "marker")
	for {
		select {
		case ev := <-events:
			if ev.Project == alias {
				t.Fatalf("published for the phantom project: %+v", ev)
			}
			if ev.Message == "marker" {
				return
			}
		default:
			t.Fatal("the marker event never arrived")
		}
	}
}

// A failed reapply is reported at the catalog's level, Error.
func TestReapplyFailureIsAnError(t *testing.T) {
	h, _ := namedPassthroughHarness(t, networkSection("ca"))
	events, unsubscribe := h.eng.Events().Subscribe(256)
	defer unsubscribe()
	h.eng.refreshSites = func([]proxy.Site) error { return errors.New("boom") }
	h.eng.reapplySites()
	unsubscribe()
	for ev := range events {
		if ev.Report != nil && ev.Report.Code == report.NetworkApplyFailed {
			if ev.Report.Level != report.Error {
				t.Fatalf("level = %v, want Error", ev.Report.Level)
			}
			return
		}
	}
	t.Fatal("no network.apply-failed event")
}

func TestOwnerTextDuringOpen(t *testing.T) {
	port := testutil.FreePort(t)
	h, _ := passthroughHarness(t)
	reached, release := holdOpen(h)
	done := make(chan error, 1)
	go func() {
		_, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
		done <- err
	}()
	<-reached
	// The route is configured once the open has its port: an open leaves
	// the port of a route it knows of alone.
	cfg := h.eng.Config()
	// Disabled, as in TestProjectLoopbackNamesPassthrough: the start below
	// must not find Apply's own start of the project in flight.
	p := remoteProject("one", "apollo", port)
	p.Enabled = false
	cfg.Projects = []config.Project{p}
	if err := h.eng.Apply(bg, cfg); err != nil {
		release()
		t.Fatal(err)
	}
	err := h.eng.StartProject(bg, "one")
	release()
	if openErr := <-done; openErr != nil {
		t.Fatal(openErr)
	}
	if err == nil || !strings.Contains(err.Error(), "already forwarded for a passthrough for claude-code on apollo (session 1a2b3c4d)") {
		t.Fatalf("err = %v", err)
	}
}

// downWrapper returns the fake ssh set, for the rest of the test, to fail
// every master with a refused connection while the returned flag file
// exists, which the session keeps retrying. Otherwise it behaves as usual.
func downWrapper(t *testing.T) (path, flag string) {
	t.Helper()
	flag = filepath.Join(t.TempDir(), "down")
	t.Setenv("FAKE_SSH_MASTER_DOWN", flag)
	return fakeSSH(t), flag
}

// endHarness is an engine with a connected server "apollo" run by sshPath,
// or the fake ssh when it is empty, with a fixed clock that the returned
// function moves to an offset from the start.
func endHarness(t *testing.T, sshPath string, sshEnv ...string) (h *harness, at func(time.Duration)) {
	t.Helper()
	cfg := &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo"}}}
	h = buildHarness(t, cfg, func(o *Options) {
		if sshPath != "" {
			o.SSHPath = sshPath
		}
	}, sshEnv...)
	// The tests run the checks themselves on the fixed clock; one the loop
	// ran as well, on real time, would land at whatever time was set.
	h.eng.passEvery = 1000 * time.Hour
	if err := h.eng.Start(bg); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 10, 27, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	now := start
	h.eng.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	h.eng.probePass = func(context.Context, string, int) bool { return true }
	sess, err := h.eng.ensureSession(cfg.Servers[0])
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitUntil(t, 5*time.Second, func() bool { return sess.Status() == transport.StatusConnected }, "apollo connected")
	return h, func(d time.Duration) {
		mu.Lock()
		now = start.Add(d)
		mu.Unlock()
	}
}

// probeAnswers makes the port check answer, or not, as the returned
// function says.
func probeAnswers(h *harness) func(bool) {
	var answers atomic.Bool
	answers.Store(true)
	h.eng.probePass = func(context.Context, string, int) bool { return answers.Load() }
	return answers.Store
}

// checksEvery runs a check at each passCheckEvery from from to to, both
// included, with the clock moved to it.
func checksEvery(h *harness, at func(time.Duration), from, to time.Duration) {
	for d := from; d <= to; d += passCheckEvery {
		at(d)
		h.eng.checkPassthroughs(bg)
	}
}

// waitClosedEvent waits for the event of the passthrough on remote closing
// with reason.
func waitClosedEvent(t *testing.T, events <-chan Event, remote int, reason string) {
	t.Helper()
	want := fmt.Sprintf("closed port %d for claude-code: %s", remote, reason)
	var seen []string
	deadline := time.After(10 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Server == "apollo" && ev.Message == want {
				return
			}
			seen = append(seen, ev.Message)
		case <-deadline:
			t.Fatalf("no event %q; got %q", want, seen)
		}
	}
}

// assertOpen fails the test unless the passthrough p1 is open.
func assertOpen(t *testing.T, h *harness) {
	t.Helper()
	if got := h.eng.Passthroughs(""); len(got) != 1 || got[0].ID != "p1" {
		t.Fatalf("Passthroughs = %+v, want p1 open", got)
	}
}

// assertClosed fails the test unless no passthrough is open and the port
// it held is free.
func assertClosed(t *testing.T, h *harness, local int) {
	t.Helper()
	testutil.WaitUntil(t, 5*time.Second, func() bool { return len(h.eng.Passthroughs("")) == 0 && h.eng.PortFree(local) }, "the passthrough closed")
}

func openP1(t *testing.T, h *harness) Passthrough {
	t.Helper()
	p, err := h.eng.OpenPassthrough(bg, passthroughSpec(testutil.FreePort(t)))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// waitStatus waits for apollo's session to reach a status for which ok holds.
func waitStatus(t *testing.T, h *harness, what string, ok func(transport.Status) bool) {
	t.Helper()
	testutil.WaitUntil(t, 20*time.Second, func() bool {
		st, _ := h.eng.ServerStatus("apollo")
		return ok(st)
	}, what)
}

func connected(st transport.Status) bool { return st == transport.StatusConnected }

func away(st transport.Status) bool {
	return st == transport.StatusReconnecting || st == transport.StatusConnecting
}

func TestDisconnectServerClosesPassthroughs(t *testing.T) {
	h, _ := endHarness(t, "")
	events, cancel := h.eng.bus.Subscribe(64)
	defer cancel()
	p := openP1(t, h)
	if err := h.eng.DisconnectServer("apollo"); err != nil {
		t.Fatal(err)
	}
	waitClosedEvent(t, events, p.Remote, "apollo was disconnected")
	assertClosed(t, h, p.Local)
}

func TestDropServerClosesPassthroughs(t *testing.T) {
	h, _ := endHarness(t, "")
	events, cancel := h.eng.bus.Subscribe(64)
	defer cancel()
	p := openP1(t, h)
	if err := h.eng.Apply(bg, &config.Config{}); err != nil {
		t.Fatal(err)
	}
	waitClosedEvent(t, events, p.Remote, "apollo was removed from Nearhost")
	assertClosed(t, h, p.Local)
}

func TestReplacedSessionClosesPassthroughs(t *testing.T) {
	h, _ := endHarness(t, "")
	events, cancel := h.eng.bus.Subscribe(64)
	defer cancel()
	p := openP1(t, h)
	cfg := &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo.example"}}}
	if err := h.eng.Apply(bg, cfg); err != nil {
		t.Fatal(err)
	}
	waitClosedEvent(t, events, p.Remote, "apollo was disconnected")
	assertClosed(t, h, p.Local)
}

func TestShortDisconnectKeeps(t *testing.T) {
	ssh, flag := downWrapper(t)
	h, at := endHarness(t, ssh)
	p := openP1(t, h)
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.dropMaster(t, "apollo")
	waitStatus(t, h, "apollo away", away)
	checksEvery(h, at, passCheckEvery, 9*time.Minute)
	assertOpen(t, h)
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h, "apollo back", connected)
	at(9*time.Minute + passCheckEvery)
	h.eng.checkPassthroughs(bg)
	assertOpen(t, h)
	if f, lost := h.forwards("apollo"), h.unapplied("apollo"); len(f) != 1 || f[0][0] != p.Local || len(lost) != 0 {
		t.Fatalf("forwards %v, not applied %v", f, lost)
	}
}

func TestLongDisconnectCloses(t *testing.T) {
	ssh, flag := downWrapper(t)
	h, at := endHarness(t, ssh)
	events, cancel := h.eng.bus.Subscribe(256)
	defer cancel()
	p := openP1(t, h)
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.dropMaster(t, "apollo")
	waitStatus(t, h, "apollo away", away)
	// The first check to find apollo away is at 30s, so 10 minutes away
	// ends at 10m30s.
	checksEvery(h, at, passCheckEvery, passGoneFor)
	assertOpen(t, h)
	at(passGoneFor + passCheckEvery)
	h.eng.checkPassthroughs(bg)
	waitClosedEvent(t, events, p.Remote, "apollo was disconnected for 10 minutes")
	assertClosed(t, h, p.Local)
}

func TestReapplyFailureCloses(t *testing.T) {
	failFile := filepath.Join(t.TempDir(), "forward-fails")
	h, at := endHarness(t, "", "FAKE_SSH_FORWARD_FAIL_FILE="+failFile)
	events, cancel := h.eng.bus.Subscribe(256)
	defer cancel()
	p := openP1(t, h)
	if err := os.WriteFile(failFile, []byte(strconv.Itoa(p.Local)), 0o600); err != nil {
		t.Fatal(err)
	}
	h.dropMaster(t, "apollo")
	testutil.WaitUntil(t, 20*time.Second, func() bool {
		st, _ := h.eng.ServerStatus("apollo")
		return st == transport.StatusConnected && len(h.unapplied("apollo")) == 1
	}, "a reconnect whose re-apply failed")
	at(passCheckEvery)
	h.eng.checkPassthroughs(bg)
	waitClosedEvent(t, events, p.Remote, fmt.Sprintf("laptop port %d was taken while apollo was away", p.Local))
	assertClosed(t, h, p.Local)
}

func TestPortCheckCloses(t *testing.T) {
	h, at := endHarness(t, "")
	events, cancel := h.eng.bus.Subscribe(64)
	defer cancel()
	answers := probeAnswers(h)
	p := openP1(t, h)
	answers(false)
	checksEvery(h, at, 0, passFailFor-passCheckEvery)
	assertOpen(t, h)
	at(passFailFor)
	h.eng.checkPassthroughs(bg)
	waitClosedEvent(t, events, p.Remote, fmt.Sprintf("nothing answered on port %d for 5 minutes", p.Remote))
	assertClosed(t, h, p.Local)
}

func TestPortCheckStreakResets(t *testing.T) {
	h, at := endHarness(t, "")
	answers := probeAnswers(h)
	openP1(t, h)
	answers(false)
	checksEvery(h, at, 0, 4*time.Minute+30*time.Second)
	answers(true)
	checksEvery(h, at, 5*time.Minute, 5*time.Minute)
	answers(false)
	checksEvery(h, at, 5*time.Minute+passCheckEvery, 9*time.Minute)
	assertOpen(t, h)
}

func TestPortCheckPausedWhileDisconnected(t *testing.T) {
	ssh, flag := downWrapper(t)
	h, at := endHarness(t, ssh)
	events, cancel := h.eng.bus.Subscribe(256)
	defer cancel()
	answers := probeAnswers(h)
	p := openP1(t, h)
	answers(false)
	checksEvery(h, at, 0, 4*time.Minute)
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h.dropMaster(t, "apollo")
	waitStatus(t, h, "apollo away", away)
	checksEvery(h, at, 4*time.Minute+passCheckEvery, 12*time.Minute)
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h, "apollo back", connected)
	// A minute on from the end of the disconnection, the port has failed
	// for under 5 minutes of connected checks.
	checksEvery(h, at, 12*time.Minute+passCheckEvery, 13*time.Minute)
	assertOpen(t, h)
	// The next one makes 5.
	at(13*time.Minute + passCheckEvery)
	h.eng.checkPassthroughs(bg)
	waitClosedEvent(t, events, p.Remote, fmt.Sprintf("nothing answered on port %d for 5 minutes", p.Remote))
}

func TestShutdownReleasesPassthroughs(t *testing.T) {
	h, _ := endHarness(t, "")
	p := openP1(t, h)
	if err := h.eng.Shutdown(bg); err != nil {
		t.Fatal(err)
	}
	if !h.eng.PortFree(p.Local) || len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("a passthrough outlived Shutdown")
	}
}

// serveOnce listens on 127.0.0.1 and hands each connection to serve.
func serveOnce(t *testing.T, serve func(net.Conn)) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func TestDefaultProbe(t *testing.T) {
	silent := serveOnce(t, func(c net.Conn) {
		time.Sleep(3 * time.Second)
		c.Close()
	})
	talks := serveOnce(t, func(c net.Conn) {
		c.Write([]byte("SSH-2.0-hello\r\n"))
		time.Sleep(time.Second)
		c.Close()
	})
	refuses := serveOnce(t, func(c net.Conn) { c.Close() })
	closed := testutil.FreePort(t)
	for name, tc := range map[string]struct {
		port int
		want bool
	}{
		"silent":  {silent, true},
		"talks":   {talks, true},
		"refuses": {refuses, false},
		"closed":  {closed, false},
	} {
		if got := probePassthroughPort(bg, "127.0.0.1", tc.port); got != tc.want {
			t.Errorf("%s: probe = %v, want %v", name, got, tc.want)
		}
	}
}

func TestPassthroughCheckIntervalDefault(t *testing.T) {
	if got := New(&config.Config{}, Options{}).passEvery; got != 30*time.Second {
		t.Fatalf("passEvery %v", got)
	}
}

func TestOpenedPublishedBeforeClose(t *testing.T) {
	h, _ := endHarness(t, "")
	events, cancel := h.eng.bus.Subscribe(64)
	defer cancel()
	// The open reads the clock once its forward is made, as it marks the
	// passthrough open. Taking the bus there keeps it from publishing its
	// event until the test lets go.
	at := h.eng.now()
	var once sync.Once
	held := make(chan struct{})
	h.eng.now = func() time.Time {
		once.Do(func() {
			h.eng.bus.mu.Lock()
			close(held)
		})
		return at
	}
	port := testutil.FreePort(t)
	opened := make(chan error, 1)
	go func() {
		_, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
		opened <- err
	}()
	<-held
	// A close can begin once the passthrough is listed, so it must not be
	// listed before its event is published.
	visible := make(chan struct{})
	closed := make(chan error, 1)
	go func() {
		for len(h.eng.Passthroughs("")) == 0 {
			time.Sleep(time.Millisecond)
		}
		close(visible)
		closed <- h.eng.ClosePassthrough(bg, "p1", "done")
	}()
	early := false
	select {
	case <-visible:
		early = true
	case <-time.After(300 * time.Millisecond):
	}
	h.eng.bus.mu.Unlock()
	if err := <-opened; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if early {
		t.Fatal("the passthrough was listed, so could be closed, before its open was published")
	}
	var order []string
	for len(events) > 0 {
		ev := <-events
		switch {
		case strings.HasPrefix(ev.Message, fmt.Sprintf("opened port %d ", port)):
			order = append(order, "opened")
		case strings.HasPrefix(ev.Message, fmt.Sprintf("closed port %d ", port)):
			order = append(order, "closed")
		}
	}
	if strings.Join(order, ",") != "opened,closed" {
		t.Fatalf("events = %v, want opened then closed", order)
	}
}

func TestShutdownWaitsForInFlightOpen(t *testing.T) {
	h, _ := endHarness(t, "")
	reached, release := holdOpen(h)
	port := testutil.FreePort(t)
	opened := make(chan error, 1)
	go func() {
		_, err := h.eng.OpenPassthrough(bg, passthroughSpec(port))
		opened <- err
	}()
	<-reached
	shut := make(chan error, 1)
	go func() { shut <- h.eng.Shutdown(bg) }()
	select {
	case err := <-shut:
		release()
		t.Fatalf("Shutdown returned (%v) while an open was in flight", err)
	case <-time.After(300 * time.Millisecond):
	}
	release()
	if err := <-opened; err != nil {
		t.Fatalf("the in-flight open: %v", err)
	}
	if err := <-shut; err != nil {
		t.Fatal(err)
	}
	h.eng.mu.Lock()
	records, ports, relays := len(h.eng.passthroughs), len(h.eng.ports), len(h.eng.relays)
	h.eng.mu.Unlock()
	if records != 0 || ports != 0 || relays != 0 {
		t.Fatalf("after Shutdown: %d passthroughs, %d ports, %d relays", records, ports, relays)
	}
	if _, err := h.eng.OpenPassthrough(bg, passthroughSpec(port)); !errors.Is(err, errShutDown) {
		t.Fatalf("open after Shutdown: err = %v, want errShutDown", err)
	}
	if err := h.eng.ClosePassthrough(bg, "p1", "done"); !errors.Is(err, errShutDown) {
		t.Fatalf("close after Shutdown: err = %v, want errShutDown", err)
	}
}

func TestReopenAfterCloseKeepsItsPort(t *testing.T) {
	h, _ := passthroughHarness(t)
	port := testutil.FreePort(t)
	if _, err := h.eng.OpenPassthrough(bg, passthroughSpec(port)); err != nil {
		t.Fatal(err)
	}
	var reopened Passthrough
	var reopenErr error
	h.eng.afterClose = func(id string) {
		h.eng.afterClose = nil
		reopened, reopenErr = h.eng.OpenPassthrough(bg, passthroughSpec(port))
	}
	if err := h.eng.ClosePassthrough(bg, "p1", "done"); err != nil {
		t.Fatal(err)
	}
	if reopenErr != nil {
		t.Fatalf("reopen: %v", reopenErr)
	}
	if reopened.Local != port {
		t.Fatalf("reopen got laptop port %d, want %d: the close still held it", reopened.Local, port)
	}
	if h.eng.PortFree(port) {
		t.Fatal("the close released the reopen's port")
	}
	h.eng.mu.Lock()
	owner := h.eng.ports[port]
	h.eng.mu.Unlock()
	if owner != passthroughOwner("p1") {
		t.Fatalf("port %d owner = %q, want the reopen", port, owner)
	}
	if c, err := net.DialTimeout("tcp", net.JoinHostPort("::1", strconv.Itoa(port)), time.Second); err != nil {
		t.Fatalf("the reopen's [::1] relay is gone: %v", err)
	} else {
		c.Close()
	}
}

// A stopped project's loopback route needs its port on this machine when
// the project starts. A passthrough leaves it alone, though it is free.
func TestOpenPassthroughLeavesALoopbackRoutesPortAlone(t *testing.T) {
	kept := testutil.FreePort(t)
	h, _ := passthroughHarness(t, remoteProject("myapp", "apollo", kept))

	// The server's port is the route's: another is used.
	got, err := h.eng.OpenPassthrough(bg, passthroughSpec(kept))
	if err != nil {
		t.Fatal(err)
	}
	if got.Local == kept || got.Local == 0 || got.Remote != kept {
		t.Fatalf("a passthrough of the route's port: %+v", got)
	}

	// The system offers the route's port: it is passed over.
	other := testutil.FreePort(t)
	spare := testutil.FreePort(t)
	l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(other))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	offerPorts(h, kept, kept, spare)
	spec := passthroughSpec(other)
	spec.ID = "p2"
	got, err = h.eng.OpenPassthrough(bg, spec)
	if err != nil {
		t.Fatal(err)
	}
	if got.Local != spare {
		t.Fatalf("Local = %d, want %d, the first port offered that no route needs", got.Local, spare)
	}
	if !h.eng.PortFree(kept) {
		t.Fatal("the loopback route's port is taken")
	}
}

// Every port offered is one a loopback route needs: the open fails with the
// reason, and does not go on asking.
func TestOpenPassthroughGivesUpWhenOnlyRoutePortsAreOffered(t *testing.T) {
	kept := testutil.FreePort(t)
	h, _ := passthroughHarness(t, remoteProject("myapp", "apollo", kept))
	offers := 0
	h.eng.freePort = func() (int, error) {
		offers++
		return kept, nil
	}
	_, err := h.eng.OpenPassthrough(bg, passthroughSpec(kept))
	if err == nil || !strings.Contains(err.Error(), "kept for a project's route") {
		t.Fatalf("err = %v", err)
	}
	if offers != webPortSkips {
		t.Fatalf("%d ports asked for, want %d", offers, webPortSkips)
	}
	if len(h.eng.Passthroughs("")) != 0 || !h.eng.PortFree(kept) {
		t.Fatal("the failed open left a passthrough or a port behind")
	}
}

// namedPassthroughHarness is an engine with a connected server "hera", on
// cfg's network (none when nil), recording each apply of the sites.
func namedPassthroughHarness(t *testing.T, network *config.Network, projects ...config.Project) (*harness, *proxyOps) {
	t.Helper()
	cfg := &config.Config{
		Servers:  []config.Server{{Name: "hera", SSHHost: "hera"}},
		Projects: projects,
		Network:  network,
	}
	h := buildHarness(t, cfg, nil)
	if err := h.eng.Start(bg); err != nil {
		t.Fatal(err)
	}
	ops := watchProxy(h, false)
	sess, err := h.eng.ensureSession(cfg.Servers[0])
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitUntil(t, 5*time.Second, func() bool { return sess.Status() == transport.StatusConnected }, "hera connected")
	return h, ops
}

func namedSpec() PassthroughSpec {
	return PassthroughSpec{ID: "n1", Server: "hera", Requester: "claude-code", Label: "web", Remote: 5173}
}

func passthroughSite(h *harness, host string) (found bool, site int) {
	for i, s := range h.eng.Sites() {
		if slices.Contains(s.Hosts, host) {
			return true, i
		}
	}
	return false, 0
}

func TestPassthroughGetsANetworkName(t *testing.T) {
	h, _ := namedPassthroughHarness(t, networkSection("ca"))
	got, err := h.eng.OpenPassthrough(bg, namedSpec())
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("https://p5173-hera.lab.example.dev:%d", h.httpsPort)
	if got.NetworkURL != url {
		t.Fatalf("opened NetworkURL = %q", got.NetworkURL)
	}
	list := h.eng.Passthroughs("")
	if len(list) != 1 || list[0].NetworkURL != url {
		t.Fatalf("Passthroughs = %+v", list)
	}
	ok, i := passthroughSite(h, "p5173-hera.lab.example.dev")
	if !ok {
		t.Fatalf("no site for the name: %+v", h.eng.Sites())
	}
	s := h.eng.Sites()[i]
	if !IsPassthroughSite(s) || s.Alias == "" || s.Upstream != fmt.Sprintf("127.0.0.1:%d", got.Local) || s.Forwarded || s.Server != "hera" || s.Port != 5173 || s.Project != "web" {
		t.Fatalf("site = %+v", s)
	}
}

func TestPassthroughNameGoesWithIt(t *testing.T) {
	h, ops := namedPassthroughHarness(t, networkSection("ca"))
	if _, err := h.eng.OpenPassthrough(bg, namedSpec()); err != nil {
		t.Fatal(err)
	}
	// Opening applied the sites with the name.
	applies := func() int { return strings.Count(strings.Join(ops.list(), ","), "refresh") }
	opened := applies()
	if err := h.eng.ClosePassthrough(bg, "n1", "done"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := passthroughSite(h, "p5173-hera.lab.example.dev"); ok {
		t.Fatal("the closed passthrough still has a site")
	}
	if applies() <= opened {
		t.Fatalf("the close did not apply the sites: %v", ops.list())
	}
}

func TestPassthroughOpenAppliesSites(t *testing.T) {
	h, ops := namedPassthroughHarness(t, networkSection("ca"))
	before := len(ops.list())
	if _, err := h.eng.OpenPassthrough(bg, namedSpec()); err != nil {
		t.Fatal(err)
	}
	if got := ops.list(); len(got) <= before || got[len(got)-1] != "refresh" {
		t.Fatalf("opening did not refresh the sites: %v", ops.list())
	}
}

func TestPassthroughNeverTakesAProjectHost(t *testing.T) {
	p := localProjectRoutes("shop", webRoute(upstream(t, "shop"), "shop.test", "p5173-hera."+testDomain))
	h, _ := namedPassthroughHarness(t, networkSection("ca"), p)
	if st := h.eng.Status("shop"); st.State != StateStopped {
		t.Fatalf("shop is %s, want stopped", st.State)
	}
	got, err := h.eng.OpenPassthrough(bg, namedSpec())
	if err != nil {
		t.Fatal(err)
	}
	if got.NetworkURL != "" {
		t.Fatalf("NetworkURL = %q", got.NetworkURL)
	}
}

// A passthrough's site is valid to the proxy and is behind the device guard
// on a networked core that listens.
func TestPassthroughSiteIsGatedByPairing(t *testing.T) {
	h, _ := namedPassthroughHarness(t, networkSection("ca"))
	if _, err := h.eng.OpenPassthrough(bg, namedSpec()); err != nil {
		t.Fatal(err)
	}
	var pass []proxy.Site
	for _, s := range h.eng.Sites() {
		if IsPassthroughSite(s) {
			pass = append(pass, s)
		}
	}
	if len(pass) != 1 {
		t.Fatalf("sites %+v", h.eng.Sites())
	}
	opts := func(listen bool) proxy.Options {
		return proxy.Options{StorageRoot: h.storage, HTTPSPort: h.httpsPort, HTTPPort: h.httpPort,
			Network: &proxy.NetworkOptions{Domain: testDomain, Certificates: "ca", Listen: listen, Allow: config.DefaultNetworkAllow}}
	}
	cfg, err := proxy.BuildConfig(pass, opts(true))
	if err != nil {
		t.Fatalf("BuildConfig: %v", err)
	}
	// The site route and the down route each carry the guard.
	if n := strings.Count(string(cfg), `"nearhost_device"`); n < 2 {
		t.Fatalf("the device guard appears %d times in the config for the passthrough host", n)
	}
	if !strings.Contains(string(cfg), "p5173-hera."+testDomain) {
		t.Fatal("the passthrough host is not in the config")
	}
}

func TestPassthroughNeverTakesAProjectName(t *testing.T) {
	h, _ := namedPassthroughHarness(t, networkSection("ca"), localProject("p5173-hera", upstream(t, "p")))
	if st := h.eng.Status("p5173-hera"); st.State != StateStopped {
		t.Fatalf("the project is %s, want stopped", st.State)
	}
	got, err := h.eng.OpenPassthrough(bg, namedSpec())
	if err != nil {
		t.Fatal(err)
	}
	if got.NetworkURL != "" {
		t.Fatalf("NetworkURL = %q", got.NetworkURL)
	}
	if ok, _ := passthroughSite(h, "p5173-hera.lab.example.dev"); ok {
		t.Fatal("a site took the project's name")
	}
	if l := h.eng.Passthroughs(""); len(l) != 1 || l[0].NetworkURL != "" {
		t.Fatalf("Passthroughs = %+v", l)
	}
}

func TestNoPassthroughNamesWhenNotNetworked(t *testing.T) {
	h, _ := namedPassthroughHarness(t, nil)
	got, err := h.eng.OpenPassthrough(bg, namedSpec())
	if err != nil {
		t.Fatal(err)
	}
	if got.NetworkURL != "" || len(h.eng.Sites()) != 0 {
		t.Fatalf("NetworkURL %q, sites %+v", got.NetworkURL, h.eng.Sites())
	}
}

func TestPassthroughNamesFollowTheNetwork(t *testing.T) {
	h, _ := namedPassthroughHarness(t, networkSection("ca"))
	if _, err := h.eng.OpenPassthrough(bg, namedSpec()); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Servers: []config.Server{{Name: "hera", SSHHost: "hera"}}, Network: networkSection("ca")}
	cfg.Network.Domain = "other.example.dev"
	if err := h.eng.Apply(bg, cfg); err != nil {
		t.Fatal(err)
	}
	if l := h.eng.Passthroughs(""); len(l) != 1 || l[0].NetworkURL != fmt.Sprintf("https://p5173-hera.other.example.dev:%d", h.httpsPort) {
		t.Fatalf("Passthroughs = %+v", l)
	}
	if ok, _ := passthroughSite(h, "p5173-hera.other.example.dev"); !ok {
		t.Fatalf("site did not move: %+v", h.eng.Sites())
	}
	if ok, _ := passthroughSite(h, "p5173-hera.lab.example.dev"); ok {
		t.Fatal("the old name still has a site")
	}
	cfg.Network = nil
	if err := h.eng.Apply(bg, cfg); err != nil {
		t.Fatal(err)
	}
	if l := h.eng.Passthroughs(""); len(l) != 1 || l[0].NetworkURL != "" || len(h.eng.Sites()) != 0 {
		t.Fatalf("Passthroughs = %+v, sites %+v", l, h.eng.Sites())
	}
}

func TestPassthroughLabel(t *testing.T) {
	for _, c := range []struct{ origin, machine, want string }{
		{"hera", "leto", "hera"},
		{"My Server", "leto", "my-server"},
		{config.LocalServer, "leto", "leto"},
		{config.LocalServer, "", "local"},
		{config.LocalServer, "!!!", "local"},
	} {
		if got := passthroughLabel(c.origin, c.machine); got != c.want {
			t.Errorf("passthroughLabel(%q, %q) = %q, want %q", c.origin, c.machine, got, c.want)
		}
	}
}

// localPassthroughHarness is a networked engine on machine "leto" with a
// listener on a free port, which stands for a dev server on this machine.
func localPassthroughHarness(t *testing.T, network *config.Network) (*harness, net.Listener, int) {
	t.Helper()
	old := machineName
	machineName = func() (string, error) { return "leto", nil }
	t.Cleanup(func() { machineName = old })
	h, _ := namedPassthroughHarness(t, network)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return h, l, l.Addr().(*net.TCPAddr).Port
}

func localSpec(port int) PassthroughSpec {
	return PassthroughSpec{ID: "l1", Server: config.LocalServer, Requester: "claude-code", Label: "web", Remote: port}
}

func TestLocalPassthroughOnANetworkedCore(t *testing.T) {
	h, _, port := localPassthroughHarness(t, networkSection("ca"))
	got, err := h.eng.OpenPassthrough(bg, localSpec(port))
	if err != nil {
		t.Fatal(err)
	}
	if got.Local != port {
		t.Fatalf("Local = %d, want %d", got.Local, port)
	}
	url := fmt.Sprintf("https://p%d-leto.lab.example.dev:%d", port, h.httpsPort)
	if got.NetworkURL != url {
		t.Fatalf("NetworkURL = %q, want %q", got.NetworkURL, url)
	}
	ok, i := passthroughSite(h, fmt.Sprintf("p%d-leto.lab.example.dev", port))
	if !ok {
		t.Fatalf("no site: %+v", h.eng.Sites())
	}
	if s := h.eng.Sites()[i]; !IsPassthroughSite(s) || s.Upstream != fmt.Sprintf("localhost:%d", port) || s.Forwarded {
		t.Fatalf("site = %+v", s)
	}
	if f := h.forwards("hera"); len(f) != 0 {
		t.Fatalf("a forward was asked: %v", f)
	}
	if list := h.eng.Passthroughs(config.LocalServer); len(list) != 1 || list[0].Local != port {
		t.Fatalf("Passthroughs = %+v", list)
	}
	// The same id is a duplicate, as for a server's.
	if _, err := h.eng.OpenPassthrough(bg, localSpec(port)); err == nil {
		t.Fatal("a duplicate was accepted")
	}
	if err := h.eng.ClosePassthrough(bg, "l1", "done"); err != nil {
		t.Fatal(err)
	}
	if len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("still open")
	}
	if ok, _ := passthroughSite(h, fmt.Sprintf("p%d-leto.lab.example.dev", port)); ok {
		t.Fatal("the site stayed")
	}
	// The listener's port was never the engine's to free or claim.
	h.eng.mu.Lock()
	_, held := h.eng.ports[port]
	h.eng.mu.Unlock()
	if held {
		t.Fatal("the engine claimed the port")
	}
}

func TestLocalPassthroughRefusedWhenNotNetworked(t *testing.T) {
	h, _, port := localPassthroughHarness(t, nil)
	if _, err := h.eng.OpenPassthrough(bg, localSpec(port)); err == nil {
		t.Fatal("accepted without a network")
	}
	if len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("something was recorded")
	}
	h.eng.mu.Lock()
	n := len(h.eng.passthroughs)
	h.eng.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d records", n)
	}
}

func TestLocalPassthroughClosesWhenThePortStops(t *testing.T) {
	h, l, port := localPassthroughHarness(t, networkSection("ca"))
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	h.eng.now = func() time.Time { return at }
	events, cancel := h.eng.bus.Subscribe(64)
	defer cancel()
	if _, err := h.eng.OpenPassthrough(bg, localSpec(port)); err != nil {
		t.Fatal(err)
	}
	h.eng.checkPassthroughs(bg)
	if len(h.eng.Passthroughs("")) != 1 {
		t.Fatal("closed while the port answered")
	}
	l.Close()
	h.eng.checkPassthroughs(bg)
	at = at.Add(passFailFor - time.Second)
	h.eng.checkPassthroughs(bg)
	if len(h.eng.Passthroughs("")) != 1 {
		t.Fatal("closed inside the grace")
	}
	at = at.Add(time.Second)
	h.eng.checkPassthroughs(bg)
	want := fmt.Sprintf("closed port %d for claude-code: nothing answered on port %d for 5 minutes", port, port)
	for done := false; !done; {
		select {
		case ev := <-events:
			done = ev.Message == want && ev.Server == ""
			if done && (ev.Report == nil || ev.Report.Data["server"] != "") {
				t.Fatalf("the warning names another server than the event: %+v", ev.Report)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no event %q", want)
		}
	}
	if len(h.eng.Passthroughs("")) != 0 {
		t.Fatal("still open")
	}
	if ok, _ := passthroughSite(h, fmt.Sprintf("p%d-leto.lab.example.dev", port)); ok {
		t.Fatal("the site stayed")
	}
	for _, s := range h.eng.Sites() {
		if IsPassthroughSite(s) {
			t.Fatalf("a passthrough site stayed: %+v", s)
		}
	}
}

// A second passthrough of the same server and port, as another session may
// ask for, shares the first's name; the first alone publishes the site, and
// when it closes the second takes it over.
func TestPassthroughsOfTheSamePortShareTheName(t *testing.T) {
	h, _ := namedPassthroughHarness(t, networkSection("ca"))
	first, err := h.eng.OpenPassthrough(bg, namedSpec())
	if err != nil {
		t.Fatal(err)
	}
	spec := namedSpec()
	spec.ID, spec.Requester = "n2", "codex"
	second, err := h.eng.OpenPassthrough(bg, spec)
	if err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("https://p5173-hera.lab.example.dev:%d", h.httpsPort)
	if first.NetworkURL != url || second.NetworkURL != url {
		t.Fatalf("NetworkURLs %q and %q, want %q", first.NetworkURL, second.NetworkURL, url)
	}
	for _, p := range h.eng.Passthroughs("") {
		if p.NetworkURL != url {
			t.Fatalf("Passthroughs = %+v", h.eng.Passthroughs(""))
		}
	}
	count := func() (n int, s proxy.Site) {
		for _, site := range h.eng.Sites() {
			if slices.Contains(site.Hosts, "p5173-hera.lab.example.dev") {
				n, s = n+1, site
			}
		}
		return n, s
	}
	if n, s := count(); n != 1 || s.Upstream != fmt.Sprintf("127.0.0.1:%d", first.Local) {
		t.Fatalf("%d sites, %+v", n, s)
	}
	if err := h.eng.ClosePassthrough(bg, "n1", "done"); err != nil {
		t.Fatal(err)
	}
	if l := h.eng.Passthroughs(""); len(l) != 1 || l[0].NetworkURL != url {
		t.Fatalf("Passthroughs = %+v", l)
	}
	if n, s := count(); n != 1 || s.Upstream != fmt.Sprintf("127.0.0.1:%d", second.Local) {
		t.Fatalf("%d sites, %+v", n, s)
	}
}

// A long server name is cut, with a hash, so the whole label still fits.
func TestPassthroughNameOfALongServer(t *testing.T) {
	long := strings.Repeat("a", 70)
	label := passthroughLabel(long, "leto")
	host := "p65535-" + label + "." + testDomain
	if len("p65535-"+label) > 63 || hostname.Valid(host) != nil {
		t.Fatalf("label %q (%d) is not valid in %q", label, len("p65535-"+label), host)
	}
	if passthroughLabel(long+"b", "leto") == label {
		t.Fatal("two long names share a label")
	}
	// The record of a long server's open passthrough stands in for one opened
	// over ssh: a connected session to a server of that name would need a
	// control socket, and a hashed socket name does not fit under macOS's
	// long temporary directory (see transport.Session.Preflight). Naming
	// reads only the record.
	h, _ := namedPassthroughHarness(t, networkSection("ca"))
	h.eng.mu.Lock()
	p := &passthrough{Passthrough: Passthrough{PassthroughSpec: PassthroughSpec{ID: "n1", Server: long, Requester: "claude-code", Remote: 5173}, Local: 5173}}
	p.Opened = h.eng.now()
	h.eng.passthroughs["n1"] = p
	h.eng.mu.Unlock()
	want := fmt.Sprintf("https://p5173-%s.%s:%d", passthroughLabel(long, "leto"), testDomain, h.httpsPort)
	if l := h.eng.Passthroughs(long); len(l) != 1 || l[0].NetworkURL != want {
		t.Fatalf("Passthroughs = %+v, want NetworkURL %q", l, want)
	}
	if ok, _ := passthroughSite(h, "p5173-"+label+"."+testDomain); !ok {
		t.Fatalf("no site for the long server's name: %+v", h.eng.Sites())
	}
	h.eng.mu.Lock()
	delete(h.eng.passthroughs, "n1")
	h.eng.mu.Unlock()
}

// Turning the network off closes this machine's passthroughs, as a core that
// is not networked has none, with a warning. The apply runs on a goroutine
// so a deadlock fails the test rather than hanging it.
func TestLocalPassthroughClosesWhenTheNetworkGoes(t *testing.T) {
	h, _, port := localPassthroughHarness(t, networkSection("ca"))
	events, cancel := h.eng.bus.Subscribe(64)
	defer cancel()
	if _, err := h.eng.OpenPassthrough(bg, localSpec(port)); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Servers: []config.Server{{Name: "hera", SSHHost: "hera"}}}
	done := make(chan error, 1)
	go func() { done <- h.eng.Apply(bg, cfg) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("turning the network off did not return: deadlock?")
	}
	if l := h.eng.Passthroughs(""); len(l) != 0 {
		t.Fatalf("still open: %+v", l)
	}
	for _, s := range h.eng.Sites() {
		if IsPassthroughSite(s) {
			t.Fatalf("a passthrough site stayed: %+v", s)
		}
	}
	for {
		select {
		case ev := <-events:
			if strings.HasPrefix(ev.Message, fmt.Sprintf("closed port %d for claude-code", port)) {
				if ev.Report == nil || ev.Report.Level != report.Warning || ev.Server != "" {
					t.Fatalf("event = %+v", ev)
				}
				return
			}
		case <-time.After(10 * time.Second):
			t.Fatal("no close event")
		}
	}
}

// A server's passthrough is probed at 127.0.0.1, where its forward listens,
// and this machine's own port by name.
func TestProbeHostFollowsTheOrigin(t *testing.T) {
	h, l, port := localPassthroughHarness(t, networkSection("ca"))
	defer l.Close()
	var mu sync.Mutex
	got := map[int]string{}
	h.eng.probePass = func(_ context.Context, host string, local int) bool {
		mu.Lock()
		defer mu.Unlock()
		got[local] = host
		return true
	}
	server, err := h.eng.OpenPassthrough(bg, namedSpec())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.eng.OpenPassthrough(bg, localSpec(port)); err != nil {
		t.Fatal(err)
	}
	h.eng.checkPassthroughs(bg)
	mu.Lock()
	defer mu.Unlock()
	if got[server.Local] != "127.0.0.1" || got[port] != "localhost" {
		t.Fatalf("probed %v", got)
	}
}

// A close whose cancel fails leaves the record closing, which serves no
// name, so the name goes at once.
func TestFailedCloseDropsTheName(t *testing.T) {
	h, ops := namedPassthroughHarness(t, networkSection("ca"))
	applies := func() int { return strings.Count(strings.Join(ops.list(), ","), "refresh") }
	w := h.holdCancels(t, "hera")
	if _, err := h.eng.OpenPassthrough(bg, namedSpec()); err != nil {
		t.Fatal(err)
	}
	if ok, _ := passthroughSite(h, "p5173-hera.lab.example.dev"); !ok {
		t.Fatal("no site")
	}
	refreshed := applies()
	w.hold()
	ctx, cancel := context.WithTimeout(bg, 50*time.Millisecond)
	defer cancel()
	if err := h.eng.ClosePassthrough(ctx, "n1", "done"); err == nil {
		t.Fatal("the close worked though its cancel was held")
	}
	if ok, _ := passthroughSite(h, "p5173-hera.lab.example.dev"); ok {
		t.Fatal("the closing passthrough still has a site")
	}
	if applies() <= refreshed {
		t.Fatal("the failed close did not apply the sites")
	}
}
