package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nearhost/nearhost/internal/netbind"
	"github.com/nearhost/nearhost/internal/report"
)

// perProcess is a Transport that keeps no ControlMaster, for an ssh that has
// none (Windows' ssh.exe). Its link is a plain long-lived `ssh -N` per server,
// supervised as Session supervises its master; every other job runs an ssh of
// its own.
type perProcess struct {
	supervision
	SSHPath    string
	Env        []string
	Foreground bool

	lifecycle sync.Mutex // serialises Start and Stop; held while Stop waits for the supervisor
	// link is the running `ssh -N`, nil while there is none, and
	// linkStderr what it has written.
	link       *exec.Cmd
	linkStderr *sshStderr
	cancel     context.CancelFunc
	done       chan struct{}
	// live counts the long-lived ssh processes started and not yet reaped.
	live int

	// forwards are the desired forwards by forwardKey, each carried by an
	// ssh process of its own while the link is up.
	forwards map[string]*perProcessForward
	// linkCtx is the context of the link that is up, from the start of
	// the re-apply pass until the forwards are closed with it; nil
	// otherwise. It ends when the link exits.
	linkCtx context.Context
	// fwdMu serialises forward changes, the re-apply pass after the link
	// gets ready and the closing of the forwards when it exits, as
	// Session's does. It is taken before mu and held while forwards start.
	// Logf is called with it held, so a Logf callback must not call
	// AddForward or CancelForward; Status and ForwardStates are fine.
	fwdMu sync.Mutex
	// launchSlots holds a token for each forward that is starting, at most
	// maxForwardLaunches.
	launchSlots chan struct{}

	// agent is the socket forwarded for coding agents; nil for none.
	agent *AgentForward
	// prepareAgent readies ~/.nearhost on the server and returns the path
	// of the forward's socket there. Tests replace it.
	prepareAgent func(ctx context.Context, f AgentForward) (string, error)
	// listen is netbind.Listen, for the check that a forward's local port is
	// free before its ssh starts. Tests replace it.
	listen func(network, address string) (net.Listener, error)

	// winKnown is whether windows says if the server of the link being
	// made, or up, runs Windows; both are reset for each link.
	winKnown, windows bool
	// socksAddr is the address of the dynamic forward a Windows server's
	// relays go through, "" while there is none. socksCancel ends the ssh
	// that carries it, and socksDone closes once it has ended; both nil
	// when there is none.
	socksAddr   string
	socksCancel context.CancelFunc
	socksDone   chan struct{}
}

var _ Transport = (*perProcess)(nil)

// newPerProcess returns an idle per-process transport for c. Call Start to
// connect.
func newPerProcess(c Config) *perProcess {
	p := &perProcess{
		SSHPath:     c.SSHPath,
		Env:         c.Env,
		Foreground:  c.Foreground,
		forwards:    map[string]*perProcessForward{},
		launchSlots: make(chan struct{}, maxForwardLaunches),
		listen:      netbind.Listen,
	}
	p.init(c.Name, c.Host)
	p.clock = c.Clock.withDefaults()
	p.prepareAgent = func(ctx context.Context, f AgentForward) (string, error) {
		return prepareAgentWith(ctx, p.OpenSFTP, p.Name, f)
	}
	if c.Logf != nil {
		p.Logf = c.Logf
	}
	if c.Notify != nil {
		p.Notify = c.Notify
	}
	return p
}

// ConfigError is returned when the user's ssh configuration for a host sets
// options that would change every connection Nearhost makes to it, and that
// a per-process transport cannot switch off on the command line.
type ConfigError struct {
	Host    string
	Options []string
}

// Error is the report's title, then its step.
func (e *ConfigError) Error() string {
	m := e.Report()
	return m.Title + " " + m.Fix[0].Text
}

// Report is the message for the configuration, ssh.config-conflict: the
// options it sets, and where to move them.
func (e *ConfigError) Report() *report.Message {
	return report.Errorf(report.SSHConfigConflict, "%s's ssh configuration sets %s, which Nearhost can't keep out of its own connections on this system.",
		e.Host, strings.Join(e.Options, ", ")).
		Then("Move them to a Host entry Nearhost doesn't use.").
		With("host", e.Host).With("options", slices.Clone(e.Options))
}

// Unwrap is the report message, so report.As finds it.
func (e *ConfigError) Unwrap() error { return e.Report() }

