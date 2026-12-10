package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nearhost/nearhost/internal/oserr"
)

// perProcessForward is one desired forward of a per-process transport.
// Its fields other than local and remote are guarded by the transport's mu.
type perProcessForward struct {
	local, remote int
	// proc is the ssh carrying the forward, nil when none.
	proc *sshProc
	// applied is whether proc has said it listens. It is reported only
	// while the transport is connected.
	applied bool
	// retrying is whether the forward is unapplied with its supervisor
	// relaunching it, err is then ssh's error from the last attempt, and
	// portRefused whether that attempt could not bind the local port.
	retrying    bool
	err         string
	portRefused bool
	// cancel ends the forward's supervisor, and done closes once it has
	// ended with its process reaped; kick asks it for an attempt now,
	// answered on the channel sent. All nil when there is none.
	cancel context.CancelFunc
	done   chan struct{}
	kick   chan chan error
	// relay listens on local in place of ssh when the server runs Windows
	// (see relay), and up are the loopback ports of proc's two -L forwards
	// it dials, to the server's 127.0.0.1 and ::1, zero while proc is not
	// up; nil and zero otherwise.
	relay *relay
	up    [2]int
	// relayed is whether f is carried by a relay, as the server of the
	// link runs Windows. Its launch makes the relay if it has none, so one
	// whose port is taken is retried as a -L whose bind failed is.
	relayed bool
}

// AddForward records a desired -L forward and, while connected, starts the
// ssh that carries it and returns its error. Forwards recorded while
// disconnected are started once the link is up. For a forward whose
// supervisor is retrying it, AddForward has it try at once and returns
// that attempt's error; the forward stays tracked and retrying either way.
func (p *perProcess) AddForward(ctx context.Context, localPort, remotePort int) error {
	p.fwdMu.Lock()
	defer p.fwdMu.Unlock()
	key := forwardKey(localPort, remotePort)
	p.mu.Lock()
	f, existed := p.forwards[key]
	linkCtx := p.linkCtx
	connected := p.status == StatusConnected && linkCtx != nil
	if existed && connected && f.done != nil && f.retrying {
		kick, done := f.kick, f.done
		p.mu.Unlock()
		return retryNow(ctx, kick, done)
	}
	if existed && (f.done != nil || !connected) {
		p.mu.Unlock()
		return nil // running on this link already, or started once it is up
	}
	if !existed {
		f = &perProcessForward{local: localPort, remote: remotePort}
		p.forwards[key] = f
	}
	p.mu.Unlock()
	if !connected {
		return nil
	}
	windows := p.serverWindows(ctx)
	p.mu.Lock()
	f.relayed = windows
	p.mu.Unlock()
	first := p.superviseLocked(linkCtx, f, false)
	var err error
	select {
	case err = <-first:
	case <-ctx.Done():
		select {
		case err = <-first:
		default:
			err = ctx.Err()
		}
	}
	if err == nil {
		return nil
	}
	p.unsupervise(f)
	spec := p.specOf(f)
	p.closeRelay(f)
	if ctx.Err() == nil && linkCtx.Err() != nil {
		return nil // the link went down: the forward starts when it is back
	}
	p.mu.Lock()
	wasApplied := f.applied
	if existed {
		f.applied = false
	} else {
		delete(p.forwards, key)
	}
	p.mu.Unlock()
	if wasApplied && !existed { // a forward kept tracked is not cancelled
		p.Logf("%s: cancel %s", p.Name, spec)
	}
	return err
}

