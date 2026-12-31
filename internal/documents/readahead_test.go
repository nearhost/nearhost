package documents

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"
)

// fakeReaderAt is data read through ReadAt, which counts its calls. Calls
// for an offset that blocked accepts wait until release is closed.
type fakeReaderAt struct {
	data    []byte
	blocked func(off int64) bool
	release chan struct{}
	// most is the most bytes one call gives, or 0 for no limit, and fail
	// the error in place of io.EOF where data ends.
	most int
	fail error

	mu             sync.Mutex
	calls, waiting int
}

// ReadAt reads data at off, once release lets it.
func (r *fakeReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	r.calls++
	wait := r.blocked != nil && r.blocked(off)
	if wait {
		r.waiting++
	}
	r.mu.Unlock()
	if wait {
		<-r.release
		r.mu.Lock()
		r.waiting--
		r.mu.Unlock()
	}
	if off >= int64(len(r.data)) {
		return 0, r.end()
	}
	want := len(p)
	if r.most > 0 && len(p) > r.most {
		p = p[:r.most]
	}
	n := copy(p, r.data[off:])
	if n < want {
		// As sftp.File does, whether the file ends here or the server
		// gave less than it was asked for.
		return n, r.end()
	}
	return n, nil
}

func (r *fakeReaderAt) end() error {
	if r.fail != nil {
		return r.fail
	}
	return io.EOF
}

// counts returns how many calls were made and how many are blocked.
func (r *fakeReaderAt) counts() (calls, waiting int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.waiting
}

// randomBytes returns n bytes that differ from place to place.
func randomBytes(n int) []byte {
	b := make([]byte, n)
	src := rand.NewChaCha8([32]byte{1})
	_, _ = src.Read(b)
	return b
}

// eventually fails unless ok becomes true within 5 seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); {
		if time.Now().After(end) {
			t.Fatalf("after 5 seconds, not yet: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// nothingToClose is the close function of a readAhead over a fake.
func nothingToClose() error { return nil }

// waitClosed fails unless a's file closes within 5 seconds.
func waitClosed(t *testing.T, a *readAhead) {
	t.Helper()
	select {
	case <-a.closed():
	case <-time.After(5 * time.Second):
		t.Fatal("the file was never closed")
	}
}

func TestReadAheadGivesTheFile(t *testing.T) {
	data := randomBytes(3<<20 + 7)
	for _, step := range []int{1, 32 << 10, 1 << 20} {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			a := newReadAhead(&fakeReaderAt{data: data}, int64(len(data)), nothingToClose)
			defer a.Close()
			got := make([]byte, 0, len(data))
			buf := make([]byte, step)
			for {
				n, err := a.Read(buf)
				got = append(got, buf[:n]...)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if !bytes.Equal(got, data) {
				t.Errorf("read %d bytes that differ from the file's %d", len(got), len(data))
			}
		})
	}
}

// Seeks to the end and back, which http.ServeContent makes for the size, read
// nothing, and a range as small as a player's first costs one read.
func TestReadAheadReadsNoMoreThanAsked(t *testing.T) {
	r := &fakeReaderAt{data: randomBytes(8 << 20)}
	a := newReadAhead(r, int64(len(r.data)), nothingToClose)
	if n, err := a.Seek(0, io.SeekEnd); err != nil || n != 8<<20 {
		t.Errorf("Seek to the end = %d, %v", n, err)
	}
	if n, err := a.Seek(0, io.SeekStart); err != nil || n != 0 {
		t.Errorf("Seek to the start = %d, %v", n, err)
	}
	if calls, _ := r.counts(); calls != 0 {
		t.Errorf("%d reads before the first Read, want none", calls)
	}
	got := make([]byte, 2)
	if _, err := io.ReadFull(a, got); err != nil || !bytes.Equal(got, r.data[:2]) {
		t.Errorf("read %x, %v; want %x", got, err, r.data[:2])
	}
	// Every read has returned once the file has closed, so none is missed.
	a.Close()
	waitClosed(t, a)
	if calls, _ := r.counts(); calls != 1 {
		t.Errorf("%d reads for 2 bytes, want 1", calls)
	}
}

func TestReadAheadSeek(t *testing.T) {
	a := newReadAhead(&fakeReaderAt{data: []byte("0123456789")}, 10, nothingToClose)
	defer a.Close()
	for _, c := range []struct {
		offset int64
		whence int
		at     int64
	}{{4, io.SeekStart, 4}, {2, io.SeekCurrent, 6}, {-3, io.SeekEnd, 7}, {5, io.SeekEnd, 15}} {
		if at, err := a.Seek(c.offset, c.whence); err != nil || at != c.at {
			t.Errorf("Seek(%d, %d) = %d, %v; want %d", c.offset, c.whence, at, err, c.at)
		}
	}
	if n, err := a.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		t.Errorf("Read past the end = %d, %v; want io.EOF", n, err)
	}
	if _, err := a.Seek(-1, io.SeekStart); err == nil {
		t.Error("Seek before the start gave no error")
	}
	if _, err := a.Seek(0, 3); err == nil {
		t.Error("Seek with an unknown whence gave no error")
	}
}