// configConflicts reads `ssh -G` output for host and returns a *ConfigError
// naming the options in it that a per-process connection cannot override:
// forwards the configuration adds (ClearAllForwardings=yes would clear
// Nearhost's own -L and -R with them), ClearAllForwardings itself, and
// ForkAfterAuthentication, which would put the link in the background where
// it cannot be supervised.
func configConflicts(host, config string) error {
	var options []string
	for _, line := range strings.Split(config, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		key := strings.ToLower(fields[0])
		value := ""
		if len(fields) > 1 {
			value = strings.ToLower(fields[1])
		}
		conflict := false
		switch key {
		case "localforward", "remoteforward", "dynamicforward":
			conflict = true
		case "forkafterauthentication", "clearallforwardings":
			conflict = value == "yes"
		}
		if conflict && !slices.Contains(options, key) {
			options = append(options, key)
		}
	}
	if len(options) == 0 {
		return nil
	}
	return &ConfigError{Host: host, Options: options}
}

// Preflight has nothing to check: there is no control socket to fit.
func (p *perProcess) Preflight() error { return nil }

func (p *perProcess) command(ctx context.Context, args ...string) *exec.Cmd {
	return SSHCommand(ctx, p.SSHPath, p.Env, args...)
}

// longLived is command for an ssh that stays up: the link, and SFTP. As with
// Session.longLived, it runs in a process group of its own unless the
// transport is a foreground one.
func (p *perProcess) longLived(ctx context.Context, args ...string) *exec.Cmd {
	cmd := p.command(ctx, args...)
	if !p.Foreground {
		ownGroup(cmd)
	}
	return cmd
}

// args are the arguments of every long-lived per-process ssh: extra between
// the options that keep the user's configuration from changing its job and
// the host. With no ControlMaster, the configuration's own sharing is
// switched off, and DEBUG1 makes ssh say when it has authenticated and set
// up each forward.
func (p *perProcess) args(extra ...string) []string {
	a := []string{
		"-o", "BatchMode=yes",
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "RemoteCommand=none",
		"-o", "LogLevel=DEBUG1",
		"-o", "PermitLocalCommand=no",
		"-o", "Tunnel=no",
	}
	a = append(a, extra...)
	return append(a, "--", p.host)
}

// Check verifies that ssh can reach the host without prompting, as
// Session.Check does.
func (p *perProcess) Check(ctx context.Context) error {
	return checkHost(&p.supervision, p.command(ctx, checkArgs(p.host)...))
}

// OpenSFTP starts `ssh -s sftp` on a connection of its own. ctx bounds the
// handshake only; the subsystem lives until Close.
func (p *perProcess) OpenSFTP(ctx context.Context) (*SFTP, error) {
	cmd := p.longLived(context.Background(),
		"-o", "BatchMode=yes",
		"-o", "ControlMaster=no",
		"-o", "ControlPath=none",
		"-o", "RemoteCommand=none",
		"-o", "ClearAllForwardings=yes",
		"-s", "--", p.host, "sftp")
	return openSFTP(ctx, &p.supervision, cmd)
}

// SetAgentForward chooses the socket forwarded for coding agents. Call it
// before Start.
func (p *perProcess) SetAgentForward(f AgentForward) {
	p.mu.Lock()
	p.agent = &f
	p.mu.Unlock()
}