// retryNow asks the supervisor whose kick and done these are for an
// attempt now and returns its error. A supervisor that ends first, as the
// link went down, retries the forward once it is back, so that is nil.
func retryNow(ctx context.Context, kick chan chan error, done chan struct{}) error {
	reply := make(chan error, 1)
	select {
	case kick <- reply:
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-reply:
		return err
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CancelForward removes a forward and ends the ssh that carries it.
func (p *perProcess) CancelForward(ctx context.Context, localPort, remotePort int) error {
	p.fwdMu.Lock()
	defer p.fwdMu.Unlock()
	key := forwardKey(localPort, remotePort)
	p.mu.Lock()
	f, ok := p.forwards[key]
	delete(p.forwards, key)
	p.mu.Unlock()
	if !ok {
		return nil
	}
	p.unsupervise(f)
	spec := p.specOf(f)
	p.closeRelay(f)
	p.mu.Lock()
	wasApplied := f.applied
	p.mu.Unlock()
	if wasApplied {
		p.Logf("%s: cancel %s", p.Name, spec)
	}
	return nil
}

// Forwards lists desired forwards as (local, remote) pairs sorted by local port.
func (p *perProcess) Forwards() [][2]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][2]int, 0, len(p.forwards))
	for _, f := range p.forwards {
		out = append(out, [2]int{f.local, f.remote})
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out
}

// ForwardStates returns the connection status together with the desired
// forwards, sorted by local port, each with whether its ssh listens, or
// whether it is being retried and why, from one snapshot. As with Session,
// the status is connected only after the re-apply pass has tried every
// forward once, so a forward that is not applied then has failed, or has
// been lost, and is being retried.
func (p *perProcess) ForwardStates() (Status, []ForwardState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ForwardState, 0, len(p.forwards))
	for _, f := range p.forwards {
		out = append(out, ForwardState{
			Local:       f.local,
			Remote:      f.remote,
			Applied:     p.status == StatusConnected && f.applied,
			Retrying:    f.retrying,
			Err:         f.err,
			PortRefused: f.portRefused,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Local < out[j].Local })
	return p.status, out
}

// sortedForwardsLocked returns the desired forwards sorted by local port.
// The caller holds mu.
func (p *perProcess) sortedForwardsLocked() []*perProcessForward {
	out := make([]*perProcessForward, 0, len(p.forwards))
	for _, f := range p.forwards {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].local < out[j].local })
	return out
}

// markConnected starts every desired forward on the link whose context is
// linkCtx, at most maxForwardLaunches at a time, waits for each first
// attempt to listen or fail, then reports the transport connected. It
// holds fwdMu throughout, so AddForward and CancelForward run wholly before
// or after it, and whoever sees the connected status sees every forward
// settled. A forward that fails is logged and stays tracked but unapplied,
// while its supervisor goes on trying with its own backoff. It
// reports false, leaving the status alone, when the link went down or the
// transport is stopping during the pass.
func (p *perProcess) markConnected(linkCtx context.Context) bool {
	p.fwdMu.Lock()
	defer p.fwdMu.Unlock()
	p.mu.Lock()
	p.linkCtx = linkCtx
	todo := p.sortedForwardsLocked()
	p.mu.Unlock()
	windows := len(todo) > 0 && p.serverWindows(linkCtx)
	p.mu.Lock()
	for _, f := range todo {
		f.relayed = windows
	}
	p.mu.Unlock()
	firsts := make([]<-chan error, len(todo))
	for i, f := range todo {
		firsts[i] = p.superviseLocked(linkCtx, f, true)
	}
	for i := range todo {
		if err := <-firsts[i]; err != nil {
			if linkCtx.Err() == nil {
				p.Logf("%s: reapply failed: %v", p.Name, err)
			}
		}
	}
	if linkCtx.Err() != nil {
		return false
	}
	p.setStatus(StatusConnected, "")
	return true
}

// endForwards ends every forward's ssh, once the link has gone, and marks
// the forwards unapplied; they stay desired, to start with the next link.
func (p *perProcess) endForwards() {
	p.fwdMu.Lock()
	defer p.fwdMu.Unlock()
	p.mu.Lock()
	p.linkCtx = nil
	all := p.sortedForwardsLocked()
	p.mu.Unlock()
	for _, f := range all {
		p.unsupervise(f)
		p.closeRelay(f)
	}
	changed := false
	p.mu.Lock()
	for _, f := range all {
		if f.applied {
			f.applied = false
			changed = true
		}
	}
	p.mu.Unlock()
	if changed {
		p.Logf("%s: forwards closed with the link", p.Name)
	}
}

