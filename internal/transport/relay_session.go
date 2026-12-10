package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
)

// sessionRelay is a relay of a Session and the two unix-socket -L forwards
// of its master that carry its connections, one to each of the server's
// loopback addresses. The sockets are in a folder only this user can open,
// so nothing new listens on a TCP port.
type sessionRelay struct {
	r     *relay
	paths [2]string
	specs [2]string
}

// relayDir is the folder of the relays' sockets, in the run directory.
func (s *Session) relayDir() string {
	return filepath.Join(s.runDir, "r")
}

// applyForward forwards local to remote on the current master: with ssh's
// -L, or for a Windows server with a relay (see relay). It holds no
// session lock; the caller holds fwdMu.
func (s *Session) applyForward(ctx context.Context, local, remote int) error {
	if !s.serverWindows(ctx) {
		return s.controlForward(ctx, "forward", local, remote)
	}
	key := forwardKey(local, remote)
	s.mu.Lock()
	gen := s.launches
	have := s.relays[key] != nil
	s.mu.Unlock()
	if have {
		return nil // listening since an earlier pass on this master
	}
	dir := s.relayDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("forward %s: %w", relaySpec(local, remote), err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("forward %s: %w", relaySpec(local, remote), err)
	}
	sr := &sessionRelay{}
	for family := range 2 {
		sr.paths[family] = filepath.Join(dir, strconv.Itoa(local)+"."+strconv.Itoa(4+2*family))
		sr.specs[family] = sr.paths[family] + ":" + relayTarget(family, remote)
		// A forward the master still has for the spec, from a pass whose
		// relay was not kept, would make it answer "found existing
		// forwarding" while its socket is gone: it is cancelled first. A
		// socket a master that has gone left behind would refuse the bind.
		s.controlSpec(ctx, "cancel", sr.specs[family])
		os.Remove(sr.paths[family])
		if err := s.controlSpec(ctx, "forward", sr.specs[family]); err != nil {
			s.cancelLegs(ctx, sr, family, false)
			return fmt.Errorf("forward %s: %w", relaySpec(local, remote), err)
		}
	}
	r, err := startRelay(local, remote, sr.dial, func(format string, args ...any) {
		s.Logf("%s: "+format, append([]any{s.Name}, args...)...)
	})
	if err != nil {
		s.cancelLegs(ctx, sr, 2, false)
		return fmt.Errorf("forward %s: %w", relaySpec(local, remote), err)
	}
	sr.r = r
	s.mu.Lock()
	// closeRelays, which the master's end runs without fwdMu, may have come
	// meanwhile: a relay for a master that has gone is not kept.
	gone := s.relaysClosedGen == gen || s.launches != gen
	if !gone {
		s.relays[key] = sr
	}
	s.mu.Unlock()
	if gone {
		r.close()
		// Most likely the master has gone, and the cancels fail; if it has
		// not, its forwards are not left listening at sockets now gone.
		s.cancelLegs(ctx, sr, 2, true)
		return fmt.Errorf("forward %s: the connection to the server ended", relaySpec(local, remote))
	}
	s.Logf("%s: forward %s via %s and %s", s.Name, relaySpec(local, remote), sr.paths[relayIPv4], sr.paths[relayIPv6])
	return nil
}

// dial connects to the socket of family's forward.
func (sr *sessionRelay) dial(ctx context.Context, family int) (net.Conn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", sr.paths[family])
	if err != nil {
		return nil, errors.Join(errForwardDown, err)
	}
	return c, nil
}

// removeSockets removes the relay's sockets, which ssh leaves.
func (sr *sessionRelay) removeSockets() {
	for _, p := range sr.paths {
		if p != "" {
			os.Remove(p)
		}
	}
}

// cancelLegs cancels the first n of sr's forwards on the master, then
// removes the sockets. A cancel that fails is logged unless quiet: the
// forward goes with the master in any case.
func (s *Session) cancelLegs(ctx context.Context, sr *sessionRelay, n int, quiet bool) {
	for family := range n {
		if err := s.controlSpec(ctx, "cancel", sr.specs[family]); err != nil && !quiet {
			s.Logf("%s: %v", s.Name, err)
		}
	}
	sr.removeSockets()
}

// cancelRelay closes sr and cancels its forwards.
func (s *Session) cancelRelay(ctx context.Context, sr *sessionRelay) {
	sr.r.close()
	s.cancelLegs(ctx, sr, 2, false)
	s.Logf("%s: cancel %s", s.Name, relaySpec(sr.r.local, sr.r.remote))
}

// serverWindows says whether the server of the current master runs
// Windows, asking it (see probeWindows) once per master.
func (s *Session) serverWindows(ctx context.Context) bool {
	s.mu.Lock()
	gen := s.launches
	if s.winGen == gen && gen != 0 {
		w := s.windows
		s.mu.Unlock()
		return w
	}
	s.mu.Unlock()
	w := s.probeWindows(ctx)
	if ctx.Err() != nil {
		return w // stopping: what the probe found says nothing
	}
	s.mu.Lock()
	if s.launches == gen {
		s.winGen, s.windows = gen, w
	}
	s.mu.Unlock()
	return w
}

// closeRelays closes every relay, and the connections they carry, once the
// master has gone, as its -L forwards went with it, and removes their
// sockets. They stay desired, and listen again when the forwards are
// re-applied. It takes no fwdMu: an AddForward or CancelForward may hold
// it, waiting on the master that has gone; applyForward drops a relay it
// makes for a master after this.
func (s *Session) closeRelays() {
	s.mu.Lock()
	all := s.relays
	s.relays = map[string]*sessionRelay{}
	s.relaysClosedGen = s.launches
	s.mu.Unlock()
	for _, sr := range all {
		sr.r.close()
		sr.removeSockets()
	}
}