// Start launches the supervisor. While a supervisor is running it does
// nothing, except that one that gave up for now (auth failed, waiting
// authRetryEvery) makes one attempt at once. When none is running, Start
// launches one; while logins have been refused since the link last
// connected, it too makes one attempt before it waits.
func (p *perProcess) Start() {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cancel != nil {
		p.retryAtOnceLocked()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.cancel, p.done = cancel, done
	p.failures = 0
	go p.run(ctx, cancel, done)
}

// Stop ends the link and waits for the supervisor to exit.
func (p *perProcess) Stop() {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	p.mu.Lock()
	cancel, done := p.cancel, p.done
	p.cancel, p.done = nil, nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	// Also covers a supervisor that gave up for good (auth failed).
	if p.Status() != StatusDisconnected {
		p.setStatus(StatusDisconnected, "")
	}
}

// readConfig runs `ssh -G` for the host and returns a *ConfigError when its
// configuration sets what a per-process connection cannot override. It
// connects to nothing, so it runs in nearhost's own process group. fatal
// says whether a failure counts towards giving up: ssh that did not start
// at all does, and ssh that ran and failed does when what it said does.
// authHost is the name ssh connects to when it goes through a jump host,
// which it names when it says it has authenticated there, and "" when it
// goes straight to the host.
func (p *perProcess) readConfig(ctx context.Context) (authHost string, conflict error, fatal bool, err error) {
	cmd := p.command(ctx, "-G", "--", p.host)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := p.runSSH(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		var exit *exec.ExitError
		return "", nil, !errors.As(err, &exit) || isFatalSSHError(msg), errors.New("ssh -G: " + msg)
	}
	return configAuthHost(out.String()), configConflicts(p.host, out.String()), false, nil
}

// configAuthHost is the value of the hostname line in `ssh -G` output when
// that output sets a ProxyJump or ProxyCommand, so ssh logs in to another
// host on the way, and "" when it sets neither or has no hostname line.
func configAuthHost(config string) string {
	hostname, jumped := "", false
	for _, line := range strings.Split(config, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch strings.ToLower(fields[0]) {
		case "hostname":
			if hostname == "" && len(fields) == 2 {
				hostname = fields[1]
			}
		case "proxyjump", "proxycommand":
			if !strings.EqualFold(fields[1], "none") {
				jumped = true
			}
		}
	}
	if !jumped {
		return ""
	}
	return hostname
}

// ConfigValue is the first value of key in `ssh -G` output, with the rest of
// the line joined by single spaces, or "" when the output does not set it.
// ssh prints keys in lower case.
func ConfigValue(config, key string) string {
	for _, line := range strings.Split(config, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.EqualFold(fields[0], key) {
			return strings.Join(fields[1:], " ")
		}
	}
	return ""
}

// run supervises the link: it reads the host's configuration, launches
// `ssh -N`, marks the transport connected once ssh has authenticated and
// forwarded the agent socket and the forwards are re-applied, closes the
// forwards when the link exits, and relaunches it with backoff when it exits,
// until ctx ends or the configuration is one it cannot work with. After
// maxAuthFailures refusals since it last connected it relaunches the link
// once every authRetryEvery after each further refusal (see waitToRetry). A link that exits
// because the server refused the agent socket, or because ssh could not
// parse its forward, is relaunched at once without it, as the same attempt;
// the next full reconnect tries it again.
func (p *perProcess) run(ctx context.Context, cancel context.CancelFunc, done chan struct{}) {
	defer func() {
		// On self-exit, release the slot so a later Start can relaunch.
		// If Stop already took it, p.done differs and nothing is touched.
		p.mu.Lock()
		if p.done == done {
			p.cancel, p.done = nil, nil
		}
		p.mu.Unlock()
		cancel()
		close(done)
	}()
	backoff := p.baseBackoff
	withAgent := true
	for {
		if ctx.Err() != nil { // stopped before (re)launching the link
			p.setStatus(StatusDisconnected, "")
			return
		}
		if withAgent { // a relaunch without the agent is still connecting
			p.setStatus(StatusConnecting, "")
		}
		end, ok := p.connect(ctx, withAgent)
		if !ok {
			return // the status is set
		}
		withAgent = !end.agentRefused
		if end.agentRefused {
			continue
		}
		if end.connected {
			backoff = p.baseBackoff
		}
		// Fatal errors, and failures to start ssh at all, give up for now
		// after maxAuthFailures since the link last connected.
		retryNow := p.attemptFailed(end.msg, end.fatal, backoff)
		p.endForwards() // after the status has left connected
		if !p.waitToRetry(ctx, retryNow, &backoff) {
			p.setStatus(StatusDisconnected, "")
			return
		}
	}
}

// linkEnd is how one launch of the link ended.
type linkEnd struct {
	// connected is whether the link had connected.
	connected bool
	// msg says why the link exited, and fatal whether that counts towards
	// giving up.
	msg   string
	fatal bool
	// agentRefused is whether the link exited, before it connected,
	// because the server refused the agent socket's forward or ssh could
	// not parse it.
	agentRefused bool
}

// connect makes one attempt: it reads the configuration, readies the agent
// socket on the server when withAgent is set, then runs the link until it
// exits. ok is false when the supervisor is to stop, with the final status
// set.
func (p *perProcess) connect(ctx context.Context, withAgent bool) (end linkEnd, ok bool) {
	authHost, conflict, fatal, err := p.readConfig(ctx)
	if ctx.Err() != nil {
		p.setStatus(StatusDisconnected, "")
		return linkEnd{}, false
	}
	if err != nil {
		return linkEnd{msg: err.Error(), fatal: fatal}, true
	}
	if conflict != nil {
		m, _ := report.As(conflict)
		p.giveUpWith(conflict.Error(), m)
		return linkEnd{}, false
	}

	p.mu.Lock()
	p.winKnown, p.windows = false, false
	p.mu.Unlock()
	args := []string{"-N"}
	var ag agentLink
	if withAgent {
		ag = p.readyAgent(ctx)
		if ctx.Err() != nil {
			p.setStatus(StatusDisconnected, "")
			return linkEnd{}, false
		}
		if ag.remote != "" {
			args = append(args, "-R", ag.remote+":"+ag.local)
		}
	}
	remote := ag.remote

	stderr := newSSHStderr(remote, authHost)
	link, err := p.startProc(p.args(args...), stderr)
	if err != nil {
		return linkEnd{msg: "start ssh: " + err.Error(), fatal: true}, true
	}
	p.mu.Lock()
	p.link, p.linkStderr = link.cmd, stderr
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.link, p.linkStderr = nil, nil
		written := p.agentAddr != ""
		p.agentPath, p.agentAddr = "", "" // the server drops it with the link
		p.mu.Unlock()
		if written {
			p.removeAgentAddr(ag.addrPath)
		}
	}()

	// The link has connectTimeout to get ready. With the agent socket to
	// forward, it has connectTimeout to authenticate, then as long again
	// for the server to answer the forward; a server that never does
	// counts as one that refused.
	timeout := time.NewTimer(p.connectTimeout)
	defer timeout.Stop()
	var authenticated <-chan struct{}
	if remote != "" {
		authenticated = stderr.authenticated
	}
	answering := false
wait:
	for {
		select {
		case <-ctx.Done():
			link.stop()
			p.setStatus(StatusDisconnected, "")
			return linkEnd{}, false
		case <-authenticated:
			authenticated = nil
			answering = true
			timeout.Reset(p.connectTimeout)
		case <-timeout.C:
			link.stop()
			if answering {
				p.setForwardErr(ag, fmt.Errorf("the server never answered the forward of %s", remote), AgentRefused)
				return linkEnd{agentRefused: true}, true
			}
			// The link is alive but never got ready. Kill it and retry.
			p.Logf("%s: connect timed out after %s", p.Name, p.connectTimeout)
			return linkEnd{msg: "connect timed out"}, true
		case <-stderr.ready:
			end.connected = true
			stderr.ForgetFatal()
			agentAt := remote
			switch {
			case ag.addrPath != "":
				agentAt = p.agentAddrReady(ctx, ag, stderr.AllocatedPort())
			case remote != "":
				p.mu.Lock()
				p.agentPath, p.agentErr, p.agentProblem, p.agentAddr = remote, "", AgentOK, ""
				p.mu.Unlock()
			}
			if !p.linkUp(ctx, link, agentAt) {
				return end, false
			}
			break wait
		case <-link.exited:
			break wait
		}
	}

	<-link.drained // why the link exited is in what it wrote last
	if refusal := stderr.Refusal(); refusal != "" && !end.connected {
		err := fmt.Errorf("the server refused to forward %s: %s", remote, refusal)
		problem := AgentRefused
		if ag.addrPath == "" && len(remote) > maxRemoteSocket {
			problem = AgentTooLong
			err = errSocketTooLong(remote)
		}
		p.setForwardErr(ag, err, problem)
		return linkEnd{agentRefused: true}, true
	}
	// ssh rejects a -R it cannot parse before it connects: a local socket
	// path holding a colon, as a Windows path does. That is no fault of
	// the server, and the link goes on without the agent socket.
	if bad := stderr.BadSpec(); bad != "" && !end.connected {
		p.setAgentErr(fmt.Errorf("ssh cannot forward %s: %s", remote, bad), AgentNotReady)
		return linkEnd{agentRefused: true}, true
	}
	end.msg, end.fatal = stderr.ExitMessage()
	return end, true
}