func TestReadAheadKeepsToItsWindow(t *testing.T) {
	const chunks = 40
	r := &fakeReaderAt{data: randomBytes(chunks * readChunk)}
	a := newReadAhead(r, int64(len(r.data)), nothingToClose)
	defer a.Close()
	buf := make([]byte, readChunk)
	for i := range chunks {
		if _, err := io.ReadFull(a, buf); err != nil {
			t.Fatal(err)
		}
		// i chunks were taken before this one, which still counted.
		if calls, _ := r.counts(); calls-i > readWindow {
			t.Fatalf("%d reads with %d chunks taken: more than %d ahead", calls, i, readWindow)
		}
	}
}

// blockedWindow returns a readAhead of 80 chunks whose window is full of
// blocked reads, with a Read waiting for the first of them. The Read's
// result, of up to 100 bytes, comes on the channel. Reads from the file's
// second half are blocked only when all is set.
func blockedWindow(t *testing.T, all bool, closeFile func() error) (*fakeReaderAt, *readAhead, chan readResult) {
	t.Helper()
	const from = 10 * readChunk
	r := &fakeReaderAt{data: randomBytes(80 * readChunk), release: make(chan struct{})}
	r.blocked = func(off int64) bool { return off >= from && (all || off < int64(len(r.data)/2)) }
	a := newReadAhead(r, int64(len(r.data)), closeFile)
	if _, err := io.CopyN(io.Discard, a, from); err != nil {
		t.Fatal(err)
	}
	got := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 100)
		n, err := a.Read(buf)
		got <- readResult{buf[:n], err}
	}()
	eventually(t, "a window of blocked reads", func() bool {
		_, waiting := r.counts()
		return waiting == readWindow
	})
	return r, a, got
}

// readResult is what one Read gave.
type readResult struct {
	b   []byte
	err error
}

// result returns what comes on got, failing if nothing does for 5 seconds.
func result(t *testing.T, got chan readResult) readResult {
	t.Helper()
	select {
	case r := <-got:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("Read did not return")
		return readResult{}
	}
}

func TestReadAheadSeeksPastBlockedReads(t *testing.T) {
	r, a, got := blockedWindow(t, false, nothingToClose)
	defer a.Close()
	defer close(r.release)
	half := int64(len(r.data) / 2)
	if _, err := a.Seek(half, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	// The Read that was waiting goes on from the new place, and so does the
	// next one.
	first := result(t, got)
	if first.err != nil || len(first.b) == 0 || !bytes.Equal(first.b, r.data[half:half+int64(len(first.b))]) {
		t.Errorf("the waiting Read gave %d bytes, %v; want those at the new place", len(first.b), first.err)
	}
	next := make([]byte, 100)
	n, err := a.Read(next)
	at := half + int64(len(first.b))
	if err != nil || n == 0 || !bytes.Equal(next[:n], r.data[at:at+int64(n)]) {
		t.Errorf("the next Read gave %d bytes, %v; want those that follow", n, err)
	}
	if _, waiting := r.counts(); waiting != readWindow {
		t.Errorf("%d reads still blocked, want all %d", waiting, readWindow)
	}
}

// However often the reader moves while reads hang, the reads left behind
// never exceed a window and the one the reader waits for.
func TestReadAheadBoundsAbandonedReads(t *testing.T) {
	r, a, got := blockedWindow(t, true, nothingToClose)
	defer a.Close()
	last := int64(0)
	for i := range 20 {
		last = int64(50+i) * readChunk
		if _, err := a.Seek(last, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the waiting Read at the new place", func() bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.next >= last
		})
	}
	a.mu.Lock()
	reading := a.reading
	a.mu.Unlock()
	if reading != readWindow+1 {
		t.Errorf("%d reads under way after 20 seeks, want %d", reading, readWindow+1)
	}
	close(r.release)
	if g := result(t, got); g.err != nil || len(g.b) == 0 || !bytes.Equal(g.b, r.data[last:last+int64(len(g.b))]) {
		t.Errorf("Read gave %d bytes, %v; want those at the last place", len(g.b), g.err)
	}
}

