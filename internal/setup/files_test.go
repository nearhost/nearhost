package setup

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeConn is an open connection that counts its closes.
type fakeConn struct {
	id     int
	mu     sync.Mutex
	closed int
}

func (c *fakeConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed > 0
}

// fakeTimers is a clock whose timers fire only when the test says.
type fakeTimers struct {
	mu     sync.Mutex
	timers []*fakeTimer
}

type fakeTimer struct {
	d       time.Duration
	f       func()
	stopped bool
}

func (t *fakeTimer) Stop() bool {
	was := !t.stopped
	t.stopped = true
	return was
}

func (ft *fakeTimers) after(d time.Duration, f func()) Timer {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	t := &fakeTimer{d: d, f: f}
	ft.timers = append(ft.timers, t)
	return t
}

// fire runs every timer not stopped, as the clock passing d would.
func (ft *fakeTimers) fire() {
	ft.mu.Lock()
	var due []*fakeTimer
	for _, t := range ft.timers {
		if !t.stopped {
			t.stopped = true
			due = append(due, t)
		}
	}
	ft.mu.Unlock()
	for _, t := range due {
		t.f()
	}
}

func (ft *fakeTimers) last() *fakeTimer {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	if len(ft.timers) == 0 {
		return nil
	}
	return ft.timers[len(ft.timers)-1]
}

type opener struct {
	mu     sync.Mutex
	opened []*fakeConn
	err    error
}

func (o *opener) open(context.Context) (*fakeConn, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return nil, o.err
	}
	c := &fakeConn{id: len(o.opened) + 1}
	o.opened = append(o.opened, c)
	return c, nil
}

func (o *opener) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.opened)
}

func newTestFiles(timers *fakeTimers) *Files[*fakeConn] {
	return NewFiles(FilesOptions[*fakeConn]{
		Close: func(c *fakeConn) error {
			c.mu.Lock()
			c.closed++
			c.mu.Unlock()
			return nil
		},
		Broken:    func(err error) bool { return errors.Is(err, errBroken) },
		AfterFunc: timers.after,
	})
}

var errBroken = errors.New("connection lost")