// linkUp runs while the link that has just got ready stays up: it
// re-applies the forwards, reports the transport connected, and waits for
// the link to exit. It reports false when ctx ended first, with the link
// stopped, the status set and the forwards closed. Otherwise the caller
// closes the forwards, once the status says why the link went.
func (p *perProcess) linkUp(ctx context.Context, link *sshProc, remote string) bool {
	linkCtx, cancelLink := context.WithCancel(ctx)
	defer cancelLink()
	go func() {
		select {
		case <-link.exited:
			cancelLink()
		case <-linkCtx.Done():
		}
	}()
	if p.markConnected(linkCtx) {
		if remote != "" {
			p.Logf("%s: agents reach nearhost at %s", p.Name, remote)
		}
		select {
		case <-ctx.Done():
		case <-link.exited:
			// The forwards are carried no more: say so before the caller
			// reads why, which may wait on a child holding the link's
			// stderr.
			p.dropped()
		}
	}
	if ctx.Err() != nil {
		link.stop()
		p.setStatus(StatusDisconnected, "")
		p.endForwards()
		return false
	}
	return true
}

// agentLink is the agent forward of the link about to launch: -R
// remote:local. On a Windows server remote is a port the server picks,
// addrPath the file in ~/.nearhost its address goes in, and token what
// goes beside it.
type agentLink struct {
	remote, local, addrPath string
	// token is written beside addrPath with the address.
	token string
}

