package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nearhost/pwa"
	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
)

// webAppFS is the web app this Nearhost was built with. Tests stand in a
// module without a build.
var webAppFS = pwa.FS

// coreWatchInterval is how often the core looks at the config file, as the
// interface does. Tests shorten it.
var coreWatchInterval = time.Second

// setAPI and setLink give the page's server what answers /api, and under it
// what answers a linked core. Tests replace them to see their order.
var (
	setAPI  = proxy.SetAPI
	setLink = proxy.SetLink
)

// coreMode is what sets one way of running the core apart from another:
// `nearhost up` in a terminal, or the core in the background.
type coreMode struct {
	out       io.Writer // where events and summaries go
	startedBy control.StartedBy
	// keepRunning keeps the core going when its first round of starts has
	// nothing to start, or serves nothing: a core in the background waits
	// for the config to give it something to do.
	keepRunning bool
	// hosts is the EnsureHosts the engine gets. nil keeps up's: the one of
	// the backend, which may ask for sudo, asked once a run.
	hosts func(ctx context.Context, aliases []string) error
	// watch applies changes to the config file as they are saved.
	watch bool
	// stamped says out puts the date and time before each line itself, so
	// event lines leave out their own time.
	stamped bool
}

// runCore runs the engine and serves the projects named in args, or every
// enabled one, until it is interrupted, stopped through the control API, or,
// unless mode.keepRunning, finds nothing to serve. It answers the control
// API on the run directory's socket while it serves.
func runCore(cmd *cobra.Command, b upBackend, flags serveFlags, args []string, mode coreMode) error {
	if err := flags.validate(); err != nil {
		return err
	}
	// What the core reports goes to the terminal for up, and to the log
	// for a core in the background.
	sink := sinkOf(cmd)
	// Before anything reads the CA's directory, so this run serves from
	// where it lands.
	migrateCA(sink)
	// A panel installed by an older Nearhost gets this one's, so it speaks
	// the API this core serves.
	if b.herdr != nil {
		if m := b.herdr(); m != nil {
			sink.Report(m)
		}
	}
	// The watcher looks at the file before it is read, so a change saved
	// from here on is applied once the watcher runs, after the engine
	// starts.
	var watcher *config.Watcher
	if mode.watch {
		path, err := configPath(cmd)
		if err != nil {
			return err
		}
		watcher = config.NewWatcher(path)
	}
	cfg, cfgPath, err := loadConfig(cmd)
	if err != nil {
		return err
	}
	// Absolute, as the state reports it: a core restarted from it runs in
	// another directory.
	if abs, err := filepath.Abs(cfgPath); err == nil {
		cfgPath = abs
	}
	// A config file named that does not exist is a mistake, but for the
	// core the interface starts: the interface offers to add the first
	// project, which makes the file.
	if msg := missingConfigMessage(cmd); msg != "" && len(cfg.Projects) == 0 && mode.startedBy != control.StartedTUI {
		return errors.New(msg)
	}
	names, err := upTargets(cfg, args)
	if err != nil {
		// A core that keeps running waits for the config to name something
		// to serve; a project named that does not exist is still refused.
		if !mode.keepRunning || len(args) > 0 {
			return err
		}
		names = nil
	}
	opts, err := engineOptions(b.ssh, flags, warnNoTerminal(sink, b.ensureHosts), b.lookup)
	if err != nil {
		return err
	}
	if mode.hosts != nil && opts.EnsureHosts != nil {
		opts.EnsureHosts = mode.hosts
	}
	// On Windows a networked core listens on the network only once the
	// firewall rule is there: the engine asks the watch, which looks for
	// the rule outside the engine's locks.
	fw := newFirewallWatch(cfg.NetworkOn())
	if fw != nil {
		opts.Firewall = fw.engineReady
	}
	// Each start re-reads the project's .nearhostrc. A change that needs no
	// approval is saved to the config and served at once; one that does
	// waits for the interface.
	opts.Review = reviewProject(saveTo(cfgPath))
	// The one notification service of the run. It is made before the agents,
	// who send through it, and needs no agent socket. The engine and the
	// devices store it asks are stored once there are any.
	var running atomic.Pointer[engine.Engine]
	var paired atomic.Pointer[devices.Store]
	// The hub streams to the control API's clients what the service, the
	// agents and the engine publish.
	hub := control.NewHub()
	notes, noteProblem, err := openNotifications(cfg.NetworkOn(), &running, &paired, hub)
	if err != nil {
		return err
	}
	// Closed after the agents, so that no new send arrives. This deferred
	// close covers a run that ends early.
	defer notes.Close()
	// The warning about the history goes to the events, below. A run that
	// ends before anything prints them says it here instead: the next one
	// will find nothing wrong.
	eventsPrinted := false
	defer func() {
		if noteProblem != nil && !eventsPrinted {
			sink.Report(noteProblem)
		}
	}()
	// Agents can read the projects' status. What needs the user's answer is
	// reviewed while the page is served or a client follows the core's
	// stream, below: with no one to answer, the API refuses it.
	ag, agentNote := serveAgents(b.agents, &opts, cfg, cfgPath, flags.httpsPort, agentEnv{
		ssh: b.ssh, doctor: systemDoctorEnv(b.lookup, flags.noHosts, opts.StorageRoot), restart: true, notifier: notes,
	})
	// Closed once, before the engine's shutdown lets go of the instance
	// lock: a core started as soon as that is free must find the agents'
	// socket free too. The deferred close covers a run that ends earlier.
	closeAgents := sync.OnceFunc(ag.close)
	defer closeAgents()
	eng := engine.New(cfg, opts)
	running.Store(eng)
	ag.attach(eng)
	// The printer and the approval lines' writer share the output from
	// goroutines of their own: each Write goes out whole, whatever the
	// output is.
	out := &lockedWriter{w: mode.out}
	p := &upPrinter{out: out, eng: eng, keepRunning: mode.keepRunning, stamped: mode.stamped}
	// The clients of the control API see what the engine publishes. The
	// engine publishes an event once its state has changed, so a client
	// that fetches the state on an event finds the change in it.
	ag.follow(hub)
	// What the agents ask waits in the queue, which streams it to the
	// clients.
	queue := newApprovals(hub, time.Now)
	defer queue.close()
	ops := &coreOps{eng: eng, agents: ag, approvals: queue, path: cfgPath, httpsPort: flags.httpsPort, firewall: fw, ssh: b.ssh,
		presets: systemPresets(), lookup: b.lookup, notes: notes}
	defer ops.closeFiles()

	events, unsubscribe := eng.Events().Subscribe(eventBuffer)
	defer unsubscribe()
	stopForwarding := forwardEvents(eng.Events(), hub)
	defer stopForwarding()
	if agentNote != "" {
		eng.Events().Publish(engine.Event{Message: agentNote})
	}
	ag.publishHeld(eng)
	if noteProblem != nil {
		eng.Events().Publish(engine.Event{Message: noteProblem.Title, Report: noteProblem})
	}
	// A Stop through the control API ends base, and so ctx, as the first
	// signal does: the signal after it hurries the shutdown, as a second
	// signal does.
	base, stopCore := context.WithCancel(cmd.Context())
	defer stopCore()
	ctx, again, release := b.notify(base)
	defer release()
	// Nearhost's page is the web app. It is set before the engine starts, so
	// no page host answers without it while the core starts, and cleared only
	// when the function returns, after the engine has stopped, so none does
	// while it stops. A module without a build is served as a short page
	// saying so.
	proxy.SetApp(webAppFS())
	defer proxy.SetApp(nil)
	if err := b.start(eng, ctx); err != nil {
		if engine.IsAlreadyRunning(err) {
			return err // its message says how to stop the other
		}
		return b.bind.advise(err)
	}
	core := &coreBackend{
		coreOps: ops, hub: hub, ctx: ctx, stop: stopCore,
		httpPort: flags.httpPort, webPort: eng.WebPort(), // 0 once the page could not be served
		noHosts: flags.noHosts, noCapture: flags.noCapture,
		info: control.Info{
			API: control.APIVersion, Version: Version, PID: os.Getpid(), Started: time.Now(),
			StartedBy: mode.startedBy, Reloads: mode.watch,
		},
	}
	// The core looks for a new release for as long as it runs, and says so
	// once, through the events every client already follows. Its own
	// context ends it, with the core's, and every return ends it first, so
	// a core that fails to start never waits for the next check.
	updateCtx, stopUpdates := context.WithCancel(ctx)
	var updated sync.WaitGroup
	defer func() {
		stopUpdates()
		updated.Wait()
	}()
	if b.updates != nil {
		core.updates = b.updates(eng.Events().Publish)
	}
	if core.updates != nil {
		updated.Add(1)
		go func() {
			defer updated.Done()
			core.updates.run(updateCtx)
		}()
	}
	// A networked core that waits for the firewall rule looks for it every
	// firewallRecheck, and listens on the network once it is there. It
	// ends with the update check, when the shutdown begins.
	if fw != nil && !fw.Ready() {
		fw.publish = eng.Events().Publish
		ticker := time.NewTicker(firewallRecheck)
		updated.Add(1)
		go func() {
			defer updated.Done()
			defer ticker.Stop()
			fw.run(updateCtx, eng, ticker.C)
		}()
	}

	// Nearhost's own notifications. They end with ctx, and every return waits
	// for them before the notification service closes and before the engine
	// stops, so nothing is sent because the core itself is going.
	own, stopOwn := startCoreEvents(ctx, eng, queue, notes)
	defer stopOwn()
	ops.onAdded = own.added

	// Nearhost's page, the web app set above, uses the API the core serves
	// from this process, never through the control socket. The API is
	// cleared before the engine stops (it is set once the control server
	// exists, below), and its event streams end with it.
	closePage := func() {}
	if eng.WebPort() != 0 {
		// Devices pair on the page, and the sites of a networked core
		// check them, for as long as the page is served. The store stays
		// open on a core that is not networked, so networking turned on
		// later finds it; the page serves pairing only while networked.
		store, err := openPageDevices(cfg.NetworkOn(), eng.Events().Publish)
		if store != nil {
			store.OnPaired = own.paired
			proxy.SetDevices(store)
			ops.devices = store
			paired.Store(store)
			defer proxy.SetDevices(nil)
		}
		ops.devicesErr = err
		closePage = sync.OnceFunc(func() { setAPI(nil) })
	}
	defer closePage()
	notes.forgetUnpaired()

	// Each request is said where the core's events are, with where to
	// answer it. The agent API tells the queue with its lock held, so the
	// line is handed to a writer of its own, never written there: output
	// that blocks must not hold up the agents, nor the answers. The page's
	// address is fixed for the run once the engine has started.
	pageURL, _ := eng.PageURL() // "" when the page is not served
	lines := newLineWriter(out, approvalLinesBuffer)
	defer lines.close()
	queue.onAdd = func(a control.Approval) {
		line := approvalLine(a, pageURL)
		if !mode.stamped {
			line = time.Now().Format("15:04:05") + " " + line
		}
		lines.put(line)
		own.asked()
	}
	queue.onOpened, queue.onShown = own.opened, own.shown
	// The queue is the agents' reviewer whenever someone can answer: for
	// the whole run when the page is served, as its web port is fixed once
	// the engine has started; otherwise only while a client follows the
	// stream, so no new request waits on a reviewer that is not there. One
	// already queued when the last client goes waits until it expires.
	if eng.WebPort() != 0 {
		ag.review(queue)
	} else {
		hub.OnAttached(func(attached bool) {
			if attached {
				ag.review(queue)
			} else {
				ag.review(nil)
			}
		})
	}

	ctl, err := control.Listen(control.SocketPath(opts.RunDir), core, hub)
	if err != nil {
		// The engine's instance lock has already refused any other core
		// with this run directory, so this is one that got past it.
		if errors.Is(err, control.ErrInUse) {
			m := report.Errorf(report.CoreAlreadyRunning, "Another Nearhost answers on %s.", control.SocketPath(opts.RunDir)).Wrap(err)
			m.Fix = engine.AlreadyRunningSteps()
			err = m
		} else {
			err = fmt.Errorf("serve the control socket: %w", err)
		}
		stopOwn()
		// The page and the agents' socket go first, as in the shutdown
		// below, so the lock is never free while they still answer.
		closePage()
		closeAgents()
		notes.Close()
		stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if stopErr := b.shutdown(eng, stopCtx); stopErr != nil {
			return errors.Join(err, fmt.Errorf("shut down: %w", stopErr))
		}
		return err
	}
	// The API is cleared before the control server closes, so no /api
	// request reaches a closed server. The link goes after it: to the API
	// alone the other core's token is no credential, and that core would take
	// the refusal for one of a core that doesn't know it.
	closeControl := sync.OnceFunc(func() {
		proxy.SetSender(nil)
		setAPI(nil)
		setLink(nil)
		ctl.Close()
	})
	defer closeControl()
	// The page serves the API too, at /api: the control routes the network
	// may reach, with the page's or a paired device's cookie. It is cleared
	// with the control server and again with the page, and closing the
	// control server ends its event streams, which run on the page's server
	// rather than the socket's.
	notes.link.Start(ops.linkMachines)
	if eng.WebPort() != 0 {
		// Another core, linked with this one or about to be, calls there too.
		// Its handler comes first, as it goes last: see closeControl.
		setLink(notes.link)
		setAPI(ctl.NetworkHandler())
		// So do scripts and apps on the network, to send with a token.
		proxy.SetSender(notes)
	}

	// The watcher has a context of its own: a core that stops because it
	// has nothing to serve was not interrupted, and ctx goes on.
	watchCtx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	watched := make(chan struct{})
	if mode.watch {
		go func() {
			defer close(watched)
			watchConfig(watchCtx, ops, watcher)
		}()
	} else {
		close(watched)
	}

	// Projects start side by side: one whose server is slow to answer does
	// not hold the others up, and a failure stays with its project.
	startErrs := make([]error, len(names))
	var starts sync.WaitGroup
	for i, name := range names {
		starts.Add(1)
		go func() {
			defer starts.Done()
			startErrs[i] = eng.StartProject(ctx, name)
		}()
	}
	started := make(chan struct{})
	go func() {
		starts.Wait()
		close(started)
	}()

	// Whether the system trusts the local CA is asked on the side, so a slow
	// trust store holds nothing up.
	trustHint := make(chan string, 1)
	go func() { trustHint <- untrustedCA(b.trust, opts.StorageRoot) }()
	eventsPrinted = true
	nothing := p.untilInterrupted(ctx, events, started, trustHint, names, startErrs)

	stopOwn() // first, so that nothing below is told as a failure
	// No client may talk to an engine that is stopping, nor a new config
	// reach it: the socket goes first, so one that asks from here on finds
	// no core. Agents go next, for the same reason, and so that their
	// socket is free before the lock is.
	closeControl()
	closePage()
	closeAgents()
	notes.Close() // no send arrives now: pushes and retries under way end
	// The last that a linked core hears. Nothing here calls it after, and the
	// next core can't start yet.
	notes.link.Leave(core.forGood.Load())
	lines.close() // the agents ask no more: what they asked is said first
	stopWatch()

	// A second signal must not end the process: the ssh masters are outside
	// its process group and would be left running. It cuts the shutdown
	// short instead; the engine then gives up on what it was waiting for and
	// still ends every master.
	p.advise = false // what goes wrong while stopping is not for the user to fix
	fmt.Fprintln(p.out, "shutting down")
	stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- b.shutdown(eng, stopCtx) }()
	var stopErr error
	hurry := again
	for stopping := true; stopping; {
		select {
		case ev := <-events:
			p.event(ev)
		case <-hurry:
			hurry = nil
			fmt.Fprintln(p.out, "stopping now")
			cancel()
		case stopErr = <-stopped:
			stopping = false
		}
	}
	<-started // Shutdown interrupted any start still in flight
	core.close()
	<-watched // an Apply under way when ctx ended has failed on the shut engine
	unsubscribe()
	for ev := range events {
		p.event(ev)
	}
	stopForwarding()
	if stopErr != nil {
		return fmt.Errorf("shut down: %w", stopErr)
	}
	fmt.Fprintln(p.out, "stopped")
	if nothing {
		// The summary has said why; Main adds nothing.
		return alreadySaid{report.Errorf(report.CoreNothingToServe, "Nothing can be served.")}
	}
	return nil
}

