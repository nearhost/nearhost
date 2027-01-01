package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePasser records what it opens and closes. A port in taken is not free,
// and Open forwards it to local instead, when set. With block set, Open
// sends on started and waits for block to close, then records whether its
// context was cancelled meanwhile.
type fakePasser struct {
	mu       sync.Mutex
	live     map[string]Passthrough
	opens    []Passthrough
	closes   []string
	taken    map[int]bool
	local    int
	netURL   string // the network URL Open gives, "" for none
	err      error
	block    chan struct{}
	started  chan struct{}
	openCtx  []error // ctx.Err() as each blocked Open returned
	closeCtx []error // ctx.Err() as each Close was called
	// onClose, when set, runs as each Close is called, with the number of
	// closes so far including this one. An error it returns fails that
	// Close, leaving the forward open.
	onClose func(ctx context.Context, n int) error
	// onOpen, when set, runs as each Open is called, before it opens.
	onOpen func()
}

func (f *fakePasser) Open(ctx context.Context, p Passthrough) (int, string, error) {
	f.mu.Lock()
	block, started, hook := f.block, f.started, f.onOpen
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if block != nil {
		started <- struct{}{}
		<-block
		f.mu.Lock()
		f.openCtx = append(f.openCtx, ctx.Err())
		f.mu.Unlock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return 0, "", f.err
	}
	p.NetworkURL = f.netURL
	p.Local = p.Remote
	if f.taken[p.Remote] && f.local != 0 {
		p.Local = f.local
	}
	f.live[p.ID] = p
	f.opens = append(f.opens, p)
	return p.Local, p.NetworkURL, nil
}

func (f *fakePasser) Close(ctx context.Context, id string) error {
	f.mu.Lock()
	f.closeCtx = append(f.closeCtx, ctx.Err())
	f.closes = append(f.closes, id)
	hook, n := f.onClose, len(f.closes)
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, n); err != nil {
			return err
		}
	}
	f.mu.Lock()
	delete(f.live, id)
	f.mu.Unlock()
	return nil
}

func (f *fakePasser) List(origin string) []Passthrough {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Passthrough
	for _, p := range f.live {
		if origin == "" || p.Origin == origin {
			out = append(out, p)
		}
	}
	return out
}

func (f *fakePasser) Free(port int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.taken[port]
}

// blocking makes Open wait until the returned func is called.
func (f *fakePasser) blocking() (release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.block, f.started = make(chan struct{}), make(chan struct{}, 4)
	block := f.block
	return sync.OnceFunc(func() { close(block) })
}

func (f *fakePasser) ctxErrs() (open, closes []error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]error(nil), f.openCtx...), append([]error(nil), f.closeCtx...)
}

func (f *fakePasser) drop(id string) {
	f.mu.Lock()
	delete(f.live, id)
	f.mu.Unlock()
}

func (f *fakePasser) opened() []Passthrough {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Passthrough(nil), f.opens...)
}

func (f *fakePasser) closed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.closes...)
}

// fakeGrants keeps one token per server and requester.
type fakeGrants struct {
	mu     sync.Mutex
	tokens map[[2]string]string
	allows [][2]string
	err    error
	// allowErr fails Allow, and onAllow runs as it is called, before it fails.
	allowErr error
	onAllow  func()
}

func (f *fakeGrants) Allow(server, requester string) (string, error) {
	f.mu.Lock()
	hook, allowErr := f.onAllow, f.allowErr
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	if allowErr != nil {
		return "", allowErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allows = append(f.allows, [2]string{server, requester})
	tok := fmt.Sprintf("tok-%d", len(f.allows))
	f.tokens[[2]string{server, requester}] = tok
	return tok, nil
}

func (f *fakeGrants) Check(server, requester, token string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	return token != "" && f.tokens[[2]string{server, requester}] == token, nil
}

func (f *fakeGrants) allowed() [][2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]string(nil), f.allows...)
}

// apollo runs a project that forwards its loopback port 5173.
var apollo = []Project{
	{Name: "shop", Path: "/srv/shop", URL: "https://shop.test", State: "running", Web: 8080,
		Routes: []Route{
			{Port: 8080, Role: "web", Applied: true},
			{Port: 5173, Role: "loopback", Applied: true},
			{Port: 5174, Role: "loopback", Applied: false},
		}},
}

type passEnv struct {
	s      *Server
	r      *fakeReviewer
	p      *fakePasser
	g      *fakeGrants
	c      *clock
	local  string
	remote string // apollo's socket
	other  string // mini's socket
	// hungUp gets a signal each time a client hangs up on a request the
	// server is still answering.
	hungUp chan struct{}
}

func newPassServer(t *testing.T, review bool) *passEnv {
	t.Helper()
	e := &passEnv{
		r:      &fakeReviewer{},
		p:      &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}},
		g:      &fakeGrants{tokens: map[[2]string]string{}},
		c:      &clock{now: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)},
		hungUp: make(chan struct{}, 8),
	}
	e.s = New(Options{
		ID: "laptop-id", Laptop: "dev@laptop", Source: fakeSource{"apollo": apollo, "mini": mini},
		Passer: e.p, Grants: e.g, Now: e.c.Now,
	})
	if review {
		e.s.SetReviewer(e.r)
	}
	next := e.s.handler
	e.s.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-r.Context().Done():
				select {
				case <-done: // the handler returned; this is not a hang-up
				default:
					e.hungUp <- struct{}{}
				}
			case <-done:
			}
		}()
		next.ServeHTTP(w, r)
	})
	dir := shortDir(t)
	e.local, e.remote, e.other = filepath.Join(dir, "local.sock"), filepath.Join(dir, "apollo.sock"), filepath.Join(dir, "mini.sock")
	for origin, sock := range map[string]string{"local": e.local, "apollo": e.remote, "mini": e.other} {
		if err := e.s.Listen(origin, sock); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(e.s.Close)
	return e
}

// ask posts a passthrough request and returns its status and reply.
func (e *passEnv) ask(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	return call(t, e.remote, "POST", "/v1/passthroughs", body)
}

// waitHungUp waits for the server to see a client hang up mid-request.
func (e *passEnv) waitHungUp(t *testing.T) {
	t.Helper()
	select {
	case <-e.hungUp:
	case <-time.After(2 * time.Second):
		t.Fatal("the server did not see the hang-up")
	}
}