// readyAgent readies the agent socket on the server for the link about to
// launch, and returns its path there and the local socket it reaches, or
// none when the link is to forward none: there is no agent forward, the
// server is this machine, or readying failed, which Health then says. A
// server whose software says it runs Windows is readied for a forward from
// a loopback port instead. Unlike a ControlMaster session's, the check
// asks no shell: the link has no master to run it over, and a server whose
// software says nothing is taken to be POSIX.
func (p *perProcess) readyAgent(ctx context.Context) agentLink {
	p.mu.Lock()
	f := p.agent
	p.mu.Unlock()
	if f == nil {
		return agentLink{}
	}
	if f.Loopback != nil {
		windows := p.serverWindows(ctx)
		if ctx.Err() != nil {
			return agentLink{}
		}
		if windows {
			return p.readyLoopback(ctx, *f)
		}
	}
	remote, err := p.prepareAgent(ctx, *f)
	if ctx.Err() != nil {
		return agentLink{} // stopping: what this pass found says nothing
	}
	if errors.Is(err, ErrThisMachine) {
		p.mu.Lock()
		p.agentPath, p.agentErr, p.agentProblem, p.agentAddr = "", "", AgentOK, ""
		p.mu.Unlock()
		p.Logf("%s: agents here reach nearhost on this machine's own socket", p.Name)
		return agentLink{}
	}
	if err != nil {
		p.setAgentErr(err, AgentNotReady)
		return agentLink{}
	}
	return agentLink{remote: remote, local: f.Local}
}

// readyLoopback readies ~/.nearhost on a Windows server for a forward
// from a loopback port there to f's loopback listener here.
func (p *perProcess) readyLoopback(ctx context.Context, f AgentForward) agentLink {
	local, token, err := f.Loopback()
	if err != nil {
		p.setLoopbackErr(fmt.Errorf("listen for agents on a loopback port: %w", err), AgentNotReady)
		return agentLink{}
	}
	addrPath, err := prepareAddrWith(ctx, p.OpenSFTP, p.Name, f)
	if ctx.Err() != nil {
		return agentLink{}
	}
	if errors.Is(err, ErrThisMachine) {
		p.mu.Lock()
		p.agentPath, p.agentErr, p.agentProblem, p.agentAddr = "", "", AgentOK, ""
		p.agentLoopback = false
		p.mu.Unlock()
		p.Logf("%s: agents here reach nearhost on this machine's own socket", p.Name)
		return agentLink{}
	}
	if err != nil {
		p.setLoopbackErr(err, AgentNotReady)
		return agentLink{}
	}
	return agentLink{remote: loopbackListen, local: local, addrPath: addrPath, token: token}
}

// agentAddrReady writes the address of the port a Windows server picked
// for ag's forward, which the link has just set up, in ag.addrPath there,
// and returns it; or "", with Health saying why, when it could not be.
func (p *perProcess) agentAddrReady(ctx context.Context, ag agentLink, port int) string {
	if port <= 0 || port > 65535 {
		p.setLoopbackErr(fmt.Errorf("the server forwarded a loopback port but did not say which"), AgentRefused)
		return ""
	}
	addr := "127.0.0.1:" + strconv.Itoa(port)
	if err := writeAddrWith(ctx, p.OpenSFTP, ag.addrPath, addr, ag.token); err != nil {
		if ctx.Err() == nil {
			p.setLoopbackErr(err, AgentNotReady)
		}
		return ""
	}
	p.mu.Lock()
	p.agentPath, p.agentErr, p.agentProblem, p.agentAddr = ag.addrPath, "", AgentOK, addr
	p.mu.Unlock()
	return addr + ", written in " + ag.addrPath
}

// removeAgentAddrWait bounds removeAgentAddr, so a server that cannot be
// reached holds up a stop or the next connect only that long.
const removeAgentAddrWait = 5 * time.Second