// watchConfig applies the config file, which w watches, to the engine
// through ops each time a change to it has settled, until ctx ends: one
// Apply at a time with the clients' reloads, and pruning the agents' grants
// as they do. A file that cannot be loaded or applied leaves the engine
// serving what it served, and that is said as an event of the engine's,
// which the printer prints like any other: the engine's own "config
// applied" says when one was applied.
func watchConfig(ctx context.Context, ops *coreOps, w *config.Watcher) {
	path := ops.path
	bad := func(err error) {
		if ctx.Err() != nil {
			return // cut short by the shutdown: the file is not at fault
		}
		warning := badConfig(path, err)
		ops.eng.Events().Publish(engine.Event{Message: warning.Title, Report: warning})
	}
	// What the watcher read and validated is applied: it refuses a file caught
	// empty or half saved. A client's Reload reads in Apply's turn, so it
	// never applies an older read over this one; should this one be older
	// than a Reload's, the change after it is seen on the next poll.
	w.Run(ctx, coreWatchInterval, func(cfg *config.Config) {
		if err := ops.Apply(ctx, cfg); err != nil {
			bad(err)
		}
	}, bad)
}

// badConfig is the warning for the config file at path that could not be
// loaded or applied with err: the core goes on serving the last good one.
// Its title is the problem's own, naming the file, which a file that does
// not parse names already; its explanation and fix stay the problem's.
func badConfig(path string, err error) *report.Message {
	w := messageOf(err)
	title := w.Title
	if !strings.Contains(title, path) {
		title = path + ": " + title
	}
	if w.Code == report.Unexpected {
		w.Code = report.ConfigInvalid
	}
	w.Level, w.Context = report.Warning, ""
	w.Title = strings.TrimSuffix(title, ".") + "; still serving the last good config"
	return w.Wrap(err)
}