// status calls the API and returns only the status, for replies with no body.
func status(t *testing.T, sock, method, path string) int {
	t.Helper()
	req, err := http.NewRequest(method, "http://nearhost"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client(sock).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestHelloAdvertisesPassthrough(t *testing.T) {
	e := newPassServer(t, true)
	_, out := call(t, e.remote, "GET", "/v1", "")
	caps, _ := out["capabilities"].([]any)
	if len(caps) != 1 || caps[0] != "passthrough" || out["id"] != "laptop-id" {
		t.Fatalf("with a Passer: %v", out)
	}
	_, _, _, _, remote := newServer(t, true)
	_, out = call(t, remote, "GET", "/v1", "")
	if caps, _ := out["capabilities"].([]any); len(caps) != 0 {
		t.Fatalf("without a Passer: %v", out)
	}
	if _, ok := out["id"]; ok {
		t.Fatalf("without a Passer, an id: %v", out)
	}
}

func TestPassthroughValidation(t *testing.T) {
	e := newPassServer(t, true)
	for name, body := range map[string]string{
		"port 0":        `{"port": 0, "requester": "claude-code"}`,
		"port 65536":    `{"port": 65536, "requester": "claude-code"}`,
		"capitals":      `{"port": 3000, "requester": "Claude"}`,
		"long":          `{"port": 3000, "requester": "` + strings.Repeat("a", 33) + `"}`,
		"no requester":  `{"port": 3000}`,
		"long session":  `{"port": 3000, "requester": "claude-code", "session": "` + strings.Repeat("s", 129) + `"}`,
		"label newline": `{"port": 3000, "requester": "claude-code", "label": "two\nlines"}`,
	} {
		if st, out := e.ask(t, body); st != 400 || out["error"] == nil {
			t.Errorf("%s: %d %v", name, st, out)
		}
	}
	if st, out := call(t, e.local, "POST", "/v1/passthroughs", `{"port": 3000, "requester": "claude-code"}`); st != 400 || out["error"] == nil {
		t.Errorf("on local: %d %v", st, out)
	}
	if len(e.r.prompts()) != 0 || len(e.p.opened()) != 0 {
		t.Fatalf("a bad request went through: %v %v", e.r.prompts(), e.p.opened())
	}
}

// A label with nothing in it to see is none.
func TestPassthroughBlankLabel(t *testing.T) {
	e := newPassServer(t, true)
	if st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "label": " \u3164"}`); st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	if got := e.r.prompts(); len(got) != 1 || got[0].Label != "" {
		t.Fatalf("got %+v, want no label", got)
	}
}

func TestPassthroughPrompt(t *testing.T) {
	e := newPassServer(t, true)
	e.p.taken[3000] = true
	st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s1", "label": "browser preview"}`)
	if st != 202 || out["id"] == nil || out["expires_at"] != "2026-10-27T12:10:00Z" {
		t.Fatalf("%d %v", st, out)
	}
	st, out2 := e.ask(t, `{"port": 3001, "requester": "agent"}`)
	if st != 202 {
		t.Fatalf("agent: %d %v", st, out2)
	}
	got := e.r.prompts()
	if len(got) != 2 {
		t.Fatalf("prompts: %+v", got)
	}
	want := PassRequest{ID: out["id"].(string), Origin: "apollo", Requester: "claude-code", Session: "s1", Label: "browser preview",
		Remote: 3000, LocalTaken: true, CanAlways: true, Expires: e.c.Now().Add(10 * time.Minute)}
	if got[0] != want {
		t.Fatalf("got %+v, want %+v", got[0], want)
	}
	if got[1].LocalTaken || got[1].CanAlways || got[1].Requester != RequesterUnknown {
		t.Fatalf("agent's prompt: %+v", got[1])
	}
}

func TestPassthroughYes(t *testing.T) {
	e := newPassServer(t, true)
	e.p.taken[3000], e.p.local = true, 49152
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s1"}`)
	id := out["id"].(string)
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "pending" {
		t.Fatalf("before the answer: %v", out)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		if err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes); err != nil {
			t.Error(err)
		}
	}()
	start := time.Now()
	_, out = call(t, e.remote, "GET", "/v1/passthroughs/"+id+"?wait=5", "")
	if time.Since(start) > 3*time.Second {
		t.Fatal("the long poll did not return early")
	}
	if out["state"] != "open" || out["url"] != "http://localhost:49152/" || out["local_port"] != float64(49152) {
		t.Fatalf("after yes: %v", out)
	}
	if _, ok := out["token"]; ok {
		t.Fatalf("a token after yes: %v", out)
	}
	opens := e.p.opened()
	if len(opens) != 1 || opens[0].ID != id || opens[0].Remote != 3000 || opens[0].Session != "s1" || opens[0].Origin != "apollo" {
		t.Fatalf("opened %+v", opens)
	}
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes); err == nil {
		t.Fatal("a second answer was taken")
	}
	if err := e.s.AnswerPassthrough(context.Background(), "nope", AnswerYes); err == nil {
		t.Fatal("an unknown id was answered")
	}
	if len(e.r.notices()) != 0 {
		t.Fatal("a prompted open was announced as always allowed")
	}
}

func TestPassthroughAlways(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerAlways); err != nil {
		t.Fatal(err)
	}
	_, out = call(t, e.remote, "GET", "/v1/passthroughs/"+id+"?wait=5", "")
	if out["state"] != "open" || out["token"] != "tok-1" || out["url"] != "http://localhost:3000/" {
		t.Fatalf("first read: %v", out)
	}
	_, out = call(t, e.remote, "GET", "/v1/passthroughs/"+id, "")
	if _, ok := out["token"]; ok || out["state"] != "open" {
		t.Fatalf("second read: %v", out)
	}
	if got := e.g.allowed(); len(got) != 1 || got[0] != [2]string{"apollo", "claude-code"} {
		t.Fatalf("allowed %v", got)
	}
}