// removeAgentAddr removes the .addr, and the .token beside it, that the
// link that has just ended left on a Windows server, so no agent sends the
// token to a port that is now nobody's, or another account's. It is best
// effort, over a connection of its own: the link has gone, and with a
// server that cannot be reached the next connect replaces both files
// anyway, and the token they held is refused from then on.
func (p *perProcess) removeAgentAddr(addrPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), removeAgentAddrWait)
	defer cancel()
	if err := removeAddrWith(ctx, p.OpenSFTP, addrPath); err != nil {
		p.Logf("%s: %v", p.Name, err)
	}
}

// setAgentErr notes and logs why agents on the server cannot reach
// nearhost.
func (p *perProcess) setAgentErr(err error, problem AgentProblem) {
	p.noteAgentErr(err, problem, false)
}

// setLoopbackErr is setAgentErr for the forward from a loopback port of a
// Windows server.
func (p *perProcess) setLoopbackErr(err error, problem AgentProblem) {
	p.noteAgentErr(err, problem, true)
}

// setForwardErr is setAgentErr for ag, the forward the link carried.
func (p *perProcess) setForwardErr(ag agentLink, err error, problem AgentProblem) {
	p.noteAgentErr(err, problem, ag.addrPath != "")
}

// noteAgentErr notes and logs err, about the loopback forward or not.
func (p *perProcess) noteAgentErr(err error, problem AgentProblem, loopback bool) {
	p.mu.Lock()
	p.agentPath, p.agentErr, p.agentProblem, p.agentAddr = "", err.Error(), problem, ""
	p.agentLoopback = loopback
	p.mu.Unlock()
	p.Logf("%s: agents unavailable: %v", p.Name, err)
}

// sshProc is a long-lived ssh that has started: the link, or a forward's.
type sshProc struct {
	cmd    *exec.Cmd
	stderr *sshStderr
	// exited closes once the process has been reaped.
	exited chan struct{}
	// drained closes once stderr has been read after that: to its end, or
	// for stderrDrainWait while a child of ssh holds the pipe. Read why
	// the process exited only after it.
	drained <-chan struct{}
}

// procWaitDelay bounds how long reaping an SFTP session or a short ssh
// waits for its stderr to close: a ProxyCommand or ProxyJump child that
// inherited the pipe would otherwise hold Wait, and with it SFTP's Close,
// until it exits. A long-lived ssh writes its stderr to a pipe of its own
// (see stderrPipe), so its Wait returns once it is reaped; it keeps the
// setting for any pipe exec still makes for it.
const procWaitDelay = 5 * time.Second

// startProc starts a long-lived ssh with args, its stderr going to stderr
// through a pipe of its own (see stderrPipe), and reaps it when it exits;
// running counts it until then.
func (p *perProcess) startProc(args []string, stderr *sshStderr) (*sshProc, error) {
	cmd := p.longLived(context.Background(), args...) // not tied to a context: we stop it ourselves
	pipe, err := pipeStderr(cmd, stderr)
	if err != nil {
		return nil, err
	}
	cmd.WaitDelay = procWaitDelay
	err = p.startSSH(cmd)
	pipe.started()
	if err != nil {
		pipe.end(0)
		return nil, err
	}
	p.mu.Lock()
	p.live++
	p.mu.Unlock()
	proc := &sshProc{cmd: cmd, stderr: stderr, exited: make(chan struct{}), drained: pipe.done}
	go func() {
		cmd.Wait()
		p.mu.Lock()
		p.live--
		p.mu.Unlock()
		close(proc.exited)
		pipe.end(stderrDrainWait)
	}()
	return proc, nil
}

// stop kills the process and waits until it has been reaped.
func (sp *sshProc) stop() {
	sp.cmd.Process.Kill()
	<-sp.exited
}

// running counts the long-lived ssh processes that have not been reaped.
func (p *perProcess) running() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live
}

// exitMessage picks why the link exited from the last lines of its stderr:
// the last that is not ssh's DEBUG1 chatter, a refused channel or the byte
// counts it prints on the way out. It looks no further back than ssh's saying it has
// authenticated, since what came before (a banner, a known_hosts warning)
// is not why a logged-in ssh exited: then it is "ssh exited". An ssh that
// never said it authenticated and wrote only chatter gives its last line;
// one that wrote nothing gives "ssh exited".
func exitMessage(lines []string) string {
	last := ""
	for i := len(lines) - 1; i >= 0; i-- {
		l := lines[i]
		if saysAuthenticated(l) {
			return "ssh exited"
		}
		if refusedChannel.MatchString(l) {
			continue
		}
		if last == "" {
			last = l
		}
		if !strings.HasPrefix(l, "debug") && !strings.HasPrefix(l, "Transferred:") && !strings.HasPrefix(l, "Bytes per second:") {
			return l
		}
	}
	if last != "" {
		return last
	}
	return "ssh exited"
}

