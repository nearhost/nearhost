package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/discovery"
	"github.com/nearhost/nearhost/internal/dockernet"
	"github.com/nearhost/nearhost/internal/doctor"
	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/hosts"
	"github.com/nearhost/nearhost/internal/netbind"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/transport"
)

// State is a project's lifecycle state.
type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateError    State = "error"
	// StateDegraded is a project with a published site whose server's SSH
	// connection is down. It returns to the state it had (running, or the
	// error it started with) when the server reconnects.
	StateDegraded State = "degraded"
)

// Options configures an Engine.
type Options struct {
	RunDir      string   // SSH control sockets
	StorageRoot string   // Caddy storage
	SSHPath     string   // ssh binary; empty means the one on PATH, found once
	SSHEnv      []string // extra environment for ssh (tests)
	HTTPSPort   int      // 0 means 443
	HTTPPort    int      // 0 means 80

	// SSHClock is the clock of the sessions' wait after refused logins;
	// the zero one is the real clock (tests set it).
	SSHClock transport.Clock

	// WebPort is a port of the proxy's own that serves Nearhost's page at
	// https://nearhost.localhost:<port>, and at localhost on the same port.
	// 0 means none. If the port is taken when the engine starts, the proxy
	// runs without the page.
	WebPort int
	// Capture keeps each request the proxy passes on, and its response, in
	// memory, for Captured and Replay.
	Capture bool
	// Version is the Nearhost version, shown on Nearhost's page. Empty
	// means dev.
	Version string
	// EnsureHosts makes every given name resolve to 127.0.0.1. It gets the
	// hosts file names of the configuration (config.HostsFileNames: valid
	// aliases and the exact hosts of web routes), less those Lookup finds DNS
	// already sends here, sorted, each time a project starts; calls are
	// never concurrent. ctx ends when that start is interrupted (StopProject,
	// Shutdown, or the context given to StartProject); the function must
	// then give up and return, including when it is waiting for a password.
	// nil disables hosts management.
	EnsureHosts func(ctx context.Context, names []string) error
	// Lookup finds the addresses DNS gives a name, so EnsureHosts is only
	// asked for names that need a hosts entry. nil keeps every name.
	Lookup hosts.Lookup
	// Agent gives the socket each server's session forwards for coding
	// agents, the first time the session starts; false forwards none. It may
	// block, and is called once per session, never under the engine's lock.
	// nil forwards none.
	Agent func(server string) (transport.AgentForward, bool)
	// AgentDone is told a server's session has gone for good, as a reload
	// that removes the server does, so what Agent set up for it can go
	// too. It is called once per session Agent was asked about, never under
	// the engine's lock. nil does nothing.
	AgentDone func(server string)
	// Review re-reads a project's .nearhostrc through files, each time the
	// project starts and on Recheck, and says what it found (see Review).
	// What needs no approval it saves to the config file itself before it
	// returns. It may block, and is never called under the engine's lock;
	// ctx ends when the start is interrupted. nil reads no .nearhostrc.
	Review func(ctx context.Context, p config.Project, files discovery.FileReader) Review
	// DockerRanges gives the subnets of the local Docker daemon's networks,
	// which projects that opt in with docker_clients are served to besides
	// loopback. It is called with no engine lock held: when such a project
	// starts while Docker has never answered, and then every DockerRefresh
	// while one runs. nil means dockernet.Ranges.
	DockerRanges func(ctx context.Context) ([]string, error)
	// DockerRefresh is how often DockerRanges is asked again while a project
	// that opts in runs, so a network created later is served too. 0 means
	// 30s.
	DockerRefresh time.Duration
	// DNSToken gives the DNS provider's API token for a networked core
	// whose certificates come from ACME. It is asked each time the network
	// options are worked out, with no engine lock held. An error or an
	// empty token makes the core fall back to the local CA, as does nil.
	DNSToken func() (string, error)
	// Firewall reports whether the system's firewall lets other devices
	// reach the core, so a networked core may listen on the network. nil
	// means ready.
	Firewall func() bool
}

// ProjectStatus is a snapshot of one project.
type ProjectStatus struct {
	State   State
	Message string // why the project is in State; empty when there is nothing to say
	// Problem is Message as a message, with its code, fix and data: the
	// project's error, why it is degraded, why its start waits or why it
	// was stopped. Its title is Message. It is nil when the state needs
	// nothing: running or stopped with no reason, starting with no error,
	// or degraded only because its server was disconnected on purpose.
	Problem *report.Message
	Alias   string
	// WebLocalPort is the local port the proxy sends the alias to, that of
	// the primary (first) web route; 0 when the site is not published.
	WebLocalPort int
	// WebLocalPorts maps the port of each web route to the local port the
	// proxy sends that route's hosts to; nil when the site is not published.
	WebLocalPorts map[int]int
	// Pending is the change the project's .nearhostrc asks for that waits
	// for approval; nil when there is none. The project serves what was
	// approved meanwhile. It is shared: do not change it.
	Pending *Change
	// Notice is why the project's .nearhostrc could not be taken into
	// account at its last read; empty when nothing went wrong.
	Notice string
	// Waiting is the name of the server whose session the project's start
	// waits for, to run once it connects; empty when the start waits for
	// nothing. It is set while the project shows starting and while it
	// shows the error of a server that gave up, and goes with the state
	// shown: while a stop tears such a project down, until it records
	// stopped.
	Waiting string
}

