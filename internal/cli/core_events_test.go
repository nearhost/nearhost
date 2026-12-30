package cli

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/transport"
)

// eventsWorld is the engine as coreEvents sees it, set by the test, and a
// coreEvents over it whose clock and ticks are the test's.
type eventsWorld struct {
	t     *testing.T
	clock *fakeClock
	e     *coreEvents
	queue *approvals

	mu       sync.Mutex
	cfg      *config.Config
	statuses map[string]engine.ProjectStatus
	health   map[string]engine.ServerHealth
	network  engine.NetworkState
	sent     []notify.Notification

	states chan engine.Event // unbuffered, as are ticks: see settle
	ticks  chan time.Time
	stop   func()
}

func (w *eventsWorld) Config() *config.Config {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := *w.cfg
	return &c
}

func (w *eventsWorld) Status(name string) engine.ProjectStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	if st, ok := w.statuses[name]; ok {
		return st
	}
	return engine.ProjectStatus{State: engine.StateStopped}
}

func (w *eventsWorld) ServerHealth(name string) engine.ServerHealth {
	if name == config.LocalServer {
		return engine.ServerHealth{Health: transport.Health{Status: transport.StatusConnected}}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if h, ok := w.health[name]; ok {
		return h
	}
	return engine.ServerHealth{Health: transport.Health{Status: transport.StatusDisconnected}}
}

func (w *eventsWorld) NetworkState() engine.NetworkState {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.network
}

func (w *eventsWorld) MachineName() string { return "studio" }

// newEventsWorld has the local project web, and api on the server mini, which
// is connected. Nothing runs until start.
func newEventsWorld(t *testing.T) *eventsWorld {
	t.Helper()
	w := &eventsWorld{
		t: t, clock: newFakeClock(),
		cfg:      &config.Config{Servers: mini, Projects: []config.Project{localProject("web", 3000, true), remoteProject("api")}},
		statuses: map[string]engine.ProjectStatus{},
		health:   map[string]engine.ServerHealth{},
		states:   make(chan engine.Event), ticks: make(chan time.Time),
	}
	w.setServer("mini", transport.StatusConnected)
	w.queue = newApprovals(control.NewHub(), w.clock.now)
	t.Cleanup(w.queue.close)
	w.e = newCoreEvents(w, w.queue.Pending, func(n notify.Notification) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.sent = append(w.sent, n)
	}, w.clock.now)
	w.queue.onAdd = func(control.Approval) { w.e.asked() }
	w.queue.onOpened, w.queue.onShown = w.e.opened, w.e.shown
	return w
}

func (w *eventsWorld) start() *eventsWorld {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.e.run(ctx, w.states, w.ticks)
	}()
	w.stop = sync.OnceFunc(func() {
		cancel()
		<-done
	})
	w.t.Cleanup(w.stop)
	return w
}

// settle returns once all that was handed over has been dealt with.
func (w *eventsWorld) settle() {
	w.t.Helper()
	for w.idle(); len(w.e.requests) > 0 || len(w.e.notices) > 0; w.idle() {
	}
	w.idle() // done with the last one it took too
}

// idle returns once the goroutine is done with what it took before: only then
// does it take an event, and an empty one is nothing to it.
func (w *eventsWorld) idle() {
	w.t.Helper()
	give(w.t, w.states, engine.Event{})
}

func give[T any](t *testing.T, to chan<- T, v T) {
	t.Helper()
	select {
	case to <- v:
	case <-time.After(10 * time.Second):
		t.Fatalf("the goroutine did not take %+v", v)
	}
}

func take[T any](t *testing.T, from <-chan T) {
	t.Helper()
	select {
	case <-from:
	case <-time.After(10 * time.Second):
		t.Fatal("nothing came")
	}
}

func (w *eventsWorld) publish(ev engine.Event) {
	w.t.Helper()
	give(w.t, w.states, ev)
	w.idle()
}

