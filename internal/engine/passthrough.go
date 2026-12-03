package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/transport"
)

// ErrNotConnected is returned, wrapped, when a passthrough is asked for on a
// server whose session is not connected. Nothing starts a session for it.
var ErrNotConnected = errors.New("server not connected")

// PassthroughSpec describes a passthrough to open: one port of a server,
// forwarded to this machine for a while on behalf of a coding agent.
type PassthroughSpec struct {
	ID        string // unique among open passthroughs
	Server    string // the configured server whose port is forwarded
	Requester string // the tool that asked, such as claude-code
	Session   string // the requester's session, which may be empty
	Label     string // what the port serves, as the requester described it
	Remote    int    // the port on the server
}

// Passthrough is an open passthrough.
type Passthrough struct {
	PassthroughSpec
	Local  int       // the port on this machine that reaches Remote
	Opened time.Time // when it was opened
	// NetworkURL is its address on the network, such as
	// https://p5173-hera.lab.example.dev; empty when the core is not
	// networked or no name was free.
	NetworkURL string
}

// passthrough is a passthrough with the session that carries it. It is
// recorded as soon as its id is accepted, so its id and port are held while
// it opens. Its fields other than Passthrough are guarded by Engine.mu.
type passthrough struct {
	Passthrough
	// sess is nil for a passthrough of this machine's own port (see
	// openLocalPassthrough): it has no forward, no claimed port and no session.
	sess transport.Transport
	// opening is true until the forward is in place. Passthroughs does not
	// list the passthrough until then.
	opening bool
	// closing is set by a close. One that arrives while the passthrough is
	// opening only marks it: the open then undoes itself and fails, so the
	// caller's close is honoured and nothing is left forwarded. Otherwise the
	// close cancels the forward and drops the record, and frees the port,
	// only once the cancel has worked. Until then the record keeps its id
	// and port, so neither is handed out while the forward may still be
	// live, and Passthroughs does not list it. When a cancel fails, closing
	// stays set on a record that is not opening, and the next check closes
	// it again.
	closing bool
	// cancelling is true while a close's cancel runs. Another close then
	// returns at once, so the port is released by one closer only.
	cancelling bool
	// closeReason is why the passthrough is closing, once it has opened: the
	// reason given by its first close, or that it was closed while it opened.
	// A retry publishes it.
	closeReason string
	// closeWarn is set when the engine itself closes it, for a reason that
	// is a warning: its server or its port went away.
	closeWarn bool
	// checked is when a check last found the server connected, or when the
	// passthrough opened.
	checked time.Time
	// awaySince is when a check first found the server away, and zero
	// while it is connected.
	awaySince time.Time
	// failingSince is when the port check began to fail, moved on by any
	// time away, and zero while the port answers.
	failingSince time.Time
}

// eventServer is the server an event about p names: none for this machine.
func (p *passthrough) eventServer() string {
	if p.sess == nil {
		return ""
	}
	return p.Server
}

// passthroughOwnerPrefix starts the owner of a port held by a passthrough. It
// begins with a NUL byte, which no project name can contain.
const passthroughOwnerPrefix = "\x00passthrough:"

// passthroughSiteAlias starts the alias of the site of a passthrough, so no
// project's site can be mistaken for it, nor it for one, though its Project
// is what the passthrough serves and may be a project's name.
const passthroughSiteAlias = "passthrough:"

// IsPassthroughSite reports whether s is the site of a passthrough.
func IsPassthroughSite(s proxy.Site) bool {
	return strings.HasPrefix(s.Alias, passthroughSiteAlias)
}

// passthroughOwner is the owner recorded in Engine.ports for the passthrough
// with the given id.
func passthroughOwner(id string) string {
	return passthroughOwnerPrefix + id
}

