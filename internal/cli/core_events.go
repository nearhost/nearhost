package cli

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/transport"
	"github.com/nearhost/nearhost/internal/tui"
)

const (
	// eventsLook is how often coreEvents looks at the servers and projects.
	eventsLook = 15 * time.Second
	// sleptAfter is the time between two looks from which the machine is taken
	// to have slept: nothing then says how long a server was really tried.
	sleptAfter = 3 * eventsLook
	// unreachableAfter is how long a server is tried before the user is told.
	unreachableAfter = 2 * time.Minute
	// noticesBuffer is how many notices may wait for coreEvents' goroutine.
	noticesBuffer = 256
)

// eventsEngine is what coreEvents asks of the engine.
type eventsEngine interface {
	Config() *config.Config
	Status(project string) engine.ProjectStatus
	ServerHealth(name string) engine.ServerHealth
	NetworkState() engine.NetworkState
	MachineName() string
}

// coreEvents sends Nearhost's own notifications: when something waits for the
// user's answer, an agent opened or showed something, a project appears, a
// project or server fails or recovers, and a device pairs. The link's own are
// sent from openLink and the link itself.
//
// The hooks (asked, opened, shown, added and paired) are called with locks of
// the agent API's or the core's held, so they only hand over to one goroutine,
// through a buffered channel, and never wait. What happens when that is full
// depends on what is handed over:
//
//   - A request, or a change of a .nearhostrc, is never dropped. Its hook only
//     says that there is something to look at, which one waiting signal says as
//     well as many; the goroutine finds it in the queue, or in the engine.
//   - A state of a project or server that the engine's bus drops is found at
//     the next look, which reads them all afresh. So what decides about a
//     recovery is right again within eventsLook, though a failure that came and
//     went meanwhile is never told.
//   - The other notices are dropped. They need no answer, and what they are
//     about is listed elsewhere in the app.
type coreEvents struct {
	eng     eventsEngine
	pending func() []control.Approval // what waits for an answer now
	send    func(notify.Notification) // the service's SendOwn
	end     func(id string)           // the service's End
	// latest is the newest record of a key in the history (Store.Latest).
	latest  func(src notify.Source, app, key string) (notify.Notification, bool)
	now     func() time.Time
	machine string // this machine's name, the source of what is sent
	homes   homes

	requests chan struct{} // of one: there may be a new request, or one gone
	notices  chan func()   // run on the goroutine

	// The rest is the goroutine's alone.
	ctx      context.Context   // the core's: once it ends nothing is sent
	told     map[string]bool   // the waiting requests the user was told of
	changes  map[string]string // the ID of what told of the .nearhostrc that waits, by project
	projects map[string]*projectWatch
	servers  map[string]*serverWatch
	looked   time.Time      // the last look at everything
	waiting  []engine.Event // taken off the bus by a look, oldest first
}

// projectWatch is what coreEvents knows of a project.
type projectWatch struct {
	state   engine.State
	message string
	// cut is set for an error that is only a start cut short, as by the user
	// stopping the project or editing it.
	cut bool
	// told is whether the user was told it failed, in this run or an earlier
	// one, and not yet that it runs again.
	told bool
}

// serverWatch is what coreEvents knows of a server.
type serverWatch struct {
	host string    // its ssh_host: another one is another machine
	up   time.Time // since when it is seen connected; zero when it isn't
	down time.Time // since when it is tried without being connected; zero when it isn't
	used bool      // it was connected, so it counts as down when it no longer is
	told bool      // as a project's: that it is unreachable, and not yet that it is back
}

func newCoreEvents(eng eventsEngine, pending func() []control.Approval, send func(notify.Notification), end func(id string), latest func(src notify.Source, app, key string) (notify.Notification, bool), now func() time.Time) *coreEvents {
	machine := eng.MachineName()
	if machine == "" {
		machine = "this machine" // as the agent API names it
	}
	home, _ := os.UserHomeDir()
	return &coreEvents{
		eng: eng, pending: pending, send: send, end: end, latest: latest,
		// Without the monotonic clock, which stops on some systems while the
		// machine sleeps, so a sleep shows on each.
		now:     func() time.Time { return now().Round(0) },
		machine: machine, homes: newHomes(home),
		requests: make(chan struct{}, 1), notices: make(chan func(), noticesBuffer),
		told: map[string]bool{}, changes: map[string]string{},
		projects: map[string]*projectWatch{}, servers: map[string]*serverWatch{},
	}
}