// state moves a project to st, as the engine does: its status, then its event.
func (w *eventsWorld) state(name string, st engine.State, message string) {
	w.t.Helper()
	w.setStatus(name, engine.ProjectStatus{State: st, Message: message})
	text := "state: " + string(st)
	if message != "" {
		text += ": " + message
	}
	w.publish(engine.Event{Project: name, State: st, Message: text})
}

func (w *eventsWorld) setStatus(name string, st engine.ProjectStatus) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.statuses[name] = st
}

func (w *eventsWorld) setServer(name string, st transport.Status) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.health[name] = engine.ServerHealth{Health: transport.Health{Status: st}}
}

// server moves a server to st and publishes a line of its session.
func (w *eventsWorld) server(name string, st transport.Status) {
	w.t.Helper()
	w.setServer(name, st)
	w.publish(engine.Event{Server: name, Message: string(st)})
}

func (w *eventsWorld) apply(cfg *config.Config) {
	w.t.Helper()
	w.mu.Lock()
	w.cfg = cfg
	w.mu.Unlock()
	w.publish(engine.Event{Message: "config applied", ConfigApplied: true})
}

// pass lets d go by with a look every eventsLook, and one at its end.
func (w *eventsWorld) pass(d time.Duration) {
	w.t.Helper()
	for d > 0 {
		step := min(d, eventsLook)
		w.clock.advance(step)
		d -= step
		w.look()
	}
}

func (w *eventsWorld) look() {
	w.t.Helper()
	give(w.t, w.ticks, time.Time{})
	w.idle()
}

// want checks the titles sent since the last call, and returns what was sent.
func (w *eventsWorld) want(titles ...string) []notify.Notification {
	w.t.Helper()
	w.settle()
	w.mu.Lock()
	defer w.mu.Unlock()
	sent := w.sent
	w.sent = nil
	var got []string
	for _, n := range sent {
		got = append(got, n.Title)
	}
	if !slices.Equal(got, titles) {
		w.t.Errorf("sent %q, want %q", got, titles)
	}
	if len(got) != len(titles) {
		w.t.FailNow()
	}
	return sent
}