// coreBackend is the engine, as the control API sees it.
type coreBackend struct {
	// coreOps does the actions the interface asks for.
	*coreOps
	// hub streams what happens in the core to its clients.
	hub  *control.Hub
	info control.Info
	// ctx is the core's: it ends when the shutdown begins, and so do the
	// retries HostsChanged starts.
	ctx context.Context
	// stop begins the shutdown, as the first signal does.
	stop func()
	// forGood is whether the user stopped the core, for the one linked with it.
	// A signal doesn't say: a reboot sends the same as a restart.
	forGood atomic.Bool
	// httpPort and webPort are ports the core serves on, beside coreOps'
	// httpsPort.
	httpPort, webPort int
	// noHosts is set when the core was started with --no-hosts.
	noHosts bool
	// noCapture is set when the core was started with --no-capture.
	noCapture bool
	// updates is the check for a new release; nil when this core makes none.
	updates *updateWatch
	// retries counts the starts HostsChanged has under way, which the
	// shutdown waits for. closed, under mu, is set once it has begun: a
	// request still being answered then starts nothing.
	retries sync.WaitGroup
	mu      sync.Mutex
	closed  bool
}

var _ control.Backend = (*coreBackend)(nil)

// Info says what this core is.
func (c *coreBackend) Info() control.Info { return c.info }