func TestPassthroughAlwaysRefusedForAgent(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "agent"}`)
	id := out["id"].(string)
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerAlways); err == nil {
		t.Fatal("always allow was taken for agent")
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "pending" {
		t.Fatalf("after the refusal: %v", out)
	}
	if len(e.g.allowed()) != 0 || len(e.p.opened()) != 0 {
		t.Fatal("agent got a grant or a forward")
	}
}

func TestPassthroughNo(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerNo); err != nil {
		t.Fatal(err)
	}
	_, out = call(t, e.remote, "GET", "/v1/passthroughs/"+id+"?wait=5", "")
	if _, ok := out["reason"]; out["state"] != "declined" || ok {
		t.Fatalf("a user's no has a reason: %v", out)
	}
	if len(e.p.opened()) != 0 {
		t.Fatal("no opened a forward")
	}
}

func TestPassthroughNoOnAnUnknownRequestIsANoOp(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	e.c.add(10 * time.Minute)
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "expired" {
		t.Fatalf("not expired: %v", out)
	}
	if err := e.s.AnswerPassthrough(context.Background(), "nope", AnswerNo); err != nil {
		t.Fatalf("no on an unknown request: %v", err)
	}
	err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes)
	if !errors.Is(err, ErrPassEnded) || !strings.Contains(err.Error(), "has ended: expired") {
		t.Fatalf("yes on an expired request: %v", err)
	}
	if err := e.s.AnswerPassthrough(context.Background(), "nope", AnswerYes); !errors.Is(err, ErrPassEnded) {
		t.Fatalf("yes on an unknown request: %v", err)
	}
}

func TestPassthroughExpires(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	e.c.add(10 * time.Minute)
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "expired" {
		t.Fatalf("%v", out)
	}
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes); err == nil {
		t.Fatal("an expired prompt was answered")
	}
}

func TestPassthroughOpenFails(t *testing.T) {
	e := newPassServer(t, true)
	e.p.err = errors.New("ssh: the forward failed")
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes)
	if err == nil || err.Error() != "ssh: the forward failed" || !errors.Is(err, ErrPassEnded) || !errors.Is(err, ErrNotOpened) || !errors.Is(err, e.p.err) {
		t.Fatalf("got %v", err)
	}
	// Answering it again finds it ended, not that it failed to open.
	err = e.s.AnswerPassthrough(context.Background(), id, AnswerYes)
	if !errors.Is(err, ErrPassEnded) || errors.Is(err, ErrNotOpened) {
		t.Fatalf("again: %v", err)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "declined" || out["reason"] != "ssh: the forward failed" {
		t.Fatalf("%v", out)
	}
}

// A second answer while the first still opens the request is told so, by
// an error that does not say the request ended, and opens nothing.
func TestPassthroughAnsweredWhileOpening(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	release := e.p.blocking()
	defer release()
	first := make(chan error, 1)
	go func() { first <- e.s.AnswerPassthrough(context.Background(), id, AnswerYes) }()
	e.waitStarted(t)
	for _, a := range []Answer{AnswerYes, AnswerNo} {
		err := e.s.AnswerPassthrough(context.Background(), id, a)
		if !errors.Is(err, ErrBeingAnswered) || errors.Is(err, ErrPassEnded) || err.Error() != "the request for port 3000 is already being answered" {
			t.Fatalf("answer %v while opening: %v", a, err)
		}
	}
	release()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if n := len(e.p.opened()); n != 1 {
		t.Fatalf("%d opens, want 1", n)
	}
}

func TestPassthroughToken(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s1", "token": "good"}`)
	if st != 201 || out["state"] != "open" || out["url"] != "http://localhost:3000/" || out["local_port"] != float64(3000) || out["id"] == nil {
		t.Fatalf("a valid token: %d %v", st, out)
	}
	if len(e.r.prompts()) != 0 {
		t.Fatal("a valid token was prompted")
	}
	if n := e.r.notices(); len(n) != 1 || n[0].Remote != 3000 || n[0].Local != 3000 || n[0].Requester != "claude-code" {
		t.Fatalf("Opened: %+v", n)
	}
	st, out = e.ask(t, `{"port": 3001, "requester": "claude-code", "token": "bad"}`)
	if st != 401 || !strings.Contains(out["error"].(string), "revoked or never existed") {
		t.Fatalf("a wrong token: %d %v", st, out)
	}
	if len(e.r.prompts()) != 0 {
		t.Fatal("a wrong token was prompted")
	}
	if st, _ := e.ask(t, `{"port": 3002, "requester": "claude-code"}`); st != 202 || len(e.r.prompts()) != 1 {
		t.Fatalf("no token: %d %v", st, e.r.prompts())
	}
	e.g.err = errors.New("grants.json: permission denied")
	if st, out := e.ask(t, `{"port": 3003, "requester": "claude-code", "token": "good"}`); st != 500 || !strings.Contains(out["error"].(string), "permission denied") {
		t.Fatalf("a failed check: %d %v", st, out)
	}
}

func TestPassthroughHeadless(t *testing.T) {
	e := newPassServer(t, false)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	if st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`); st != 201 || out["state"] != "open" {
		t.Fatalf("a valid token: %d %v", st, out)
	}
	st, out := e.ask(t, `{"port": 3001, "requester": "claude-code"}`)
	if st != 409 || out["error"] != noReviewerCopy {
		t.Fatalf("no token: %d %v", st, out)
	}
}

func TestPassthroughRepeats(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	_, first := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s1", "token": "good"}`)
	st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s1"}`)
	if st != 200 || out["id"] != first["id"] || out["state"] != "open" || out["url"] != "http://localhost:3000/" {
		t.Fatalf("an open repeat: %d %v", st, out)
	}
	if len(e.p.opened()) != 1 || len(e.r.prompts()) != 0 {
		t.Fatal("a repeat opened again or prompted")
	}

	_, pending := e.ask(t, `{"port": 4000, "requester": "claude-code", "session": "s1"}`)
	st, out = e.ask(t, `{"port": 4000, "requester": "claude-code", "session": "s1"}`)
	if st != 202 || out["id"] != pending["id"] {
		t.Fatalf("a pending repeat: %d %v", st, out)
	}
	if len(e.r.prompts()) != 1 {
		t.Fatalf("prompted %d times", len(e.r.prompts()))
	}

	for _, port := range []string{"3000", "4000"} {
		st, out := e.ask(t, `{"port": `+port+`, "requester": "claude-code", "session": "s2"}`)
		if msg, _ := out["error"].(string); st != 409 || !strings.Contains(msg, "claude-code") || !strings.Contains(msg, "s1") {
			t.Errorf("port %s from another session: %d %v", port, st, out)
		}
	}
	if st, _ := e.ask(t, `{"port": 3000, "requester": "codex", "session": "s1"}`); st != 409 {
		t.Errorf("another requester: %d", st)
	}
	// Another server's port of the same number is its own.
	if st, _ := call(t, e.other, "POST", "/v1/passthroughs", `{"port": 3000, "requester": "claude-code", "session": "s2"}`); st != 202 {
		t.Errorf("on mini: %d", st)
	}
}