// Engine owns the proxy, one SSH session per server and the runtime state of
// every project. All methods are safe for concurrent use.
//
// # Locking
//
// Locks are taken in this order; a later one may be taken while holding an
// earlier one, never the reverse:
//
//	lifeMu -> projectRun.op -> serverConn.ensure, hostsTurn, applyMu -> mu -> Bus.mu
//
// mu guards all state and is the only lock readers (Status, Sites,
// ServerStatus) take. It is never held across anything that can block: no ssh
// subprocess, proxy apply, hosts update or process lookup runs under it. While
// holding it the engine only publishes events (which never blocks) and reads a
// session's status and forward states (a short mutex inside transport).
//
// The other locks exist to serialise one kind of slow operation each, and are
// held across it on purpose: lifeMu covers Start, Shutdown and Apply, a project's op
// covers its start and stop, a server's ensure covers (re)starting its
// session, hostsTurn covers a hosts update, and applyMu covers changing the
// set of published sites together with applying it to the proxy, so the proxy
// always ends up with the latest set. serverConn.ensure, hostsTurn and
// applyMu are never held together. hostsTurn is a channel rather than a
// mutex because a hosts update can wait for a person: a start that is
// interrupted while it waits for its turn gives up instead of queueing.
//
// A session calls back into the engine through Logf, from its supervisor and
// from AddForward and CancelForward, in each case while it may hold its
// forward lock (fwdMu) but never its state lock. The callback (serverLog)
// takes mu, reads the session's status and forward states and publishes. It
// starts no process and never calls AddForward or CancelForward, so it never
// holds up the session. The engine in turn never calls a session method that
// runs ssh while holding mu. So the only orders that exist are fwdMu -> mu ->
// session state lock, and they cannot deadlock.
//
// A project whose start waits for its server is started, once the session
// connects, by a goroutine of its own (resumeStart) that serverLog hands the
// start to under mu: the start takes the project's op, which serverLog must
// never wait for. It runs only while the project still waits, which StopProject
// clears under mu, so a stop never races it into starting. StopProject also
// takes that op under mu when the project waits, with TryLock, which never
// waits: so the order above still holds.
//
// Which process holds the port of a lost forward is asked by a goroutine of
// its own (lookupHolder). It holds no lock while it asks, and takes mu
// afterwards to check that the answer still applies before publishing it.
// Shutdown ends these lookups and waits for them.
//
// Passthroughs that end on their own are closed by the check loop
// (watchPassthroughs), by Apply as it drops a session, and, when serverLog
// finds a session failed for good or DisconnectServer holds one, by a
// goroutine of their own, because serverLog may run under fwdMu and
// ClosePassthrough needs it. Shutdown waits for all of them (passWork), then
// lets go of the passthroughs that are left.
//
// The proxy's gates (see gate.go) are set under mu, as a leaf lock. A
// forward that goes down or comes back changes only its gate: the proxy is
// not reloaded.
//
// The Docker networks are asked for the same way, with no lock held: by a
// start, before it publishes, and by the refresh loop (refreshDocker). An
// answer that changes them is applied under applyMu then mu, like a site
// change, and dropped if the loop was stopped meanwhile. Shutdown waits for
// the loop.
type Engine struct {
	opts  Options
	bus   *Bus
	proxy *proxy.Proxy

	connectWait time.Duration // how long a start waits for its server
	// holderOf names the process listening on a local TCP port, or returns ""
	// when it cannot tell or ctx ends first. Tests replace it.
	holderOf func(ctx context.Context, port int) string
	// listen and listenPacket are netbind.Listen and netbind.ListenPacket
	// (exclusive binds on Windows), which probePort binds the proxy's ports
	// with. Tests replace them.
	listen       func(network, addr string) (net.Listener, error)
	listenPacket func(network, addr string) (net.PacketConn, error)
	// freePort is transport.FreePort, which picks the local port of a web
	// forward, and of a passthrough whose own port is taken. Tests replace
	// it.
	freePort func() (int, error)
	// applySites gives the proxy the set of sites that includes a project
	// being started. It is the proxy's Apply; tests wrap it.
	applySites func(sites []proxy.Site) error
	// refreshSites gives the proxy the sites again when the Docker networks
	// change, unless another engine has taken the proxy over. Tests wrap it.
	refreshSites func(sites []proxy.Site) error
	// setNetwork gives the proxy its network options, for its next apply.
	// It is the proxy's SetNetwork, called under mu; tests wrap it.
	setNetwork func(n *proxy.NetworkOptions)
	// netOpts are the network options the proxy has last been given, nil
	// while the core is not networked, and netState what NetworkState
	// says. Both are guarded by mu.
	netOpts  *proxy.NetworkOptions
	netState NetworkState
	// dnsTokens are every DNS token the proxy has been given, which
	// errors and log lines never show. Guarded by mu.
	dnsTokens map[string]bool
	// ctx ends at Shutdown; the lookups started for lost forwards run under
	// it and are counted in lookups.
	ctx     context.Context
	stop    context.CancelFunc
	lookups sync.WaitGroup
	// dockerLoops counts the Docker refresh loops, which run under ctx too.
	dockerLoops sync.WaitGroup
	// starts counts the project starts Apply has begun, and those of
	// projects that waited for their server (resumeStart). Shutdown waits
	// for them; each returns at once when it finds the engine closed.
	starts sync.WaitGroup

	// releaseInstance lets go of the run directory's instance lock, which
	// Start takes and Shutdown releases; nil while the engine holds none.
	// lifeMu guards it.
	releaseInstance func()
	// startErr is why the last Start failed, nil when none has; mu guards
	// it. ensureSession gives it while the engine has not started.
	startErr error

	lifeMu    sync.Mutex
	hostsTurn chan struct{} // holds one token while a hosts update runs
	applyMu   sync.Mutex

	mu sync.Mutex
	// The configuration and what is derived from it. Apply replaces all of
	// them together, under mu; a *config.Config is never changed once it is
	// here, so a copy of the pointer taken under mu can be read without it.
	cfg     *config.Config
	order   []string               // project names in config order, without duplicates
	runs    map[string]*projectRun // one per name in order
	byAlias map[string]string      // alias -> project name
	// hostNames are the names the hosts file is asked to hold, before DNS
	// filtering: config.HostsFileNames of cfg.
	hostNames []string

	started bool
	closed  bool
	// webPort is the port Nearhost's page is served on, 0 when there is none:
	// the option was 0, or the port was taken at Start.
	webPort int
	lookup  uint64 // number of the last holder lookup started
	servers map[string]*serverConn
	// held names the servers disconnected on purpose, so nothing starts
	// their sessions behind the user's back. It is kept by name, not on the
	// session, so a reload that replaces the session keeps it.
	held  map[string]bool
	ports map[int]string // local port held by a forward -> project name or passthroughOwner
	// restarting names the servers whose session ReconnectServer is ending
	// on purpose: their sites dial nothing until the session has stopped.
	restarting map[string]bool
	// relays are the [::1] listeners of loopback forwards, by port; they
	// go when the port is released.
	relays map[int]net.Listener
	// docker is what is known of the local Docker networks, shared by every
	// project that opts in, as they share the machine's Docker.
	docker dockerState
	// passthroughs are the temporary passthroughs that are open, by id.
	passthroughs map[string]*passthrough
	// now is the clock; tests replace it.
	now func() time.Time
	// beforeForward, when set, runs in OpenPassthrough after the local port
	// is claimed and before it is forwarded. Tests use it to hold an open.
	beforeForward func(id string)
	// beforeWaiting, when set, runs in a start whose server did not connect
	// in time, after the wait and before the start records that it waits,
	// with the start's context. Tests use it to stop the project there.
	beforeWaiting func(ctx context.Context, name string)
	// startQueued, when set, runs in a start that was not refused as busy,
	// just before it takes the project's op. stopHeld, when set, runs in
	// StopProject once it holds op, before the teardown. Tests use them to
	// order a start after a stop.
	startQueued func(name string)
	stopHeld    func(name string)
	// afterClose, when set, runs in ClosePassthrough once the record is gone
	// and mu is released, before the close is published. Tests use it to
	// open the same id again there.
	afterClose func(id string)
	// probePass checks that something answers on the local port of a
	// passthrough, at host. Tests replace it.
	probePass func(ctx context.Context, host string, local int) bool
	// passEvery is how often the loop checks the passthroughs:
	// passCheckEvery, unless a test that runs the checks itself stops it.
	passEvery time.Duration
	// passWork counts the passthrough check loop and the closes run in the
	// background. Shutdown waits for them.
	passWork sync.WaitGroup
	// passOps counts the OpenPassthrough and ClosePassthrough calls under
	// way. Each is added under mu while closed is not set, so Shutdown,
	// which sets it first, waits for every one before it lets go of the
	// passthroughs.
	passOps sync.WaitGroup
}

