package control

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/testutil"
)

// fakeBackend is a Backend that records the calls it gets.
type fakeBackend struct {
	UnimplementedActions
	info   Info
	status Status
	state  State

	mu      sync.Mutex
	stops   int
	changed int
	forGood []bool // what each Stop was
}

func (f *fakeBackend) Info() Info     { return f.info }
func (f *fakeBackend) Status() Status { return f.status }

// State is the fake's state, whose media is never null, as the core's.
func (f *fakeBackend) State() State {
	st := f.state
	if st.Media == nil {
		st.Media = []documents.Collection{}
	}
	return st
}

func (f *fakeBackend) Stop(forGood bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	f.forGood = append(f.forGood, forGood)
}
func (f *fakeBackend) HostsChanged(context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.changed++
}
func (f *fakeBackend) calls() (stops, changed int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stops, f.changed
}

func newFake() *fakeBackend {
	// The status and state carry the info too, as the core's do: a zero
	// Info has no StartedBy, which no core sends.
	info := Info{
		API:       APIVersion,
		Version:   "1.2.3",
		PID:       4242,
		Started:   time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC),
		StartedBy: StartedDetached,
		Reloads:   true,
	}
	return &fakeBackend{
		info:  info,
		state: State{Info: info},
		status: Status{
			Info:    info,
			Servers: []ServerInfo{{Name: "leto", State: "connected", Message: ""}},
			Projects: []ProjectInfo{
				{Name: "shop", State: "serving", URL: "https://shop.test"},
				{Name: "blog", State: "failed", Message: "hosts file is read-only"},
			},
		},
	}
}

// serve starts a server for b on a fresh run directory and returns the
// directory. The server is closed when the test ends.
func serve(t *testing.T, b Backend) string {
	t.Helper()
	dir := testutil.TempDir(t, "ctl")
	s, err := Listen(SocketPath(dir), b, NewHub())
	if err != nil {
		t.Fatal(err)
	}
	checkTraffic(t, s)
	return dir
}

func dial(t *testing.T, dir string) *Client {
	t.Helper()
	c, err := Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestInfoRoundTrip(t *testing.T) {
	b := newFake()
	c := dial(t, serve(t, b))
	got, err := c.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, b.info) {
		t.Fatalf("Info = %+v, want %+v", got, b.info)
	}
}

func TestStatusRoundTrip(t *testing.T) {
	b := newFake()
	b.status.Info = b.info
	c := dial(t, serve(t, b))
	got, err := c.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, b.status) {
		t.Fatalf("Status = %+v, want %+v", got, b.status)
	}
}

func TestStopCallsBackend(t *testing.T) {
	b := newFake()
	c := dial(t, serve(t, b))
	if err := c.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The answer goes out before the backend is told to stop.
	testutil.WaitUntil(t, 5*time.Second, func() bool { stops, _ := b.calls(); return stops == 1 }, "the backend to be told to stop")
}

// Only a stop that says so is for good. An older client sends no body, and any
// other that can't be read stops nothing.
func TestStopForGood(t *testing.T) {
	b := newFake()
	c := dial(t, serve(t, b))
	stops := func(want ...bool) {
		t.Helper()
		testutil.WaitUntil(t, 5*time.Second, func() bool { n, _ := b.calls(); return n == len(want) }, "the backend to be told to stop")
		b.mu.Lock()
		defer b.mu.Unlock()
		if !slices.Equal(b.forGood, want) {
			t.Errorf("the stops were for good: %v, want %v", b.forGood, want)
		}
	}
	if err := c.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	stops(false)
	if err := c.StopForGood(t.Context()); err != nil {
		t.Fatal(err)
	}
	stops(false, true)
	for body, want := range map[string]int{`{}`: http.StatusAccepted, `{"forGood":`: http.StatusBadRequest} {
		if code, _, err := c.send(t.Context(), http.MethodPost, "/v1/stop", []byte(body), true); err != nil || code != want {
			t.Errorf("POST /v1/stop with %s = %d, %v, want %d", body, code, err, want)
		}
	}
	stops(false, true, false)
}

// closingBackend closes its server as soon as it is asked to stop, as the
// core's shutdown does.
type closingBackend struct {
	*fakeBackend
	srv *Server
}

func (c *closingBackend) Stop(forGood bool) {
	c.fakeBackend.Stop(forGood)
	c.srv.Close()
}