// startCoreEvents sends the notifications of the run of eng until ctx ends or
// stop is called; stop returns once nothing more is sent. It may be called more
// than once. The queue must not be reviewing anything yet.
func startCoreEvents(ctx context.Context, eng *engine.Engine, queue *approvals, notes *notifications) (e *coreEvents, stop func()) {
	e = newCoreEvents(eng, queue.Pending, notes.SendOwn, notes.End, notes.history.Latest, time.Now)
	queue.onEnd = e.asked // to look again: what has gone is pushed no more
	ctx, cancel := context.WithCancel(ctx)
	states, unsubscribe := eng.Events().Subscribe(eventBuffer)
	ticker := time.NewTicker(eventsLook)
	var running sync.WaitGroup
	running.Go(func() { e.run(ctx, states, ticker.C) })
	return e, sync.OnceFunc(func() {
		cancel()
		running.Wait()
		ticker.Stop()
		unsubscribe()
	})
}

// asked says that a request may have been queued, or have left the queue.
func (e *coreEvents) asked() {
	select {
	case e.requests <- struct{}{}:
	default: // the goroutine has yet to look, and will find this one too
	}
}

// opened tells of a passthrough that opened without asking.
func (e *coreEvents) opened(p agentapi.Passthrough) {
	e.later(func() {
		link := ""
		if e.eng.NetworkState().Listening {
			link = p.NetworkURL
		}
		e.tell(notify.Notification{
			Event: notify.EventOpened, Link: link,
			Title: fmt.Sprintf("%s opened port %d", tui.RequesterName(p.Requester), p.Remote),
		})
	})
}

// shown tells of a document or media shown without asking, at address on
// Nearhost's page.
func (e *coreEvents) shown(requester, doc, address string) {
	e.later(func() {
		// The page's host is this machine's own name for it, but its path is
		// the same wherever the device opens the page.
		link := ""
		if u, err := url.Parse(address); err == nil && strings.HasPrefix(u.Path, "/") {
			link = u.RequestURI()
		}
		e.tell(notify.Notification{
			Event: notify.EventOpened, Link: link,
			Title: tui.RequesterName(requester) + " showed " + printable(doc),
		})
	})
}

// added tells of projects that appeared in the config.
func (e *coreEvents) added(names []string) {
	e.later(func() {
		for _, name := range names {
			e.tell(notify.Notification{Event: notify.EventProjects, Title: name + " was added", Link: projectLink(name)})
		}
	})
}

// paired tells of a device that was paired. It isn't told itself, as it has yet
// to subscribe.
func (e *coreEvents) paired(d devices.Device) {
	e.later(func() {
		e.tell(notify.Notification{Event: notify.EventDevices, Title: d.Name + " was paired", Link: "/machine"})
	})
}

// later has the goroutine run f, or drops f when too many wait.
func (e *coreEvents) later(f func()) {
	select {
	case e.notices <- f:
	default:
	}
}

// run sends what the hooks, the engine's events in states and the looks at
// each tick find, until ctx ends.
func (e *coreEvents) run(ctx context.Context, states <-chan engine.Event, ticks <-chan time.Time) {
	e.ctx, e.looked = ctx, e.now()
	e.remember()
	e.sync()
	for ctx.Err() == nil {
		select { // the requests first, whatever else waits
		case <-e.requests:
			e.tellRequests()
			continue
		default:
		}
		if len(e.waiting) > 0 { // older than what is still on the bus
			ev := e.waiting[0]
			e.waiting = e.waiting[1:]
			e.event(ev)
			continue
		}
		select {
		case <-ctx.Done():
		case <-e.requests:
			e.tellRequests()
		case f := <-e.notices:
			f()
		case ev := <-states:
			e.event(ev)
		case <-ticks:
			e.look(states)
		}
	}
}