// New creates an engine for a snapshot of cfg: later changes to cfg are not
// seen until they are given to Apply. Call Start before starting projects.
func New(cfg *config.Config, opts Options) *Engine {
	bus := NewBus()
	// The proxy's own warnings, as a CA folder that cannot be made
	// private, are events like the engine's.
	proxyReports := report.SinkFunc(func(m *report.Message) { bus.Publish(Event{Message: m.Title, Report: m}) })
	e := &Engine{
		opts:         opts,
		webPort:      opts.WebPort,
		bus:          bus,
		connectWait:  30 * time.Second,
		holderOf:     PortHolder,
		listen:       netbind.Listen,
		listenPacket: netbind.ListenPacket,
		freePort:     transport.FreePort,
		hostsTurn:    make(chan struct{}, 1),
		servers:      map[string]*serverConn{},
		held:         map[string]bool{},
		restarting:   map[string]bool{},
		ports:        map[int]string{},
		relays:       map[int]net.Listener{},
		passthroughs: map[string]*passthrough{},
		now:          time.Now,
		probePass:    probePassthroughPort,
		passEvery:    passCheckEvery,
	}
	snapshot := cloneConfig(cfg)
	e.netOpts, e.netState = e.networkFor(snapshot, opts.WebPort)
	e.rememberTokenLocked(e.netOpts)
	e.proxy = proxy.New(proxy.Options{StorageRoot: opts.StorageRoot, HTTPSPort: opts.HTTPSPort, HTTPPort: opts.HTTPPort, WebPort: opts.WebPort,
		Capture: opts.Capture, Version: opts.Version, HomeWithNoSites: true, Reports: proxyReports, Network: e.netOpts})
	e.setNetwork = e.proxy.SetNetwork
	e.applySites = e.proxy.Apply
	e.refreshSites = func(sites []proxy.Site) error {
		_, err := e.proxy.ApplyIfRunning(sites)
		return err
	}
	e.docker.source = &dockernet.Source{Logf: e.logDocker}
	e.ctx, e.stop = context.WithCancel(context.Background())
	e.setConfigLocked(snapshot, nil)
	return e
}