// refusedChannel matches the line ssh logs for a forwarded connection it
// could not open, which is not why a link exited.
var refusedChannel = regexp.MustCompile(`^channel \d+: open failed`)

// saysAuthenticated reports whether line is ssh saying it has logged in.
func saysAuthenticated(line string) bool {
	return strings.Contains(line, "Authenticated to ") || strings.Contains(line, "Authentication succeeded")
}

const (
	// stderrLines is how many of ssh's last non-empty stderr lines are kept.
	stderrLines = 20
	// maxStderrLine is the most of one line that is kept.
	maxStderrLine = 1024
)

// sshStderr takes a long-lived ssh's stderr for its whole life. It keeps
// the last stderrLines non-empty lines and closes authenticated at the
// first line that says ssh has logged in; through a jump host, the line
// that names the host it was asked for, not the jump host. ready closes at the line that
// says the process has done its job: for a link that forwards the agent
// socket, that the server forwards it, and the line that says it refused is
// kept; for a link without, ready is authenticated; for a forward's
// process, that it listens. It holds at most stderrLines lines of
// maxStderrLine bytes, however long ssh writes.
type sshStderr struct {
	authenticated chan struct{}
	ready         chan struct{}
	// readyOn is what the line that closes ready contains, "" when ready
	// is authenticated.
	readyOn string
	// agent is the agent socket's path on the server, "" for none, or
	// loopbackListen for a forward from a port the server picks.
	agent string
	// refusalOn is what the line in which ssh says the server refused the
	// agent's forward contains.
	refusalOn string
	// authenticatedOn is what the line that closes authenticated contains,
	// lowercased, as ssh may write the host's name in another case: ssh
	// naming the host it was asked for, as `ssh -G` resolves it, when it
	// goes through a jump host. For "", any line saysAuthenticated does.
	authenticatedOn string

	mu      sync.Mutex
	partial []byte // the line being written, cut at maxStderrLine
	lines   []string
	authed  bool
	isReady bool
	refusal string
	badSpec string
	// allocated is the port the server picked for a forward from
	// loopbackListen, once ssh has said; 0 until then.
	allocated int
	// fatal is the last line that isFatalSSHError matches and offending the
	// last that names a host key to fix, kept when the ring drops them.
	fatal     string
	offending string
}

// newSSHStderr returns an sshStderr for a link that forwards the agent
// socket to agent on the server, or none for "". authHost is the host's
// name, as `ssh -G` resolves it, when the link goes through a jump host,
// and otherwise "", for any login to count.
func newSSHStderr(agent, authHost string) *sshStderr {
	w := &sshStderr{authenticated: make(chan struct{}), agent: agent, authenticatedOn: authenticatedLine(authHost)}
	w.ready = w.authenticated
	switch agent {
	case "":
	case loopbackListen:
		// ssh says which port the server picked just after it says the
		// forward succeeded: the link is ready once that is known.
		w.ready = make(chan struct{})
		w.readyOn = "Allocated port "
		w.refusalOn = "remote port forwarding failed for listen port 0"
	default:
		w.ready = make(chan struct{})
		w.readyOn = "remote forward success for: listen " + agent
		w.refusalOn = "remote port forwarding failed for listen path " + agent
	}
	return w
}

// allocatedPattern finds the port the server picked for a remote forward
// from port 0, in the line ssh writes once it knows.
var allocatedPattern = regexp.MustCompile(`Allocated port (\d+) for remote forward`)

// authenticatedLine is what ssh's line saying it has logged in to hostname
// contains, lowercased, or "" for any login.
func authenticatedLine(hostname string) string {
	if hostname == "" {
		return ""
	}
	return "authenticated to " + strings.ToLower(hostname) + " "
}

// saysAuthenticatedTo reports whether line says ssh has logged in: to the
// host whose authenticatedLine is on, or anywhere for "".
func saysAuthenticatedTo(line, on string) bool {
	if on == "" {
		return saysAuthenticated(line)
	}
	return strings.Contains(strings.ToLower(line), on)
}

// newForwardStderr returns an sshStderr for the process of the forward
// from local, ready once ssh listens there.
func newForwardStderr(local int) *sshStderr {
	return &sshStderr{
		authenticated: make(chan struct{}),
		ready:         make(chan struct{}),
		readyOn:       fmt.Sprintf("Local forwarding listening on 127.0.0.1 port %d.", local),
	}
}