func TestFilesReusesOneConnectionPerServer(t *testing.T) {
	timers := &fakeTimers{}
	f := newTestFiles(timers)
	op := &opener{}
	ctx := context.Background()
	var seen []int
	for range 3 {
		if err := f.Use(ctx, "mini", op.open, func(c *fakeConn) error { seen = append(seen, c.id); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if op.count() != 1 || seen[0] != 1 || seen[2] != 1 {
		t.Errorf("opened %d, used %v; want one connection for three requests", op.count(), seen)
	}
	if err := f.Use(ctx, "vps", op.open, func(*fakeConn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if op.count() != 2 {
		t.Errorf("another server opened %d in all, want 2", op.count())
	}
	if tm := timers.last(); tm == nil || tm.d != FilesIdle {
		t.Errorf("idle timer %+v, want %v", tm, FilesIdle)
	}
}

func TestFilesClosesAfterIdleAndOpensAgain(t *testing.T) {
	timers := &fakeTimers{}
	f := newTestFiles(timers)
	op := &opener{}
	ctx := context.Background()
	if err := f.Use(ctx, "mini", op.open, func(*fakeConn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	timers.fire()
	if !op.opened[0].isClosed() {
		t.Fatal("the connection was not closed once idle")
	}
	if err := f.Use(ctx, "mini", op.open, func(c *fakeConn) error {
		if c.isClosed() {
			t.Error("a request got a closed connection")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if op.count() != 2 {
		t.Errorf("opened %d, want a new one after the idle close", op.count())
	}
}

// A timer that fires while a request holds the connection closes nothing:
// the request in flight keeps it, and the idle clock starts again after.
func TestFilesIdleCloseWaitsForARequestInFlight(t *testing.T) {
	timers := &fakeTimers{}
	f := newTestFiles(timers)
	op := &opener{}
	ctx := context.Background()
	if err := f.Use(ctx, "mini", op.open, func(*fakeConn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	stale := timers.last()
	inside := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error)
	go func() {
		done <- f.Use(ctx, "mini", op.open, func(c *fakeConn) error {
			close(inside)
			<-release
			if c.isClosed() {
				return errors.New("closed under the request")
			}
			return nil
		})
	}()
	<-inside
	// The timer stopped when the request came: fire it anyway, as a timer
	// already on its way to the lock would.
	stale.f()
	if op.opened[0].isClosed() {
		t.Error("the idle close ran during a request")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	stale.f()
	if op.opened[0].isClosed() {
		t.Error("an old timer closed the connection a later request renewed")
	}
	timers.fire()
	if !op.opened[0].isClosed() {
		t.Error("the connection was not closed once idle after the request")
	}
}

func TestFilesRunsOneRequestAtATimePerServer(t *testing.T) {
	f := newTestFiles(&fakeTimers{})
	op := &opener{}
	ctx := context.Background()
	var mu sync.Mutex
	in, most := 0, 0
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_ = f.Use(ctx, "mini", op.open, func(*fakeConn) error {
				mu.Lock()
				in++
				most = max(most, in)
				mu.Unlock()
				time.Sleep(time.Millisecond)
				mu.Lock()
				in--
				mu.Unlock()
				return nil
			})
		})
	}
	wg.Wait()
	if most != 1 || op.count() != 1 {
		t.Errorf("%d at once, %d opened; want 1 and 1", most, op.count())
	}
}

func TestFilesDropsABrokenConnectionAndAFailedOpen(t *testing.T) {
	f := newTestFiles(&fakeTimers{})
	op := &opener{}
	ctx := context.Background()
	if err := f.Use(ctx, "mini", op.open, func(*fakeConn) error { return errBroken }); !errors.Is(err, errBroken) {
		t.Fatalf("Use = %v", err)
	}
	if !op.opened[0].isClosed() {
		t.Error("a broken connection was kept")
	}
	// A plain error, such as a folder that is not there, keeps it.
	plain := errors.New("no such folder")
	_ = f.Use(ctx, "mini", op.open, func(*fakeConn) error { return plain })
	_ = f.Use(ctx, "mini", op.open, func(*fakeConn) error { return nil })
	if op.count() != 2 {
		t.Errorf("opened %d, want 2", op.count())
	}

	op.err = errors.New("refused")
	if err := f.Use(ctx, "vps", op.open, func(*fakeConn) error { t.Error("ran without a connection"); return nil }); err == nil {
		t.Error("a failed open was not returned")
	}
	op.err = nil
	if err := f.Use(ctx, "vps", op.open, func(*fakeConn) error { return nil }); err != nil {
		t.Errorf("after a failed open: %v", err)
	}
}

// A request whose context ends mid-read cuts its connection, as quitting the
// form does, so a read stuck on a server that stopped answering ends.
func TestFilesCutsTheConnectionWhenTheRequestEnds(t *testing.T) {
	f := newTestFiles(&fakeTimers{})
	op := &opener{}
	ctx, cancel := context.WithCancel(context.Background())
	err := f.Use(ctx, "mini", op.open, func(c *fakeConn) error {
		cancel()
		for !c.isClosed() {
			time.Sleep(time.Millisecond)
		}
		return errors.New("read cut")
	})
	if err == nil {
		t.Fatal("no error")
	}
	if err := f.Use(context.Background(), "mini", op.open, func(c *fakeConn) error {
		if c.isClosed() {
			t.Error("got the cut connection")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if op.count() != 2 {
		t.Errorf("opened %d, want 2", op.count())
	}
}

// A request that waits for another's turn gives up when its context ends.
func TestFilesWaitEndsWithTheContext(t *testing.T) {
	f := newTestFiles(&fakeTimers{})
	op := &opener{}
	inside, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = f.Use(context.Background(), "mini", op.open, func(*fakeConn) error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := f.Use(ctx, "mini", op.open, func(*fakeConn) error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting Use = %v", err)
	}
	close(release)
}

func TestFilesCloseEndsEverything(t *testing.T) {
	f := newTestFiles(&fakeTimers{})
	op := &opener{}
	ctx := context.Background()
	_ = f.Use(ctx, "mini", op.open, func(*fakeConn) error { return nil })
	inside, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = f.Use(ctx, "vps", op.open, func(*fakeConn) error {
			close(inside)
			<-release
			return nil
		})
	}()
	<-inside
	f.Close()
	if !op.opened[0].isClosed() {
		t.Error("an idle connection outlived Close")
	}
	if op.opened[1].isClosed() {
		t.Error("Close cut a request in flight")
	}
	close(release)
	<-done
	if !op.opened[1].isClosed() {
		t.Error("the connection in use was not closed once its request ended")
	}
	if err := f.Use(ctx, "mini", op.open, func(*fakeConn) error { return nil }); err == nil {
		t.Error("Use after Close worked")
	}
}

// A request that runs past the timeout, as one on a half-open connection
// does, has its connection cut and returns ErrStalled; the next request
// opens another, so the server's turn is not held for ever.
func TestFilesTimeoutCutsAStalledRequest(t *testing.T) {
	timers := &fakeTimers{}
	f := NewFiles(FilesOptions[*fakeConn]{
		Close: func(c *fakeConn) error {
			c.mu.Lock()
			c.closed++
			c.mu.Unlock()
			return nil
		},
		AfterFunc: timers.after,
		Timeout:   20 * time.Millisecond,
	})
	op := &opener{}
	ctx := context.Background()
	err := f.Use(ctx, "mini", op.open, func(c *fakeConn) error {
		for !c.isClosed() {
			time.Sleep(time.Millisecond)
		}
		return errors.New("read on a closed connection")
	})
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("stalled Use = %v", err)
	}
	if err := f.Use(ctx, "mini", op.open, func(c *fakeConn) error {
		if c.isClosed() {
			t.Error("got the stalled connection")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if op.count() != 2 {
		t.Errorf("opened %d, want 2", op.count())
	}
	if f := NewFiles(FilesOptions[*fakeConn]{}); f.opts.Timeout != FilesCallTimeout {
		t.Errorf("default timeout %v", f.opts.Timeout)
	}
}