// ownerTextLocked describes the owner of a local port for a message: the
// project's name, or the requester, server and session of a passthrough. It
// must be called with e.mu held.
func (e *Engine) ownerTextLocked(owner string) string {
	id, ok := strings.CutPrefix(owner, passthroughOwnerPrefix)
	if !ok {
		return fmt.Sprintf("project %q", owner)
	}
	p := e.passthroughs[id]
	if p == nil {
		return "a passthrough"
	}
	text := fmt.Sprintf("a passthrough for %s on %s", p.Requester, p.Server)
	if p.Session != "" {
		text += fmt.Sprintf(" (session %s)", p.Session[:min(len(p.Session), 8)])
	}
	return text
}

// OpenPassthrough forwards spec.Remote on spec.Server to this machine. It
// uses the same port here when that is free and another one when not. It
// refuses unless the server is connected now, and never starts a session.
// Once Shutdown has begun it refuses with an error wrapping errShutDown.
func (e *Engine) OpenPassthrough(ctx context.Context, spec PassthroughSpec) (Passthrough, error) {
	if spec.Server == config.LocalServer {
		return e.openLocalPassthrough(spec)
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return Passthrough{}, fmt.Errorf("opening passthrough %q: %w", spec.ID, errShutDown)
	}
	c := e.servers[spec.Server]
	if c == nil || c.sess.Status() != transport.StatusConnected {
		e.mu.Unlock()
		return Passthrough{}, fmt.Errorf("%w: Nearhost isn't connected to %s", ErrNotConnected, spec.Server)
	}
	if old, dup := e.passthroughs[spec.ID]; dup {
		stillClosing := old.closing && !old.opening // read under mu
		e.mu.Unlock()
		if stillClosing {
			return Passthrough{}, fmt.Errorf("passthrough %q is still closing", spec.ID)
		}
		return Passthrough{}, fmt.Errorf("passthrough %q is already open", spec.ID)
	}
	p := &passthrough{Passthrough: Passthrough{PassthroughSpec: spec}, sess: c.sess, opening: true}
	e.passthroughs[spec.ID] = p
	loopback := loopbackPorts(e.cfg, nil)
	e.passOps.Add(1) // under mu and before closed is set, so before Shutdown waits
	e.mu.Unlock()
	defer e.passOps.Done()
	// forget drops the record of a passthrough that did not open.
	forget := func() {
		e.mu.Lock()
		delete(e.passthroughs, spec.ID)
		e.mu.Unlock()
	}
	local, err := e.claimPassthroughPort(ctx, passthroughOwner(spec.ID), spec.Remote, loopback)
	if err != nil {
		forget()
		return Passthrough{}, err
	}
	e.mu.Lock()
	p.Local = local
	e.mu.Unlock()
	if e.beforeForward != nil {
		e.beforeForward(spec.ID)
	}
	if err := c.sess.AddForward(ctx, local, spec.Remote); err != nil {
		e.releasePort(local)
		forget()
		return Passthrough{}, fmt.Errorf("forwarding port %d on %s: %w", spec.Remote, spec.Server, err)
	}
	e.mu.Lock()
	if p.closing {
		e.mu.Unlock()
		// The forward was just made, so the cancel uses a context that the
		// caller's cancellation cannot cut short, bounded like any other
		// close run on the engine's behalf.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), passCloseWait)
		err := c.sess.CancelForward(cctx, local, spec.Remote)
		cancel()
		if err != nil {
			err = fmt.Errorf("passthrough %q was closed while it opened, and cancelling port %d on %s failed: %w", spec.ID, spec.Remote, spec.Server, err)
			e.mu.Lock()
			if e.closed {
				// Shutdown stops the sessions, waits for this open, and then
				// releases the passthroughs. The check loop has ended, so
				// nothing else will release this one; its session is
				// stopped, and the forward with it.
				e.mu.Unlock()
				e.releasePort(local)
				forget()
				return Passthrough{}, err
			}
			// The session keeps a forward it could not cancel, and puts it
			// back on a reconnect, so the record and port stay. The record
			// is left closing, so it is not listed, and the next check
			// closes it again.
			p.opening = false
			p.closeReason = "it was closed while it opened"
			p.Opened = e.now()
			p.checked = p.Opened
			e.mu.Unlock()
			return Passthrough{}, err
		}
		e.releasePort(local)
		forget()
		return Passthrough{}, fmt.Errorf("passthrough %q was closed while it opened", spec.ID)
	}
	p.opening = false
	p.Opened = e.now()
	p.checked = p.Opened
	got := e.passthroughWithURLLocked(p)
	// Published under mu, which Publish never blocks on, so no close of this
	// passthrough can begin, and publish its own event, before this one.
	e.bus.Publish(Event{Server: spec.Server, Message: fmt.Sprintf("opened port %d for %s on laptop port %d", spec.Remote, spec.Requester, local)})
	e.mu.Unlock()
	e.reapplySites()
	return got, nil
}