// setConfigLocked makes next the engine's configuration. A project keeps its
// run unless its name is in replace; a project new to the engine, or in
// replace, gets a fresh stopped one. A run that is left out is marked gone.
func (e *Engine) setConfigLocked(next *config.Config, replace map[string]bool) {
	runs := map[string]*projectRun{}
	byAlias := map[string]string{}
	var order []string
	for _, p := range next.Projects {
		if _, dup := runs[p.Name]; dup {
			continue // like config.Project, the first of a name wins
		}
		order = append(order, p.Name)
		run := e.runs[p.Name]
		if run == nil || replace[p.Name] {
			run = &projectRun{name: p.Name, alias: p.Alias, server: p.Server, state: StateStopped, announced: StateStopped}
		}
		runs[p.Name] = run
		if _, taken := byAlias[p.Alias]; !taken {
			byAlias[p.Alias] = p.Name
		}
	}
	for name, run := range e.runs {
		if runs[name] != run {
			run.gone = true
		}
	}
	e.cfg, e.order, e.runs, e.byAlias, e.hostNames = next, order, runs, byAlias, next.HostsFileNames()
}

// cloneConfig copies every top-level field of cfg, deep enough that the copy
// shares no slice or pointer with it. The core reports its configuration to
// its clients from such a copy, so a field left out here never reaches them.
func cloneConfig(cfg *config.Config) *config.Config {
	out := &config.Config{}
	if cfg == nil {
		return out
	}
	out.Servers = append([]config.Server(nil), cfg.Servers...)
	out.Projects = append([]config.Project(nil), cfg.Projects...)
	for i := range out.Projects {
		out.Projects[i].Routes = cloneRoutes(out.Projects[i].Routes)
		out.Projects[i].Nearhostrc = out.Projects[i].Nearhostrc.Clone()
	}
	out.Registries = append([]config.Registry(nil), cfg.Registries...)
	out.Presets = append([]config.PresetRef(nil), cfg.Presets...)
	out.RegistryPrompt = cloneBool(cfg.RegistryPrompt)
	out.Notifications = cloneBool(cfg.Notifications)
	out.KeepRunning = cloneBool(cfg.KeepRunning)
	if n := cfg.Network; n != nil {
		c := *n
		c.Enabled = cloneBool(n.Enabled)
		c.OpenLocally = cloneBool(n.OpenLocally)
		c.Allow = append([]string(nil), n.Allow...)
		if n.ACME != nil {
			a := *n.ACME
			c.ACME = &a
		}
		out.Network = &c
	}
	return out
}

// cloneBool copies an optional setting, so the copy shares nothing with the
// original. Absent stays absent.
func cloneBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

// cloneRoutes copies routes along with their hosts, so a copy of the
// configuration shares no slices with the original.
func cloneRoutes(routes []config.Route) []config.Route {
	if routes == nil {
		return nil
	}
	out := make([]config.Route, len(routes))
	for i, r := range routes {
		out[i] = r
		out[i].Hosts = append([]string(nil), r.Hosts...)
		if r.Hosts == nil {
			out[i].Hosts = nil
		}
	}
	return out
}

// Events returns the event bus.
func (e *Engine) Events() *Bus { return e.bus }

// WebPort returns the port Nearhost's page is served on, or 0 when there is
// none: the option was 0, or the port was taken when the engine started.
func (e *Engine) WebPort() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.webPort
}

// StorageRoot is where the proxy stores the local CA.
func (e *Engine) StorageRoot() string { return e.opts.StorageRoot }

// HTTPPort is the port the proxy serves plain HTTP on: 80 when the option
// is 0.
func (e *Engine) HTTPPort() int {
	if e.opts.HTTPPort == 0 {
		return 80
	}
	return e.opts.HTTPPort
}

// errNoPage is PageURL's error when Nearhost's page was not asked for: the
// web port option is 0.
var errNoPage = errors.New("Nearhost's page isn't served: --web-port is 0")

// PageURL returns the base URL of Nearhost's page, which documents are
// given out below: https://nearhost.localhost:<web port>, the only host the
// page gives its cookie at. The page answers at localhost on the web port
// too, without the cookie; localhost on the HTTPS port belongs to projects.
// With no web port, it returns errNoPage when the option was 0, and
// otherwise an error naming the port that was taken when the engine
// started.
func (e *Engine) PageURL() (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.webPort == 0 {
		if port := e.opts.WebPort; port != 0 {
			return "", fmt.Errorf("Nearhost's page isn't served: port %d wasn't available when Nearhost started", port)
		}
		return "", errNoPage
	}
	return fmt.Sprintf("https://%s:%d", hostname.PageHost, e.webPort), nil
}

// Config returns a copy of the engine's configuration.
func (e *Engine) Config() *config.Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneConfig(e.cfg)
}

