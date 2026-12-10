package transport

import (
	"context"
	"encoding/binary"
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
// relay instead: nearhost listens on 127.0.0.1:L itself and takes each
// connection through the session's dynamic forward (ssh -D, SOCKS5) to
// 127.0.0.1:R, and, when nothing answers there, to [::1]:R.

// relaySpec is how a relay is named in the log, where a -L forward is
// named by its forwardSpec.
func relaySpec(local, remote int) string {
	return fmt.Sprintf("127.0.0.1:%d → 127.0.0.1|::1:%d via socks", local, remote)
}

// maxReplay is the most a client may say before the relay knows which of
// the server's loopback addresses answers. It is kept to say again to the
// next address; past it the relay stays with the address it is trying.
const maxReplay = 1 << 20

// socksHandshakeTimeout bounds the SOCKS5 exchange with ssh's dynamic
// forward, which is on this machine.
const socksHandshakeTimeout = 10 * time.Second

// relay is one forward to a Windows server: a listener on 127.0.0.1:local
// whose connections reach the server's port remote through the dynamic
// forward that socks names.
type relay struct {
	local, remote int
	ln            net.Listener
	// socks is the address of the dynamic forward that is up, "" while
	// there is none: a connection is then closed at once, as one to a -L
	// whose ssh is gone is refused.
	socks func() string
	// dial asks the dynamic forward for a connection to target.
	dial func(ctx context.Context, socks, target string) (net.Conn, error)
	// ipv6First is whether [::1] answered last, so it is tried first.
	ipv6First atomic.Bool

	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

// startRelay listens on 127.0.0.1:local, as ssh's -L would, and relays its
// connections to the server's port remote through the dynamic forward
// socks names, asking it with dial: socks5Dial but in tests. A port that
// cannot be bound is a *portRefusedError.
func startRelay(local, remote int, socks func() string, dial func(ctx context.Context, socks, target string) (net.Conn, error)) (*relay, error) {
	ln, err := netbind.Listen("tcp", "127.0.0.1:"+strconv.Itoa(local))
	if oserr.AddrInUse(err) {
		return nil, &portRefusedError{fmt.Errorf("bind [127.0.0.1]:%d: Address already in use", local)}
	}
	if err != nil {
		return nil, &portRefusedError{fmt.Errorf("bind [127.0.0.1]:%d: %w", local, err)}
	}
	ctx, cancel := context.WithCancel(context.Background())
	r := &relay{local: local, remote: remote, ln: ln, socks: socks, dial: dial,
		ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}}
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
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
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

// targets are the server's addresses for the port, the one that answered
// last first.
func (r *relay) targets() []string {
	v4, v6 := "127.0.0.1:"+strconv.Itoa(r.remote), "[::1]:"+strconv.Itoa(r.remote)
	if r.ipv6First.Load() {
		return []string{v6, v4}
	}
	return []string{v4, v6}
}

// handle carries one client connection until both directions have ended,
// or either fails.
func (r *relay) handle(client net.Conn) {
	defer r.wg.Done()
	defer r.drop(client)
	stop := make(chan struct{})
	defer close(stop)
	in := make(chan []byte)
	go readInto(client, in, stop)
	up, inDone := r.pick(client, in)
	if up == nil {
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
	if !inDone {
		for b := range in {
			if _, err := up.Write(b); err != nil {
				break
			}
		}
		closeWrite(up)
	}
	<-done
}

// readInto sends what c says on in, a chunk at a time, and closes in once
// c has ended, or stop has.
func readInto(c net.Conn, in chan<- []byte, stop <-chan struct{}) {
	defer close(in)
	for {
		buf := make([]byte, 32<<10)
		n, err := c.Read(buf)
		if n > 0 {
			select {
			case in <- buf[:n]:
			case <-stop:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// pick finds the address on the server that answers: it tries each of
// targets in turn, saying to each what the client has said so far, and
// returns the connection to the first whose app says anything, which it
// has passed on to the client, with whether the client has ended its side.
// ssh's dynamic forward accepts every request at once and only closes the
// connection when the server could not connect, so a connection that
// closes before it says a word is an address nothing listens on. It
// returns nil when none answers, the relay closes, or there is no dynamic
// forward.
func (r *relay) pick(client net.Conn, in <-chan []byte) (up net.Conn, inDone bool) {
	socks := r.socks()
	if socks == "" {
		return nil, false
	}
	var said []byte
	stay := false // the client said more than maxReplay: no going back
	for _, target := range r.targets() {
		c, err := r.dial(r.ctx, socks, target)
		if err != nil {
			if r.ctx.Err() != nil {
				return nil, false
			}
			continue
		}
		if !r.track(c) {
			return nil, false
		}
		// What fails here is seen in the reply: the connection closes.
		if len(said) > 0 {
			c.Write(said)
		}
		if inDone {
			closeWrite(c)
		}
		reply := make(chan []byte, 1)
		go func() {
			buf := make([]byte, 32<<10)
			n, _ := c.Read(buf)
			reply <- buf[:n]
		}()
	wait:
		for {
			src := in
			if inDone {
				src = nil
			}
			select {
			case b, ok := <-src:
				if !ok {
					inDone = true
					closeWrite(c)
					continue
				}
				c.Write(b)
				if !stay {
					if len(said)+len(b) > maxReplay {
						stay, said = true, nil
					} else {
						said = append(said, b...)
					}
				}
			case b := <-reply:
				if len(b) > 0 {
					r.ipv6First.Store(target[0] == '[')
					if _, err := client.Write(b); err != nil {
						r.drop(c)
						return nil, false
					}
					return c, inDone
				}
				r.drop(c)
				if stay || r.ctx.Err() != nil {
					return nil, false
				}
				break wait
			}
		}
	}
	return nil, false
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

// socks5Dial asks the SOCKS5 server at socks, ssh's dynamic forward, for a
// connection to target, an IP address and port, and returns it.
func socks5Dial(ctx context.Context, socks, target string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	ip := net.ParseIP(host)
	port, err := strconv.Atoi(portStr)
	if ip == nil || err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("socks5: bad target %q", target)
	}
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", socks)
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(socksHandshakeTimeout))
	if err := socks5Handshake(c, ip, port); err != nil {
		c.Close()
		return nil, fmt.Errorf("socks5 %s: %w", target, err)
	}
	c.SetDeadline(time.Time{})
	return c, nil
}

// socks5Handshake asks for no authentication, then for a connection to
// ip and port, and reads the answer.
func socks5Handshake(c net.Conn, ip net.IP, port int) error {
	if _, err := c.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var method [2]byte
	if _, err := io.ReadFull(c, method[:]); err != nil {
		return err
	}
	if method[0] != 5 || method[1] != 0 {
		return fmt.Errorf("refused the method: % x", method)
	}
	req := []byte{5, 1, 0}
	if v4 := ip.To4(); v4 != nil {
		req = append(append(req, 1), v4...)
	} else {
		req = append(append(req, 4), ip.To16()...)
	}
	req = binary.BigEndian.AppendUint16(req, uint16(port))
	if _, err := c.Write(req); err != nil {
		return err
	}
	var head [4]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return err
	}
	if head[0] != 5 || head[1] != 0 {
		return fmt.Errorf("refused: reply %d", head[1])
	}
	var skip int
	switch head[3] {
	case 1:
		skip = 4
	case 4:
		skip = 16
	case 3:
		var n [1]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return err
		}
		skip = int(n[0])
	default:
		return fmt.Errorf("bad address type %d", head[3])
	}
	_, err := io.ReadFull(c, make([]byte, skip+2))
	return err
}