func TestPassthroughCoveredByProject(t *testing.T) {
	e := newPassServer(t, true)
	st, out := e.ask(t, `{"port": 5173, "requester": "claude-code"}`)
	if st != 200 || out["state"] != "open" || out["via"] != "project" || out["url"] != "http://localhost:5173/" {
		t.Fatalf("%d %v", st, out)
	}
	// A project's port has no network address here, so even a networked
	// core gives the local one, alone.
	e.s.opts.Networked = func() bool { return true }
	st, out = e.ask(t, `{"port": 5173, "requester": "claude-code"}`)
	if _, ok := out["local_url"]; st != 200 || ok || out["url"] != "http://localhost:5173/" {
		t.Fatalf("networked: %d %v", st, out)
	}
	if len(e.r.prompts()) != 0 || len(e.p.opened()) != 0 {
		t.Fatal("a project's port was prompted or opened")
	}
	// A route that is not applied does not reach the laptop.
	if st, _ := e.ask(t, `{"port": 5174, "requester": "claude-code"}`); st != 202 {
		t.Fatalf("an unapplied route: %d", st)
	}
}

func TestPassthroughNotConnected(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	e.p.err = fmt.Errorf("apollo: %w", ErrNotConnected)
	st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`)
	if msg, _ := out["error"].(string); st != 409 || !strings.Contains(msg, "apollo") || !strings.Contains(msg, "press c") {
		t.Fatalf("%d %v", st, out)
	}
	// Nothing holds the port afterwards.
	e.p.err = nil
	if st, _ := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "other", "token": "good"}`); st != 201 {
		t.Fatalf("asked again: %d", st)
	}
}

func TestPassthroughLimit(t *testing.T) {
	e := newPassServer(t, true)
	for i := range 3 {
		if st, out := call(t, e.remote, "POST", "/v1/proposals", fmt.Sprintf(`{"path": "/srv/app%d"}`, i)); st != 202 {
			t.Fatalf("proposal %d: %d %v", i, st, out)
		}
	}
	for i := range 3 {
		if st, out := e.ask(t, fmt.Sprintf(`{"port": %d, "requester": "claude-code"}`, 3000+i)); st != 202 {
			t.Fatalf("prompt %d: %d %v", i, st, out)
		}
	}
	if st, out := e.ask(t, `{"port": 3003, "requester": "claude-code"}`); st != 429 || out["error"] == nil {
		t.Fatalf("a fourth: %d %v", st, out)
	}
}

func TestPassthroughClosed(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes); err != nil {
		t.Fatal(err)
	}
	e.p.drop(id)
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "closed" {
		t.Fatalf("%v", out)
	}
	// The port is free to ask for again, from any session.
	if st, _ := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s2"}`); st != 202 {
		t.Fatalf("asked again: %d", st)
	}
}

func TestPassthroughList(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s1", "token": "good"}`)
	e.ask(t, `{"port": 3001, "requester": "claude-code", "session": "s2"}`)
	call(t, e.other, "POST", "/v1/passthroughs", `{"port": 3002, "requester": "claude-code", "session": "s1"}`)

	_, out := call(t, e.remote, "GET", "/v1/passthroughs", "")
	all := out["passthroughs"].([]any)
	if len(all) != 2 {
		t.Fatalf("listed %v", all)
	}
	states := map[float64]any{}
	for _, p := range all {
		m := p.(map[string]any)
		states[m["port"].(float64)] = m["state"]
	}
	if states[3000] != "open" || states[3001] != "pending" {
		t.Fatalf("listed %v", all)
	}
	_, out = call(t, e.remote, "GET", "/v1/passthroughs?session=s2", "")
	if got := out["passthroughs"].([]any); len(got) != 1 || got[0].(map[string]any)["port"] != float64(3001) {
		t.Fatalf("s2's: %v", got)
	}
	_, out = call(t, e.remote, "GET", "/v1/passthroughs?session=none", "")
	if got := out["passthroughs"].([]any); len(got) != 0 {
		t.Fatalf("none's: %v", got)
	}
}

func TestPassthroughDelete(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	e.g.tokens[[2]string{"mini", "claude-code"}] = "good"
	_, one := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s1", "token": "good"}`)
	if st := status(t, e.remote, "DELETE", "/v1/passthroughs/"+one["id"].(string)); st != 204 {
		t.Fatalf("delete one: %d", st)
	}
	if got := e.p.closed(); len(got) != 1 || got[0] != one["id"] {
		t.Fatalf("closed %v", got)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+one["id"].(string), ""); out["state"] != "closed" {
		t.Fatalf("after delete: %v", out)
	}

	_, a := e.ask(t, `{"port": 3001, "requester": "claude-code", "session": "s", "token": "good"}`)
	_, b := e.ask(t, `{"port": 3002, "requester": "claude-code", "session": "t", "token": "good"}`)
	if st, out := call(t, e.other, "POST", "/v1/passthroughs", `{"port": 3003, "requester": "claude-code", "session": "s", "token": "good"}`); st != 201 {
		t.Fatalf("mini's open: %d %v", st, out)
	}
	_, pend := e.ask(t, `{"port": 3004, "requester": "claude-code", "session": "s"}`)
	if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=s"); st != 204 {
		t.Fatalf("delete a session: %d", st)
	}
	closed := e.p.closed()
	if len(closed) != 2 || closed[1] != a["id"] {
		t.Fatalf("closed %v; want only %v after the first", closed, a["id"])
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+b["id"].(string), ""); out["state"] != "open" {
		t.Fatalf("another session's: %v", out)
	}
	if live := e.p.List("mini"); len(live) != 1 || live[0].Session != "s" {
		t.Fatalf("mini's passthrough did not survive apollo's session delete: %v", live)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+pend["id"].(string), ""); out["state"] != "closed" {
		t.Fatalf("the session's prompt: %v", out)
	}
	if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=nobody"); st != 204 {
		t.Fatalf("a session with none: %d", st)
	}
}

// waitStarted waits for a blocked Open to start.
func (e *passEnv) waitStarted(t *testing.T) {
	t.Helper()
	select {
	case <-e.p.started:
	case <-time.After(5 * time.Second):
		t.Fatal("Open did not start")
	}
}