// superviseLocked starts f's supervisor on the link whose context is
// linkCtx and returns the channel that gets its first launch's result. A
// supervisor that keepTrying goes on after a first launch that fails. The
// caller holds fwdMu.
func (p *perProcess) superviseLocked(linkCtx context.Context, f *perProcessForward, keepTrying bool) <-chan error {
	ctx, cancel := context.WithCancel(linkCtx)
	first := make(chan error, 1)
	done := make(chan struct{})
	kick := make(chan chan error)
	p.mu.Lock()
	f.cancel, f.done, f.kick = cancel, done, kick
	p.mu.Unlock()
	go p.superviseForward(ctx, f, kick, first, done, keepTrying)
	return first
}

// unsupervise ends f's supervisor, if it has one, waits until its process
// is reaped, and forgets it. It leaves applied alone.
func (p *perProcess) unsupervise(f *perProcessForward) {
	p.mu.Lock()
	cancel, done := f.cancel, f.done
	f.cancel, f.done, f.kick = nil, nil, nil
	p.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// superviseForward runs f's ssh until ctx ends. The first launch's result
// goes to first; a first launch that fails ends the supervisor unless
// keepTrying. Otherwise a launch that fails, or a process that exits, is
// relaunched after the forward's own backoff, for as long as ctx lasts,
// with the forward marked retrying meanwhile. A channel sent on kick asks
// for an attempt now and gets its result. A failed retry, asked for or
// not, is logged when its message differs from the last failure reported.
func (p *perProcess) superviseForward(ctx context.Context, f *perProcessForward, kick <-chan chan error, first chan<- error, done chan struct{}, keepTrying bool) {
	defer func() {
		p.mu.Lock()
		f.retrying, f.err, f.portRefused = false, "", false
		p.mu.Unlock()
		close(done)
	}()
	spec := p.specOf(f)
	backoff := p.baseBackoff
	// reply is the AddForward waiting for this attempt's result, nil for
	// none; logged is the failure last reported.
	var reply chan error
	logged := ""
	for {
		proc, up, err := p.launchForward(ctx, f)
		if err != nil {
			if ctx.Err() != nil {
				if first != nil {
					first <- err
				}
				return
			}
			if first != nil && !keepTrying {
				first <- err // the caller says why
				return
			}
			var refused *portRefusedError
			p.mu.Lock()
			f.retrying, f.err, f.portRefused = true, err.Error(), errors.As(err, &refused)
			p.mu.Unlock()
			// The caller of the first attempt says why. Any other failure
			// is logged unless it fails as the last one reported did, and
			// is handed to the AddForward that asked for it too, since
			// only a log line has the engine look at the forward again.
			if first != nil {
				first <- err
				first = nil
			} else if err.Error() != logged {
				p.Logf("%s: forward %s failed: %v", p.Name, spec, err)
			}
			if reply != nil {
				reply <- err
				reply = nil
			}
			logged = err.Error()
			if reply = p.pause(ctx, &backoff, kick); ctx.Err() != nil {
				return
			}
			continue
		}
		backoff, logged = p.baseBackoff, ""
		p.mu.Lock()
		f.proc, f.up, f.applied, f.retrying, f.err, f.portRefused = proc, up, true, false, "", false
		p.mu.Unlock()
		p.Logf("%s: forward %s", p.Name, spec)
		if first != nil {
			first <- nil
			first = nil
		}
		if reply != nil {
			reply <- nil
			reply = nil
		}
	running:
		for {
			select {
			case <-ctx.Done():
				break running
			case <-proc.exited:
				break running
			case r := <-kick: // asked just as it got applied
				r <- nil
			}
		}
		if ctx.Err() != nil {
			proc.stop()
			p.mu.Lock()
			f.proc, f.up = nil, [2]int{}
			p.mu.Unlock()
			return
		}
		// The port is free from the moment ssh exited: say so before
		// reading why, which may wait on a child holding its stderr.
		p.mu.Lock()
		f.proc, f.up, f.applied, f.retrying, f.err, f.portRefused = nil, [2]int{}, false, true, "ssh exited", false
		p.mu.Unlock()
		p.Notify()
		<-proc.drained
		msg := exitMessage(proc.stderr.Lines())
		p.mu.Lock()
		f.err = msg
		p.mu.Unlock()
		p.Logf("%s: forward %s lost: %s", p.Name, spec, msg)
		if reply = p.pause(ctx, &backoff, kick); ctx.Err() != nil {
			return
		}
	}
}

// pause waits out *backoff, then lengthens it, or until a channel sent on
// kick asks for an attempt now, which it returns with *backoff left as it
// is; or until ctx ends.
func (p *perProcess) pause(ctx context.Context, backoff *time.Duration, kick <-chan chan error) chan error {
	t := time.NewTimer(*backoff)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return nil
	case <-t.C:
		*backoff = p.nextBackoff(*backoff)
		return nil
	case r := <-kick:
		return r
	}
}

