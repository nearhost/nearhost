package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/firewall"
	"github.com/nearhost/nearhost/internal/hostname"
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
	ended    []string                       // the IDs whose pushes were ended
	history  map[string]notify.Notification // the newest record, by key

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

func (w *eventsWorld) latest(src notify.Source, app, key string) (notify.Notification, bool) {
	n, ok := w.history[key]
	return n, ok && app == "" && src == notify.Source{Kind: notify.FromNearhost, Name: "studio"}
}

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
	}, func(id string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.ended = append(w.ended, id)
	}, w.latest, w.clock.now)
	w.queue.onAdd = func(control.Approval) { w.e.asked() }
	w.queue.onEnd = w.e.asked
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

// wantEnded checks whose pushes were ended since the last call.
func (w *eventsWorld) wantEnded(ids ...string) {
	w.t.Helper()
	w.settle()
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Equal(w.ended, ids) {
		w.t.Errorf("ended %q, want %q", w.ended, ids)
	}
	w.ended = nil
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
		ID: "request:p1", Event: notify.EventRequests, Priority: notify.High, Link: "/approve/p1", Approval: "p1", Expires: expires,
	})
	// It is told once, whatever comes after it.
	w.queue.ReviewDocument(agentapi.DocRequest{ID: "d1", Origin: config.LocalServer, Requester: "codex", Doc: "docs/plan.md", Expires: expires})
	w.want("Codex on this machine asks to show docs/plan.md")
	w.queue.Review(agentapi.Proposal{ID: "a1", Origin: "mini", Path: "/home/me/code/shop", Expires: expires})
	w.want("A coding agent on mini proposes adding ~/code/shop")
	w.queue.ReviewMedia(agentapi.MediaRequest{ID: "m1", Origin: "mini", Requester: "codex", Title: "Heroes", Files: make([]documents.MediaFile, 2), Expires: expires})
	w.want("Codex on mini asks to show \"Heroes\" (2 files)")
	// One that waits no longer, answered or expired, is pushed no more.
	w.wantEnded()
	w.queue.Ended("d1")
	w.wantEnded("request:d1")
	w.queue.Ended("d1")
	w.queue.ReviewPassthrough(passAt("p2", expires))
	w.want("Claude Code on mini asks to open port 5173")
	w.wantEnded()
	w.clock.advance(10*time.Minute + time.Second)
	w.queue.Pending() // drops them, as the sweeper does
	w.settle()
	w.mu.Lock()
	slices.Sort(w.ended)
	w.mu.Unlock()
	w.wantEnded("request:a1", "request:m1", "request:p1", "request:p2")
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
	told := func(sha string) string {
		t.Helper()
		n := w.want("web wants to change its routes")[0]
		if !strings.HasPrefix(n.ID, changeID("web", sha)+":") {
			t.Errorf("ID %q for version %s", n.ID, sha)
		}
		same(t, n, notify.Notification{
			ID: n.ID, Key: "change:web", Event: notify.EventRequests, Priority: notify.High, Link: "/change/web",
		})
		return n.ID
	}
	one := told("one")
	// Read again, or not readable for a while, it is the same change.
	w.publish(line)
	w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning, Notice: "cannot read it"})
	w.look()
	pending("one")
	w.look()
	w.want()
	pending("two")
	w.wantEnded()
	w.look() // the event was dropped
	two := told("two")
	w.wantEnded(one)
	// Answered before it was looked at.
	w.setStatus("web", engine.ProjectStatus{State: engine.StateRunning})
	w.publish(line)
	w.want()
	w.wantEnded(two)
	// It waits as its project leaves the config.
	pending("three")
	w.look()
	three := told("three")
	w.apply(&config.Config{})
	w.wantEnded(three)
}

