package agentapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
)

// noPush is a push service no notification here may reach: the core the tests
// stand in is not networked.
type noPush struct{ t *testing.T }

func (p noPush) Push(context.Context, notify.Subscription, notify.Notification) (notify.Outcome, error) {
	p.t.Error("a notification was pushed")
	return notify.Refused, errors.New("no push in tests")
}

// testNotifications is a real notification service that no device can reach,
// with its history in dir.
func testNotifications(t *testing.T, dir string) (*notify.Store, *notify.Service) {
	t.Helper()
	history := notify.OpenStore(filepath.Join(dir, "notifications.json"), time.Now)
	service := notify.New(notify.Options{
		Store:     history,
		Push:      notify.OpenPushStore(filepath.Join(dir, "push.json"), time.Now),
		Pusher:    noPush{t},
		Paired:    func() ([]string, error) { return nil, nil },
		Networked: func() bool { return false },
		Core:      "k3f9q2",
		Publish:   func(notify.Notification) {},
		Now:       time.Now,
	})
	t.Cleanup(service.Close)
	return history, service
}

// notifyServer is a server with testNotifications, on this machine's socket
// and on mini's. It has no reviewer.
func notifyServer(t *testing.T) (history *notify.Store, local, remote string) {
	t.Helper()
	dir := shortDir(t)
	history, service := testNotifications(t, dir)
	s := New(Options{Laptop: "dev@laptop", Machine: "studio.lan", Source: fakeSource{}, Notifier: service})
	s.SetReviewer(nil)
	local, remote = filepath.Join(dir, "local.sock"), filepath.Join(dir, "mini.sock")
	for origin, sock := range map[string]string{"local": local, "mini": remote} {
		if err := s.Listen(origin, sock); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(s.Close)
	return history, local, remote
}

func TestNotificationsSourceIsTheSocket(t *testing.T) {
	history, local, remote := notifyServer(t)
	for _, c := range []struct{ sock, id, machine string }{
		{local, "from-here", "studio.lan"},
		{remote, "from-mini", "mini"},
	} {
		// A source in the body, as any field the core doesn't know, is ignored.
		status, out := call(t, c.sock, "POST", "/v1/notifications", `{"id": "`+c.id+`", "title": "Build done", "body": "All green",
			"link": "https://ci.example.dev/7", "priority": "high", "app": "ci", "key": "build",
			"source": {"kind": "nearhost", "name": "forged"}, "from_a_newer_sender": true}`)
		if status != 200 || out["id"] != c.id || out["duplicate"] != false || out["delivered"] != float64(0) || out["reason"] != "not-networked" {
			t.Fatalf("POST on %s: %d %v", c.machine, status, out)
		}
		got, ok := history.Get(c.id)
		if !ok {
			t.Fatalf("%s is not in the history", c.id)
		}
		if want := (notify.Source{Kind: notify.FromMachine, Name: c.machine}); got.Source != want {
			t.Errorf("source = %+v, want %+v", got.Source, want)
		}
		if got.Title != "Build done" || got.Body != "All green" || got.Link != "https://ci.example.dev/7" ||
			got.Priority != notify.High || got.App != "ci" || got.Key != "build" {
			t.Errorf("kept %+v", got)
		}
	}
	// The same ID again sends nothing.
	if status, out := call(t, local, "POST", "/v1/notifications", `{"id": "from-here", "title": "Build done"}`); status != 200 || out["duplicate"] != true {
		t.Errorf("a repeat: %d %v", status, out)
	}
}

// Every field at its longest is taken, all emoji and written as \u escapes, as
// Python's json.dumps writes anything outside ASCII.
func TestNotificationsTakeTheLongestInput(t *testing.T) {
	history, local, _ := notifyServer(t)
	emoji := func(n int) string { return strings.Repeat(`\ud83d\ude00`, n) }
	id := strings.Repeat("i", 64)
	body := `{"id": "` + id + `", "title": "` + emoji(200) + `", "body": "` + emoji(4000) + `", "link": "/` + emoji(2047) +
		`", "priority": "normal", "app": "` + emoji(64) + `", "key": "` + emoji(64) + `"}`
	if status, out := call(t, local, "POST", "/v1/notifications", body); status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	n, _ := history.Get(id)
	kept := func(n int) string { return strings.Repeat("\U0001F600", n) }
	if n.ID != id || n.Title != kept(200) || n.Body != kept(4000) || n.Link != "/"+kept(2047) || n.App != kept(64) || n.Key != kept(64) {
		t.Errorf("kept %d, %d, %d, %d and %d bytes of the title, body, link, app and key", len(n.Title), len(n.Body), len(n.Link), len(n.App), len(n.Key))
	}

	status, out := call(t, local, "POST", "/v1/notifications", `{"title": "t", "body": "`+strings.Repeat("x", 128<<10)+`"}`)
	if status != 400 || out["code"] != "agent.bad-request" || out["error"] != "the request is over 128 KiB" {
		t.Errorf("over 128 KiB: %d %v", status, out)
	}
	// The other routes keep their own limit.
	status, out = call(t, local, "POST", "/v1/proposals", `{"path": "/srv/app", "name": "`+strings.Repeat("x", 5000)+`"}`)
	if status != 400 || out["error"] != "the request is over 4 KiB" {
		t.Errorf("a proposal over 4 KiB: %d %v", status, out)
	}
}

func TestNotificationsRefuseBadRequests(t *testing.T) {
	history, local, _ := notifyServer(t)
	for _, c := range []struct{ name, body, code string }{
		{"no title", `{"body": "b"}`, "notify.invalid"},
		{"priority", `{"title": "t", "priority": "urgent"}`, "notify.invalid"},
		{"the reserved app", `{"title": "t", "app": "NearHost"}`, "notify.invalid"},
		{"link", `{"title": "t", "link": "file:///etc/passwd"}`, "notify.invalid"},
		{"not JSON", `{"title": `, "agent.bad-request"},
	} {
		if status, out := call(t, local, "POST", "/v1/notifications", c.body); status != 400 || out["code"] != c.code || out["error"] == nil {
			t.Errorf("%s: %d %v, want 400 %s", c.name, status, out, c.code)
		}
	}
	if got := history.List(); len(got) != 0 {
		t.Errorf("a refused notification was kept: %+v", got)
	}
}

func TestNotificationsPastTheLimitSayWhenToTryAgain(t *testing.T) {
	_, local, _ := notifyServer(t)
	for i := range 30 {
		if status, out := call(t, local, "POST", "/v1/notifications", `{"title": "t"}`); status != 200 {
			t.Fatalf("send %d: %d %v", i+1, status, out)
		}
	}
	resp, err := client(local).Post("http://nearhost/v1/notifications", "application/json", strings.NewReader(`{"title": "t"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	// The window is 5 minutes, and some of it has passed.
	secs := resp.Header.Get("Retry-After")
	if resp.StatusCode != http.StatusTooManyRequests || secs == "" || secs == "0" || len(secs) > 3 {
		t.Fatalf("send 31: %d, Retry-After %q, %s", resp.StatusCode, secs, data)
	}
	if !strings.Contains(string(data), `"seconds":`+secs) || !strings.Contains(string(data), `"code":"notify.rate-limited"`) {
		t.Errorf("send 31 = %s, want seconds %s", data, secs)
	}
}

// fakeNotifier is a Notifier whose Send and CanPush a test sets.
type fakeNotifier struct {
	send    func(context.Context) (notify.Result, error)
	canPush bool
}

func (f fakeNotifier) Send(ctx context.Context, _ notify.Source, _ notify.Input) (notify.Result, error) {
	return f.send(ctx)
}

func (f fakeNotifier) CanPush() bool { return f.canPush }

func TestNotificationsCapabilityAndPush(t *testing.T) {
	for _, canPush := range []bool{true, false} {
		s := New(Options{Source: fakeSource{}, Notifier: fakeNotifier{canPush: canPush}})
		sock := filepath.Join(shortDir(t), "a.sock")
		if err := s.Listen("local", sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		_, out := call(t, sock, "GET", "/v1", "")
		caps, _ := out["capabilities"].([]any)
		if !slices.Contains(caps, any("notifications")) || out["push"] != canPush {
			t.Errorf("GET /v1 with CanPush %v: %v", canPush, out)
		}
	}
}

func TestNotificationsAreNotThereWithoutANotifier(t *testing.T) {
	_, _, _, local, _ := newServer(t, true)
	_, out := call(t, local, "GET", "/v1", "")
	caps, _ := out["capabilities"].([]any)
	if _, has := out["push"]; has || slices.Contains(caps, any("notifications")) {
		t.Errorf("GET /v1: %v", out)
	}
	if status, out := call(t, local, "POST", "/v1/notifications", `{"title": "t"}`); status != 404 || out["code"] != "agent.no-such-call" {
		t.Errorf("POST: %d %v", status, out)
	}
}

// A send may wait for devices for longer than a request may take to arrive,
// and holds up no other call while it does.
func TestNotificationsSlowSendIsWaitedFor(t *testing.T) {
	old := readTimeout
	readTimeout = 300 * time.Millisecond
	t.Cleanup(func() { readTimeout = old })
	sending, release := make(chan struct{}), make(chan struct{})
	s := New(Options{Source: fakeSource{}, Notifier: fakeNotifier{send: func(ctx context.Context) (notify.Result, error) {
		close(sending)
		select {
		case <-release:
			return notify.Result{ID: "slow", Delivered: 1}, nil
		case <-ctx.Done():
			return notify.Result{}, ctx.Err()
		}
	}}})
	sock := filepath.Join(shortDir(t), "a.sock")
	if err := s.Listen("local", sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	// The answer as it came, or why none did: call would end the test from
	// a goroutine that isn't its own.
	answered := make(chan string, 1)
	go func() {
		resp, err := client(sock).Post("http://nearhost/v1/notifications", "application/json", strings.NewReader(`{"title": "t"}`))
		if err != nil {
			answered <- err.Error()
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		answered <- fmt.Sprintf("%d %s", resp.StatusCode, data)
	}()
	select {
	case <-sending:
	case got := <-answered:
		t.Fatalf("answered without sending: %s", got)
	}
	if status, _ := call(t, sock, "GET", "/v1", ""); status != 200 {
		t.Errorf("GET /v1 during a send: %d", status)
	}
	select {
	case got := <-answered:
		t.Fatalf("answered before the send ended: %s", got)
	case <-time.After(3 * readTimeout):
	}
	close(release)
	if got := <-answered; !strings.HasPrefix(got, `200 {"id":"slow","duplicate":false,"delivered":1}`) {
		t.Errorf("the slow send: %s", got)
	}
}