// remember takes the failures that an earlier run told, and whose recovery none
// did, as told, for what is still in the config: a restart of the core doesn't
// repeat them. So it takes a change of a .nearhostrc that reached a device, as
// it may still wait, even if the user declined it. A history that can't be read
// has none.
func (e *coreEvents) remember() {
	cfg := e.eng.Config()
	for _, s := range cfg.Servers {
		if e.toldEarlier(serverKey(s.Name)) {
			e.servers[s.Name] = &serverWatch{host: s.SSHHost, told: true}
		}
	}
	for _, p := range cfg.Projects {
		if e.toldEarlier(projectKey(p.Name)) {
			e.projects[p.Name] = &projectWatch{told: true}
		}
		if n, ok := e.newest(changeKey(p.Name)); ok && n.Delivered > 0 {
			e.changes[p.Name] = n.ID
		}
	}
}

// toldEarlier reports whether the newest of Nearhost's own records with key is
// a failure; a recovery is Low.
func (e *coreEvents) toldEarlier(key string) bool {
	n, ok := e.newest(key)
	return ok && n.Event == notify.EventProblems && n.Priority != notify.Low
}

// newest is the newest of Nearhost's own records with key.
func (e *coreEvents) newest(key string) (notify.Notification, bool) {
	return e.latest(notify.Source{Kind: notify.FromNearhost, Name: e.machine}, "", key)
}

// tell sends n, unless the core is stopping: what fails then fails because of
// that.
func (e *coreEvents) tell(n notify.Notification) {
	if e.ctx.Err() != nil {
		return
	}
	n.Source.Name = e.machine
	n.Title, n.Body = e.homes.hide(n.Title), e.homes.hide(n.Body)
	if !notify.TakesLink(n.Link) {
		n.Link = ""
	}
	e.send(n)
}

// projectLink is the project's page in the app.
func projectLink(name string) string { return "/projects/" + url.PathEscape(name) }

// tellRequests tells of the requests that wait and were not told of. One that
// was answered or withdrawn meanwhile has left the queue, and if it was told of
// a push that is still tried is tried no more.
func (e *coreEvents) tellRequests() {
	waiting := map[string]bool{}
	for _, a := range e.pending() {
		waiting[a.ID] = true
		expires := approvalExpires(a)
		if e.told[a.ID] || !e.now().Before(expires) {
			continue
		}
		e.tell(notify.Notification{
			ID: requestID(a.ID), Event: notify.EventRequests, Title: approvalSummary(a), Priority: notify.High,
			Link: "/approve/" + url.PathEscape(a.ID), Approval: a.ID, Expires: expires,
		})
	}
	for id := range e.told {
		if !waiting[id] {
			e.end(requestID(id))
		}
	}
	e.told = waiting
}

// requestID is the ID of the notification of the approval id.
func requestID(id string) string { return "request:" + id }

// changeID is what the IDs of the notifications of a change of the project's
// .nearhostrc to the version with the hash sha begin with, so that a restarted
// core knows the version by its record. The quotes keep the two apart, whatever
// they hold.
func changeID(name, sha string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q", name, sha))
	return "change:" + hex.EncodeToString(sum[:16])
}

// newChangeID is the ID of one notification of that change. A version that
// waits again, as after switching branches and back, needs another, as the
// history takes an ID only once.
func newChangeID(name, sha string) string {
	b := make([]byte, 8)
	rand.Read(b) // never fails
	return changeID(name, sha) + ":" + hex.EncodeToString(b)
}

// approvalExpires is when a stops waiting for an answer.
func approvalExpires(a control.Approval) time.Time {
	switch {
	case a.Pass != nil:
		return a.Pass.Expires
	case a.Doc != nil:
		return a.Doc.Expires
	case a.Media != nil:
		return a.Media.Expires
	case a.Proposal != nil:
		return a.Proposal.Expires
	}
	return time.Time{}
}