// An ID says which version of which project's file is meant, and is one a
// record can have.
func TestChangeID(t *testing.T) {
	id := changeID("web", "one")
	if id != changeID("web", "one") || id == changeID("web", "two") || id == changeID("api", "one") || changeID("a b", "c") == changeID("a", "b c") {
		t.Error("the ID doesn't tell versions and projects apart")
	}
	first, second := newChangeID("web", "one"), newChangeID("web", "one")
	if first == second || !strings.HasPrefix(first, id+":") {
		t.Errorf("two waits of one version have %q and %q", first, second)
	}
	if _, err := notify.Clean(notify.Input{Title: "x", ID: first}); err != nil {
		t.Errorf("%q: %v", id, err)
	}
}

// changesRun is one run of a core, over the history and the devices in a folder
// that the runs share.
type changesRun struct {
	*eventsWorld
	store *notify.Store
	close func()
}

// changesWorld is what the runs share, and what the test sets between steps.
type changesWorld struct {
	t         *testing.T
	dir       string
	networked atomic.Bool
	refuses   atomic.Bool // no push gets through, and each is tried again
	mu        sync.Mutex
	pushed    []string // the IDs of what the phone got
}

func (c *changesWorld) Push(_ context.Context, _ notify.Subscription, n notify.Notification) (notify.Outcome, error) {
	if c.refuses.Load() {
		return notify.Retry, errors.New("couldn't reach the push service")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pushed = append(c.pushed, n.ID)
	return notify.Took, nil
}

func (c *changesWorld) pushFile() *notify.PushStore {
	return notify.OpenPushStore(filepath.Join(c.dir, "push.json"), time.Now)
}

func (c *changesWorld) subscribe() {
	c.t.Helper()
	if err := c.pushFile().Subscribe("phone", testSubscription(c.t, "https://web.push.apple.com/phone")); err != nil {
		c.t.Fatal(err)
	}
}

// run starts a core whose project web waits with the version sha.
func (c *changesWorld) run(sha string) *changesRun {
	c.t.Helper()
	w := newEventsWorld(c.t)
	store := notify.OpenStore(filepath.Join(c.dir, "notifications.json"), w.clock.now)
	svc := notify.New(notify.Options{
		Store: store, Push: c.pushFile(), Pusher: c, Core: "k3f9q2", Now: w.clock.now,
		Paired:    func() ([]string, error) { return []string{"phone"}, nil },
		Networked: c.networked.Load,
		Publish:   func(notify.Notification) {},
	})
	w.e.send, w.e.end, w.e.latest = svc.SendOwn, svc.End, store.Latest
	r := &changesRun{eventsWorld: w, store: store, close: sync.OnceFunc(func() { w.stop(); svc.Close() })}
	w.start()
	c.t.Cleanup(r.close)
	r.waits(sha)
	return r
}

// waits has the project wait with the version sha, or with none for "".
func (r *changesRun) waits(sha string) {
	r.t.Helper()
	st := engine.ProjectStatus{State: engine.StateRunning}
	if sha != "" {
		st.Pending = &engine.Change{SHA256: sha}
	}
	r.setStatus("web", st)
	r.look()
	r.look()
}

// listed waits for the newest of the project's notifications to have reason,
// and returns its ID.
func (r *changesRun) listed(reason notify.Reason) string {
	r.t.Helper()
	var n notify.Notification
	testutil.WaitUntil(r.t, 4*time.Second, func() bool {
		n, _ = r.store.Latest(notify.Source{Kind: notify.FromNearhost, Name: "studio"}, "", "change:web")
		return n.Reason == reason
	}, "the change to be "+string(reason))
	return n.ID
}

// wantPushed checks that the phone got count notifications, each its own.
func (c *changesWorld) wantPushed(count int) {
	c.t.Helper()
	got := func() []string { c.mu.Lock(); defer c.mu.Unlock(); return slices.Clone(c.pushed) }
	testutil.WaitUntil(c.t, 4*time.Second, func() bool { return len(got()) >= count }, fmt.Sprintf("push %d", count))
	ids := got()
	slices.Sort(ids)
	if len(ids) != count || len(slices.Compact(slices.Clone(ids))) != count {
		c.t.Errorf("pushed %q, want %d", ids, count)
	}
}

// A change of routes is told once each time it waits, and not again after a
// restart if a device got it.
func TestEventsChangeToldOncePerWait(t *testing.T) {
	test := func(name string, f func(c *changesWorld)) {
		t.Run(name, func(t *testing.T) {
			c := &changesWorld{t: t, dir: t.TempDir()}
			c.networked.Store(true)
			c.subscribe()
			f(c)
		})
	}
	test("back to an earlier version", func(c *changesWorld) {
		r := c.run("one")
		c.wantPushed(1)
		r.waits("two")
		c.wantPushed(2)
		r.waits("one")
		c.wantPushed(3)
		if n := len(r.store.List()); n != 1 {
			c.t.Errorf("%d are listed, want the newest", n)
		}
	})
	test("ended while it was tried", func(c *changesWorld) {
		c.refuses.Store(true)
		r := c.run("one")
		first := r.listed(notify.ReasonPending)
		r.waits("")
		if id := r.listed(notify.ReasonPushFailed); id != first {
			c.t.Errorf("%s ended, want %s", id, first)
		}
		c.refuses.Store(false)
		r.waits("one")
		c.wantPushed(1)
	})
	test("its project removed and added", func(c *changesWorld) {
		r := c.run("one")
		c.wantPushed(1)
		cfg := r.Config()
		r.apply(&config.Config{})
		r.apply(cfg)
		r.look()
		c.wantPushed(2)
	})
	test("no phone", func(c *changesWorld) {
		if err := c.pushFile().Unsubscribe("phone"); err != nil {
			c.t.Fatal(err)
		}
		r := c.run("one")
		r.listed(notify.ReasonNoDevices)
		r.close()
		c.subscribe()
		c.run("one")
		c.wantPushed(1)
	})
	test("networked mode off", func(c *changesWorld) {
		c.networked.Store(false)
		r := c.run("one")
		r.listed(notify.ReasonNotNetworked)
		r.close()
		c.networked.Store(true)
		c.run("one")
		c.wantPushed(1)
	})
	test("stopped while it was tried", func(c *changesWorld) {
		c.refuses.Store(true)
		r := c.run("one")
		r.listed(notify.ReasonPending)
		r.close()
		c.refuses.Store(false)
		c.run("one")
		c.wantPushed(1)
	})
	test("still waiting after a restart", func(c *changesWorld) {
		r := c.run("one")
		c.wantPushed(1)
		id := r.listed(notify.ReasonDelivered)
		r.waits("") // declined, which the next run doesn't know
		r.close()
		for range 2 {
			r = c.run("one")
			r.close() // which sends what is queued
			if got := r.listed(notify.ReasonDelivered); got != id {
				c.t.Errorf("listed again as %s, after %s", got, id)
			}
		}
		c.wantPushed(1)
		// The first look only: one that waits anew is told.
		r = c.run("one")
		r.waits("")
		r.waits("one")
		c.wantPushed(2)
		r.listed(notify.ReasonDelivered)
		r.close()
		c.run("two")
		c.wantPushed(3)
	})
}

// busyPusher is a push service that can't be reached.
type busyPusher struct{ asked chan struct{} }

func (p busyPusher) Push(context.Context, notify.Subscription, notify.Notification) (notify.Outcome, error) {
	p.asked <- struct{}{}
	return notify.Retry, errors.New("couldn't reach the push service")
}

// The answer to a request ends the retries of its push at once.
func TestAnsweredRequestIsPushedNoMore(t *testing.T) {
	dir := t.TempDir()
	push := notify.OpenPushStore(filepath.Join(dir, "push.json"), time.Now)
	if err := push.Subscribe("phone", testSubscription(t, "https://web.push.apple.com/phone")); err != nil {
		t.Fatal(err)
	}
	history := notify.OpenStore(filepath.Join(dir, "notifications.json"), time.Now)
	pusher := busyPusher{make(chan struct{}, 100)}
	svc := notify.New(notify.Options{
		Store: history, Push: push, Pusher: pusher, Core: "k3f9q2", Now: time.Now,
		Paired:    func() ([]string, error) { return []string{"phone"}, nil },
		Networked: func() bool { return true },
		Publish:   func(notify.Notification) {},
	})
	t.Cleanup(svc.Close)
	queue := newApprovals(control.NewHub(), time.Now)
	t.Cleanup(queue.close)
	own, stop := startCoreEvents(context.Background(), engine.New(&config.Config{}, engine.Options{}), queue, &notifications{Service: svc, history: history})
	t.Cleanup(stop)
	queue.onAdd = func(control.Approval) { own.asked() }
	queue.ReviewPassthrough(passAt("p1", time.Now().Add(time.Hour)))
	take(t, pusher.asked)
	reason := func() notify.Reason { n, _ := history.Get("request:p1"); return n.Reason }
	if got := reason(); got != notify.ReasonPending {
		t.Fatalf("reason %q while it is tried", got)
	}
	queue.Ended("p1")
	// The next try is 5 seconds after the first, and the last 10 minutes.
	testutil.WaitUntil(t, 4*time.Second, func() bool { return reason() == notify.ReasonPushFailed }, "the delivery to end")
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
	w.queue.Shown("mini", "codex", "a\u200bb.md", "https://nearhost.localhost:6327/d/tree/a%E2%80%8Bb.md")
	same(t, w.want("Codex showed a<U+200B>b.md")[0], notify.Notification{Event: notify.EventOpened, Link: "/d/tree/a%E2%80%8Bb.md"})

	w.queue.ShownMedia(agentapi.ShownMedia{Origin: "mini", Requester: "claude-code", ID: "c1", Name: "Homepage hero options", Files: 6, Titled: true, URL: "https://nearhost.localhost:6327/d/c1/"})
	same(t, w.want("Claude Code showed \"Homepage hero options\"")[0], notify.Notification{Event: notify.EventOpened, Link: "/d/c1/"})
	w.queue.ShownMedia(agentapi.ShownMedia{Origin: "mini", Requester: "claude-code", ID: "c2", Name: "a.png and 1 more", Files: 2, URL: "https://nearhost.localhost:6327/d/c2/"})
	same(t, w.want("Claude Code showed a.png and 1 more")[0], notify.Notification{Event: notify.EventOpened, Link: "/d/c2/"})
}

// A request to show media notifies as one to show a document does.
func TestEventsMediaRequest(t *testing.T) {
	w := newEventsWorld(t).start()
	expires := w.clock.now().Add(10 * time.Minute)
	w.queue.ReviewMedia(agentapi.MediaRequest{ID: "m1", Origin: "mini", Requester: "claude-code", Title: "Heroes",
		Files: []documents.MediaFile{{Name: "a.png"}, {Name: "b.png"}}, Expires: expires})
	same(t, w.want("Claude Code on mini asks to show \"Heroes\" (2 files)")[0], notify.Notification{
		ID: "request:m1", Event: notify.EventRequests, Priority: notify.High, Link: "/approve/m1", Approval: "m1", Expires: expires,
	})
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

// Only an event that waits and says the state of the project itself puts off
// what a look finds of it: an access line, or another project's state, doesn't.
func TestEventsLookPastOtherEvents(t *testing.T) {
	w := newEventsWorld(t)
	w.e.ctx = context.Background()
	w.e.sync()
	w.setStatus("web", engine.ProjectStatus{State: engine.StateError, Message: "boom"})
	waiting := make(chan engine.Event, 3)
	waiting <- engine.Event{Project: "web", Message: "GET / 200"}
	waiting <- engine.Event{Project: "api", State: engine.StateRunning, Message: "state: running"}
	waiting <- engine.Event{Message: "a line of the proxy's"}
	w.e.look(waiting)
	if len(w.sent) != 1 || w.sent[0].Title != "web failed" {
		t.Errorf("sent %+v, want that web failed", w.sent)
	}
}

// An event that a look took off the bus is dealt with after it, in order, and
// what follows a state that a look read is told once.
func TestEventsWaitingAreKeptInOrder(t *testing.T) {
	w := newEventsWorld(t)
	// The events of a failure, a recovery and a failure wait, and the status
	// is already the last of them.
	states := make(chan engine.Event, 10)
	for _, st := range []engine.State{engine.StateError, engine.StateRunning, engine.StateError} {
		states <- engine.Event{Project: "web", State: st, Message: "state: " + string(st)}
	}
	w.setStatus("web", engine.ProjectStatus{State: engine.StateError})
	w.e.ctx = context.Background()
	w.e.look(states)
	if len(w.sent) != 0 {
		t.Fatalf("the look sent %+v", w.sent)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.e.run(ctx, states, w.ticks) }()
	give(t, w.ticks, time.Time{})
	testutil.WaitUntil(t, 10*time.Second, func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.sent) >= 3
	}, "three notifications")
	give(t, w.ticks, time.Time{})
	cancel()
	<-done
	var got []string
	for _, n := range w.sent {
		got = append(got, n.Title)
	}
	if want := []string{"web failed", "web is running again", "web failed"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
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

	// A real failure after one, whose events the bus dropped.
	w.setStatus("web", engine.ProjectStatus{State: engine.StateError, Message: cut.Error(), Problem: problem})
	w.look()
	w.want()
	w.setStatus("web", engine.ProjectStatus{State: engine.StateError, Message: "boom"})
	w.look()
	if n := w.want("web failed")[0]; n.Body != "boom" {
		t.Errorf("body %q", n.Body)
	}
}

// toldFailure and toldRecovery are the newest record of a key, as an earlier run left it.
func toldFailure() notify.Notification {
	return notify.Notification{Event: notify.EventProblems, Priority: notify.Normal}
}

func toldRecovery() notify.Notification {
	return notify.Notification{Event: notify.EventProblems, Priority: notify.Low}
}

// A failure told in an earlier run is not told again, and its recovery is,
// once the project runs or the server is connected.
func TestEventsAfterARestart(t *testing.T) {
	w := newEventsWorld(t)
	w.history = map[string]notify.Notification{"project:web": toldFailure(), "server:mini": toldFailure()}
	w.setServer("mini", transport.StatusDisconnected)
	w.start()
	w.pass(time.Minute) // nothing has started or connected yet
	w.want()
	w.server("mini", transport.StatusConnecting)
	w.state("web", engine.StateStarting, "")
	w.state("web", engine.StateError, "boom")
	w.state("api", engine.StateError, "waiting for mini") // held back by its server
	w.pass(5 * time.Minute)
	w.want()
	w.state("web", engine.StateRunning, "")
	w.want("web is running again")
	w.server("mini", transport.StatusConnected)
	w.want("mini is connected again")
	w.pass(2 * eventsLook)
	w.want("api failed")
	w.state("web", engine.StateError, "boom")
	w.want("web failed")
}

// What ran and was connected again when it was last told of starts afresh, and
// so does what the history says nothing of.
func TestEventsAfterARestartWhenWell(t *testing.T) {
	w := newEventsWorld(t)
	w.history = map[string]notify.Notification{"project:web": toldRecovery(), "server:mini": toldRecovery()}
	w.start()
	w.state("web", engine.StateRunning, "")
	w.look()
	w.want()
	w.state("web", engine.StateError, "boom")
	w.want("web failed")
	w.server("mini", transport.StatusReconnecting)
	w.pass(unreachableAfter)
	w.want("mini is unreachable")
}

// A project or server that has left the config since it was told of is
// forgotten, also when it comes back later in the run.
func TestEventsAfterARestartWithoutThem(t *testing.T) {
	w := newEventsWorld(t)
	w.history = map[string]notify.Notification{"project:web": toldFailure(), "server:mini": toldFailure()}
	full := w.Config()
	w.cfg = &config.Config{}
	w.start()
	w.look()
	w.apply(full)
	w.server("mini", transport.StatusConnected)
	w.state("web", engine.StateRunning, "")
	w.look()
	w.want()
}

// Through the history on disk: the second run knows what the first told, and
// one that can't read it knows nothing.
func TestEventsAfterARestartFromTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notifications.json")
	run := func(state engine.State, want ...string) {
		t.Helper()
		w := newEventsWorld(t)
		store := notify.OpenStore(path, w.clock.now)
		svc := notify.New(notify.Options{
			Store: store, Push: notify.OpenPushStore(filepath.Join(t.TempDir(), "push.json"), w.clock.now),
			Pusher: new(pushes), Core: "k3f9q2", Now: w.clock.now,
			Paired:    func() ([]string, error) { return nil, nil },
			Networked: func() bool { return false },
			Publish:   func(notify.Notification) {},
		})
		send := w.e.send
		w.e.send = func(n notify.Notification) { send(n); svc.SendOwn(n) }
		w.e.latest = store.Latest
		w.start()
		w.state("web", state, "")
		w.want(want...)
		w.stop()
		svc.Close()
	}
	run(engine.StateError, "web failed")
	run(engine.StateError)
	run(engine.StateRunning, "web is running again")
	run(engine.StateRunning)
	run(engine.StateError, "web failed")
	// A folder in its place can't be read, nor written over.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	run(engine.StateError, "web failed")
}

