package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/netbind"
	"github.com/nearhost/nearhost/internal/oserr"
)

// A Windows server's sshd resolves "localhost" in a -L forward to ::1 alone
// and does not fall back to 127.0.0.1, so an app bound only to 127.0.0.1
// (or 0.0.0.0) would get no connection through `-L 127.0.0.1:L:localhost:R`.
// Linux sshd tries every address. For a Windows server the forward is a
// relay instead: nearhost listens on 127.0.0.1:L itself, and ssh carries
// two plain forwards for the route, one to 127.0.0.1:R and one to [::1]:R,
// which only nearhost dials. Each connection goes to 127.0.0.1:R, and, when
// nothing answers there, to [::1]:R. What can reach the server through the
// route is what -L gave: that one port, on its loopback addresses.

// The server's loopback addresses, as the relay names them.
const (
	relayIPv4 = 0
	relayIPv6 = 1
	// relayUnknown is a relay that has not yet seen which answers.
	relayUnknown = -1
)

// relayHost is the server's loopback address of each family, as a -L
// forward's target names it.
var relayHost = [2]string{"127.0.0.1", "[::1]"}

// relayName is the address of each family as the log names it.
var relayName = [2]string{"127.0.0.1", "::1"}

// relaySpec is how a relay is named in the log, where a -L forward is
// named by its forwardSpec.
func relaySpec(local, remote int) string {
	return fmt.Sprintf("127.0.0.1:%d → 127.0.0.1|::1:%d", local, remote)
}

// relayTarget is the target of the -L that carries a relay's connections to
// family's address on the server, port remote.
func relayTarget(family, remote int) string {
	return relayHost[family] + ":" + strconv.Itoa(remote)
}

// maxReplay is the most a client may say before the relay knows which of
// the server's loopback addresses answers. It is kept to say again to the
// next address; past it the relay stays with the address it is trying.
const maxReplay = 256 << 10

// fallbackWindow is how soon after the connection was made a close without
// a word means nothing listens at the address, and the next is tried. ssh's
// -L accepts the connection at once, then closes it when the server cannot
// connect; Windows takes about 2s to give up on a refused loopback port. A
// close that comes later is the app's, and the client is told.
const fallbackWindow = 3 * time.Second