// same checks a notification but for its title, which want has checked.
func same(t *testing.T, got, want notify.Notification) {
	t.Helper()
	got.Title, want.Source.Name = "", "studio"
	if got != want {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

func passAt(id string, expires time.Time) agentapi.PassRequest {
	return agentapi.PassRequest{ID: id, Origin: "mini", Requester: "claude-code", Remote: 5173, Expires: expires}
}

func TestEventsRequests(t *testing.T) {
	w := newEventsWorld(t).start()
	expires := w.clock.now().Add(10 * time.Minute)
	w.queue.ReviewPassthrough(passAt("p1", expires))
	sent := w.want("Claude Code on mini asks to open port 5173")
	same(t, sent[0], notify.Notification{
		Event: notify.EventRequests, Priority: notify.High, Link: "/approve/p1", Approval: "p1", Expires: expires,
	})
	// It is told once, whatever comes after it.
	w.queue.ReviewDocument(agentapi.DocRequest{ID: "d1", Origin: config.LocalServer, Requester: "codex", Doc: "docs/plan.md", Expires: expires})
	w.want("Codex on this machine asks to show docs/plan.md")
	w.queue.Review(agentapi.Proposal{ID: "a1", Origin: "mini", Path: "/home/me/code/shop", Expires: expires})
	w.want("A coding agent on mini proposes adding ~/code/shop")
}

// A request answered, withdrawn or expired before the goroutine gets to it is
// not sent, and no burst loses one that still waits.
func TestEventsRequestsStillWaiting(t *testing.T) {
	w := newEventsWorld(t)
	now := w.clock.now()
	w.queue.ReviewPassthrough(passAt("answered", now.Add(time.Hour)))
	w.queue.ReviewPassthrough(passAt("short", now.Add(time.Minute)))
	var want []string
	for i := range 3 * noticesBuffer {
		w.queue.Opened(agentapi.Passthrough{Requester: "codex", Remote: 1}) // fills the buffer
		p := passAt(fmt.Sprint("p", i), now.Add(time.Hour))
		p.Remote = i
		w.queue.ReviewPassthrough(p)
		want = append(want, fmt.Sprintf("Claude Code on mini asks to open port %d", i))
	}
	w.queue.Ended("answered")
	w.clock.advance(time.Minute) // the queue drops "short" only after this
	w.start().settle()
	w.mu.Lock()
	defer w.mu.Unlock()
	var got []string
	for _, n := range w.sent {
		if n.Event == notify.EventRequests {
			got = append(got, n.Title)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("%d requests sent, want the %d that wait, in order", len(got), len(want))
	}
}

// However many other notices wait, a request goes before the next of them.
func TestEventsRequestsGoFirst(t *testing.T) {
	w := newEventsWorld(t)
	expires := w.clock.now().Add(time.Hour)
	var want []string
	for i := range 20 {
		w.queue.Opened(agentapi.Passthrough{Requester: "codex", Remote: i})
		want = append(want, fmt.Sprintf("Codex opened port %d", i), "Claude Code on mini asks to open port 5173")
	}
	send := w.e.send
	w.e.send = func(n notify.Notification) {
		send(n)
		if n.Event == notify.EventOpened { // a request comes in meanwhile
			w.queue.ReviewPassthrough(passAt("for "+n.Title, expires))
		}
	}
	w.start().want(want...)
}

func TestEventsChangeOfRoutes(t *testing.T) {
	w := newEventsWorld(t).start()
	pending := func(sha string) {
		w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning, Pending: &engine.Change{SHA256: sha}})
	}
	line := engine.Event{Project: "web", Report: report.Warnf(report.NearhostrcPending, "asks")}
	pending("one")
	w.publish(line)
	same(t, w.want("web wants to change its routes")[0], notify.Notification{
		Event: notify.EventRequests, Priority: notify.High, Link: "/change/web",
	})
	// Read again, or not readable for a while, it is the same change.
	w.publish(line)
	w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning, Notice: "cannot read it"})
	w.look()
	pending("one")
	w.look()
	w.want()
	pending("two")
	w.look() // the event was dropped
	w.want("web wants to change its routes")
	// Answered before it was looked at.
	w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning})
	w.publish(line)
	w.want()
}

func TestEventsOpened(t *testing.T) {
	w := newEventsWorld(t).start()
	p := agentapi.Passthrough{Origin: "mini", Requester: "claude-code", Remote: 5173, Local: 5173, NetworkURL: "https://5173-mini.lab.example.dev"}
	w.queue.Opened(p)
	same(t, w.want("Claude Code opened port 5173")[0], notify.Notification{Event: notify.EventOpened})

	w.mu.Lock()
	w.network = engine.NetworkState{On: true, Listening: true}
	w.mu.Unlock()
	w.queue.Opened(p)
	same(t, w.want("Claude Code opened port 5173")[0], notify.Notification{Event: notify.EventOpened, Link: p.NetworkURL})
	p.NetworkURL = ""
	w.queue.Opened(p)
	same(t, w.want("Claude Code opened port 5173")[0], notify.Notification{Event: notify.EventOpened})

	w.queue.Shown("mini", "codex", "plans/a b.md", "https://nearhost.localhost:6327/d/tree/plans/a%20b.md")
	same(t, w.want("Codex showed plans/a b.md")[0], notify.Notification{Event: notify.EventOpened, Link: "/d/tree/plans/a%20b.md"})
}