// maxForwardLaunches is how many forwards may be logging in at once. Each
// is a whole ssh login, and sshd by default (MaxStartups 10:30:100) starts
// dropping unauthenticated connections beyond 10.
const maxForwardLaunches = 4

// portRefusedError is a forward's launch failing because its local port
// could not be bound: the check before ssh starts could not listen there,
// or ssh said it could not.
type portRefusedError struct{ err error }

func (e *portRefusedError) Error() string { return e.err.Error() }
func (e *portRefusedError) Unwrap() error { return e.err }

// refusesPort reports whether msg, why a forward's ssh exited, is ssh
// saying it could not bind the local port.
func refusesPort(msg string) bool {
	return strings.Contains(msg, "Could not request local forwarding") || strings.Contains(msg, "bind [")
}

// checkLocalPort fails with a *portRefusedError when another process holds
// the loopback port that a forward's ssh is about to bind, so ssh is not
// started against it. It binds 127.0.0.1, the address ssh binds, with
// p.listen, which is netbind.Listen: on Windows that asks for exclusive use
// and so sees a holder there that a plain bind would not. It does not bind
// the wildcard address, as netbind.LoopbackProbe does on Windows: that
// would collide with the engine's own relay on [::1] for the same port, and
// so refuse every loopback forward and passthrough. A holder on the
// wildcard address alone is seen on Linux only; elsewhere ssh's bind
// succeeds beside it too, and loopback clients reach ssh. Another process
// can still take the port before ssh binds it; ssh then exits under
// ExitOnForwardFailure and launchForward reports that as a refused port.
func (p *perProcess) checkLocalPort(local int) error {
	l, err := p.listen("tcp", fmt.Sprintf("127.0.0.1:%d", local))
	if oserr.AddrInUse(err) {
		return &portRefusedError{fmt.Errorf("bind [127.0.0.1]:%d: Address already in use", local)}
	}
	if err != nil {
		return &portRefusedError{fmt.Errorf("bind [127.0.0.1]:%d: %w", local, err)}
	}
	l.Close()
	return nil
}

// launchForward starts the ssh that carries f and waits until it listens,
// holding one of the launch slots while it does: an `ssh -N -L` from f's
// local port, or for f's relay two -L forwards from free loopback ports,
// which it returns. It fails when a port is taken, when ssh exits first,
// after connectTimeout, or when ctx ends; the process is then reaped. A
// failure to bind f's local port is a *portRefusedError.
func (p *perProcess) launchForward(ctx context.Context, f *perProcessForward) (*sshProc, [2]int, error) {
	p.mu.Lock()
	relayed, listening := f.relayed, f.relay != nil
	p.mu.Unlock()
	if !relayed {
		proc, err := p.launchListener(ctx, []int{f.local}, "-L", forwardSpec(f.local, f.remote))
		return proc, [2]int{}, err
	}
	if !listening {
		if err := p.listenRelay(f); err != nil {
			return nil, [2]int{}, err // a *portRefusedError for f's own port
		}
	}
	// The ports are picked here, and one may be taken before ssh binds it:
	// it is tried once more with others. It is no fault of f's own port.
	err := errors.New("no two free loopback ports for the relay's forwards")
	for range 2 {
		var up [2]int
		var specs []string
		for family := range 2 {
			var perr error
			if up[family], perr = p.freePort(); perr != nil {
				return nil, [2]int{}, perr
			}
			specs = append(specs, "-L", fmt.Sprintf("127.0.0.1:%d:%s", up[family], relayTarget(family, f.remote)))
		}
		if up[0] == up[1] {
			continue
		}
		var proc *sshProc
		proc, err = p.launchListener(ctx, up[:], specs...)
		if err == nil {
			return proc, up, nil
		}
		var refused *portRefusedError
		if !errors.As(err, &refused) {
			return nil, [2]int{}, err
		}
		err = errors.New(err.Error())
	}
	return nil, [2]int{}, err
}