func TestReadAheadClosesOnceItsReadsReturn(t *testing.T) {
	closes := make(chan struct{}, 2)
	r, a, got := blockedWindow(t, true, func() error {
		closes <- struct{}{}
		return nil
	})
	ended := make(chan error, 1)
	go func() { ended <- a.Close() }()
	select {
	case err := <-ended:
		if err != nil {
			t.Errorf("Close = %v", err)
		}
	case <-time.After(2 * time.Second):
		close(r.release)
		t.Fatal("Close waits for blocked reads")
	}
	if g := result(t, got); !errors.Is(g.err, fs.ErrClosed) {
		t.Errorf("the waiting Read gave %v, want fs.ErrClosed", g.err)
	}
	if _, err := a.Read(make([]byte, 1)); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Read after Close gave %v, want fs.ErrClosed", err)
	}
	if _, err := a.Seek(0, io.SeekStart); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("Seek after Close gave %v, want fs.ErrClosed", err)
	}
	if err := a.Close(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("a second Close = %v, want fs.ErrClosed", err)
	}
	if len(closes) != 0 {
		t.Error("the file was closed with reads under way")
	}
	close(r.release)
	waitClosed(t, a)
	if len(closes) != 1 {
		t.Errorf("the file was closed %d times, want once", len(closes))
	}
}

// http.ServeContent reads several ranges in a goroutine that can still be
// reading and seeking when the handler closes the file.
func TestReadAheadCloseAlongsideReadAndSeek(t *testing.T) {
	data := randomBytes(20 * readChunk)
	for range 50 {
		a := newReadAhead(&fakeReaderAt{data: data}, int64(len(data)), nothingToClose)
		started := make(chan struct{})
		ended := make(chan error, 1)
		go func() {
			buf := make([]byte, 32<<10)
			for i := 0; ; i++ {
				if _, err := a.Seek(int64(i%20)*readChunk, io.SeekStart); err != nil {
					ended <- err
					return
				}
				if _, err := a.Read(buf); err != nil {
					ended <- err
					return
				}
				if i == 3 {
					close(started)
				}
			}
		}()
		<-started
		a.Close()
		if err := <-ended; !errors.Is(err, fs.ErrClosed) {
			t.Fatalf("reading ended with %v, want fs.ErrClosed", err)
		}
		waitClosed(t, a)
	}
}

func TestReadAheadErrorsComeAfterTheBytesBeforeThem(t *testing.T) {
	lost := errors.New("connection lost")
	data := randomBytes(3*readChunk + 1000)
	for _, c := range []struct {
		name string
		fail error
		want error
	}{
		{"a read that fails", lost, lost},
		{"a file cut short", nil, io.ErrUnexpectedEOF},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newReadAhead(&fakeReaderAt{data: data, fail: c.fail}, 10*readChunk, nothingToClose)
			defer a.Close()
			got, err := io.ReadAll(a)
			if !errors.Is(err, c.want) || !bytes.Equal(got, data) {
				t.Errorf("read %d bytes, %v; want the %d there are, then %v", len(got), err, len(data), c.want)
			}
			if _, err := a.Read(make([]byte, 1)); !errors.Is(err, c.want) {
				t.Errorf("the next Read gave %v, want %v again", err, c.want)
			}
		})
	}
}

// A server may answer a read with less than was asked for before the file's
// end, and pkg/sftp calls that io.EOF.
func TestReadAheadGoesOnAfterAShortRead(t *testing.T) {
	data := randomBytes(readChunk + 1000)
	a := newReadAhead(&fakeReaderAt{data: data, most: 30_000}, int64(len(data)), nothingToClose)
	defer a.Close()
	if got, err := io.ReadAll(a); err != nil || !bytes.Equal(got, data) {
		t.Errorf("read %d bytes, %v; want all %d", len(got), err, len(data))
	}
}

// openFS is an FS whose Open gives file.
type openFS struct {
	LocalFS
	file File
}

// Open returns f.file.
func (f openFS) Open(context.Context, string, string, string) (File, string, error) {
	return f.file, "clip.mp4", nil
}

// held returns how many calls and files hold p's client for server.
func held(p *Pool, server string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.clients[server].busy
}

