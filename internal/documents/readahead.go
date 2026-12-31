package documents

import (
	"errors"
	"io"
	"io/fs"
	"sync"
)

const (
	readChunk  = 256 << 10 // one ReadAt, which sftp splits into 8 concurrent packets
	readWindow = 16        // chunks in flight or waiting: 4 MiB a stream
)

// readAhead reads a file in order through an io.ReaderAt, asking for the
// chunks after the reader's place before it gets there, so a slow round trip
// is waited for once and not for every read. The window of chunks starts at
// one and doubles with each chunk handed over, up to readWindow: a small
// range costs one read. A reader that moves out of the window starts a new
// one, and doesn't wait for the old one's reads.
//
// Read, Seek and Close may be called alongside each other: http.ServeContent
// reads several ranges in a goroutine that can outlive the handler's Close.
type readAhead struct {
	r         io.ReaderAt
	size      int64
	closeFile func() error
	gone      chan struct{} // closed once closeFile has returned

	mu      sync.Mutex
	changed sync.Cond // a read returned, the reader moved, or Close
	pos     int64     // the reader's place
	window  []*chunk  // consecutive, the first holding pos once Read has placed it
	next    int64     // where the chunk after the window starts
	ahead   int       // how many chunks the window may hold
	reading int       // reads under way, those of dropped chunks included
	ended   bool      // Close was called
}

// chunk is a piece of the file, len(buf) bytes from off. Once done is set, n
// of them were read, and err says why when that isn't all.
type chunk struct {
	off  int64
	buf  []byte
	done bool
	n    int
	err  error
}

// end is the offset just past c.
func (c *chunk) end() int64 { return c.off + int64(len(c.buf)) }

// newReadAhead reads size bytes of r in order, keeping up to readWindow
// chunks ahead of the reader. close closes r, once no read uses it.
func newReadAhead(r io.ReaderAt, size int64, close func() error) *readAhead {
	a := &readAhead{r: r, size: size, closeFile: close, gone: make(chan struct{}), ahead: 1}
	a.changed.L = &a.mu
	return a
}

// Read gives the bytes at the reader's place, waiting for the first of them
// only. A file that ends before size gives io.ErrUnexpectedEOF there.
func (a *readAhead) Read(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for {
		switch {
		case a.ended:
			return 0, fs.ErrClosed
		case len(p) == 0:
			return 0, nil
		case a.pos >= a.size:
			return 0, io.EOF
		}
		a.place()
		a.fill()
		if len(a.window) > 0 && a.window[0].done {
			break
		}
		a.changed.Wait()
	}
	c := a.window[0]
	at := int(a.pos - c.off)
	n := copy(p, c.buf[min(at, c.n):c.n])
	if n == 0 {
		return 0, c.err
	}
	a.pos += int64(n)
	if a.pos == c.end() {
		a.dropFirst()
		a.ahead = min(2*a.ahead, readWindow)
	}
	return n, nil
}

// place drops the chunks before the reader's place, or, when it is outside
// the window, all of them, and starts a new window there. It is done when
// something is read, not by Seek, so that the seeks to the end and back that
// http.ServeContent makes for the size keep what was read.
func (a *readAhead) place() {
	if len(a.window) > 0 && a.pos >= a.window[0].off {
		for len(a.window) > 0 && a.pos >= a.window[0].end() {
			a.dropFirst()
		}
	} else {
		a.window = nil
	}
	if len(a.window) == 0 && a.pos != a.next {
		a.next, a.ahead = a.pos, 1
	}
}

// dropFirst takes the first chunk out of the window, and out of the array
// under it, which would keep its bytes in memory.
func (a *readAhead) dropFirst() {
	a.window[0] = nil
	a.window = a.window[1:]
}

// fill starts reads until the window is full. Dropped chunks whose reads are
// still under way count too, but the chunk at the reader's place is read even
// when those alone make a whole window. So a file never holds more than
// readWindow+1 chunks.
func (a *readAhead) fill() {
	held := a.reading
	for _, c := range a.window {
		if c.done {
			held++
		}
	}
	for ; a.next < a.size && len(a.window) < a.ahead; held++ {
		if held > readWindow || (held == readWindow && len(a.window) > 0) {
			return
		}
		c := &chunk{off: a.next, buf: make([]byte, min(readChunk, a.size-a.next))}
		a.window = append(a.window, c)
		a.next = c.end()
		a.reading++
		go a.fetch(c)
	}
}

// fetch reads c, and closes the file when Close was called and no other read
// is under way.
func (a *readAhead) fetch(c *chunk) {
	n, err := a.readFull(c.buf, c.off)
	a.mu.Lock()
	c.n, c.err, c.done = n, err, true
	a.reading--
	last := a.ended && a.reading == 0
	a.mu.Unlock()
	a.changed.Broadcast()
	if last {
		a.finish()
	}
}

// readFull fills buf from off, or says why it couldn't. A server may answer
// with less than it was asked for, which pkg/sftp gives as io.EOF wherever it
// is in the file, so only a read that gives nothing is the file's end.
func (a *readAhead) readFull(buf []byte, off int64) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := a.r.ReadAt(buf[n:], off+int64(n))
		n += m
		switch {
		case n == len(buf):
		case err != nil && !errors.Is(err, io.EOF):
			return n, err
		case m == 0:
			return n, io.ErrUnexpectedEOF
		}
	}
	return n, nil
}

// Seek moves the reader and reads nothing. The end is size, without asking
// the server.
func (a *readAhead) Seek(offset int64, whence int) (int64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ended {
		return 0, fs.ErrClosed
	}
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += a.pos
	case io.SeekEnd:
		offset += a.size
	default:
		return 0, errors.New("documents: seek from an unknown place")
	}
	if offset < 0 {
		return 0, errors.New("documents: seek to before the file's start")
	}
	a.pos = offset
	a.changed.Broadcast()
	return offset, nil
}

// Close ends reading at once, a waiting Read included. The file itself closes
// after the last read under way returns, and in the background even with none,
// as that takes a round trip; closed says when. An error from it has no one
// left to go to, so it is dropped.
func (a *readAhead) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ended {
		return fs.ErrClosed
	}
	a.ended = true
	a.window = nil
	a.changed.Broadcast()
	if a.reading == 0 {
		go a.finish()
	}
	return nil
}

// finish closes the file.
func (a *readAhead) finish() {
	_ = a.closeFile()
	close(a.gone)
}

// closed is closed once the file itself has, some time after Close.
func (a *readAhead) closed() <-chan struct{} { return a.gone }
