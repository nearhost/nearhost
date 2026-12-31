package testutil

import (
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// delayPipe is an in-memory pipe that gives each write to its reader delay
// after it was made, and never limits how much is on its way.
type delayPipe struct {
	delay *atomic.Int64 // a time.Duration
	rest  []byte        // what the reader has yet to take of a write

	mu     sync.Mutex
	came   *sync.Cond // a write or Close has come
	sent   []delayed
	closed bool
}

// delayed is one write and when its reader gets it.
type delayed struct {
	b   []byte
	due time.Time
}

// NewDelayPipe returns both ends of an in-memory pipe that gives each write to
// its reader delay, a time.Duration, after it was made, and never limits how
// much is on its way.
func NewDelayPipe(delay *atomic.Int64) (io.Reader, io.WriteCloser) {
	p := &delayPipe{delay: delay}
	p.came = sync.NewCond(&p.mu)
	return p, p
}

// Write puts a copy of b on its way.
func (p *delayPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, io.ErrClosedPipe
	}
	p.sent = append(p.sent, delayed{append([]byte(nil), b...), time.Now().Add(time.Duration(p.delay.Load()))})
	p.came.Signal()
	return len(b), nil
}

// Read gives the next bytes once they are due, and io.EOF after Close, which
// drops what is still on its way. Only one Read may run at a time.
func (p *delayPipe) Read(b []byte) (int, error) {
	if len(p.rest) == 0 {
		d, ok := p.next()
		if !ok {
			return 0, io.EOF
		}
		time.Sleep(time.Until(d.due))
		p.rest = d.b
	}
	n := copy(b, p.rest)
	p.rest = p.rest[n:]
	return n, nil
}

// next waits for a write and takes it; ok is false once the pipe is closed.
func (p *delayPipe) next() (d delayed, ok bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.sent) == 0 && !p.closed {
		p.came.Wait()
	}
	if p.closed {
		return delayed{}, false
	}
	d, p.sent = p.sent[0], p.sent[1:]
	return d, true
}

// Close ends the pipe for both ends.
func (p *delayPipe) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.came.Broadcast()
	return nil
}
