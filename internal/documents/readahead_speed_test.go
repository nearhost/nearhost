//go:build !race

package documents

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/testutil"
)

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
	client, _ := sftpOver(t, f.dir, func() (io.Reader, io.WriteCloser) { return testutil.NewDelayPipe(&delay) })
	fsys := volumeFS{SFTPFS(client)}
	f.h = NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return fsys, nil })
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

// Every range a player asks for repeats the checks on the file's path, so
// they must not take a round trip for each folder. The answer is timed against
// 12 round trips made one after another over the same connection, which a busy
// machine slows as well.
func TestSeekingADeepFileIsPrompt(t *testing.T) {
	if testing.Short() {
		t.Skip("times requests over a slow connection")
	}
	f := newFixture(t)
	deep := strings.Repeat("d/", 12) + "clip.mp4"
	f.write(t, deep, "0123456789")
	var delay atomic.Int64
	client, _ := sftpOver(t, f.dir, func() (io.Reader, io.WriteCloser) { return testutil.NewDelayPipe(&delay) })
	slow := SFTPFS(client).(sftpFS)
	real := slow.lstat
	slow.lstat = pinAbove(f.dir, real)
	fsys := volumeFS{slow}
	f.h = NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return fsys, nil })
	delay.Store(int64(25 * time.Millisecond))
	defer delay.Store(0)
	seek := func() time.Duration {
		t.Helper()
		req := httptest.NewRequest("GET", "/d/"+f.tree.ID+"/"+deep, nil)
		req.Header.Set("Range", "bytes=5-6")
		rec := httptest.NewRecorder()
		began := time.Now()
		f.h.ServeHTTP(rec, req)
		took := time.Since(began)
		if rec.Code != http.StatusPartialContent || rec.Body.String() != "56" {
			t.Fatalf("status %d, body %q; want the range", rec.Code, rec.Body.String())
		}
		return took
	}
	roundTrips := func() time.Duration {
		t.Helper()
		began := time.Now()
		for range 12 {
			if _, err := real(serverPath(f.root)); err != nil {
				t.Fatal(err)
			}
		}
		return time.Since(began)
	}
	for range 3 {
		got, limit := seek(), roundTrips()
		t.Logf("2 bytes of a file 12 folders deep with a 50 ms round trip: %v; 12 round trips: %v", got, limit)
		if got <= limit {
			return
		}
	}
	t.Error("the range took more than 12 round trips, three times over")
}