func (w *sshStderr) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(b)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		chunk := b
		if i >= 0 {
			chunk = b[:i]
		}
		if room := maxStderrLine - len(w.partial); room > 0 {
			w.partial = append(w.partial, chunk[:min(room, len(chunk))]...)
		}
		if i < 0 {
			break
		}
		w.endLine()
		b = b[i+1:]
	}
	return n, nil
}

// endLine files the line in partial.
func (w *sshStderr) endLine() {
	line := cleanLine(w.partial)
	w.partial = w.partial[:0]
	if line == "" {
		return
	}
	w.noteFatal(line)
	if !w.authed && saysAuthenticatedTo(line, w.authenticatedOn) {
		w.authed = true
		close(w.authenticated)
	}
	if w.agent == loopbackListen && w.allocated == 0 {
		if m := allocatedPattern.FindStringSubmatch(line); m != nil {
			w.allocated, _ = strconv.Atoi(m[1])
		}
	}
	if w.readyOn != "" && !w.isReady && strings.Contains(line, w.readyOn) {
		w.isReady = true
		close(w.ready)
	}
	if w.refusalOn != "" && w.refusal == "" && strings.Contains(line, w.refusalOn) {
		w.refusal = line
	}
	if w.agent != "" && w.badSpec == "" && strings.Contains(line, "Bad remote forwarding specification") {
		w.badSpec = line
	}
	if len(w.lines) == stderrLines {
		copy(w.lines, w.lines[1:])
		w.lines = w.lines[:stderrLines-1]
	}
	w.lines = append(w.lines, line)
}

// Refusal is the line in which ssh said the server refused to forward the
// agent socket, or "".
func (w *sshStderr) Refusal() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.refusal
}

// AllocatedPort is the port the server picked for the agent's forward from
// loopbackListen, once ssh has said which; 0 until then, or for any other
// forward.
func (w *sshStderr) AllocatedPort() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.allocated
}

// BadSpec is the line in which ssh said it could not parse the agent
// socket's -R, or "".
func (w *sshStderr) BadSpec() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.badSpec
}

// Lines returns the last non-empty lines ssh wrote, oldest first, a final
// line without a newline included.
func (w *sshStderr) Lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := append([]string(nil), w.lines...)
	if line := cleanLine(w.partial); line != "" {
		out = append(out[max(0, len(out)-stderrLines+1):], line)
	}
	return out
}

// cleanLine is the line in b, trimmed, with a rune that the cut at
// maxStderrLine split dropped.
func cleanLine(b []byte) string {
	if len(b) >= maxStderrLine {
		for len(b) > 0 {
			if r, size := utf8.DecodeLastRune(b); r == utf8.RuneError && size <= 1 {
				b = b[:len(b)-1]
				continue
			}
			break
		}
	}
	return strings.TrimSpace(string(b))
}

// noteFatal remembers line if it is a fatal error or names a key to fix.
func (w *sshStderr) noteFatal(line string) {
	// A refused channel carries the server's error text, not ssh's own.
	if refusedChannel.MatchString(line) {
		return
	}
	if isFatalSSHError(line) {
		w.fatal = line
	}
	if strings.Contains(line, "Offending") {
		w.offending = line
	}
}

// Fatal returns the last line ssh wrote that retrying cannot fix, and the
// last that names the host key to fix, "" for none, since the last
// ForgetFatal. A final line without a newline counts.
func (w *sshStderr) Fatal() (fatal, offending string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fatal, offending = w.fatal, w.offending
	if line := cleanLine(w.partial); line != "" {
		if isFatalSSHError(line) {
			fatal = line
		}
		if strings.Contains(line, "Offending") {
			offending = line
		}
	}
	return fatal, offending
}

// ExitMessage is why ssh exited and whether retrying cannot fix it. For a
// fatal error it is the line that says so, and for a host key the line
// naming the key to fix after it, however much ssh wrote since; otherwise
// it is exitMessage of the last lines.
func (w *sshStderr) ExitMessage() (msg string, fatal bool) {
	if line, offending := w.Fatal(); line != "" {
		if offending != "" {
			line += "\n" + offending
		}
		return line, true
	}
	return exitMessage(w.Lines()), false
}

// ForgetFatal drops what Fatal remembers, once ssh has connected: what it
// logged before is not why it exits later.
func (w *sshStderr) ForgetFatal() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.fatal, w.offending = "", ""
}