// The session-end hook closes the session while a token open is in flight,
// as the agent's client is torn down: the forward that opens must still be
// closed, with a context the hang-up did not cancel.
func TestPassthroughSessionClosedDuringATokenOpen(t *testing.T) {
	for _, hangUp := range []bool{false, true} {
		t.Run(fmt.Sprintf("hangUp=%v", hangUp), func(t *testing.T) {
			e := newPassServer(t, true)
			e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
			release := e.p.blocking()
			defer release()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", "http://nearhost/v1/passthroughs",
				strings.NewReader(`{"port": 3000, "requester": "claude-code", "session": "s", "token": "good"}`))
			type result struct {
				status int
				body   string
				err    error
			}
			got := make(chan result, 1)
			go func() {
				resp, err := client(e.remote).Do(req)
				if err != nil {
					got <- result{err: err}
					return
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(resp.Body)
				got <- result{status: resp.StatusCode, body: string(b)}
			}()
			e.waitStarted(t)
			if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=s"); st != 204 {
				t.Fatalf("delete the session: %d", st)
			}
			if hangUp {
				cancel()
				<-got
				e.waitHungUp(t)
			}
			release()
			if !hangUp {
				res := <-got
				if res.status != 409 || strings.Contains(res.body, `"open"`) {
					t.Fatalf("the POST: %d %s", res.status, res.body)
				}
			}
			deadline := time.Now().Add(5 * time.Second)
			for len(e.p.closed()) == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if closed := e.p.closed(); len(closed) != 1 {
				t.Fatalf("the forward was not closed: %v", closed)
			}
			if _, closes := e.p.ctxErrs(); len(closes) != 1 || closes[0] != nil {
				t.Fatalf("Close got a cancelled context: %v", closes)
			}
			if live := e.p.List("apollo"); len(live) != 0 {
				t.Fatalf("a forward is left: %v", live)
			}
		})
	}
}

func TestPassthroughTokenOpenOutlivesTheClient(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	release := e.p.blocking()
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://nearhost/v1/passthroughs",
		strings.NewReader(`{"port": 3000, "requester": "claude-code", "session": "s", "token": "good"}`))
	hungUp := make(chan struct{})
	go func() {
		defer close(hungUp)
		if resp, err := client(e.remote).Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	e.waitStarted(t)
	cancel()
	<-hungUp
	e.waitHungUp(t)
	release()

	// The agent asks again and finds it open.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s"}`)
		if st == 200 && out["state"] == "open" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("asked again: %d %v", st, out)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if opens, _ := e.p.ctxErrs(); len(opens) != 1 || opens[0] != nil {
		t.Fatalf("the hang-up cancelled Open: %v", opens)
	}
}

func TestPassthroughAlwaysWhileTheSessionCloses(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s"}`)
	id := out["id"].(string)
	release := e.p.blocking()
	defer release()
	answered := make(chan error, 1)
	go func() { answered <- e.s.AnswerPassthrough(context.Background(), id, AnswerAlways) }()
	e.waitStarted(t)
	if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=s"); st != 204 {
		t.Fatalf("delete the session: %d", st)
	}
	release()
	if err := <-answered; err == nil || !strings.Contains(err.Error(), "session was closed") {
		t.Fatalf("answer: %v", err)
	}
	if got := e.g.allowed(); len(got) != 0 {
		t.Fatalf("a grant was saved: %v", got)
	}
	if closed := e.p.closed(); len(closed) != 1 || closed[0] != id {
		t.Fatalf("the forward was not closed: %v", closed)
	}
	if _, closes := e.p.ctxErrs(); len(closes) != 1 || closes[0] != nil {
		t.Fatalf("Close got a cancelled context: %v", closes)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "closed" {
		t.Fatalf("after: %v", out)
	}
}

// The first close hangs until its own time is up; the others still run, each
// with a context that is not done.
func TestSessionCloseGivesEachCloseItsOwnTime(t *testing.T) {
	old := closeTimeout
	closeTimeout = 150 * time.Millisecond
	defer func() { closeTimeout = old }()
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	for _, port := range []int{3001, 3002, 3003} {
		body := fmt.Sprintf(`{"port": %d, "requester": "claude-code", "session": "s", "token": "good"}`, port)
		if st, out := e.ask(t, body); st != 201 {
			t.Fatalf("open %d: %d %v", port, st, out)
		}
	}
	e.p.mu.Lock()
	e.p.onClose = func(ctx context.Context, n int) error {
		if n == 1 {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	e.p.mu.Unlock()
	if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=s"); st != 502 {
		t.Fatalf("delete the session: %d; the hung close should be reported", st)
	}
	if closed := e.p.closed(); len(closed) != 3 {
		t.Fatalf("closed %v; want every record tried", closed)
	}
	_, closes := e.p.ctxErrs()
	for i, err := range closes {
		if err != nil {
			t.Fatalf("close %d got a context that was done: %v", i+1, err)
		}
	}
	if live := e.p.List("apollo"); len(live) != 1 {
		t.Fatalf("%d forwards are left; want only the one whose close hung", len(live))
	}
}

// A close that fails for a request whose session closed while it opened is
// said so, never dropped.
func TestFailedCloseWhileOpeningIsReported(t *testing.T) {
	failClose := func(e *passEnv) {
		e.p.mu.Lock()
		e.p.onClose = func(context.Context, int) error { return errors.New("link down") }
		e.p.mu.Unlock()
	}
	t.Run("token", func(t *testing.T) {
		e := newPassServer(t, true)
		e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
		failClose(e)
		release := e.p.blocking()
		defer release()
		// The POST runs off the test goroutine, so it hands back its error
		// rather than failing the test there.
		type reply struct {
			status int
			body   []byte
			err    error
		}
		got := make(chan reply, 1)
		go func() {
			body := `{"port": 3000, "requester": "claude-code", "session": "s", "token": "good"}`
			resp, err := client(e.remote).Post("http://nearhost/v1/passthroughs", "application/json", strings.NewReader(body))
			if err != nil {
				got <- reply{err: err}
				return
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			got <- reply{resp.StatusCode, data, err}
		}()
		e.waitStarted(t)
		if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=s"); st != 204 {
			t.Fatalf("delete the session: %d", st)
		}
		release()
		res := <-got
		if res.err != nil {
			t.Fatalf("the POST: %v", res.err)
		}
		if res.status != 502 || !strings.Contains(string(res.body), "link down") {
			t.Fatalf("the POST: %d %s", res.status, res.body)
		}
	})
	t.Run("answer", func(t *testing.T) {
		e := newPassServer(t, true)
		failClose(e)
		_, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s"}`)
		id := out["id"].(string)
		release := e.p.blocking()
		defer release()
		answered := make(chan error, 1)
		go func() { answered <- e.s.AnswerPassthrough(context.Background(), id, AnswerYes) }()
		e.waitStarted(t)
		if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=s"); st != 204 {
			t.Fatalf("delete the session: %d", st)
		}
		release()
		err := <-answered
		if !errors.Is(err, ErrPassEnded) || err == nil || !strings.Contains(err.Error(), "closing it failed") || !strings.Contains(err.Error(), "link down") {
			t.Fatalf("answer: %v", err)
		}
	})
}