// Status lists the servers, this machine first as the interface does, and
// the projects that are enabled or are not stopped.
func (c *coreBackend) Status() control.Status {
	cfg := c.eng.Config()
	st := control.Status{Info: c.info, Servers: []control.ServerInfo{}, Projects: []control.ProjectInfo{}, Approvals: []control.ApprovalInfo{}}
	st.Page, _ = c.eng.PageURL() // "" when the page is not served
	st.Update = c.updates.latestNewer()
	st.Network = c.networkInfo()
	st.Push = c.pushStatus()
	st.Link = c.linkStatus()
	for _, name := range serverNames(cfg) {
		h := c.eng.ServerHealth(name)
		st.Servers = append(st.Servers, control.ServerInfo{Name: name, State: string(h.Status), Message: h.LastError, Problem: h.Problem})
	}
	networkURL := networkSiteURLs(c.eng.NetworkState(), c.eng.Sites, c.httpsPort)
	for _, p := range cfg.Projects {
		ps := c.eng.Status(p.Name)
		if !p.Enabled && ps.State == engine.StateStopped {
			continue
		}
		st.Projects = append(st.Projects, control.ProjectInfo{
			Name: p.Name, State: string(ps.State), Message: ps.Message, URL: siteURL(p.Alias, c.httpsPort),
			Problem: ps.Problem, NetworkURL: networkURL(p),
		})
	}
	for _, a := range c.approvals.Pending() {
		info := control.ApprovalInfo{ID: a.ID, Summary: approvalSummary(a)}
		if st.Page != "" {
			info.URL = st.Page + "/approve/" + a.ID
		}
		st.Approvals = append(st.Approvals, info)
	}
	for _, p := range cfg.Projects {
		change := c.eng.Status(p.Name).Pending
		if change == nil {
			continue
		}
		names := make([]string, len(change.Items))
		for i, it := range change.Items {
			names[i] = printable(it.Name())
		}
		info := control.ApprovalInfo{ID: p.Name, Summary: fmt.Sprintf("%s's %s asks for %s", printable(p.Name), nearhostrc.FileName, strings.Join(names, ", "))}
		if st.Page != "" {
			info.URL = st.Page + "/change/" + url.PathEscape(p.Name)
		}
		st.Approvals = append(st.Approvals, info)
	}
	return st
}