// ErrLocalPassthrough is returned when a passthrough is asked for on this
// machine and the core is not networked: a passthrough then has nothing to
// give this machine's port.
var ErrLocalPassthrough = errors.New("a passthrough needs a server; this machine is already local")

// openLocalPassthrough opens a passthrough of a port on this machine, which a
// networked core serves at a name of its own. Nothing is forwarded, claimed
// or relayed: Local is Remote, and the proxy's site reaches the port as a
// local project's does. It refuses unless the core is networked.
func (e *Engine) openLocalPassthrough(spec PassthroughSpec) (Passthrough, error) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return Passthrough{}, fmt.Errorf("opening passthrough %q: %w", spec.ID, errShutDown)
	}
	if e.netOpts == nil {
		e.mu.Unlock()
		return Passthrough{}, ErrLocalPassthrough
	}
	if old, dup := e.passthroughs[spec.ID]; dup {
		stillClosing := old.closing && !old.opening
		e.mu.Unlock()
		if stillClosing {
			return Passthrough{}, fmt.Errorf("passthrough %q is still closing", spec.ID)
		}
		return Passthrough{}, fmt.Errorf("passthrough %q is already open", spec.ID)
	}
	p := &passthrough{Passthrough: Passthrough{PassthroughSpec: spec, Local: spec.Remote}}
	p.Opened = e.now()
	p.checked = p.Opened
	e.passthroughs[spec.ID] = p
	got := e.passthroughWithURLLocked(p)
	e.bus.Publish(Event{Message: fmt.Sprintf("opened port %d for %s on this machine", spec.Remote, spec.Requester)})
	e.mu.Unlock()
	e.reapplySites()
	return got, nil
}