func TestEventsProjectAndDevice(t *testing.T) {
	w := newEventsWorld(t).start()
	w.e.added([]string{"shop", "a b/c"})
	sent := w.want("shop was added", "a b/c was added")
	same(t, sent[0], notify.Notification{Event: notify.EventProjects, Link: "/projects/shop"})
	same(t, sent[1], notify.Notification{Event: notify.EventProjects, Link: "/projects/a%20b%2Fc"})
	w.e.paired(devices.Device{Name: "iPad"})
	same(t, w.want("iPad was paired")[0], notify.Notification{Event: notify.EventDevices, Link: "/machine"})
}

func TestFlappingProjectSaysItOnce(t *testing.T) {
	w := newEventsWorld(t).start()
	for range 3 {
		w.state("web", engine.StateStarting, "")
		w.state("web", engine.StateError, "port 3000 is in use")
		w.look()
	}
	same(t, w.want("web failed")[0], notify.Notification{
		Event: notify.EventProblems, Priority: notify.Normal, Body: "port 3000 is in use", Link: "/projects/web", Key: "project:web",
	})
	w.state("web", engine.StateRunning, "")
	same(t, w.want("web is running again")[0], notify.Notification{
		Event: notify.EventProblems, Priority: notify.Low, Link: "/projects/web", Key: "project:web",
	})
	w.state("web", engine.StateDegraded, "x")
	w.state("web", engine.StateRunning, "")
	w.want()
	w.state("web", engine.StateError, "port 3000 is in use")
	w.want("web failed")
}

// What the engine's bus drops is found at the next look, unless events still
// wait, which say what happened in order.
func TestEventsDroppedStates(t *testing.T) {
	w := newEventsWorld(t).start()
	w.setStatus("web", engine.ProjectStatus{State: engine.StateError, Message: "boom"})
	w.look()
	if n := w.want("web failed")[0]; n.Body != "boom" {
		t.Errorf("body %q", n.Body)
	}
	w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning})
	w.look()
	w.want("web is running again")

	w.state("web", engine.StateError, "boom")
	w.want("web failed")
	w.stop()
	w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning})
	w.e.ctx = context.Background()
	waiting := make(chan engine.Event, 1)
	waiting <- engine.Event{Project: "web", State: engine.StateError, Message: "state: error: again"}
	w.e.look(waiting)
	if len(w.sent) != 0 {
		t.Errorf("sent %+v ahead of an event that waits", w.sent)
	}
}

// A project's failure while its server is away follows from that. It is told
// once the server has been back for a look and the project still fails.
func TestEventsProjectOfAnUnreachableServer(t *testing.T) {
	w := newEventsWorld(t).start()
	w.server("mini", transport.StatusReconnecting)
	w.state("api", engine.StateError, "waiting for mini")
	w.pass(time.Minute)
	w.want()
	w.server("mini", transport.StatusConnected)
	w.look()
	w.want() // the engine may be starting it again
	w.pass(eventsLook)
	w.want("api failed")

	w.state("api", engine.StateRunning, "")
	w.want("api is running again")
	w.server("mini", transport.StatusReconnecting)
	w.state("api", engine.StateError, "waiting for mini")
	w.server("mini", transport.StatusConnected)
	w.state("api", engine.StateRunning, "")
	w.pass(time.Minute)
	w.want()
}

func TestEventsUnreachableServer(t *testing.T) {
	w := newEventsWorld(t).start()
	w.server("mini", transport.StatusReconnecting)
	w.pass(2*time.Minute - time.Second)
	w.want()
	w.pass(time.Second)
	same(t, w.want("mini is unreachable")[0], notify.Notification{
		Event: notify.EventProblems, Priority: notify.Normal, Link: "/", Key: "server:mini",
	})
	w.pass(10 * time.Minute)
	w.want()
	w.server("mini", transport.StatusConnected)
	same(t, w.want("mini is connected again")[0], notify.Notification{
		Event: notify.EventProblems, Priority: notify.Low, Link: "/", Key: "server:mini",
	})
	w.server("mini", transport.StatusReconnecting)
	w.pass(time.Minute)
	w.server("mini", transport.StatusConnected)
	w.pass(5 * time.Minute)
	w.want()
}