// A core that closes its socket the moment it is asked to stop still answers
// the stop: the client is told it worked, not cut off with an EOF.
func TestStopAnswersBeforeTheSocketCloses(t *testing.T) {
	dir := testutil.TempDir(t, "ctl")
	b := &closingBackend{fakeBackend: newFake()}
	s, err := Listen(SocketPath(dir), b, NewHub())
	if err != nil {
		t.Fatal(err)
	}
	b.srv = s
	checkTraffic(t, s)
	if err := dial(t, dir).Stop(context.Background()); err != nil {
		t.Fatalf("Stop = %v, want nil", err)
	}
	// The answer goes out before the backend is told to stop.
	testutil.WaitUntil(t, 5*time.Second, func() bool { stops, _ := b.calls(); return stops == 1 }, "the backend to be told to stop")
}

func TestHostsChangedCallsBackend(t *testing.T) {
	b := newFake()
	c := dial(t, serve(t, b))
	if err := c.HostsChanged(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, changed := b.calls(); changed != 1 {
		t.Fatalf("HostsChanged called %d times, want 1", changed)
	}
}

func TestDialNotRunning(t *testing.T) {
	_, err := Dial(testutil.TempDir(t, "ctl"))
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Dial error = %v, want ErrNotRunning", err)
	}
}

// staleSocket leaves a socket file at path whose listener has gone, as a
// core that was killed does.
func staleSocket(t *testing.T, path string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Skipf("no stale socket file to test with: %v", err)
	}
}

func TestDialStaleSocket(t *testing.T) {
	dir := testutil.TempDir(t, "ctl")
	staleSocket(t, SocketPath(dir))
	start := time.Now()
	_, err := Dial(dir)
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Dial error = %v, want ErrNotRunning", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Dial took %v, want under 1s", d)
	}
}

func TestListenReplacesStaleSocket(t *testing.T) {
	dir := testutil.TempDir(t, "ctl")
	staleSocket(t, SocketPath(dir))
	b := newFake()
	s, err := Listen(SocketPath(dir), b, NewHub())
	if err != nil {
		t.Fatal(err)
	}
	checkTraffic(t, s)
	defer s.Close()
	if _, err := dial(t, dir).Info(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestListenRefusesLiveSocket(t *testing.T) {
	dir := serve(t, newFake())
	s, err := Listen(SocketPath(dir), newFake(), NewHub())
	if !errors.Is(err, ErrInUse) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("second Listen error = %v, want ErrInUse", err)
	}
	// The first server still answers: the refused Listen left its socket be.
	if _, err := dial(t, dir).Info(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestCloseRemovesSocket(t *testing.T) {
	dir := testutil.TempDir(t, "ctl")
	s, err := Listen(SocketPath(dir), newFake(), NewHub())
	if err != nil {
		t.Fatal(err)
	}
	checkTraffic(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(dir); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Dial after Close = %v, want ErrNotRunning", err)
	}
}

func TestUnknownRouteAndMethod(t *testing.T) {
	dir := serve(t, newFake())
	c := dial(t, dir)
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/v1/stop", http.StatusMethodNotAllowed},
		{"POST", "/v1", http.StatusMethodNotAllowed},
		{"POST", "/v1/state", http.StatusMethodNotAllowed},
		{"POST", "/v1/events", http.StatusMethodNotAllowed},
		{"GET", "/v2", http.StatusNotFound},
	} {
		code, body, err := c.raw(context.Background(), tc.method, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if code != tc.want {
			t.Errorf("%s %s = %d, want %d", tc.method, tc.path, code, tc.want)
		}
		if tc.want == http.StatusNotFound && !jsonHasError(body) {
			t.Errorf("%s %s body = %q, want a JSON error", tc.method, tc.path, body)
		}
	}
}

func TestDialMissingRunDir(t *testing.T) {
	_, err := Dial(filepath.Join("no-such-dir", "run")) // short and relative, under the unix socket path limit
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Dial of a missing run folder = %v, want ErrNotRunning", err)
	}
}

func TestSocketPath(t *testing.T) {
	if got, want := SocketPath(filepath.Join("a", "b")), filepath.Join("a", "b", "control.sock"); got != want {
		t.Fatalf("SocketPath = %q, want %q", got, want)
	}
}

func jsonHasError(body []byte) bool {
	var v struct{ Error string }
	return json.Unmarshal(body, &v) == nil && v.Error != ""
}