// Start prepares the engine: it creates the run directory, checks that the
// proxy's HTTPS and HTTP ports, and any page port, can be bound (the HTTPS
// port on UDP as well), takes the run directory's instance lock, which it
// holds until Shutdown, and loads the proxy with no sites, which creates the
// local CA and listens on every port to serve Nearhost's own page at
// localhost. If the HTTPS or HTTP port is taken it returns an error naming
// the port, and if another engine holds the run directory it says so; either
// way the engine stays unstarted and Start can be called again. A
// taken page port only publishes an event, and the proxy runs without the
// page. Starting a started engine does nothing.
func (e *Engine) Start(ctx context.Context) (err error) {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	defer func() {
		e.mu.Lock()
		if !e.started {
			e.startErr = err
		}
		e.mu.Unlock()
	}()
	e.mu.Lock()
	started, closed := e.started, e.closed
	e.mu.Unlock()
	if closed {
		return errShutDown
	}
	if started {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := differentProxyPorts(e.opts.HTTPSPort, e.opts.HTTPPort, e.opts.WebPort); err != nil {
		return err
	}
	if e.opts.RunDir != "" {
		if err := os.MkdirAll(e.opts.RunDir, 0o700); err != nil {
			return RunDirProblem(err)
		}
	}
	// Name the program in the way, which Caddy's own error does not.
	if err := e.probePort(ctx, "HTTPS", e.opts.HTTPSPort, 443, netbind.ServeAddrs); err != nil {
		return err
	}
	if err := e.probePort(ctx, "HTTP", e.opts.HTTPPort, 80, netbind.ServeAddrs); err != nil {
		return err
	}
	// After the probes, so a second Nearhost on the same ports says which
	// program holds them, as it always has.
	if err := e.lockRunDir(); err != nil {
		return err
	}
	// Fix the ssh this run uses now, before anything starts one. One that
	// is not found is reported when an ssh first runs, as it always was.
	if e.opts.SSHPath == "" {
		transport.FindSSH()
	}
	// From here the run directory, and any master socket left in it, is
	// this engine's alone. A master left by a run that was killed still
	// holds its forwards, and nothing else ends one for a server since
	// disabled or removed.
	for _, err := range transport.EndStaleMasters(ctx, e.opts.RunDir, e.opts.SSHPath, e.opts.SSHEnv) {
		e.bus.Publish(Event{Message: err.Error(), Report: report.Warnf(report.SSHStaleMaster, "%s", err).Wrap(err)})
	}

	// A taken page port costs only the page, not the proxy. A Start that
	// failed after dropping it tries the port again.
	e.proxy.SetWebPort(e.opts.WebPort)
	e.mu.Lock()
	e.webPort = e.opts.WebPort
	e.mu.Unlock()
	if port := e.opts.WebPort; port != 0 {
		if err := e.probePort(ctx, pageWhat, port, 0, netbind.PageAddrs); err != nil {
			e.proxy.SetWebPort(0)
			e.mu.Lock()
			e.webPort = 0
			e.mu.Unlock()
			reason := "is not available"
			var pe *portError
			if errors.As(err, &pe) {
				reason = pe.reason()
			}
			msg := fmt.Sprintf("port %d %s; serving without Nearhost's page (pass --web-port to choose another)", port, reason)
			warning := portProblem(msg, pageWhat, port, err, "")
			if pe != nil {
				warning = portProblem(msg, pageWhat, port, pe.err, strings.TrimPrefix(pe.heldBy, " by "))
			}
			warning.Level = report.Warning
			e.bus.Publish(Event{Message: msg, Report: warning})
		}
	}
	proxy.SetSink(proxy.LogFunc(e.proxyLog))
	e.applyMu.Lock()
	// The network options follow the page: without it the core does not
	// listen on the network.
	_, _, _ = e.updateNetwork()
	err = e.redactErr(e.proxy.Apply(nil))
	e.applyMu.Unlock()
	if err != nil {
		proxy.SetSink(nil)
		e.unlockRunDir()
		return fmt.Errorf("start proxy: %w", err)
	}
	e.mu.Lock()
	e.started = true
	e.mu.Unlock()
	e.passWork.Add(1) // under lifeMu, so before Shutdown can wait
	go e.watchPassthroughs(e.ctx)
	e.bus.Publish(Event{Message: "proxy ready"})
	return nil
}

// differentProxyPorts refuses the same port for any two of HTTPS, HTTP and
// Nearhost's page (0 standing for 443 and 80, and for no page). Each
// can be bound by itself, so the probes would pass, but the proxy cannot
// serve two of them on one port and no site could be published.
func differentProxyPorts(httpsPort, httpPort, webPort int) error {
	if httpsPort == 0 {
		httpsPort = 443
	}
	if httpPort == 0 {
		httpPort = 80
	}
	if httpsPort == httpPort {
		return fmt.Errorf("the HTTPS and HTTP ports must differ (both are %d)", httpPort)
	}
	if webPort == httpsPort || webPort == httpPort {
		//lint:ignore ST1005 the message starts with the name Nearhost.
		return fmt.Errorf("Nearhost's page port must differ from the HTTPS and HTTP ports (it is %d)", webPort)
	}
	return nil
}

// portError is a port the proxy cannot listen on.
type portError struct {
	what string // "HTTPS", "HTTP" or "Nearhost's page"
	port int
	udp  bool // on UDP, for HTTP/3, rather than TCP
	// heldBy names the program holding a TCP port, as Engine.heldBy does:
	// " by node (pid 4242)", or "" when it is not known.
	heldBy string
	err    error
}

// reason says why the port is not available: "needs permission to bind" when
// the user may not bind it, or else that it is in use, by whom when known.
func (e *portError) reason() string {
	switch {
	case errors.Is(e.err, fs.ErrPermission):
		return "needs permission to bind"
	case e.udp:
		return "is not available"
	}
	return "is in use" + e.heldBy
}

// Error says which port is not available, and why.
func (e *portError) Error() string {
	if e.udp {
		return fmt.Sprintf("%s port %d (UDP, for HTTP/3) %s: %v", e.what, e.port, e.reason(), e.err)
	}
	return fmt.Sprintf("%s port %d %s: %v", e.what, e.port, e.reason(), e.err)
}

// Report is the message for the port: port.needs-permission or
// port.in-use, with the port and any holder in its data and what to do.
// Its title is the error's text, and its cause the error from binding.
func (e *portError) Report() *report.Message {
	return portProblem(e.Error(), e.what, e.port, e.err, strings.TrimPrefix(e.heldBy, " by "))
}

// Unwrap is the report message, whose cause is the error from binding the
// port, so report.As and errors.Is both see through it.
func (e *portError) Unwrap() error { return e.Report() }

// pageWhat is the portError.what of Nearhost's page.
const pageWhat = "Nearhost's page"

// goos is the operating system, which decides how a port below 1024 is
// allowed; a var so tests can pick one.
var goos = runtime.GOOS

// executable is the path of the running binary, or "" if unknown, for the
// setcap command; a var so tests can replace it.
var executable = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return exe
}