// Only a server that is tried, or was connected, is unreachable.
func TestEventsServerNotTried(t *testing.T) {
	w := newEventsWorld(t)
	w.setServer("mini", transport.StatusDisconnected)
	w.start()
	w.pass(10 * time.Minute)
	w.want()
	w.server("mini", transport.StatusConnecting) // the wait starts now
	w.pass(2*time.Minute - time.Second)
	w.want()
	w.pass(time.Second)
	w.want("mini is unreachable")
	w.server("mini", transport.StatusConnected)
	w.want("mini is connected again")

	// Disconnected on purpose.
	w.mu.Lock()
	w.health["mini"] = engine.ServerHealth{Health: transport.Health{Status: transport.StatusDisconnected}, Held: true}
	w.mu.Unlock()
	w.pass(10 * time.Minute)
	w.want()

	// Another machine under the same name, which nothing has tried yet.
	w.server("mini", transport.StatusConnected)
	w.setServer("mini", transport.StatusDisconnected)
	cfg := w.Config()
	cfg.Servers = []config.Server{{Name: "mini", SSHHost: "other.lan"}}
	w.apply(cfg)
	w.pass(10 * time.Minute)
	w.want()
}

// A machine that slept says nothing of the time it was away.
func TestEventsAfterASleep(t *testing.T) {
	w := newEventsWorld(t).start()
	w.server("mini", transport.StatusReconnecting)
	w.pass(time.Minute)
	w.clock.advance(8 * time.Hour)
	w.look()
	w.want()
	w.pass(2*time.Minute - time.Second)
	w.want()
	w.pass(time.Second)
	w.want("mini is unreachable")
}

// What left the config is forgotten, without a recovery.
func TestEventsForgetWhatLeftTheConfig(t *testing.T) {
	w := newEventsWorld(t).start()
	full := w.Config()
	w.server("mini", transport.StatusReconnecting)
	w.pass(2 * time.Minute)
	w.state("web", engine.StateError, "boom")
	w.want("mini is unreachable", "web failed")
	w.apply(&config.Config{})
	w.setServer("mini", transport.StatusConnected)
	w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning})
	w.apply(full)
	w.state("web", engine.StateRunning, "")
	w.look()
	w.want()
}

// A start that the user cuts short, by stopping or editing the project, ends in
// an error for a moment. It is no failure, however long the stop takes.
func TestEventsStartCutShort(t *testing.T) {
	w := newEventsWorld(t).start()
	cut := fmt.Errorf("start: %w", context.Canceled)
	problem := report.Errorf(report.Unexpected, "%s", cut).Wrap(cut)
	w.setStatus("web", engine.ProjectStatus{State: engine.StateError, Message: cut.Error(), Problem: problem})
	w.publish(engine.Event{Project: "web", State: engine.StateError, Message: "state: error: " + cut.Error(), Report: problem})
	w.pass(time.Minute)
	w.state("web", engine.StateStopped, "")
	w.state("web", engine.StateRunning, "")
	w.want()
}

// Nothing is told once the core is stopping, though what it still publishes
// says that projects fail.
func TestEventsNothingWhileStopping(t *testing.T) {
	w := newEventsWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	w.e.ctx = ctx
	cancel()
	w.e.event(engine.Event{Project: "web", State: engine.StateError, Message: "state: error: context canceled"})
	w.queue.ReviewPassthrough(passAt("p1", w.clock.now().Add(time.Hour)))
	w.e.tellRequests()
	if len(w.sent) != 0 {
		t.Errorf("sent %+v", w.sent)
	}
}