// State is what this core is and serves, and the ports it serves on.
func (c *coreBackend) State() control.State {
	st := c.coreOps.State()
	st.Info, st.HTTPPort, st.WebPort, st.NoHosts, st.NoCapture = c.info, c.httpPort, c.webPort, c.noHosts, c.noCapture
	st.Update = c.updates.latestNewer()
	return st
}

// close waits for the starts HostsChanged began, and makes it start no more.
func (c *coreBackend) close() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.retries.Wait()
}

// serverNames lists this machine, then the configured servers.
func serverNames(cfg *config.Config) []string {
	names := []string{config.LocalServer}
	for _, s := range cfg.Servers {
		names = append(names, s.Name)
	}
	return names
}

// Stop begins the shutdown and returns at once.
func (c *coreBackend) Stop(forGood bool) {
	if forGood {
		c.forGood.Store(true)
	}
	c.stop()
}

// HostsChanged starts again, side by side, every enabled project that a start
// left in error, or stopped with a reason, which only a refused hosts file
// gives (see upPrinter.steps). A running project that a networked core
// started despite a refused hosts file (see engine.IsHostsWarning), enabled
// or started by hand, is not started again: its hosts are rechecked, which
// clears the warning once the file is right. It returns without waiting for
// them: the client does not wait long, and a start can take a while.
func (c *coreBackend) HostsChanged(context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.ctx.Err() != nil {
		return
	}
	for _, p := range c.eng.Config().Projects {
		st := c.eng.Status(p.Name)
		if st.State == engine.StateRunning && engine.IsHostsWarning(st.Problem) {
			c.retries.Add(1)
			go func() {
				defer c.retries.Done()
				c.eng.RecheckHosts(c.ctx, p.Name) // the outcome is the project's warning
			}()
			continue
		}
		if !p.Enabled {
			continue
		}
		if st.State != engine.StateError && (st.State != engine.StateStopped || st.Message == "") {
			continue
		}
		c.retries.Add(1)
		go func() {
			defer c.retries.Done()
			c.eng.StartProject(c.ctx, p.Name)
		}()
	}
}