// portProblem is the message, titled title, for the port called what that
// could not be bound with the error cause: port.needs-permission when the
// user may not bind it, and port.in-use otherwise, with holder, the program
// holding it ("node (pid 4242)"), when known. Caddy can return a bind error
// as text with the errno lost, so its text says which one too.
func portProblem(title, what string, port int, cause error, holder string) *report.Message {
	denied := errors.Is(cause, fs.ErrPermission) || cause != nil && strings.Contains(cause.Error(), "permission denied")
	const ports = "pass --https-port and --http-port."
	var m *report.Message
	switch {
	case what == pageWhat:
		code := report.PortInUse
		if denied {
			code = report.PortNeedsPermission
		}
		m = report.Errorf(code, "%s", title).Then("Pass --web-port to choose another port for Nearhost's page.")
	case denied && goos == "linux":
		m = report.Errorf(report.PortNeedsPermission, "%s", title).
			Step("Give this copy of nearhost permission to use ports below 1024, such as 443 and 80:", doctor.SetcapFix(executable())).
			Then("Do not run nearhost with sudo.")
	case denied:
		m = report.Errorf(report.PortNeedsPermission, "%s", title).
			Then("Run nearhost as a user that may bind the port, or " + ports)
	default:
		m = report.Errorf(report.PortInUse, "%s", title).
			Then("Quit the program using the port, or " + ports)
	}
	m.With("port", port)
	if holder != "" {
		m.With("holder", holder)
	}
	return m.Wrap(cause)
}

// BindNotPermitted reports whether err is a port the proxy cannot listen on
// because the user may not bind it, as opposed to the port being in use.
func BindNotPermitted(err error) bool {
	var pe *portError
	return errors.As(err, &pe) && errors.Is(pe.err, fs.ErrPermission)
}

// probePort reports whether the proxy could listen on port (def when 0): on
// TCP, and for HTTPS also on UDP, where the proxy serves HTTP/3. It binds
// addrs(port), the addresses the proxy will serve the port on. A port it
// cannot bind is a *portError, which wraps EACCES or EPERM when the user may
// not bind the port. Any other failure on TCP is the port being in use, and
// names the program holding it when that can be found. So is a program that
// listens on the port on loopback, which on macOS a bind to the wildcard
// address does not see.
func (e *Engine) probePort(ctx context.Context, what string, port, def int, addrs func(int) []string) error {
	if port == 0 {
		port = def
	}
	for _, addr := range addrs(port) {
		if err := e.probeAddr(ctx, what, port, addr); err != nil {
			return err
		}
	}
	return nil
}

// probeAddr is probePort for one of the addresses the proxy serves port on.
func (e *Engine) probeAddr(ctx context.Context, what string, port int, addr string) error {
	l, err := e.listen("tcp", addr)
	if err != nil {
		pe := &portError{what: what, port: port, err: err}
		if !errors.Is(err, fs.ErrPermission) {
			pe.heldBy = e.heldBy(ctx, port)
		}
		return pe
	}
	if err := l.Close(); err != nil {
		return fmt.Errorf("%s port %d: %w", what, port, err)
	}
	// On macOS the wildcard bind succeeds beside a program on loopback,
	// which would then get the requests to every .test name. Nothing of this
	// engine listens yet: Start probes before the proxy starts. A loopback
	// address bound here needs no dial, as its bind fails against a holder.
	if isWildcard(addr) {
		if held := loopbackHeld(ctx, port); held != "" {
			err := fmt.Errorf("a server listens on %s: %w", held, syscall.EADDRINUSE)
			return &portError{what: what, port: port, heldBy: e.heldBy(ctx, port), err: err}
		}
	}
	if what != "HTTPS" {
		return nil
	}
	pc, err := e.listenPacket("udp", addr)
	if err != nil {
		return &portError{what: what, port: port, udp: true, err: err}
	}
	if err := pc.Close(); err != nil {
		return fmt.Errorf("%s port %d (UDP): %w", what, port, err)
	}
	return nil
}

// proxyLog receives the proxy's log lines; alias is empty for its own logs.
// A passthrough's access lines are dropped: it is no project, and nothing
// shows a passthrough's log. The event keeps the line in Message, as the TUI
// and core.log read Caddy's JSON, and gives clients that show it as it is
// the plain form in Plain and Caddy's level in Level.
func (e *Engine) proxyLog(alias, line string) {
	if strings.HasPrefix(alias, passthroughSiteAlias) {
		return
	}
	project := alias
	e.mu.Lock()
	if name, ok := e.byAlias[alias]; ok && alias != "" {
		project = name
	}
	e.mu.Unlock()
	line = e.redactText(line)
	e.bus.Publish(Event{Project: project, Message: line, Plain: proxy.PlainLog(line), Level: proxy.Level(line)})
}