// Neither this machine's home folder nor one on a server is in what is sent.
func TestEventsWithoutHome(t *testing.T) {
	home := t.TempDir()
	e := &coreEvents{homes: homePattern(home)}
	for in, want := range map[string]string{
		"open " + home + "/app: no":            "open ~/app: no",
		home:                                   "~",
		"read /home/me: no, /Users/me/x":       "read ~: no, ~/x",
		`mini proposes C:\Users\me\app`:        `mini proposes ~\app`,
		"in /root/app":                         "in ~/app",
		"docs/home/me.md, /srv/home/me, /home": "docs/home/me.md, /srv/home/me, /home",
	} {
		if got := e.withoutHome(in); got != want {
			t.Errorf("withoutHome(%q) = %q, want %q", in, got, want)
		}
	}
}

// With a send that hangs, no hook waits, however much it hands over.
func TestEventsHooksNeverBlock(t *testing.T) {
	w := newEventsWorld(t)
	hung, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	w.e.send = func(notify.Notification) {
		once.Do(func() { close(hung) })
		<-release
	}
	w.start()
	t.Cleanup(sync.OnceFunc(func() { close(release) })) // before w.stop, which waits
	expires := w.clock.now().Add(time.Hour)
	w.queue.ReviewPassthrough(passAt("p0", expires))
	take(t, hung)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 2 * noticesBuffer {
			w.queue.ReviewPassthrough(passAt(fmt.Sprint("q", i), expires))
			w.queue.Opened(agentapi.Passthrough{Requester: "codex", Remote: 1})
			w.queue.Shown("mini", "codex", "a.md", "")
			w.e.added([]string{"shop"})
			w.e.paired(devices.Device{Name: "iPad"})
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a hook waits for the send")
	}
}

// pushes records the devices a notification is pushed to.
type pushes struct {
	mu  sync.Mutex
	got []string
}

func (p *pushes) Push(_ context.Context, sub notify.Subscription, n notify.Notification) (notify.Outcome, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, filepath.Base(sub.Endpoint)+": "+n.Title)
	return notify.Took, nil
}