// Always allow fails to save while the session closes: the error says both.
func TestAllowNotSavedWhenSessionClosesDuringAllow(t *testing.T) {
	e := newPassServer(t, true)
	e.g.allowErr = errors.New("disk full")
	e.g.onAllow = func() {
		if st := status(t, e.remote, "DELETE", "/v1/passthroughs?session=s"); st != 204 {
			t.Errorf("delete the session: %d", st)
		}
	}
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s"}`)
	id := out["id"].(string)
	err := e.s.AnswerPassthrough(context.Background(), id, AnswerAlways)
	if !errors.Is(err, ErrAllowNotSaved) || !errors.Is(err, ErrPassEnded) || err == nil ||
		!strings.Contains(err.Error(), "session was closed") || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("answer: %v", err)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("answer spans lines: %q", err)
	}
	if closed := e.p.closed(); len(closed) != 1 || closed[0] != id {
		t.Fatalf("the forward was not closed: %v", closed)
	}
}

func TestAllowNotSavedIsTyped(t *testing.T) {
	e := newPassServer(t, true)
	e.g.allowErr = errors.New("disk full")
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "session": "s"}`)
	id := out["id"].(string)
	err := e.s.AnswerPassthrough(context.Background(), id, AnswerAlways)
	if !errors.Is(err, ErrAllowNotSaved) || errors.Is(err, ErrPassEnded) {
		t.Fatalf("answer: %v", err)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "open" {
		t.Fatalf("after: %v", out)
	}
}

func TestNoOnEndedRequestSaysSo(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	e.c.add(10 * time.Minute)
	err := e.s.AnswerPassthrough(context.Background(), id, AnswerNo)
	if !errors.Is(err, ErrPassEnded) || err == nil || !strings.Contains(err.Error(), "has ended: expired") {
		t.Fatalf("no on an expired request: %v", err)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "expired" {
		t.Fatalf("no changed an expired request: %v", out)
	}
}

// askFull posts body to path on sock and returns the status, the
// Retry-After header and the reply.
func askFull(t *testing.T, sock, path, body string) (int, string, map[string]any) {
	t.Helper()
	req, err := http.NewRequest("POST", "http://nearhost"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client(sock).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("POST %s: not JSON: %v", path, err)
	}
	return resp.StatusCode, resp.Header.Get("Retry-After"), out
}

func TestPassthroughRefusedWaits(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	if err := e.s.AnswerPassthrough(context.Background(), out["id"].(string), AnswerNo); err != nil {
		t.Fatal(err)
	}
	e.c.add(10 * time.Second)
	st, retry, out := askFull(t, e.remote, "/v1/passthroughs", `{"port": 3001, "requester": "claude-code"}`)
	if st != http.StatusTooManyRequests || retry != "20" || out["error"] != "refused; ask again in 20 s" {
		t.Fatalf("at 10 s: %d %q %v", st, retry, out)
	}
	if n := len(e.r.prompts()); n != 1 {
		t.Fatalf("%d prompts", n)
	}

	// Another server is not held back by apollo's No.
	if st, out := call(t, e.other, "POST", "/v1/passthroughs", `{"port": 3001, "requester": "claude-code"}`); st != http.StatusAccepted {
		t.Fatalf("mini: %d %v", st, out)
	}
	// Nor is a request with a valid token.
	tok, _ := e.g.Allow("apollo", "claude-code")
	if st, out := e.ask(t, `{"port": 3002, "requester": "claude-code", "token": "`+tok+`"}`); st != http.StatusCreated {
		t.Fatalf("with a token: %d %v", st, out)
	}

	// The hold is on the server, whoever the request says it is from.
	if st, _, out := askFull(t, e.remote, "/v1/passthroughs", `{"port": 3003, "requester": "codex", "session": "s9"}`); st != http.StatusTooManyRequests {
		t.Fatalf("another requester and session: %d %v", st, out)
	}

	e.c.add(21 * time.Second)
	if st, out := e.ask(t, `{"port": 3001, "requester": "claude-code"}`); st != http.StatusAccepted {
		t.Fatalf("at 31 s: %d %v", st, out)
	}
	if n := len(e.r.prompts()); n != 3 {
		t.Fatalf("%d prompts", n)
	}
}

func TestPassthroughOnlyANoHoldsBack(t *testing.T) {
	e := newPassServer(t, true)
	// A prompt that expired unanswered is no refusal.
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	e.c.add(10 * time.Minute)
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "expired" {
		t.Fatalf("not expired: %v", out)
	}
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerNo); err == nil {
		t.Fatal("no on an expired request was taken")
	}
	st, out := e.ask(t, `{"port": 3001, "requester": "claude-code"}`)
	if st != http.StatusAccepted {
		t.Fatalf("after an expiry: %d %v", st, out)
	}
	// Nor is one its requester withdrew.
	if st := status(t, e.remote, "DELETE", "/v1/passthroughs/"+out["id"].(string)); st != http.StatusNoContent {
		t.Fatalf("withdraw: %d", st)
	}
	if err := e.s.AnswerPassthrough(context.Background(), out["id"].(string), AnswerNo); err == nil {
		t.Fatal("no on a withdrawn request was taken")
	}
	if st, out := e.ask(t, `{"port": 3002, "requester": "claude-code"}`); st != http.StatusAccepted {
		t.Fatalf("after a withdrawal: %d %v", st, out)
	}
}

func TestPassthroughNoHoldsBackTheQueue(t *testing.T) {
	e := newPassServer(t, true)
	var ids []string
	for _, port := range []string{"3000", "3001", "3002"} {
		_, out := e.ask(t, `{"port": `+port+`, "requester": "claude-code"}`)
		ids = append(ids, out["id"].(string))
	}
	_, out := call(t, e.other, "POST", "/v1/passthroughs", `{"port": 3000, "requester": "claude-code"}`)
	minis := out["id"].(string)
	if err := e.s.AnswerPassthrough(context.Background(), ids[0], AnswerNo); err != nil {
		t.Fatal(err)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+ids[0], ""); out["state"] != "declined" || out["held"] != nil || out["reason"] != nil {
		t.Fatalf("the one refused: %v", out)
	}
	e.c.add(10 * time.Second)
	for _, id := range ids[1:] {
		_, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id+"?wait=5", "")
		if out["state"] != "declined" || out["held"] != true || out["retry_after"] != 20.0 || out["reason"] == nil {
			t.Fatalf("a queued one: %v", out)
		}
		if err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes); !errors.Is(err, ErrPassEnded) {
			t.Fatalf("yes on a held one: %v", err)
		}
	}
	if _, out := call(t, e.other, "GET", "/v1/passthroughs/"+minis, ""); out["state"] != "pending" {
		t.Fatalf("mini's: %v", out)
	}
	if len(e.p.opened()) != 0 {
		t.Fatal("a held request opened")
	}
	e.c.add(30 * time.Second)
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+ids[1], ""); out["retry_after"] != 0.0 {
		t.Fatalf("after the hold: %v", out)
	}
}

func TestPassthroughCloseIsNoRefusal(t *testing.T) {
	e := newPassServer(t, true)
	_, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`)
	id := out["id"].(string)
	_, out = e.ask(t, `{"port": 3001, "requester": "claude-code"}`)
	other := out["id"].(string)
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerClose); err != nil {
		t.Fatal(err)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "declined" || out["reason"] == nil || out["held"] != nil {
		t.Fatalf("closed: %v", out)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+other, ""); out["state"] != "pending" {
		t.Fatalf("the other: %v", out)
	}
	if st, out := e.ask(t, `{"port": 3002, "requester": "claude-code"}`); st != http.StatusAccepted {
		t.Fatalf("after a close: %d %v", st, out)
	}
}