// event takes in an event of the engine's.
func (e *coreEvents) event(ev engine.Event) {
	switch {
	case ev.ConfigApplied:
		e.sync()
	case ev.Project != "" && ev.State != "":
		message := strings.TrimPrefix(strings.TrimPrefix(ev.Message, "state: "+string(ev.State)), ": ")
		e.project(ev.Project, ev.State, message, ev.Report)
	case ev.Project != "" && ev.Report != nil && ev.Report.Code == report.NearhostrcPending:
		e.change(ev.Project, e.eng.Status(ev.Project))
	case ev.Project == "" && ev.Server != "":
		e.server(ev.Server)
	}
}

// look reads the state of everything afresh, and tells what only time shows: a
// server that stayed unreachable, and a failure that its server's return left.
func (e *coreEvents) look(states <-chan engine.Event) {
	now := e.now()
	passed := now.Sub(e.looked)
	e.looked = now
	e.sync()
	if passed < 0 || passed > sleptAfter {
		for _, w := range e.servers {
			if !w.down.IsZero() {
				w.down = now
			}
			if !w.up.IsZero() {
				w.up = now
			}
		}
	}

	cfg := e.eng.Config()
	for _, s := range cfg.Servers {
		if w := e.servers[s.Name]; w != nil && !w.told && !w.down.IsZero() && now.Sub(w.down) >= unreachableAfter {
			w.told = true
			e.tell(serverProblem(s.Name, " is unreachable", notify.Normal))
		}
	}
	statuses := make([]engine.ProjectStatus, len(cfg.Projects))
	for i, p := range cfg.Projects {
		statuses[i] = e.eng.Status(p.Name)
	}
	// Only now, so that an event as old as a status, or older, was either
	// dropped or is among these.
	stale := e.takeWaiting(states)
	for i, p := range cfg.Projects {
		st := statuses[i]
		e.change(p.Name, st)
		if stale[p.Name] {
			// st may be newer than the events that wait, which say what
			// happened, in order, and are dealt with after this look.
			continue
		}
		// A state that differs from the last event's is one the bus dropped.
		w := e.state(p.Name, st.State, st.Message, st.Problem)
		// The project may have failed while its server was away. A server
		// just back starts it again, so the failure counts once it has had
		// the time.
		if w.failed() && e.settled(p.Server, now) {
			e.tellFailed(p.Name, w)
		}
	}
}

// takeWaiting moves the events on the bus that matter here to e.waiting, and
// returns the projects whose state one there says. Most of what waits may be
// access lines, which must not put off a look.
func (e *coreEvents) takeWaiting(states <-chan engine.Event) map[string]bool {
	for range len(states) {
		if ev := <-states; ev.State != "" || ev.Report != nil || ev.ConfigApplied || ev.Project == "" && ev.Server != "" {
			e.waiting = append(e.waiting, ev)
		}
	}
	projects := map[string]bool{}
	for _, ev := range e.waiting {
		if ev.State != "" {
			projects[ev.Project] = true
		}
	}
	return projects
}

// sync forgets what left the config, without a recovery, and looks at every
// server in it.
func (e *coreEvents) sync() {
	cfg := e.eng.Config()
	for name := range e.projects {
		if _, ok := cfg.Project(name); !ok {
			delete(e.projects, name)
		}
	}
	for name := range e.changes {
		if _, ok := cfg.Project(name); !ok {
			e.endChange(name)
		}
	}
	for name := range e.servers {
		if _, ok := cfg.Server(name); !ok {
			delete(e.servers, name)
		}
	}
	for _, s := range cfg.Servers {
		if w := e.servers[s.Name]; w == nil {
			e.servers[s.Name] = &serverWatch{host: s.SSHHost}
		} else if w.host != s.SSHHost {
			*w = serverWatch{host: s.SSHHost}
		}
		e.server(s.Name)
	}
}

// project takes in the state of a project, with the reason in it as message and
// problem, which may be nil: the first error after it was well is
// told, however often it tries again, and so is its running again.
func (e *coreEvents) project(name string, state engine.State, message string, problem *report.Message) {
	w := e.state(name, state, message, problem)
	if p, ok := e.eng.Config().Project(name); ok && w.failed() && e.connected(p.Server) {
		e.tellFailed(name, w)
	}
}