// What is sent goes through the service as any notification does. A
// row that a device turned off is listed, and pushed to the others; a request
// that has expired by then is listed and not pushed.
func TestOwnNotificationsThroughTheService(t *testing.T) {
	w := newEventsWorld(t)
	dir := t.TempDir()
	push := notify.OpenPushStore(filepath.Join(dir, "push.json"), w.clock.now)
	for _, id := range []string{"phone", "tablet"} {
		if err := push.Subscribe(id, testSubscription(t, "https://web.push.apple.com/"+id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := push.SetSettings("phone", notify.Settings{Off: []string{notify.EventProblems}}); err != nil {
		t.Fatal(err)
	}
	made := new(pushes)
	history := notify.OpenStore(filepath.Join(dir, "notifications.json"), w.clock.now)
	settled := make(chan notify.Notification, 100)
	svc := notify.New(notify.Options{
		Store: history, Push: push, Pusher: made, Core: "k3f9q2", Now: w.clock.now,
		Paired:    func() ([]string, error) { return []string{"phone", "tablet"}, nil },
		Networked: func() bool { return true },
		Publish:   func(n notify.Notification) { settled <- n },
	})
	late := false
	w.e.send = func(n notify.Notification) {
		if late {
			w.clock.advance(time.Hour)
		}
		svc.SendOwn(n)
	}
	w.start()
	w.state("web", engine.StateError, "boom")
	take(t, settled)
	testutil.WaitUntil(t, 10*time.Second, func() bool {
		made.mu.Lock()
		defer made.mu.Unlock()
		return slices.Equal(made.got, []string{"tablet: web failed"})
	}, "a push to the tablet alone")

	late = true
	w.queue.ReviewPassthrough(passAt("p1", w.clock.now().Add(time.Minute)))
	testutil.WaitUntil(t, 10*time.Second, func() bool { return len(history.List()) == 2 }, "the request to be listed")
	w.stop()
	svc.Close()
	list := history.List()
	if n := list[1]; n.Event != notify.EventProblems || n.Source != (notify.Source{Kind: notify.FromNearhost, Name: "studio"}) {
		t.Errorf("listed %+v", n)
	}
	if n := list[0]; n.Approval != "p1" || n.Delivered != 0 {
		t.Errorf("listed %+v, want the request without a push", n)
	}
	if len(made.got) != 1 {
		t.Errorf("pushed %q", made.got)
	}
}

// addedNames records what ops says was added.
func addedNames(o *coreOps) *[]string {
	names := new([]string)
	o.onAdded = func(n []string) { *names = append(*names, n...) }
	return names
}

// Only a project that the user didn't save through the core is new to them.
func TestEventsAddedProjects(t *testing.T) {
	o, dir := projectsCore(t, "")
	o.approvals, _, _ = newQueue(t, newFakeClock())
	names := addedNames(o)
	want := func(when string, projects ...string) {
		t.Helper()
		if !slices.Equal(*names, projects) {
			t.Errorf("%s: told of %q, want %q", when, *names, projects)
		}
		*names = nil
	}
	ctx := context.Background()
	reload := func() {
		t.Helper()
		if err := o.Reload(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// edit changes the file as nearhost add, or an editor, does.
	edit := func(fn func(*config.Config)) {
		t.Helper()
		if err := config.Update(o.path, func(cfg *config.Config) error { fn(cfg); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	add := func(name string) {
		t.Helper()
		edit(func(cfg *config.Config) { cfg.Projects = append(cfg.Projects, localProject(name, 3000, false)) })
	}

	if _, err := o.AddProject(ctx, appBody(dir)); err != nil {
		t.Fatal(err)
	}
	want("AddProject")
	body := appBody(dir)
	body.Name = "renamed"
	if _, err := o.EditProject(ctx, "app", body); err != nil {
		t.Fatal(err)
	}
	want("a rename in the app")

	add("shop")
	reload()
	want("a project in the file", "shop")
	reload()
	want("the same file")
	edit(func(cfg *config.Config) { p, _ := cfg.Project("shop"); p.Name = "store" })
	reload()
	want("a rename in the file")

	// A save that was refused says nothing about a later project of the name.
	refused := appBody(dir)
	refused.Name, refused.Alias = "blog", "shop.test" // store's
	if _, err := o.AddProject(ctx, refused); err == nil {
		t.Fatal("a taken alias was saved")
	}
	add("blog")
	reload()
	want("after a refused save", "blog")

	// The interface saves the project and then accepts the proposal; the
	// watcher may apply the file on either side of that.
	o.approvals.Review(agentapi.Proposal{ID: "a1", Origin: config.LocalServer, Path: "/tmp/first", Expires: newFakeClock().now().Add(time.Hour)})
	add("first")
	reload()
	o.AcceptProposal("a1", "first")
	want("applied before the answer")
	o.approvals.Review(agentapi.Proposal{ID: "a2", Origin: config.LocalServer, Path: "/elsewhere", Expires: newFakeClock().now().Add(time.Hour)})
	add("second")
	o.AcceptProposal("a2", "second")
	reload()
	want("applied after the answer")

	// A file that is gone for a moment brings nothing new when it is back.
	data, err := os.ReadFile(o.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(o.path); err != nil {
		t.Fatal(err)
	}
	reload()
	if n := len(o.eng.Config().Projects); n != 0 {
		t.Fatalf("%d projects without a file", n)
	}
	if err := os.WriteFile(o.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	reload()
	want("the file back")
}

// ownSent is Nearhost's own notifications in the history of the test's core,
// oldest first.
func ownSent(t *testing.T) []notify.Notification {
	t.Helper()
	path, err := config.NotificationsPath()
	if err != nil {
		t.Fatal(err)
	}
	list := notify.OpenStore(path, time.Now).List()
	slices.Reverse(list)
	return slices.DeleteFunc(list, func(n notify.Notification) bool { return n.Source.Kind != notify.FromNearhost })
}

func waitForOwn(t *testing.T, title string) notify.Notification {
	t.Helper()
	var found notify.Notification
	// Two looks and more: a failure whose event came as the server's
	// connection blinked is told at a look.
	testutil.WaitUntil(t, time.Minute, func() bool {
		for _, n := range ownSent(t) {
			if n.Title == title {
				found = n
				return true
			}
		}
		return false
	}, "the notification "+title)
	return found
}

// A running core tells of a request, of a project added to its file and of
// nothing else: not of the projects it starts with, nor of its own stop.
func TestCoreSendsItsOwnNotifications(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	fastWatch(t)
	opened := make(chan string, 10)
	u, sock := agentUp(t, func(u *upRun) {
		u.adjust = func(b *upBackend) {
			b.agents.open = func(url string) error {
				opened <- url
				return nil
			}
		}
	})
	status, out := askToShow(t, sock)
	if status != 202 {
		t.Fatalf("document request: %d %v", status, out)
	}
	id := out["id"].(string)
	n := waitForOwn(t, "Claude Code on this machine asks to show docs/p.md")
	host, _ := os.Hostname()
	if n.Approval != id || n.Link != "/approve/"+id || n.Expires.IsZero() || n.Priority != notify.High || n.Source.Name != host {
		t.Errorf("sent %+v", n)
	}
	// The answer opens it, which is not told again.
	if err := u.control().AnswerDocument(context.Background(), id, "yes"); err != nil {
		t.Fatal(err)
	}
	take(t, opened)
	if err := config.Update(u.cfgPath, func(cfg *config.Config) error {
		cfg.Projects = append(cfg.Projects, localProject("shop", testutil.Upstream(t, "shop"), true))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	waitForOwn(t, "shop was added")
	if err := u.stop(); err != nil {
		t.Fatal(err)
	}
	if got := ownSent(t); len(got) != 2 {
		t.Errorf("sent %+v, want the request and the project alone", got)
	}
}

// A project that fails to start on a connected server is told of.
func TestCoreTellsOfAFailedProject(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	api := remoteProject("api")
	port := taken.Addr().(*net.TCPAddr).Port
	api.Routes = append(api.Routes, config.Route{Port: port, Role: config.RoleLoopback})
	u := newUpRun(t, &config.Config{Servers: mini, Projects: []config.Project{api}})
	u.noHosts = true
	u.start()
	u.waitFor("[api] state: error: ")
	if n := waitForOwn(t, "api failed"); !strings.Contains(n.Body, strconv.Itoa(port)) || n.Key != "project:api" {
		t.Errorf("sent %+v", n)
	}
	if err := u.stop(); err != nil {
		t.Fatal(err)
	}
	if got := ownSent(t); len(got) != 1 {
		t.Errorf("sent %+v, want the failure alone", got)
	}
}

// A device that pairs on the page of a running core is told of.
func TestCoreTellsOfAPairedDevice(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	u := newUpRun(t, &config.Config{
		Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)},
		Network:  &config.Network{Domain: "lab.example.dev", Certificates: "ca"},
	})
	u.noHosts = true
	u.start()
	u.waitFor("Serving until interrupted")
	info, err := u.control().Pair(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const host = "nearhost.lab.example.dev"
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{
		// The core's own CA signed the certificate, which is not under test.
		TLSClientConfig: &tls.Config{ServerName: host, InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", strconv.Itoa(u.webPort)))
		},
	}}
	defer client.CloseIdleConnections()
	resp, err := client.Post(fmt.Sprintf("https://%s:%d/api/v1/devices/pair", host, u.webPort), "application/json",
		strings.NewReader(fmt.Sprintf(`{"code": %q, "name": "iPad"}`, info.Code)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("pairing: %s", resp.Status)
	}
	if n := waitForOwn(t, "iPad was paired"); n.Event != notify.EventDevices || n.Link != "/machine" {
		t.Errorf("sent %+v", n)
	}
	if err := u.stop(); err != nil {
		t.Fatal(err)
	}
}