// relay is one forward to a Windows server: a listener on 127.0.0.1:local
// whose connections reach the server's port remote at whichever of its
// loopback addresses answers.
type relay struct {
	local, remote int
	ln            net.Listener
	// dial connects to the server's address of family through ssh's -L for
	// it, failing when that is not up: the connection is then closed, as
	// one to a -L whose ssh is gone is refused.
	dial func(ctx context.Context, family int) (net.Conn, error)
	// logf logs a change in which address answers.
	logf func(format string, args ...any)
	// window is fallbackWindow, shorter in tests.
	window time.Duration
	// learned is the family that answered last, or relayUnknown. Once known,
	// only it is tried; a close from it without a word is passed to the
	// client, and the next connection tries both again. So an app restarted
	// on the other address costs one failed request.
	learned atomic.Int32
	// lastLogged is the family last logged as answering, or relayUnknown;
	// silent whether "nothing answers" is logged since anything answered.
	lastLogged atomic.Int32
	silent     atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

// startRelay listens on 127.0.0.1:local, as ssh's -L would, and relays its
// connections to the server's port remote, reaching each address with
// dial. A port that cannot be bound is a *portRefusedError.
func startRelay(local, remote int, dial func(ctx context.Context, family int) (net.Conn, error), logf func(format string, args ...any)) (*relay, error) {
	return startRelayWithin(local, remote, dial, logf, fallbackWindow)
}

// startRelayWithin is startRelay with a fallback window of window, which
// tests shorten.
func startRelayWithin(local, remote int, dial func(ctx context.Context, family int) (net.Conn, error), logf func(format string, args ...any), window time.Duration) (*relay, error) {
	ln, err := netbind.Listen("tcp", "127.0.0.1:"+strconv.Itoa(local))
	if oserr.AddrInUse(err) {
		return nil, &portRefusedError{fmt.Errorf("bind [127.0.0.1]:%d: Address already in use", local)}
	}
	if err != nil {
		return nil, &portRefusedError{fmt.Errorf("bind [127.0.0.1]:%d: %w", local, err)}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &relay{local: local, remote: remote, ln: ln, dial: dial, logf: logf, window: window,
		ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}}
	r.learned.Store(relayUnknown)
	r.lastLogged.Store(relayUnknown)
	r.wg.Add(1)
	go r.serve()
	return r, nil
}

// close stops listening, ends every connection the relay carries, and
// waits until they have ended.
func (r *relay) close() {
	r.cancel()
	r.ln.Close()
	r.mu.Lock()
	r.closed = true
	for c := range r.conns {
		c.Close()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// track adds c to the connections close ends, or closes it and reports
// false once the relay is closing.
func (r *relay) track(c net.Conn) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		c.Close()
		return false
	}
	r.conns[c] = struct{}{}
	return true
}

// drop closes c and forgets it.
func (r *relay) drop(c net.Conn) {
	c.Close()
	r.mu.Lock()
	delete(r.conns, c)
	r.mu.Unlock()
}

func (r *relay) serve() {
	defer r.wg.Done()
	for {
		c, err := r.ln.Accept()
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			// A passing failure, such as too many open files: wait, as
			// net/http does, rather than spin.
			select {
			case <-r.ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		if !r.track(c) {
			return
		}
		r.wg.Add(1)
		go r.handle(c)
	}
}

// handle carries one client connection until both directions have ended,
// or either fails.
func (r *relay) handle(client net.Conn) {
	defer r.wg.Done()
	defer r.drop(client)
	cr := newClientReader(client)
	up, pending := r.pick(client, cr)
	if up == nil {
		cr.stop()
		return
	}
	defer r.drop(up)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := io.Copy(client, up); err != nil {
			client.Close() // the app's side failed: so does the client's
			return
		}
		closeWrite(client)
	}()
	// The write pick left in flight lands first, then what the client
	// reader holds, then the rest straight from the client.
	if pending != nil && <-pending != nil {
		cr.stop()
		up.Close()
	} else if cr.handOver(up) {
		io.Copy(up, client)
	}
	closeWrite(up)
	<-done
}

// clientReader reads a client's connection, a chunk at a time, while the
// relay picks the address that answers, then hands over to a plain copy.
type clientReader struct {
	in chan []byte // what the client says; closed once the reader stops
	// abort makes the reader drop what it holds and stop; handoff makes it
	// stop before its next read, once what it has read is taken.
	abort, handoff chan struct{}
	// ended is whether the client's connection ended, set before in closes.
	ended atomic.Bool
}

func newClientReader(c net.Conn) *clientReader {
	cr := &clientReader{in: make(chan []byte), abort: make(chan struct{}), handoff: make(chan struct{})}
	go func() {
		defer close(cr.in)
		for {
			select {
			case <-cr.handoff:
				return
			case <-cr.abort:
				return
			default:
			}
			buf := make([]byte, 32<<10)
			n, err := c.Read(buf)
			if n > 0 {
				select {
				case cr.in <- buf[:n]:
				case <-cr.abort:
					return
				}
			}
			if err != nil {
				cr.ended.Store(true)
				return
			}
		}
	}()
	return cr
}

// stop has the reader drop what it holds. A read in flight ends when the
// client's connection is closed.
func (cr *clientReader) stop() { close(cr.abort) }

// handOver writes to up what the reader still holds, its read in flight
// included, and reports whether the client's connection is still open for
// a plain copy to go on with.
func (cr *clientReader) handOver(up net.Conn) bool {
	close(cr.handoff)
	for b := range cr.in {
		if _, err := up.Write(b); err != nil {
			cr.stop()
			return false
		}
	}
	return !cr.ended.Load()
}

// pick finds the address on the server that answers: it tries each in
// turn, saying to each what the client has said so far, and returns the
// connection to the first whose app says anything, which it has passed on
// to the client, and the result of the write to it still in flight, or
// nil for none. It returns nil when none answers, the relay closes, or the
// forwards are down.
func (r *relay) pick(client net.Conn, cr *clientReader) (up net.Conn, pending <-chan error) {
	learned := int(r.learned.Load())
	order := []int{relayIPv4, relayIPv6}
	if learned != relayUnknown {
		order = []int{learned}
	}
	var said []byte
	stay := false // the client said more than maxReplay: no going back
	inDone := false
	for _, family := range order {
		ended := false // the client's end is passed on to c
		start := time.Now()
		c, err := r.dial(r.ctx, family)
		if err != nil {
			return nil, nil // the forwards are down, or the relay is closing
		}
		if !r.track(c) {
			return nil, nil
		}
		// One write at a time is in flight, on its own, so that an answer
		// the app sends before it reads is not held up behind it.
		var writing chan error
		write := func(b []byte) {
			ch := make(chan error, 1)
			writing = ch
			go func() {
				_, err := c.Write(b)
				ch <- err
			}()
		}
		if len(said) > 0 {
			write(said)
		}
		reply := make(chan []byte, 1)
		go func() {
			buf := make([]byte, 32<<10)
			n, _ := c.Read(buf)
			reply <- buf[:n]
		}()
	wait:
		for {
			var src <-chan []byte
			if writing == nil && !inDone {
				src = cr.in
			}
			if writing == nil && inDone && !ended {
				closeWrite(c)
				ended = true
			}
			select {
			case b, ok := <-src:
				if !ok {
					inDone = true
					continue
				}
				write(b)
				if !stay {
					if len(said)+len(b) > maxReplay {
						stay, said = true, nil
					} else {
						said = append(said, b...)
					}
				}
			case <-writing:
				writing = nil // a failed write shows in the reply
			case b := <-reply:
				if len(b) > 0 {
					r.answered(family)
					if _, err := client.Write(b); err != nil {
						r.drop(c)
						return nil, nil
					}
					return c, writing
				}
				r.drop(c)
				if inDone && !stay && len(said) == 0 {
					// The client left having said nothing, as a browser's
					// spare connection does, and the app closed after it:
					// that says nothing of the app.
					return nil, nil
				}
				if learned != relayUnknown {
					// The address that answered no longer does: the client
					// is told, and the next connection tries both again.
					r.learned.CompareAndSwap(int32(learned), relayUnknown)
					return nil, nil
				}
				if stay || time.Since(start) > r.window || r.ctx.Err() != nil {
					return nil, nil
				}
				break wait
			}
		}
	}
	if !r.silent.Swap(true) {
		r.logf("nothing answers on port %d of the server, at 127.0.0.1 or ::1", r.remote)
	}
	return nil, nil
}

// answered notes that the app at family's address said something, and logs
// a change from the address that answered before.
func (r *relay) answered(family int) {
	r.learned.Store(int32(family))
	r.silent.Store(false)
	if prev := r.lastLogged.Swap(int32(family)); prev != relayUnknown && prev != int32(family) {
		r.logf("port %d of the server answers on %s now, not %s", r.remote, relayName[family], relayName[prev])
	}
}

// closeWrite ends c's sending side, so the far end reads its end, or closes
// c when it has none to end alone.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
		return
	}
	c.Close()
}

// errForwardDown is a relay's dial while ssh's -L for the address is not
// up.
var errForwardDown = errors.New("the forward to the server is down")
