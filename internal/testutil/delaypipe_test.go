package testutil

import (
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

func TestDelayPipe(t *testing.T) {
	var delay atomic.Int64
	delay.Store(int64(30 * time.Millisecond))
	r, w := NewDelayPipe(&delay)
	started := time.Now()
	if _, err := w.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(r, got); err != nil || string(got) != "hello" {
		t.Fatalf("read %q, %v", got, err)
	}
	if took := time.Since(started); took < 30*time.Millisecond {
		t.Errorf("read after %v, want 30ms at least", took)
	}
}

// However much is on its way, a write doesn't wait for the reader.
func TestDelayPipeNeverLimitsWrites(t *testing.T) {
	r, w := NewDelayPipe(new(atomic.Int64))
	const writes = 100_000
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range writes {
			w.Write([]byte("x"))
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("a write waits for the reader")
	}
	if n, err := io.ReadFull(r, make([]byte, writes)); err != nil {
		t.Errorf("read %d of %d, %v", n, writes, err)
	}
}

func TestDelayPipeClosed(t *testing.T) {
	r, w := NewDelayPipe(new(atomic.Int64))
	waiting := make(chan error)
	go func() {
		_, err := r.Read(make([]byte, 1))
		waiting <- err
	}()
	w.Close()
	w.Close()
	if err := <-waiting; err != io.EOF {
		t.Errorf("a read that waited: %v, want EOF", err)
	}
	for range 100 {
		if n, err := w.Write([]byte("x")); n != 0 || !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("a write once closed: %d, %v", n, err)
		}
	}
	if _, err := r.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("a read once closed: %v, want EOF", err)
	}
}