// claimPassthroughPort claims a local port for owner and starts its [::1]
// relay. It prefers the port the server uses, then tries free ports.
//
// A port in loopback, the ports of the configured loopback routes, is passed
// over, the server's own among them: such a port is free while its project
// is stopped, and the project's next start would find it taken and leave
// the route out. A port passed over is no attempt; webPortSkips bounds
// them.
func (e *Engine) claimPassthroughPort(ctx context.Context, owner string, remote int, loopback map[int]bool) (int, error) {
	last := fmt.Errorf("local port %d is kept for a project's route", remote)
	if !loopback[remote] {
		if last = e.tryLocalPort(owner, remote); last == nil {
			return remote, nil
		}
	}
	for attempt, skips := 0, 0; attempt < webPortAttempts && skips < webPortSkips && ctx.Err() == nil; {
		local, err := e.freePort()
		if err != nil {
			return 0, err
		}
		if loopback[local] {
			last = fmt.Errorf("local port %d is kept for a project's route", local)
			skips++
			continue
		}
		attempt++
		if last = e.tryLocalPort(owner, local); last == nil {
			return local, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("no free port on this machine: %w", last)
}

// tryLocalPort claims port for owner and checks it can be served on both
// loopback addresses, as forwardLoopback does. It releases the port if not.
func (e *Engine) tryLocalPort(owner string, port int) error {
	if holder, ok := e.claimPortFor(owner, port); !ok {
		return fmt.Errorf("local port %d is held by %s", port, holder)
	}
	l, err := e.listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		e.releasePort(port)
		return err
	}
	if err := l.Close(); err != nil {
		e.releasePort(port)
		return err
	}
	switch r, err := relayIPv6(port); {
	case err == nil:
		e.mu.Lock()
		e.relays[port] = r
		e.mu.Unlock()
	case errors.Is(err, syscall.EADDRNOTAVAIL) || errors.Is(err, syscall.EAFNOSUPPORT):
		// A machine without the IPv6 loopback has only 127.0.0.1 to serve.
	default:
		e.releasePort(port)
		return err
	}
	return nil
}

// ClosePassthrough cancels the passthrough with the given id and frees its
// port, telling the user why. An id that is not open is not an error, and
// nor is one whose close is under way: that close finishes it. The record
// and port are kept, marked closing, until the cancel has worked; when it
// fails they stay so, and the next check tries again. A passthrough still
// opening is marked, and its open then fails and undoes itself; the reason
// is not published, because nothing was announced. Once Shutdown has begun
// it refuses with an error wrapping errShutDown, and Shutdown lets go of the
// passthrough itself.
func (e *Engine) ClosePassthrough(ctx context.Context, id, reason string) error {
	return e.closePassthrough(ctx, id, reason, false)
}

// closePassthrough is ClosePassthrough, which the engine calls with warn set
// when it closes the passthrough itself, as its server or port went away:
// the event that says so then carries a passthrough.closed warning.
func (e *Engine) closePassthrough(ctx context.Context, id, reason string, warn bool) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return fmt.Errorf("closing passthrough %q: %w", id, errShutDown)
	}
	p := e.passthroughs[id]
	if p == nil || p.cancelling {
		e.mu.Unlock()
		return nil
	}
	if p.opening {
		p.closing = true
		e.mu.Unlock()
		return nil
	}
	p.closing = true
	if p.closeReason == "" {
		p.closeReason, p.closeWarn = reason, warn // a retry keeps the first reason
	}
	warn = p.closeWarn
	reason = p.closeReason
	p.cancelling = true
	e.passOps.Add(1) // under mu and before closed is set, so before Shutdown waits
	e.mu.Unlock()
	defer e.passOps.Done()
	var err error
	if p.sess != nil {
		err = p.sess.CancelForward(ctx, p.Local, p.Remote)
	}
	e.mu.Lock()
	p.cancelling = false
	if err != nil {
		e.mu.Unlock()
		// It stays closing, which no name is served for, so its name goes
		// now rather than at the next apply. No caller holds applyMu.
		e.reapplySites()
		return fmt.Errorf("cancelling port %d on %s: %w", p.Remote, p.Server, err)
	}
	// The port is released with the record, under the same lock, so an open
	// of the same id that follows can claim the port without this close
	// then releasing that open's claim and relay.
	delete(e.passthroughs, id)
	if p.sess != nil {
		e.releasePortLocked(p.Local)
	}
	e.mu.Unlock()
	e.reapplySites()
	if e.afterClose != nil {
		e.afterClose(id)
	}
	ev := Event{Server: p.eventServer(), Message: fmt.Sprintf("closed port %d for %s: %s", p.Remote, p.Requester, reason)}
	if warn {
		ev.Report = report.Warnf(report.PassthroughClosed, "%s", ev.Message).
			With("server", ev.Server).With("port", p.Remote).With("requester", p.Requester)
	}
	e.bus.Publish(ev)
	return nil
}