// state notes the state of a project, and tells that it runs again.
func (e *coreEvents) state(name string, state engine.State, message string, problem *report.Message) *projectWatch {
	w := e.projects[name]
	if w == nil {
		w = &projectWatch{}
		e.projects[name] = w
	}
	w.state, w.message = state, message
	w.cut = problem != nil && errors.Is(problem, context.Canceled)
	if state == engine.StateRunning && w.told {
		w.told = false
		e.tell(projectProblem(name, " is running again", "", notify.Low))
	}
	return w
}

// failed reports whether the project is in an error that is to be told.
func (w *projectWatch) failed() bool { return w.state == engine.StateError && !w.cut && !w.told }

func (e *coreEvents) tellFailed(name string, w *projectWatch) {
	w.told = true
	e.tell(projectProblem(name, " failed", w.message, notify.Normal))
}

// projectKey and serverKey group the notifications of one project or server,
// and changeKey those of the changes of a project's .nearhostrc, of which only
// the newest can still wait.
// Restarted cores look them up in the history, so they must not change.
func projectKey(name string) string { return "project:" + name }

func serverKey(name string) string { return "server:" + name }

func changeKey(name string) string { return "change:" + name }

func projectProblem(name, what, body string, p notify.Priority) notify.Notification {
	return notify.Notification{
		Event: notify.EventProblems, Title: name + what, Body: body, Priority: p,
		Link: projectLink(name), Key: projectKey(name),
	}
}

func serverProblem(name, what string, p notify.Priority) notify.Notification {
	return notify.Notification{Event: notify.EventProblems, Title: name + what, Priority: p, Link: "/", Key: serverKey(name)}
}

// connected reports whether the server is connected now. While it isn't, the
// failures of its projects follow from that.
func (e *coreEvents) connected(server string) bool {
	return e.eng.ServerHealth(server).Status == transport.StatusConnected
}

// settled reports whether the server has been connected for a whole look.
func (e *coreEvents) settled(server string, now time.Time) bool {
	if server == config.LocalServer {
		return true
	}
	w := e.servers[server]
	return w != nil && !w.up.IsZero() && now.Sub(w.up) >= eventsLook
}

// server looks at a server's connection. That it is unreachable is told by look
// alone, which knows whether the machine slept.
func (e *coreEvents) server(name string) {
	w := e.servers[name]
	if w == nil {
		return // sync has yet to see it in the config, or it has gone
	}
	switch h := e.eng.ServerHealth(name); {
	case h.Status == transport.StatusConnected:
		w.down, w.used = time.Time{}, true
		if w.up.IsZero() {
			w.up = e.now()
		}
		if w.told {
			w.told = false
			e.tell(serverProblem(name, " is connected again", notify.Low))
		}
	case h.Held:
		w.up, w.down, w.used = time.Time{}, time.Time{}, false
	case h.Status == transport.StatusDisconnected && !w.used && w.down.IsZero():
		// Nothing has tried to connect it.
	default:
		w.up = time.Time{}
		if w.down.IsZero() {
			w.down = e.now()
		}
	}
}

// endChange forgets the change of the project's .nearhostrc that the user was
// told of, if any, and has it pushed no more.
func (e *coreEvents) endChange(name string) {
	if id, ok := e.changes[name]; ok {
		delete(e.changes, name)
		e.end(id)
	}
}

// change tells of a project's .nearhostrc that waits for approval in st, once
// each time a version starts to wait. One that remember found is told already.
func (e *coreEvents) change(name string, st engine.ProjectStatus) {
	switch {
	case st.Pending != nil && !strings.HasPrefix(e.changes[name], changeID(name, st.Pending.SHA256)+":"):
		e.endChange(name)
		id := newChangeID(name, st.Pending.SHA256)
		e.changes[name] = id
		e.tell(notify.Notification{
			ID: id, Event: notify.EventRequests, Title: name + " wants to change its routes", Priority: notify.High,
			Link: "/change/" + url.PathEscape(name), Key: changeKey(name),
		})
	case st.Pending == nil && st.State == engine.StateRunning && st.Notice == "":
		// Answered or taken back. A start that has yet to read the file, or a
		// read that failed, says nothing about it.
		e.endChange(name)
	}
}