// Shutdown stops every project, ends every SSH master and stops the proxy. If
// another engine has taken the proxy over, the proxy is left to it untouched;
// this engine still cancels its forwards and ends its SSH masters. The masters
// run outside this process's group and are ended here whether or not ctx has
// ended; ctx only bounds stopping the projects. A start in
// progress is interrupted. It attempts every step even when one
// fails and returns all failures joined. The hosts file is left as it is.
// After Shutdown the engine cannot be started again; calling Shutdown again
// does nothing.
func (e *Engine) Shutdown(ctx context.Context) error {
	e.lifeMu.Lock()
	defer e.lifeMu.Unlock()
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true // from here no project start gets past its first check
	started := e.started
	// Interrupt every start now rather than one by one as the projects are
	// stopped below, so that none goes on to a hosts update (and a password
	// prompt) in the meantime.
	for _, run := range e.runs {
		if run.cancel != nil {
			run.cancel()
		}
	}
	order := e.order
	e.mu.Unlock()
	e.stop() // no holder lookup begins once closed is set; end the running ones

	var errs []error
	for _, name := range order {
		if err := e.StopProject(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	e.starts.Wait() // starts Apply began: each finds the engine closed
	// Every start has returned and none can begin; ensureSession creates and
	// starts nothing once closed is set.
	e.mu.Lock()
	conns := make([]*serverConn, 0, len(e.servers))
	for _, c := range e.servers {
		conns = append(conns, c)
	}
	e.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.stop()
		}()
	}
	wg.Wait()
	// The check loop has seen e.ctx end, and the closes begun in the
	// background find their sessions gone. Whatever passthroughs are left
	// have nothing to carry them.
	e.passWork.Wait()
	// The opens and closes under way end too: with the sessions stopped,
	// any forward or cancel left to them fails or only forgets the forward.
	e.passOps.Wait()
	e.releasePassthroughs()
	// A forward whose cancel failed kept its port, and its relay with it;
	// with the sessions gone, nothing is left for either to serve.
	e.mu.Lock()
	for port, l := range e.relays {
		_ = l.Close()
		delete(e.relays, port)
	}
	e.mu.Unlock()
	e.lookups.Wait()
	// The last site that opted in is gone, which ends the refresh loop, and
	// e.stop ended it in any case.
	e.dockerLoops.Wait()
	// Caddy and its log sink are process-global. If another engine has taken
	// the proxy over since Start, both are that engine's now: leave them.
	if started && e.proxy.Running() {
		e.applyMu.Lock()
		err := e.proxy.Stop()
		e.applyMu.Unlock()
		if err != nil {
			errs = append(errs, fmt.Errorf("stop proxy: %w", err))
		}
		proxy.SetSink(nil)
		proxy.ClearCaptured()
	}
	// Every master has ended, so the run directory is free for the next.
	e.unlockRunDir()
	return errors.Join(errs...)
}

// lockRunDir takes the run directory's instance lock, unless the
// engine holds it already or has no run directory. Another engine holding it
// is the alreadyRunning message. lifeMu must be held.
func (e *Engine) lockRunDir() error {
	if e.releaseInstance != nil || e.opts.RunDir == "" {
		return nil
	}
	release, err := lockInstance(e.opts.RunDir)
	if err != nil {
		return err
	}
	e.releaseInstance = release
	return nil
}

// unlockRunDir releases the instance lock if the engine holds it.
// lifeMu must be held.
func (e *Engine) unlockRunDir() {
	if e.releaseInstance != nil {
		e.releaseInstance()
		e.releaseInstance = nil
	}
}

// Sites lists the sites published to the proxy, in config order.
func (e *Engine) Sites() []proxy.Site {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sitesLocked(nil)
}

// sitesLocked lists the published sites, one per web route of each project,
// leaving out those of skip. A remote project's site is Forwarded: the
// proxy's gate decides each request (see gate.go).
func (e *Engine) sitesLocked(skip *projectRun) []proxy.Site {
	sites, _ := e.sitesAndPassthroughHostsLocked(skip)
	return sites
}

