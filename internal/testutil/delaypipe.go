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
	delay  *atomic.Int64 // a time.Duration
	sent   chan delayed
	closed chan struct{}
	once   sync.Once
	rest   []byte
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
	// Room for far more writes than the reads of one window need.
	p := &delayPipe{delay: delay, sent: make(chan delayed, 1<<16), closed: make(chan struct{})}
	return p, p
}

// Write puts a copy of b on its way.
func (p *delayPipe) Write(b []byte) (int, error) {
	select {
	case <-p.closed:
		return 0, io.ErrClosedPipe
	case p.sent <- delayed{append([]byte(nil), b...), time.Now().Add(time.Duration(p.delay.Load()))}:
		return len(b), nil
	}
}

// Read gives the next bytes once they are due, and io.EOF after Close.
func (p *delayPipe) Read(b []byte) (int, error) {
	if len(p.rest) == 0 {
		select {
		case <-p.closed:
			return 0, io.EOF
		case d := <-p.sent:
			time.Sleep(time.Until(d.due))
			p.rest = d.b
		}
	}
	n := copy(b, p.rest)
	p.rest = p.rest[n:]
	return n, nil
}

// Close ends the pipe for both ends.
func (p *delayPipe) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}
