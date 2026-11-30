package setup

import (
	"context"
	"errors"
	"sync"
	"time"
)

// FilesIdle is how long a server's files stay open with no request.
const FilesIdle = 2 * time.Minute

// FilesCallTimeout is how long one request may use a server's files.
const FilesCallTimeout = 30 * time.Second

// ErrFilesClosed is what Files.Use returns once Close has run.
var ErrFilesClosed = errors.New("the core is shutting down")

// ErrStalled is what Files.Use returns when a request ran out of its
// Timeout: the server stopped answering, and its connection was closed.
var ErrStalled = errors.New("the server stopped answering")

// Timer is a timer that can be stopped, as *time.Timer is.
type Timer interface{ Stop() bool }

// FilesOptions is how Files closes a connection, tells a broken one, and
// keeps time.
type FilesOptions[C any] struct {
	// Close ends a connection.
	Close func(C) error
	// Broken reports whether an error a request returned means its
	// connection is no use any more, so the next request opens another.
	// Nil means none does.
	Broken func(error) bool
	// Idle is how long a connection stays open unused; 0 is FilesIdle.
	Idle time.Duration
	// Timeout bounds each request's use of a connection, so one stalled
	// on a half-open connection cannot hold the server's turn; 0 is
	// FilesCallTimeout.
	Timeout time.Duration
	// AfterFunc runs f once d has passed; nil is time.AfterFunc. Tests
	// replace it.
	AfterFunc func(d time.Duration, f func()) Timer
}

// Files keeps one open connection to each server's files, as the core's
// API walks a server's folders: each request reuses it, one request at a
// time per server, and a connection unused for Idle is closed. Requests to
// different servers do not wait for each other.
type Files[C any] struct {
	opts FilesOptions[C]

	mu     sync.Mutex
	conns  map[string]*filesEntry[C]
	closed bool
}

// filesEntry is one server's connection.
type filesEntry[C any] struct {
	// turn is held by the request using the connection: one at a time.
	turn chan struct{}
	// conn is the connection while open is set; both are only touched by
	// the request holding turn, or under Files.mu once users is 0.
	conn C
	open bool

	// Under Files.mu: the requests holding or waiting for turn, which keep
	// the entry from being closed; the count of requests so far, which
	// tells a timer set before the latest request from a current one; and
	// the idle timer.
	users int
	gen   int
	timer Timer
}

// NewFiles makes a Files.
func NewFiles[C any](opts FilesOptions[C]) *Files[C] {
	if opts.Idle == 0 {
		opts.Idle = FilesIdle
	}
	if opts.Timeout == 0 {
		opts.Timeout = FilesCallTimeout
	}
	if opts.AfterFunc == nil {
		opts.AfterFunc = func(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
	}
	return &Files[C]{opts: opts, conns: map[string]*filesEntry[C]{}}
}

// Use runs fn with the connection key names, opening it with open when none
// is open. It waits for the request before it on the same key, and gives up
// when ctx ends first. When ctx ends while fn runs, or fn runs past Timeout,
// the connection is closed, which ends a read stuck on a server that stopped
// answering, and the next request opens another; so does an error Broken
// accepts. Running past Timeout returns ErrStalled.
func (f *Files[C]) Use(ctx context.Context, key string, open func(context.Context) (C, error), fn func(C) error) error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return ErrFilesClosed
	}
	e := f.conns[key]
	if e == nil {
		e = &filesEntry[C]{turn: make(chan struct{}, 1)}
		f.conns[key] = e
	}
	e.users++
	e.gen++
	if e.timer != nil {
		e.timer.Stop()
		e.timer = nil
	}
	f.mu.Unlock()
	defer f.release(key, e)

	select {
	case e.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-e.turn }()

	if !e.open {
		c, err := open(ctx)
		if err != nil {
			return err
		}
		e.conn, e.open = c, true
	}
	conn := e.conn
	callCtx, cancel := context.WithTimeout(ctx, f.opts.Timeout)
	defer cancel()
	cut := context.AfterFunc(callCtx, func() { _ = f.opts.Close(conn) })
	err := fn(conn)
	switch {
	case !cut():
		// The request ended, or ran out of time, and closed the
		// connection under fn.
		f.forget(e)
		switch {
		case ctx.Err() != nil && err == nil:
			err = ctx.Err()
		case ctx.Err() == nil && err != nil:
			// fn failed because its time ran out and the connection
			// was cut; a fn that finished in time keeps its answer.
			err = ErrStalled
		}
	case err != nil && f.opts.Broken != nil && f.opts.Broken(err):
		_ = f.opts.Close(conn)
		f.forget(e)
	}
	return err
}

// forget drops e's connection, which the request holding its turn has
// closed.
func (f *Files[C]) forget(e *filesEntry[C]) {
	var zero C
	e.conn, e.open = zero, false
}

// release ends a request on e. The last one out starts the idle timer, or,
// once Close has run, closes the connection.
func (f *Files[C]) release(key string, e *filesEntry[C]) {
	f.mu.Lock()
	e.users--
	if e.users > 0 {
		f.mu.Unlock()
		return
	}
	if !e.open || f.closed {
		if f.conns[key] == e {
			delete(f.conns, key)
		}
		conn, open := e.conn, e.open
		e.open = false
		f.mu.Unlock()
		if open {
			_ = f.opts.Close(conn)
		}
		return
	}
	gen := e.gen
	e.timer = f.opts.AfterFunc(f.opts.Idle, func() { f.expire(key, e, gen) })
	f.mu.Unlock()
}

// expire closes e's connection when no request has come since the timer
// that calls it was set.
func (f *Files[C]) expire(key string, e *filesEntry[C], gen int) {
	f.mu.Lock()
	if f.conns[key] != e || e.users > 0 || e.gen != gen {
		f.mu.Unlock()
		return
	}
	delete(f.conns, key)
	conn, open := e.conn, e.open
	e.open, e.timer = false, nil
	f.mu.Unlock()
	if open {
		_ = f.opts.Close(conn)
	}
}

// Close closes every connection no request is using, and each one in use
// once its request ends. Use fails after it.
func (f *Files[C]) Close() {
	f.mu.Lock()
	f.closed = true
	var idle []C
	for key, e := range f.conns {
		if e.users > 0 {
			continue
		}
		if e.timer != nil {
			e.timer.Stop()
		}
		if e.open {
			idle = append(idle, e.conn)
		}
		e.open = false
		delete(f.conns, key)
	}
	f.mu.Unlock()
	for _, c := range idle {
		_ = f.opts.Close(c)
	}
}