// tooMany is the error for a passthrough past maxPassthroughs.
const tooMany = "16 passthroughs are open for this server; close one first"

// openWithToken opens ports from with a token on apollo, one at a time, and
// returns their ids.
func (e *passEnv) openWithToken(t *testing.T, from, n int) []string {
	t.Helper()
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	var ids []string
	for port := from; port < from+n; port++ {
		st, out := e.ask(t, fmt.Sprintf(`{"port": %d, "requester": "claude-code", "token": "good"}`, port))
		if st != http.StatusCreated {
			t.Fatalf("port %d: %d %v", port, st, out)
		}
		ids = append(ids, out["id"].(string))
	}
	return ids
}

func TestPassthroughCap(t *testing.T) {
	e := newPassServer(t, true)
	ids := e.openWithToken(t, 3000, maxPassthroughs)
	st, out := e.ask(t, `{"port": 4000, "requester": "claude-code", "token": "good"}`)
	if st != http.StatusTooManyRequests || out["error"] != tooMany {
		t.Fatalf("17th with a token: %d %v", st, out)
	}
	st, out = e.ask(t, `{"port": 4000, "requester": "claude-code"}`)
	if st != http.StatusTooManyRequests || out["error"] != tooMany || len(e.r.prompts()) != 0 {
		t.Fatalf("17th to prompt: %d %v, prompts %v", st, out, e.r.prompts())
	}
	// Asking again for a port that is open still answers with it.
	if st, out := e.ask(t, `{"port": 3000, "requester": "claude-code"}`); st != http.StatusOK || out["state"] != "open" {
		t.Fatalf("asked again for an open port: %d %v", st, out)
	}
	// The cap is per server.
	if st, out := call(t, e.other, "POST", "/v1/passthroughs", `{"port": 4000, "requester": "claude-code"}`); st != http.StatusAccepted {
		t.Fatalf("another server: %d %v", st, out)
	}
	if st := status(t, e.remote, "DELETE", "/v1/passthroughs/"+ids[0]); st != http.StatusNoContent {
		t.Fatalf("close: %d", st)
	}
	if st, out := e.ask(t, `{"port": 4000, "requester": "claude-code", "token": "good"}`); st != http.StatusCreated {
		t.Fatalf("after a close: %d %v", st, out)
	}
}

// A passthrough counts from the moment its open begins, so requests that
// arrive together cannot open more than the cap between them.
func TestPassthroughCapCountsOpening(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	release := e.p.blocking()
	defer release()
	var wg sync.WaitGroup
	for port := 3000; port < 3000+maxPassthroughs; port++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.ask(t, fmt.Sprintf(`{"port": %d, "requester": "claude-code", "token": "good"}`, port))
		}()
	}
	for range maxPassthroughs {
		e.waitStarted(t)
	}
	type answer struct {
		st  int
		out map[string]any
	}
	got := make(chan answer, 1)
	go func() {
		st, out := e.ask(t, `{"port": 4000, "requester": "claude-code", "token": "good"}`)
		got <- answer{st, out}
	}()
	var a answer
	select {
	case a = <-got:
	case <-time.After(2 * time.Second):
		release()
		a = <-got
	}
	release()
	wg.Wait()
	if a.st != http.StatusTooManyRequests || a.out["error"] != tooMany {
		t.Fatalf("17th while 16 open: %d %v", a.st, a.out)
	}
	if n := len(e.p.opened()); n != maxPassthroughs {
		t.Fatalf("opened %d", n)
	}
}

// A prompt the user answers after the cap filled ends declined with the
// cap as its reason, and opens nothing.
func TestPassthroughCapAtTheAnswer(t *testing.T) {
	e := newPassServer(t, true)
	e.openWithToken(t, 3000, maxPassthroughs-1)
	_, out := e.ask(t, `{"port": 4000, "requester": "claude-code"}`)
	id := out["id"].(string)
	e.openWithToken(t, 3100, 1)
	err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes)
	if err == nil || err.Error() != tooMany || !errors.Is(err, ErrPassEnded) {
		t.Fatalf("answer: %v", err)
	}
	if _, out := call(t, e.remote, "GET", "/v1/passthroughs/"+id, ""); out["state"] != "declined" || out["reason"] != tooMany {
		t.Fatalf("after the answer: %v", out)
	}
	if n := len(e.p.opened()); n != maxPassthroughs {
		t.Fatalf("opened %d", n)
	}
}

func TestLocalOriginPassthroughOnANetworkedCore(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"local", "claude-code"}] = "tok"
	body := `{"port": 3000, "requester": "claude-code", "token": "tok"}`
	// Not networked: refused, as before.
	st, out := call(t, e.local, "POST", "/v1/passthroughs", body)
	if st != 400 || out["code"] != "agent.local-passthrough" {
		t.Fatalf("not networked: %d %v", st, out)
	}
	if len(e.p.opened()) != 0 {
		t.Fatalf("opened %v", e.p.opened())
	}
	// Networked: it opens at once.
	e.s.opts.Networked = func() bool { return true }
	st, out = call(t, e.local, "POST", "/v1/passthroughs", body)
	if st != 201 || out["url"] != "http://localhost:3000/" {
		t.Fatalf("networked: %d %v", st, out)
	}
	if got := e.p.opened(); len(got) != 1 || got[0].Origin != "local" || got[0].Remote != 3000 {
		t.Fatalf("opened %v", got)
	}
}