// A reload that restarts a failed project under its name, as the engine does
// it, leaves what was told: a second failure is not told, and running is. A
// project under a new name is another.
func TestEventsFailedProjectReloaded(t *testing.T) {
	w := newEventsWorld(t).start()
	w.state("web", engine.StateError, "boom")
	w.want("web failed")
	restart := func(name string, st engine.State) {
		t.Helper()
		w.state("web", engine.StateStopped, "")
		cfg := w.Config()
		cfg.Projects = slices.Clone(cfg.Projects)
		cfg.Projects[0].Name = name
		w.apply(cfg)
		w.look()
		w.state(name, engine.StateStarting, "")
		w.state(name, st, "")
		w.look()
	}
	restart("web", engine.StateError)
	w.want()
	restart("web", engine.StateRunning)
	w.want("web is running again")
	w.state("web", engine.StateError, "boom")
	w.want("web failed")
	restart("site", engine.StateError)
	w.want("site failed")
	w.state("site", engine.StateRunning, "")
	w.want("site is running again")
}

// Another ssh_host is another machine: its own failure is told, and that it is
// connected says nothing of the one before.
func TestEventsServerMovesToAnotherMachine(t *testing.T) {
	w := newEventsWorld(t).start()
	move := func(host string) {
		t.Helper()
		cfg := w.Config()
		cfg.Servers = []config.Server{{Name: "mini", SSHHost: host}}
		w.apply(cfg)
	}
	w.server("mini", transport.StatusReconnecting)
	w.pass(unreachableAfter)
	w.want("mini is unreachable")
	w.setServer("mini", transport.StatusConnecting)
	move("other.lan")
	w.pass(unreachableAfter)
	w.want("mini is unreachable")
	w.setServer("mini", transport.StatusConnected)
	move("third.lan")
	w.look()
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
	temp := t.TempDir()
	for _, c := range []struct{ home, in, want string }{
		{temp, "open " + temp + "/app: no", "open ~/app: no"},
		{temp, temp, "~"},
		{temp, fmt.Sprintf("open %q", filepath.Join(temp, "app")), "open " + strings.ReplaceAll(fmt.Sprintf("%q", filepath.Join("~", "app")), "/", string(filepath.Separator))},
		{"", "read /home/me: no, /Users/me/x", "read ~: no, ~/x"},
		{"", "/root /root /home/me", "~ ~ ~"},
		{"", `mini proposes C:\Users\me\app`, `mini proposes ~\app`},
		{"", `open "C:\\Users\\me\\app": no`, `open "~\\app": no`},
		{"", "open c:/users/me/app", "open ~/app"},
		{"", "in /root/app", "in ~/app"},
		{"", "/rooted, /root-x, /root.d", "/rooted, /root-x, /root.d"},
		{"", "docs/home/me.md, /srv/home/me, /home", "docs/home/me.md, /srv/home/me, /home"},
		{"", "see file:///home/me/x and file:///C:/Users/me/x", "see file://~/x and file:///~/x"},
		{"", `open "/Users/Jane Doe/x"`, `open "~/x"`},
		{"/opt/alice", "/opt/alice/x (/opt/alice), in /opt/alice.", "~/x (~), in ~."},
		{"/opt/alice", "/opt/alice-old /opt/alice.foo /opt/alice_2 /opt/alicia", "/opt/alice-old /opt/alice.foo /opt/alice_2 /opt/alicia"},
		{"/home/alice", "/home/alice-old/x", "~/x"},
		{"/Users/Jane Doe", "open /Users/Jane Doe/x, file:///Users/Jane%20Doe/x", "open ~/x, file://~/x"},
		{`C:\Users\Jane Doe`, `C:\Users\Jane Doe\x "C:\\Users\\Jane Doe\\x"`, `~\x "~\\x"`},
		{`D:\me`, `D:\me\x d:/me/x "D:\\me\\x" D:\me-old`, `~\x ~/x "~\\x" D:\me-old`},
		{"/", "/srv/x", "/srv/x"},
	} {
		if got := newHomes(c.home).hide(c.in); got != c.want {
			t.Errorf("with home %q, %q became %q, want %q", c.home, c.in, got, c.want)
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
	remove := func(name string) {
		t.Helper()
		edit(func(cfg *config.Config) {
			cfg.Projects = slices.DeleteFunc(cfg.Projects, func(p config.Project) bool { return p.Name == name })
		})
	}
	// A later project of the name is new.
	addAgain := func(name string) {
		t.Helper()
		remove(name)
		reload()
		add(name)
		reload()
		want("added again after a proposal", name)
	}
	addAgain("first")
	o.approvals.Review(agentapi.Proposal{ID: "a2", Origin: config.LocalServer, Path: "/elsewhere", Expires: newFakeClock().now().Add(time.Hour)})
	add("second")
	o.AcceptProposal("a2", "second")
	reload()
	want("applied after the answer")
	addAgain("second")

	// One project replaced by two at its place: one of them is new, and which
	// is known when the user renamed the other in the app.
	edit(func(cfg *config.Config) {
		p, _ := cfg.Project("first")
		p.Name, p.Alias = "one", "one.test"
		q := localProject("two", 3000, false)
		q.Server, q.Path = p.Server, p.Path
		cfg.Projects = append(cfg.Projects, q)
	})
	reload()
	want("one replaced by two", "two")
	edit(func(cfg *config.Config) {
		p, _ := cfg.Project("one")
		p.Name, p.Alias = "uno", "uno.test"
		q := localProject("saved", 3000, false)
		q.Server, q.Path = p.Server, p.Path
		cfg.Projects = append(cfg.Projects, q)
	})
	o.saving.add("saved")
	reload()
	want("one of the two saved in the app", "uno")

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
	if n.Approval != id || n.Link != "/approve/"+id || n.Expires.IsZero() || n.Priority != notify.High || n.Source.Name != hostname.Short(host) {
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
	// Windows has the core wait for its firewall rule before it listens.
	fakeFirewall(t)
	if _, err := netshRun(firewall.AddCommand(firewallTestExe)...); err != nil {
		t.Fatal(err)
	}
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

// failWhileClosing publishes, as the core that gave its engine to eng is about
// to close its notification service, that project failed, and checks that nothing
// is told of it. It reports whether the core got there.
func failWhileClosing(t *testing.T, eng <-chan *engine.Engine, project string) (closed *atomic.Bool) {
	t.Helper()
	closed = new(atomic.Bool)
	before := notesClosing
	t.Cleanup(func() { notesClosing = before })
	notesClosing = func() {
		if closed.Swap(true) {
			return // the deferred close
		}
		(<-eng).Events().Publish(engine.Event{Project: project, State: engine.StateError, Message: "state: error: stop " + project})
		// Long enough for one that still listens; the history is written as
		// the notification is sent.
		for range 20 {
			time.Sleep(50 * time.Millisecond)
			for _, n := range ownSent(t) {
				if n.Title == project+" failed" {
					t.Error("a failure while the core stops was told")
					return
				}
			}
		}
	}
	return closed
}

// A core that stops by itself, as nothing can be served, tells of no failure
// that comes from the stop, though its context goes on.
func TestCoreWithNothingToServeStopsTelling(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	u := newUpRun(t, &config.Config{Projects: []config.Project{
		localProject("api", testutil.Upstream(t, "api"), true), localProject("web", 3000, false),
	}})
	u.hostsErr = errors.New("sudo: a password is required") // so api isn't served
	eng := make(chan *engine.Engine, 1)
	u.engineOf(eng)
	closed := failWhileClosing(t, eng, "web")
	u.start()
	if err := u.exited(); err == nil {
		t.Error("up served nothing and returned no error")
	}
	if !closed.Load() {
		t.Error("the core didn't close its notifications")
	}
}

// Nor does a core that ends because its control socket is taken.
func TestCoreWithABusySocketStopsTelling(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	u := newUpRun(t, &config.Config{Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)}})
	u.noHosts = true
	eng := make(chan *engine.Engine, 1)
	u.adjust = func(b *upBackend) {
		start := b.start
		b.start = func(e *engine.Engine, ctx context.Context) error {
			eng <- e
			if err := start(e, ctx); err != nil {
				return err
			}
			srv, err := control.Listen(control.SocketPath(u.runDir()), infoCore{}, control.NewHub())
			if err != nil {
				return err
			}
			t.Cleanup(func() { srv.Close() })
			return nil
		}
	}
	closed := failWhileClosing(t, eng, "web")
	u.start()
	if err := u.exited(); err == nil || !strings.Contains(err.Error(), "Another Nearhost answers") {
		t.Errorf("up returned %v, want a refusal for the busy socket", err)
	}
	if !closed.Load() {
		t.Error("the core didn't close its notifications")
	}
}

// A failure told in one run is not told by the next, which tells of the
// recovery: here of a project restarted by an edit, and then renamed.
func TestCoreRestartedAfterAFailure(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	fastWatch(t)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	api := remoteProject("api")
	api.Routes = append(api.Routes, config.Route{Port: taken.Addr().(*net.TCPAddr).Port, Role: config.RoleLoopback})
	web := localProject("web", testutil.Upstream(t, "web"), true) // so that there is something to serve
	u := newUpRun(t, &config.Config{Servers: mini, Projects: []config.Project{api, web}})
	u.noHosts = true
	u.start()
	waitForOwn(t, "api failed")
	if err := u.stop(); err != nil {
		t.Fatal(err)
	}
	u.out.buf.Reset() // the core that wrote to it has ended
	u.start()
	u.waitFor("[api] state: error: ")
	edit := func(fn func(p *config.Project)) {
		t.Helper()
		if err := config.Update(u.cfgPath, func(cfg *config.Config) error { fn(&cfg.Projects[0]); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	edit(func(p *config.Project) { p.Routes = p.Routes[:1] })
	waitForOwn(t, "api is running again")
	edit(func(p *config.Project) { p.Name, p.Routes = "shop", api.Routes })
	waitForOwn(t, "shop failed")
	if err := u.stop(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range ownAll(t) {
		got = append(got, n.Title)
	}
	if want := []string{"api failed", "api is running again", "shop failed"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// ownAll is every record in the history file, oldest first, with those a newer
// one of their key hides in the list.
func ownAll(t *testing.T) []notify.Notification {
	t.Helper()
	path, err := config.NotificationsPath()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d struct{ Notifications []notify.Notification }
	if err := json.Unmarshal(data, &d); err != nil {
		t.Fatal(err)
	}
	slices.Reverse(d.Notifications)
	return d.Notifications
}
