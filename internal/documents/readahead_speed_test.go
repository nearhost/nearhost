//go:build !race

package documents

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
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

// newDelayPipe returns both ends of a delayPipe.
func newDelayPipe(delay *atomic.Int64) (io.Reader, io.WriteCloser) {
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

// timedWriter is a response that counts its bytes and calls start when it
// begins.
type timedWriter struct {
	header http.Header
	start  func()
	n      int64
}

func (w *timedWriter) Header() http.Header { return w.header }
func (w *timedWriter) WriteHeader(int)     { w.start() }

// Write counts b.
func (w *timedWriter) Write(b []byte) (int, error) {
	w.n += int64(len(b))
	return len(b), nil
}

// The handler's response is compared with WriteTo, pkg/sftp's own way to read
// a whole file fast, over a connection with a 50 ms round trip. The delay
// starts with the response, so the checks before it aren't timed.
func TestReadAheadKeepsUpWithWriteTo(t *testing.T) {
	if testing.Short() {
		t.Skip("reads 400 MB over a slow connection")
	}
	const size = 100 << 20
	f := newFixture(t)
	clip := filepath.Join(f.root, "clip.mp4")
	if err := os.WriteFile(clip, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(clip, size); err != nil {
		t.Fatal(err)
	}
	var delay atomic.Int64
	client, _ := sftpOver(t, f.dir, func() (io.Reader, io.WriteCloser) { return newDelayPipe(&delay) })
	fsys := volumeFS{SFTPFS(client)}
	f.h = NewHandler(f.table, func(context.Context, string) (FS, error) { return fsys, nil })
	// timed returns how long read takes from its call to start, with the
	// delay on from there.
	timed := func(read func(start func()) int64) time.Duration {
		t.Helper()
		var began time.Time
		n := read(func() {
			delay.Store(int64(25 * time.Millisecond))
			began = time.Now()
		})
		took := time.Since(began)
		delay.Store(0)
		if n != size {
			t.Fatalf("read %d bytes, want %d", n, size)
		}
		return took
	}
	writeTo := func(start func()) int64 {
		file, err := client.Open(serverPath(f.root) + "/clip.mp4")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		start()
		n, err := file.WriteTo(io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	response := func(start func()) int64 {
		w := &timedWriter{header: http.Header{}, start: start}
		f.h.ServeHTTP(w, httptest.NewRequest("GET", "/d/"+f.tree.ID+"/clip.mp4", nil))
		return w.n
	}
	want := min(timed(writeTo), timed(writeTo))
	got := min(timed(response), timed(response))
	t.Logf("100 MB with a 50 ms round trip: WriteTo %v, the handler %v (%.2f times)", want, got, got.Seconds()/want.Seconds())
	if got.Seconds() > 1.2*want.Seconds() {
		t.Errorf("the handler took %v, more than 1.2 times WriteTo's %v", got, want)
	}
}