func TestPassthroughReplyHasTheNetworkURL(t *testing.T) {
	e := newPassServer(t, true)
	e.p.netURL = "https://3000-apollo.example.ts.net"
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`)
	if st != 201 || hasNetworkURL(out) || out["url"] != e.p.netURL || !isLocalURL(out["local_url"]) {
		t.Fatalf("opened by token: %d %v", st, out)
	}
	if n := e.r.notices(); len(n) != 1 || n[0].NetworkURL != e.p.netURL {
		t.Fatalf("the reviewer was told of %+v, want the network URL", n)
	}
	// Asking again for the same port, after the name changed, gives the new one.
	e.p.mu.Lock()
	for id, p := range e.p.live {
		p.NetworkURL = "https://renamed.example.ts.net"
		e.p.live[id] = p
	}
	e.p.mu.Unlock()
	st, out = e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`)
	if st != 200 || hasNetworkURL(out) || out["url"] != "https://renamed.example.ts.net" {
		t.Fatalf("asked again: %d %v", st, out)
	}
	// Opened on a Yes, then read by GET.
	st, out = e.ask(t, `{"port": 3001, "requester": "claude-code"}`)
	if st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	id, _ := out["id"].(string)
	if err := e.s.AnswerPassthrough(context.Background(), id, AnswerYes); err != nil {
		t.Fatal(err)
	}
	st, out = call(t, e.remote, "GET", "/v1/passthroughs/"+id+"?wait=1", "")
	if st != 200 || out["state"] != "open" || hasNetworkURL(out) || out["url"] != e.p.netURL || !isLocalURL(out["local_url"]) {
		t.Fatalf("GET after yes: %d %v", st, out)
	}
}

// Networking switched off leaves the passthrough open without its name: the
// next reply has no network_url key.
func TestPassthroughReplyLosesTheNetworkURL(t *testing.T) {
	e := newPassServer(t, true)
	e.p.netURL = "https://3000-apollo.example.ts.net"
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`)
	if st != 201 || out["url"] != e.p.netURL {
		t.Fatalf("opened: %d %v", st, out)
	}
	e.p.mu.Lock()
	for id, p := range e.p.live {
		p.NetworkURL = ""
		e.p.live[id] = p
	}
	e.p.mu.Unlock()
	st, out = e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`)
	_, local := out["local_url"]
	if _, ok := out["network_url"]; st != 200 || ok || local || !isLocalURL(out["url"]) {
		t.Fatalf("asked again: %d %v", st, out)
	}
}

func TestPassthroughReplyWithoutNetworkURL(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`)
	if st != 201 || out["url"] == nil {
		t.Fatalf("%d %v", st, out)
	}
	for _, k := range []string{"network_url", "local_url"} {
		if _, ok := out[k]; ok {
			t.Fatalf("%s on a core that is not networked: %v", k, out)
		}
	}
	st, out = e.ask(t, `{"port": 3000, "requester": "claude-code", "token": "good"}`)
	if _, ok := out["network_url"]; st != 200 || ok {
		t.Fatalf("asked again: %d %v", st, out)
	}
}

// The core may leave the network between the handler's check and the open:
// the open's refusal is the same 400 as the check's.
func TestLocalOriginPassthroughRefusedByTheOpen(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"local", "claude-code"}] = "tok"
	e.s.opts.Networked = func() bool { return true }
	e.p.err = fmt.Errorf("%w: gone", ErrLocalPassthrough)
	st, out := call(t, e.local, "POST", "/v1/passthroughs", `{"port": 3000, "requester": "claude-code", "token": "tok"}`)
	if st != 400 || out["code"] != "agent.local-passthrough" {
		t.Fatalf("%d %v", st, out)
	}
}

func TestLocalPassthroughBadPortIsABadPort(t *testing.T) {
	e := newPassServer(t, true)
	e.g.tokens[[2]string{"local", "claude-code"}] = "tok"
	for _, port := range []string{"0", "70000"} {
		st, out := call(t, e.local, "POST", "/v1/passthroughs", `{"port": `+port+`, "requester": "claude-code", "token": "tok"}`)
		if st != 400 || out["code"] != "agent.bad-request" {
			t.Errorf("port %s: %d %v", port, st, out)
		}
	}
}

func TestLocalRequestForAForwardedPort(t *testing.T) {
	e := newPassServer(t, true)
	e.s.opts.Networked = func() bool { return true }
	e.g.tokens[[2]string{"local", "claude-code"}] = "tok"
	e.p.mu.Lock()
	e.p.live["other-agent-id"] = Passthrough{ID: "other-agent-id", Origin: "apollo", Remote: 3000, Local: 8790, NetworkURL: "https://3000-apollo.example.ts.net"}
	e.p.live["other-port"] = Passthrough{ID: "other-port", Origin: "mini", Remote: 1, Local: 8791}
	e.p.mu.Unlock()
	body := `{"port": 8790, "requester": "claude-code", "token": "tok"}`
	st, out := call(t, e.local, "POST", "/v1/passthroughs", body)
	if st != 200 || out["state"] != "open" || out["via"] != "passthrough" || out["url"] != "https://3000-apollo.example.ts.net" ||
		hasNetworkURL(out) || out["local_url"] != "http://localhost:8790/" {
		t.Fatalf("%d %v", st, out)
	}
	for _, k := range []string{"id", "token"} {
		if _, ok := out[k]; ok {
			t.Fatalf("reply has %q: %v", k, out)
		}
	}
	if len(e.p.opened()) != 0 || len(e.r.prompts()) != 0 {
		t.Fatal("a second passthrough was made")
	}
	// Without a network name, no network_url key.
	e.p.mu.Lock()
	p := e.p.live["other-agent-id"]
	p.NetworkURL = ""
	e.p.live["other-agent-id"] = p
	e.p.mu.Unlock()
	st, out = call(t, e.local, "POST", "/v1/passthroughs", body)
	_, local := out["local_url"]
	if _, ok := out["network_url"]; st != 200 || ok || local || out["via"] != "passthrough" || out["url"] != "http://localhost:8790/" {
		t.Fatalf("no name: %d %v", st, out)
	}
	// A port nobody forwards still opens its own.
	st, _ = call(t, e.local, "POST", "/v1/passthroughs", `{"port": 3000, "requester": "claude-code", "token": "tok"}`)
	if st != 201 {
		t.Fatalf("other port: %d", st)
	}
}

// hasNetworkURL reports whether out still has network_url, which a reply
// whose url is already the network address leaves out.
func hasNetworkURL(out map[string]any) bool {
	_, ok := out["network_url"]
	return ok
}

// isLocalURL reports whether v is a passthrough's address on this machine.
func isLocalURL(v any) bool {
	s, _ := v.(string)
	return strings.HasPrefix(s, "http://localhost:")
}