// Passthroughs lists the open passthroughs of server, or of every server when
// it is empty, ordered by the server's port. Those still opening, and those
// being closed or whose close failed, are left out.
func (e *Engine) Passthroughs(server string) []Passthrough {
	e.mu.Lock()
	var out []Passthrough
	_, hosts := e.sitesAndPassthroughHostsLocked(nil)
	for _, p := range e.passthroughs {
		if !p.opening && !p.closing && (server == "" || p.Server == server) {
			got := p.Passthrough
			got.NetworkURL = e.networkURLLocked(hosts[p.ID])
			out = append(out, got)
		}
	}
	e.mu.Unlock()
	slices.SortFunc(out, func(a, b Passthrough) int {
		if a.Remote != b.Remote {
			return a.Remote - b.Remote
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// passthroughWithURLLocked is p's passthrough with its network name, if it
// has one.
func (e *Engine) passthroughWithURLLocked(p *passthrough) Passthrough {
	_, hosts := e.sitesAndPassthroughHostsLocked(nil)
	got := p.Passthrough
	got.NetworkURL = e.networkURLLocked(hosts[p.ID])
	return got
}

// networkURLLocked is the https address of host on this core, "" for no host.
func (e *Engine) networkURLLocked(host string) string {
	if host == "" {
		return ""
	}
	if port := e.opts.HTTPSPort; port != 0 && port != 443 {
		return "https://" + host + ":" + strconv.Itoa(port)
	}
	return "https://" + host
}

// reapplySites gives the proxy the sites again after a passthrough opened or
// went, so its name starts or stops answering. It does nothing on a core that
// has not started or is not networked (a passthrough has no site there). Like
// a site's removal it uses ApplyIfRunning, so it never takes the proxy back
// from another engine, as a close during Shutdown might. A proxy that
// refuses leaves the previous sites serving and the failure is a warning.
func (e *Engine) reapplySites() {
	e.applyMu.Lock()
	defer e.applyMu.Unlock()
	e.mu.Lock()
	if !e.started || e.netOpts == nil {
		e.mu.Unlock()
		return
	}
	sites := e.sitesLocked(nil)
	e.mu.Unlock()
	if err := e.redactErr(e.refreshSites(sites)); err != nil {
		e.bus.Publish(Event{Message: "passthrough names: " + err.Error(),
			Report: report.Errorf(report.NetworkApplyFailed, "the proxy could not apply passthrough names (%v)", err).Wrap(err)})
	}
}

// Networked reports whether this core is on a network, so it serves a
// passthrough of this machine's own port at a name of its own.
func (e *Engine) Networked() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.netOpts != nil
}

// PortFree reports whether no forward holds the local port and 127.0.0.1 can
// bind it now.
func (e *Engine) PortFree(port int) bool {
	e.mu.Lock()
	_, held := e.ports[port]
	e.mu.Unlock()
	if held {
		return false
	}
	l, err := e.listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// When a passthrough ends on its own. The port is checked every
// passCheckEvery; a passthrough closes once nothing has answered on it for
// passFailFor of checks while its server was connected, or once its server
// has been away for passGoneFor.
const (
	passCheckEvery = 30 * time.Second
	passFailFor    = 5 * time.Minute
	passGoneFor    = 10 * time.Minute
)

// passProbeWait bounds each step of the default port check: the dial, and
// the wait for the first byte.
const passProbeWait = 2 * time.Second

// passCloseWait bounds a close run in the background, so Shutdown is not
// held up by an ssh that does not answer.
const passCloseWait = 10 * time.Second

// probePassthroughPort is the default port check. It dials the local end of
// a passthrough at host and waits for one byte: 127.0.0.1 for a server's,
// whose forward listens there exactly, and localhost for this machine's own
// port, so either loopback family answers (a dev server may be on ::1 only).
// Data, or silence until the deadline,
// means something answered: a dev server may say nothing until it is asked.
// The connection closing first means nothing did, because ssh -L accepts the
// local connection and closes it when the remote port refuses. A local port
// that refuses is not answering either.
func probePassthroughPort(ctx context.Context, host string, local int) bool {
	d := net.Dialer{Timeout: passProbeWait}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(local)))
	if err != nil {
		return false
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetReadDeadline(time.Now().Add(passProbeWait))
	_, err = conn.Read(make([]byte, 1))
	switch {
	case err == nil, errors.Is(err, os.ErrDeadlineExceeded):
		return true
	case ctx.Err() != nil:
		return true // the check was cut short, which says nothing of the port
	case errors.Is(err, io.EOF):
		return false
	}
	return false // reset, or another failure before the deadline
}

// passClose is a passthrough to close and why.
type passClose struct {
	id, reason string
	// warn says the engine closes it, as a warning (see closePassthrough).
	warn bool
}

// checkPassthroughs checks every open passthrough once, at e.now. Those of a
// server that is away count the time; one away for passGoneFor closes. On a
// connected server, a passthrough whose forward the session could not put
// back after a reconnect closes, and the others have their port checked;
// one that has not answered for passFailFor of connected time closes. A
// server that failed for good, or whose session is gone, closes its
// passthroughs at once, as does a close that its open could not finish. The
// loop runs this every passCheckEvery.
func (e *Engine) checkPassthroughs(ctx context.Context) {
	now := e.now()
	var closes []passClose
	var probes []*passthrough
	e.mu.Lock()
	ids := make([]string, 0, len(e.passthroughs))
	for id := range e.passthroughs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		p := e.passthroughs[id]
		if p.opening || p.cancelling {
			continue // its open or close is under way and finishes it
		}
		if p.closing {
			// A close could not cancel the forward, so it is tried again: a
			// close of its own, or one that arrived while it opened and
			// whose undo failed.
			closes = append(closes, passClose{id, p.closeReason, p.closeWarn})
			continue
		}
		if p.sess == nil {
			// This machine's own port: nothing carries it, so its port check
			// alone decides, with the same grace.
			probes = append(probes, p)
			continue
		}
		if c := e.servers[p.Server]; c == nil || c.sess != p.sess {
			// dropServer closes these as it drops the session. One whose
			// close failed is closed again here.
			closes = append(closes, passClose{id, e.droppedReasonLocked(p.Server), true})
			continue
		}
		status, states := p.sess.ForwardStates()
		switch status {
		case transport.StatusConnected:
			if !p.awaySince.IsZero() {
				// Time away does not count against the port: neither does the
				// interval before the first check that found the server away,
				// so the shift runs from the last check that found it
				// connected.
				if !p.failingSince.IsZero() {
					p.failingSince = p.failingSince.Add(now.Sub(p.checked))
				}
				p.awaySince = time.Time{}
			}
			p.checked = now
			if !forwardApplied(states, p.Local, p.Remote) {
				closes = append(closes, passClose{id, fmt.Sprintf("laptop port %d was taken while %s was away", p.Local, p.Server), true})
				continue
			}
			probes = append(probes, p)
		case transport.StatusAuthFailed:
			closes = append(closes, passClose{id, failedReason(p.Server, p.sess), true})
		default:
			if p.awaySince.IsZero() {
				p.awaySince = now
			}
			if now.Sub(p.awaySince) >= passGoneFor {
				closes = append(closes, passClose{id, fmt.Sprintf("%s was disconnected for 10 minutes", p.Server), true})
			}
		}
	}
	e.mu.Unlock()
	e.closePassthroughs(ctx, closes)

	for _, p := range probes {
		if ctx.Err() != nil {
			return
		}
		host := "127.0.0.1"
		if p.sess == nil {
			host = "localhost"
		}
		answered := e.probePass(ctx, host, p.Local)
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		if e.passthroughs[p.ID] != p || p.closing {
			e.mu.Unlock()
			continue // closed, or being closed, meanwhile
		}
		switch {
		case answered:
			p.failingSince = time.Time{}
		case p.failingSince.IsZero():
			p.failingSince = now
		case now.Sub(p.failingSince) >= passFailFor:
			closes = []passClose{{p.ID, fmt.Sprintf("nothing answered on port %d for 5 minutes", p.Remote), true}}
		}
		e.mu.Unlock()
		if len(closes) > 0 {
			e.closePassthroughs(ctx, closes)
			closes = nil
		}
	}
}

// forwardApplied reports whether states has the forward local:remote,
// applied on the current master.
func forwardApplied(states []transport.ForwardState, local, remote int) bool {
	for _, f := range states {
		if f.Local == local && f.Remote == remote {
			return f.Applied
		}
	}
	return false
}

// failedReason is why the passthroughs of a server whose connection failed
// for good are closed.
func failedReason(server string, sess transport.Transport) string {
	return fmt.Sprintf("%s's connection failed: %s", server, sess.LastError())
}

// droppedReasonLocked is why the passthroughs of a server whose session was
// dropped are closed: the server left the configuration, or its session was
// replaced. It must be called with e.mu held.
func (e *Engine) droppedReasonLocked(server string) string {
	if _, ok := e.cfg.Server(server); !ok {
		return fmt.Sprintf("%s was removed from Nearhost", server)
	}
	return fmt.Sprintf("%s was disconnected", server)
}

// closePassthroughs closes each passthrough in closes. One whose close fails
// stays closing, and a later check tries again.
func (e *Engine) closePassthroughs(ctx context.Context, closes []passClose) {
	for _, c := range closes {
		_ = e.closePassthrough(ctx, c.id, c.reason, c.warn)
	}
}

// sessionPassthroughsLocked lists the passthroughs carried by sess, opening
// ones included, each with reason. It must be called with e.mu held.
func (e *Engine) sessionPassthroughsLocked(sess transport.Transport, reason string) []passClose {
	var out []passClose
	for id, p := range e.passthroughs {
		if p.sess == sess {
			out = append(out, passClose{id, reason, true})
		}
	}
	slices.SortFunc(out, func(a, b passClose) int { return strings.Compare(a.id, b.id) })
	return out
}

// closeLaterLocked closes the passthroughs in closes on a goroutine of its
// own, counted in passWork, so a caller that must not block (serverLog,
// which may run under the session's forward lock) does not wait for the
// session. After Shutdown has begun it does nothing: Shutdown releases every
// passthrough itself. It must be called with e.mu held.
func (e *Engine) closeLaterLocked(closes []passClose) {
	if len(closes) == 0 || e.closed {
		return
	}
	e.passWork.Add(1) // under mu and before closed is set, so before Shutdown waits
	go func() {
		defer e.passWork.Done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(e.ctx), passCloseWait)
		defer cancel()
		e.closePassthroughs(ctx, closes)
	}()
}

// closeOnFailureLocked closes the passthroughs of server once its session
// has failed for good, as serverLog finds it. It must be called with e.mu
// held.
func (e *Engine) closeOnFailureLocked(server string) {
	c := e.servers[server]
	if c == nil || c.sess.Status() != transport.StatusAuthFailed {
		return
	}
	e.closeLaterLocked(e.sessionPassthroughsLocked(c.sess, failedReason(server, c.sess)))
}

// watchPassthroughs runs checkPassthroughs every e.passEvery, by default
// passCheckEvery, until ctx ends. It is counted in passWork.
func (e *Engine) watchPassthroughs(ctx context.Context) {
	defer e.passWork.Done()
	t := time.NewTicker(e.passEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.checkPassthroughs(ctx)
		}
	}
}

// releasePassthroughs lets go of every passthrough at Shutdown, once the
// sessions that carried them have ended and every open and close has
// returned (passOps): their ports and relays are freed and their records
// dropped, closing ones included.
func (e *Engine) releasePassthroughs() {
	e.mu.Lock()
	var ports []int
	for id, p := range e.passthroughs {
		delete(e.passthroughs, id)
		if p.sess != nil {
			ports = append(ports, p.Local)
		}
	}
	e.mu.Unlock()
	for _, port := range ports {
		e.releasePort(port)
	}
}