func TestPoolHoldsTheClientForReadsStillUnderWay(t *testing.T) {
	r, a, got := blockedWindow(t, true, nothingToClose)
	p := newTestPool(t, &dialer{fss: []FS{openFS{file: sftpFile{a, nil}}}}, 0)
	fsys, err := p.Open(context.Background(), "apollo")
	if err != nil {
		t.Fatal(err)
	}
	f, _, err := fsys.Open(context.Background(), "/", "", "/clip.mp4")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	result(t, got)
	// Time for a release that waits for nothing to be seen.
	time.Sleep(20 * time.Millisecond)
	if n := held(p, "apollo"); n != 1 {
		t.Errorf("the client is held %d times with reads under way, want 1", n)
	}
	close(r.release)
	eventually(t, "the client released", func() bool { return held(p, "apollo") == 0 })
}

// cutWriter is a response whose reader goes away: once it has taken limit
// bytes it calls cut, and every later Write fails when gone is set.
type cutWriter struct {
	header http.Header
	limit  int
	cut    func()
	gone   bool
	n      int
	isCut  bool
}

func (w *cutWriter) Header() http.Header { return w.header }
func (w *cutWriter) WriteHeader(int)     {}

// Write counts b.
func (w *cutWriter) Write(b []byte) (int, error) {
	if w.isCut && w.gone {
		return 0, errors.New("the browser has gone")
	}
	w.n += len(b)
	if w.n >= w.limit && !w.isCut {
		w.isCut = true
		w.cut()
	}
	return len(b), nil
}

// clipOverPool puts a clip.mp4 of size bytes in a fixture's tree on server
// "apollo", served through a pool over an SFTP server in this process. stop
// ends that server's connection and returns what it reported.
func clipOverPool(t *testing.T, size int) (f *fixture, p *Pool, stop func() string) {
	t.Helper()
	f = newFixture(t)
	if err := os.WriteFile(filepath.Join(f.root, "clip.mp4"), randomBytes(size), 0o644); err != nil {
		t.Fatal(err)
	}
	client, stop := sftpOver(t, f.dir, memoryPipe)
	p = newTestPool(t, &dialer{fss: []FS{volumeFS{SFTPFS(client)}}}, 0)
	f.tree = f.table.Add("apollo", f.root, "claude", "clip.mp4")
	f.h = NewHandler(f.table, f.media, p.Open)
	return f, p, stop
}

func TestScrubbingLeavesNothingOpen(t *testing.T) {
	const size = 20 << 20
	for name, ranges := range map[string]func(from int) string{
		"one range":      func(from int) string { return fmt.Sprintf("bytes=%d-", from) },
		"several ranges": func(from int) string { return fmt.Sprintf("bytes=%d-%d,%d-", from, from+3<<20, from+4<<20) },
	} {
		t.Run(name, func(t *testing.T) {
			f, p, stop := clipOverPool(t, size)
			// The first request dials, so the count after it is what
			// the client and server need.
			if rec := f.ask(t, "GET", "clip.mp4", "Range", "bytes=0-1"); rec.Code != http.StatusPartialContent {
				t.Fatalf("the first range: %d", rec.Code)
			}
			eventually(t, "the first range's file closed", func() bool { return held(p, "apollo") == 0 })
			before := runtime.NumGoroutine()
			for i := range 50 {
				ctx, cancel := context.WithCancel(context.Background())
				req := httptest.NewRequest("GET", "/d/"+f.tree.ID+"/clip.mp4", nil).WithContext(ctx)
				req.Header.Set("Range", ranges(i*300_000))
				w := &cutWriter{header: http.Header{}, limit: readChunk, cut: cancel, gone: true}
				f.h.ServeHTTP(w, req)
				cancel()
				if !w.isCut || w.n >= size/2 {
					t.Fatalf("request %d sent %d bytes, want it cut after the first chunk", i, w.n)
				}
			}
			eventually(t, "the pool's client released", func() bool { return held(p, "apollo") == 0 })
			eventually(t, "the goroutines ended", func() bool { return runtime.NumGoroutine() <= before })
			if left := stop(); left != "" {
				t.Errorf("the server still had files open: %s", left)
			}
		})
	}
}

func TestServerDropsMidStream(t *testing.T) {
	const size = 20 << 20
	f, p, stop := clipOverPool(t, size)
	var dropped time.Time
	w := &cutWriter{header: http.Header{}, limit: 1 << 20, cut: func() {
		stop()
		dropped = time.Now()
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.h.ServeHTTP(w, httptest.NewRequest("GET", "/d/"+f.tree.ID+"/clip.mp4", nil))
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never returned")
	}
	if took := time.Since(dropped); !w.isCut || took > 2*time.Second {
		t.Errorf("the handler returned %v after the drop, want at most 2s", took)
	}
	if w.n >= size {
		t.Errorf("sent all %d bytes over a dropped connection", w.n)
	}
	eventually(t, "the pool's client released", func() bool { return held(p, "apollo") == 0 })
}