// sitesAndPassthroughHostsLocked is sitesLocked, and the network name of each
// open passthrough that has one, by passthrough id. The names are worked out
// after the projects', so a project's hosts, generated names and reserved
// names win.
func (e *Engine) sitesAndPassthroughHostsLocked(skip *projectRun) ([]proxy.Site, map[string]string) {
	var sites []proxy.Site
	// On a networked core, a project with no host under the network domain
	// is served there too, each web route at a generated name no published
	// site has (see generatedHostsLocked).
	taken := map[string]bool{}
	if e.netOpts != nil {
		for _, name := range e.order {
			if run := e.runs[name]; run != skip && run.site {
				for _, w := range run.web {
					for _, h := range w.Hosts {
						taken[strings.ToLower(h)] = true
					}
				}
			}
		}
	}
	var published []*projectRun
	for _, name := range e.order {
		if run := e.runs[name]; run != skip && run.site {
			published = append(published, run)
		}
	}
	generatedOf := e.generatedHostsLocked(published, taken)
	for _, run := range published {
		// A forward listens on 127.0.0.1 exactly. A local dev server may
		// listen on either loopback family (Vite's default host gives ::1
		// only), so the proxy dials it by name and tries both.
		host := "127.0.0.1"
		if run.server == config.LocalServer {
			host = "localhost"
		}
		// The page a browser gets while the app does not answer names its
		// server, or none for this machine.
		server := run.server
		if server == config.LocalServer {
			server = ""
		}
		var clients []string
		if run.docker {
			clients = e.dockerClientsLocked()
		}
		generated := generatedOf[run]
		for i, w := range run.web {
			hosts := w.Hosts
			if i < len(generated) && generated[i] != "" {
				hosts = append(slices.Clone(w.Hosts), generated[i])
			}
			sites = append(sites, proxy.Site{
				Alias: run.alias, Hosts: hosts, Upstream: fmt.Sprintf("%s:%d", host, run.webLocals[i]), Clients: slices.Clone(clients),
				Forwarded: server != "", Project: run.name, Port: w.Port, Server: server,
			})
		}
	}
	// A passthrough's site is not Forwarded: the project forward gate does
	// not know passthroughs, and a dropped forward answers as any dead
	// upstream does. Like every site of a networked core it is behind the
	// proxy's device guard.
	var hosts map[string]string
	if e.netOpts != nil {
		reserved := e.reservedHostsLocked(strings.ToLower(e.netOpts.Domain))
		// A configured project's own hosts are kept for it too, running or
		// not.
		if e.cfg != nil {
			for _, pr := range e.cfg.Projects {
				for _, w := range pr.Web() {
					for _, h := range w.Hosts {
						reserved[strings.ToLower(h)] = true
					}
				}
			}
		}
		// owners is the passthrough that publishes each name. Another of the
		// same server and port, which a second session may ask for, shares
		// the name without a site of its own; the oldest serves it, and when
		// it closes the next oldest takes over.
		owners := map[string]*passthrough{}
		for _, p := range e.openPassthroughsLocked() {
			host := e.passthroughHostLocked(p)
			if host == "" {
				continue
			}
			if o := owners[host]; o != nil {
				if o.Server == p.Server && o.Remote == p.Remote {
					if hosts == nil {
						hosts = map[string]string{}
					}
					hosts[p.ID] = host
				}
				continue
			}
			// A name a published site or a project holds is not taken.
			if taken[host] || reserved[host] {
				continue
			}
			taken[host] = true
			owners[host] = p
			if hosts == nil {
				hosts = map[string]string{}
			}
			hosts[p.ID] = host
			project := p.Label
			if project == "" {
				project = fmt.Sprintf("port %d", p.Remote)
			}
			// A forward listens on 127.0.0.1 exactly; this machine's own port
			// may be on either loopback family, so it is dialled by name.
			upstream, server := "127.0.0.1", p.Server
			if p.sess == nil {
				upstream, server = "localhost", ""
			}
			sites = append(sites, proxy.Site{
				Alias: passthroughSiteAlias + p.ID, Hosts: []string{host}, Upstream: fmt.Sprintf("%s:%d", upstream, p.Local),
				Project: project, Port: p.Remote, Server: server,
			})
		}
	}
	return sites, hosts
}

// Status reports a project's state. A running project whose server is not
// connected is reported as degraded, with the server's last error. An unknown
// project is reported as stopped with no alias. The state is the one
// announced last: the session of a server reports every change, and the
// engine announces what follows from it, so a state Status returns has
// always been published as an event first.
func (e *Engine) Status(name string) ProjectStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	run, ok := e.runs[name]
	if !ok {
		return ProjectStatus{State: StateStopped}
	}
	st, msg, problem := run.announced, run.shownMsg, run.shownProblem
	if st == "" {
		// Recorded and not announced yet: only inside a start or stop, which
		// announces before it lets go of the lock.
		st, msg, problem = e.effectiveLocked(run)
	}
	status := ProjectStatus{State: st, Message: msg, Problem: copyMessage(problem), Alias: run.alias, Pending: run.pending, Notice: run.notice}
	// Waiting goes with the state shown: while a stop tears the project
	// down, that is the one announced before it began.
	waiting := run.shownWaiting
	if run.announced == "" {
		waiting = run.waiting
	}
	if waiting {
		status.Waiting = run.server
	}
	if len(run.webLocals) > 0 {
		status.WebLocalPort = run.webLocals[0]
		status.WebLocalPorts = make(map[int]int, len(run.webLocals))
		for i, w := range run.web {
			status.WebLocalPorts[w.Port] = run.webLocals[i]
		}
	}
	return status
}

// Captured is the exchange the proxy kept under id, the nearhost_id of its
// access log line.
func (e *Engine) Captured(id string) (proxy.Exchange, bool) {
	return proxy.Captured(id)
}

// Replay sends the request the proxy kept under id again, through the
// proxy, and returns the response's status. The new exchange is logged and
// kept as usual.
func (e *Engine) Replay(ctx context.Context, id string) (int, error) {
	ex, ok := proxy.Captured(id)
	if !ok {
		return 0, errors.New("that request is no longer kept")
	}
	return proxy.Replay(ctx, ex, e.opts.StorageRoot, e.opts.HTTPSPort)
}

// RunDirProblem is the core.run-dir-failed error of a run directory that
// could not be made, err being why. Its title is the text this error has
// always had; its step says what to check: that this user can create the
// folder when permission was refused, or the folder and what is wrong with
// it otherwise.
func RunDirProblem(err error) *report.Message {
	m := report.Errorf(report.CoreRunDirFailed, "create run directory: %s", err)
	var pe *fs.PathError
	switch {
	case errors.As(err, &pe) && errors.Is(pe.Err, fs.ErrPermission):
		m.Then("Check that this user can create " + pe.Path + ".")
	case errors.As(err, &pe):
		m.Then("Fix " + pe.Path + ": " + pe.Err.Error() + ".")
	}
	return m.Wrap(err)
}