// launchListener is launchForward for an ssh with the forwards args from
// the loopback ports, which it checks are free first, and is ready once
// it listens on the last.
func (p *perProcess) launchListener(ctx context.Context, ports []int, args ...string) (*sshProc, error) {
	select {
	case p.launchSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-p.launchSlots }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, port := range ports {
		if err := p.checkLocalPort(port); err != nil {
			return nil, err
		}
	}
	spec := strings.Join(args, " ")
	stderr := newForwardStderr(ports[len(ports)-1])
	proc, err := p.startProc(p.args(append([]string{"-N"}, args...)...), stderr)
	if err != nil {
		return nil, fmt.Errorf("start ssh: %w", err)
	}
	timeout := time.NewTimer(p.connectTimeout)
	defer timeout.Stop()
	select {
	case <-stderr.ready:
		return proc, nil
	case <-proc.exited:
		<-proc.drained
		msg := exitMessage(stderr.Lines())
		err := fmt.Errorf("ssh %s: %s", spec, msg)
		if refusesPort(msg) {
			return nil, &portRefusedError{err}
		}
		return nil, err
	case <-timeout.C:
		proc.stop()
		return nil, fmt.Errorf("ssh %s: timed out after %s", spec, p.connectTimeout)
	case <-ctx.Done():
		proc.stop()
		return nil, ctx.Err()
	}
}

// serverWindows says whether the server of the link being made, or up,
// runs Windows, as the software it announces says, asking it once per
// link. Unlike a ControlMaster session's, the check asks no shell: a
// server whose software says nothing is taken to be POSIX.
func (p *perProcess) serverWindows(ctx context.Context) bool {
	p.mu.Lock()
	if p.winKnown {
		w := p.windows
		p.mu.Unlock()
		return w
	}
	p.mu.Unlock()
	sw, err := p.Software(ctx)
	windows, _ := WindowsSoftware(sw)
	windows = windows && err == nil
	if ctx.Err() != nil {
		return windows // stopping: what it found says nothing
	}
	p.mu.Lock()
	p.winKnown, p.windows = true, windows
	p.mu.Unlock()
	return windows
}

// specOf is how f is named in the log.
func (p *perProcess) specOf(f *perProcessForward) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if f.relayed {
		return relaySpec(f.local, f.remote)
	}
	return forwardSpec(f.local, f.remote)
}

// listenRelay has f carried by a relay listening on its local port, for a
// Windows server, with ssh's two -L forwards launched next. The caller
// holds fwdMu.
func (p *perProcess) listenRelay(f *perProcessForward) error {
	r, err := startRelay(f.local, f.remote, func(ctx context.Context, family int) (net.Conn, error) {
		p.mu.Lock()
		port := f.up[family]
		p.mu.Unlock()
		if port == 0 {
			return nil, errForwardDown
		}
		var d net.Dialer
		return d.DialContext(ctx, "tcp", "127.0.0.1:"+strconv.Itoa(port))
	}, func(format string, args ...any) {
		p.Logf("%s: "+format, append([]any{p.Name}, args...)...)
	})
	if err != nil {
		return fmt.Errorf("forward %s: %w", relaySpec(f.local, f.remote), err)
	}
	p.mu.Lock()
	f.relay = r
	p.mu.Unlock()
	return nil
}

// closeRelay closes f's relay, if it has one, with its connections.
func (p *perProcess) closeRelay(f *perProcessForward) {
	p.mu.Lock()
	r := f.relay
	f.relay = nil
	p.mu.Unlock()
	if r != nil {
		r.close()
	}
}