// openPageDevices opens the paired devices' store for the page, or returns
// why it can't. The failure is published as a warning only on a networked
// core: one that is not has no use for devices, and is not told, though
// pairing says why when networking is turned on later.
func openPageDevices(networked bool, publish func(engine.Event)) (*devices.Store, error) {
	store, err := openDevices()
	if err != nil {
		if networked {
			m := report.Warnf(report.NetworkDevicesUnavailable, "Paired devices can't be used: %s", err).Wrap(err)
			publish(engine.Event{Message: m.Title, Report: m})
		}
		return nil, err
	}
	return store, nil
}

// openDevices opens the paired devices' store, whose site cookies are
// signed with proxy.SiteCookieKey. A key shorter than 32 bytes is refused,
// as cookies signed with it could be forged.
func openDevices() (*devices.Store, error) {
	path, err := config.DevicesPath()
	if err != nil {
		return nil, err
	}
	key, err := proxy.SiteCookieKey()
	if err != nil {
		return nil, err
	}
	return devicesWithKey(path, key)
}

// devicesWithKey is devices.Open, refusing a key shorter than 32 bytes.
func devicesWithKey(path string, key []byte) (*devices.Store, error) {
	if len(key) < 32 {
		return nil, fmt.Errorf("the site cookie key is %d bytes, fewer than 32", len(key))
	}
	return devices.Open(path, key), nil
}
