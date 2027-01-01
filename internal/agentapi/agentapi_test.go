package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/doctor"
	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// shortDir is a temp directory short enough for a Unix socket path: the one
// t.TempDir gives on macOS is not.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "nh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	// A Windows TEMP may hold 8.3 names, such as C:\Users\RUNNER~1 on
	// GitHub's runners, which .NET and so the PowerShell script expand.
	// The long form is the one Windows users and Nearhost see.
	if runtime.GOOS == "windows" {
		if long, err := filepath.EvalSymlinks(dir); err == nil {
			dir = long
		}
	}
	return dir
}

type fakeSource map[string][]Project

func (f fakeSource) Projects(origin string) []Project { return f[origin] }

type fakeReviewer struct {
	mu     sync.Mutex
	seen   []Proposal
	passes []PassRequest
	opened []Passthrough
	docs   []DocRequest
	shown  [][3]string // origin, requester, doc
	// shownURLs are the addresses of shown.
	shownURLs []string
	media     []MediaRequest
	// shownMedia are the collections shown without asking.
	shownMedia []ShownMedia
	// log is "review <id>" for each Review*, and "ended <id>" for each
	// Ended, in the order they came.
	log []string
	// endedFirst holds the IDs whose Ended came before their Review*.
	endedFirst []string
	// slow, when set, is how long ReviewPassthrough takes before it records
	// the request, so an Ended that could overtake it does.
	slow time.Duration
}

// logLocked records that id was reviewed or ended.
func (f *fakeReviewer) logLocked(what, id string) {
	if what == "ended" && !slices.Contains(f.log, "review "+id) {
		f.endedFirst = append(f.endedFirst, id)
	}
	f.log = append(f.log, what+" "+id)
}

func (f *fakeReviewer) Ended(id string) {
	f.mu.Lock()
	f.logLocked("ended", id)
	f.mu.Unlock()
}

// endedCount is how many times Ended was told of id.
func (f *fakeReviewer) endedCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, l := range f.log {
		if l == "ended "+id {
			n++
		}
	}
	return n
}

// events is the log so far.
func (f *fakeReviewer) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *fakeReviewer) ReviewDocument(r DocRequest) {
	f.mu.Lock()
	f.docs = append(f.docs, r)
	f.logLocked("review", r.ID)
	f.mu.Unlock()
}

func (f *fakeReviewer) Shown(origin, requester, doc, url string) {
	f.mu.Lock()
	f.shownURLs = append(f.shownURLs, url)
	f.shown = append(f.shown, [3]string{origin, requester, doc})
	f.mu.Unlock()
}

func (f *fakeReviewer) docPrompts() []DocRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]DocRequest(nil), f.docs...)
}

func (f *fakeReviewer) shownDocs() [][3]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][3]string(nil), f.shown...)
}

func (f *fakeReviewer) ReviewMedia(r MediaRequest) {
	f.mu.Lock()
	f.media = append(f.media, r)
	f.logLocked("review", r.ID)
	f.mu.Unlock()
}

func (f *fakeReviewer) ShownMedia(m ShownMedia) {
	f.mu.Lock()
	f.shownMedia = append(f.shownMedia, m)
	f.mu.Unlock()
}

func (f *fakeReviewer) mediaPrompts() []MediaRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]MediaRequest(nil), f.media...)
}

func (f *fakeReviewer) shownSets() []ShownMedia {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ShownMedia(nil), f.shownMedia...)
}

func (f *fakeReviewer) ReviewPassthrough(r PassRequest) {
	time.Sleep(f.slow)
	f.mu.Lock()
	f.passes = append(f.passes, r)
	f.logLocked("review", r.ID)
	f.mu.Unlock()
}

func (f *fakeReviewer) Opened(p Passthrough) {
	f.mu.Lock()
	f.opened = append(f.opened, p)
	f.mu.Unlock()
}

func (f *fakeReviewer) prompts() []PassRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]PassRequest(nil), f.passes...)
}

func (f *fakeReviewer) notices() []Passthrough {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Passthrough(nil), f.opened...)
}

func (f *fakeReviewer) Review(p Proposal) {
	f.mu.Lock()
	f.seen = append(f.seen, p)
	f.logLocked("review", p.ID)
	f.mu.Unlock()
}

func (f *fakeReviewer) all() []Proposal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Proposal(nil), f.seen...)
}

// clock is a settable clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func client(sock string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		},
	}}
}

func call(t *testing.T, sock, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, "http://nearhost"+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client(sock).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s %s: not JSON: %q", method, path, data)
	}
	return resp.StatusCode, out
}

var mini = []Project{
	{Name: "myapp", Path: "/home/dev/code/myapp", URL: "https://myapp.test", State: "running", Web: 8080,
		Routes: []Route{{Port: 8080, Role: "web", Label: "app", Applied: true}}},
	{Name: "inner", Path: "/home/dev/code/myapp/packages/inner", URL: "https://inner.test", State: "stopped", Web: 3000},
}

func newServer(t *testing.T, review bool) (*Server, *fakeReviewer, *clock, string, string) {
	t.Helper()
	c := &clock{now: time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)}
	s := New(Options{Laptop: "dev@laptop", Source: fakeSource{"mini": mini}, Now: c.Now})
	r := &fakeReviewer{}
	if review {
		s.SetReviewer(r)
	}
	dir := shortDir(t)
	local, remote := filepath.Join(dir, "local.sock"), filepath.Join(dir, "mini.sock")
	if err := s.Listen("local", local); err != nil {
		t.Fatal(err)
	}
	if err := s.Listen("mini", remote); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, r, c, local, remote
}

func TestHelloNamesTheOriginAndTheLaptop(t *testing.T) {
	_, _, _, local, remote := newServer(t, true)
	status, out := call(t, remote, "GET", "/v1", "")
	if status != 200 || out["api"] != float64(1) || out["origin"] != "mini" || out["laptop"] != "dev@laptop" || out["interface"] != true {
		t.Fatalf("GET /v1 on mini: %d %v", status, out)
	}
	if _, out := call(t, local, "GET", "/v1", ""); out["origin"] != "local" {
		t.Fatalf("GET /v1 on local: %v", out)
	}
}

func TestProjectsAreTheOriginsOnly(t *testing.T) {
	_, _, _, local, remote := newServer(t, true)
	_, out := call(t, remote, "GET", "/v1/projects", "")
	if got := out["projects"].([]any); len(got) != 2 {
		t.Fatalf("mini's projects: %v", got)
	}
	_, out = call(t, local, "GET", "/v1/projects", "")
	if got := out["projects"].([]any); len(got) != 0 {
		t.Fatalf("local sees mini's projects: %v", got)
	}
	if status, _ := call(t, local, "GET", "/v1/projects?path=/home/dev/code/myapp", ""); status != 404 {
		t.Fatalf("local found mini's project: %d", status)
	}
}

func TestProjectsByPathFindTheNearestParent(t *testing.T) {
	_, _, _, _, remote := newServer(t, true)
	for path, want := range map[string]string{
		"/home/dev/code/myapp":                        "myapp",
		"/home/dev/code/myapp/src/":                   "myapp",
		"/home/dev/code/myapp/packages/inner/src":     "inner",
		"/home/dev/code/myapp/packages/../packages/x": "myapp",
	} {
		status, out := call(t, remote, "GET", "/v1/projects?path="+path, "")
		if status != 200 || out["name"] != want {
			t.Errorf("%s: %d %v, want %s", path, status, out, want)
		}
	}
	if status, out := call(t, remote, "GET", "/v1/projects?path=/home/dev/code/myapp2", ""); status != 404 || out["error"] == nil {
		t.Errorf("a sibling with a longer name matched: %d %v", status, out)
	}
	if status, _ := call(t, remote, "GET", "/v1/projects?path=code/myapp", ""); status != 400 {
		t.Errorf("a relative path: %d", status)
	}
}

func TestProposeRefusesBadRequests(t *testing.T) {
	_, r, _, _, remote := newServer(t, true)
	for name, body := range map[string]string{
		"relative": `{"path": "code/app"}`,
		"port":     `{"path": "/srv/app", "web": 70000}`,
		"name":     `{"path": "/srv/app", "name": "two\nlines"}`,
		"json":     `{"path": `,
		"big":      `{"path": "/srv/app", "name": "` + strings.Repeat("x", 5000) + `"}`,
	} {
		if status, out := call(t, remote, "POST", "/v1/proposals", body); status != 400 || out["error"] == nil {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	if len(r.all()) != 0 {
		t.Fatalf("a bad request reached the reviewer: %v", r.all())
	}
}

func TestProposeAPathAProjectHoldsSaysItExists(t *testing.T) {
	_, r, _, _, remote := newServer(t, true)
	status, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/home/dev/code/myapp/src"}`)
	if status != 200 || out["state"] != "exists" || out["project"].(map[string]any)["url"] != "https://myapp.test" {
		t.Fatalf("%d %v", status, out)
	}
	if len(r.all()) != 0 {
		t.Fatal("an existing project was proposed")
	}
}

func TestProposeWithoutTheInterfaceIsRefused(t *testing.T) {
	_, _, _, _, remote := newServer(t, false)
	status, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app"}`)
	if status != 409 || out["error"] != noReviewerCopy {
		t.Fatalf("%d %v", status, out)
	}
	if _, out := call(t, remote, "GET", "/v1", ""); out["interface"] != false {
		t.Fatalf("GET /v1 says there is an interface: %v", out)
	}
}

func TestProposeReachesTheReviewerAndWaitsForTheAnswer(t *testing.T) {
	s, r, c, _, remote := newServer(t, true)
	status, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app/", "name": "app", "web": 5173}`)
	if status != 202 || out["expires_at"] != "2026-10-15T12:10:00Z" {
		t.Fatalf("%d %v", status, out)
	}
	id := out["id"].(string)
	seen := r.all()
	if len(seen) != 1 || seen[0].ID != id || seen[0].Origin != "mini" || seen[0].Path != "/srv/app" || seen[0].Name != "app" || seen[0].Web != 5173 {
		t.Fatalf("the reviewer saw %+v", seen)
	}
	if _, out := call(t, remote, "GET", "/v1/proposals/"+id, ""); out["state"] != "pending" {
		t.Fatalf("before the answer: %v", out)
	}

	// The long poll returns as soon as the answer is there.
	go func() {
		time.Sleep(100 * time.Millisecond)
		if !s.Accept(id, "myapp") {
			t.Error("Accept did not answer a pending proposal")
		}
	}()
	start := time.Now()
	_, out = call(t, remote, "GET", "/v1/proposals/"+id+"?wait=30", "")
	if time.Since(start) > 5*time.Second {
		t.Fatal("the long poll did not return early")
	}
	if out["state"] != "accepted" || out["project"].(map[string]any)["url"] != "https://myapp.test" {
		t.Fatalf("after the answer: %v", out)
	}
	// An answer after the first is dropped.
	s.Decline(id, "too late")
	if _, out := call(t, remote, "GET", "/v1/proposals/"+id, ""); out["state"] != "accepted" {
		t.Fatalf("a second answer changed it: %v", out)
	}
	c.add(time.Hour)
	if status, _ := call(t, remote, "GET", "/v1/proposals/"+id, ""); status != 404 {
		t.Fatalf("an hour later it is still there: %d", status)
	}
}

func TestDeclineGivesTheReason(t *testing.T) {
	s, _, _, _, remote := newServer(t, true)
	_, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app"}`)
	id := out["id"].(string)
	s.Decline(id, "/srv/app: no such directory")
	if _, out := call(t, remote, "GET", "/v1/proposals/"+id+"?wait=5s", ""); out["state"] != "declined" || out["reason"] != "/srv/app: no such directory" {
		t.Fatalf("%v", out)
	}
}

func TestTheLongPollEndsOnTime(t *testing.T) {
	_, _, _, _, remote := newServer(t, true)
	_, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app"}`)
	start := time.Now()
	_, out = call(t, remote, "GET", "/v1/proposals/"+out["id"].(string)+"?wait=1", "")
	if d := time.Since(start); d < 900*time.Millisecond || d > 5*time.Second || out["state"] != "pending" {
		t.Fatalf("after %s: %v", d, out)
	}
	if status, _ := call(t, remote, "GET", "/v1/proposals/x?wait=soon", ""); status != 400 {
		t.Fatalf("a bad wait: %d", status)
	}
}

func TestProposalsExpireAfterTenMinutes(t *testing.T) {
	s, _, c, _, remote := newServer(t, true)
	_, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app"}`)
	id := out["id"].(string)
	c.add(10 * time.Minute)
	if _, out := call(t, remote, "GET", "/v1/proposals/"+id, ""); out["state"] != "expired" {
		t.Fatalf("%v", out)
	}
	if s.Accept(id, "app") { // saved after it expired: the agent was told already
		t.Error("Accept answered an expired proposal")
	}
	if s.Accept("nope", "app") {
		t.Error("Accept answered a proposal never made")
	}
	if _, out := call(t, remote, "GET", "/v1/proposals/"+id, ""); out["state"] != "expired" {
		t.Fatalf("accepting changed it: %v", out)
	}
}

func TestAnOriginMayHaveThreeProposalsWaiting(t *testing.T) {
	s, _, _, local, remote := newServer(t, true)
	var ids []string
	for i := range 3 {
		status, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app`+string(rune('a'+i))+`"}`)
		if status != 202 {
			t.Fatalf("proposal %d: %d %v", i, status, out)
		}
		ids = append(ids, out["id"].(string))
	}
	if status, _ := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/appd"}`); status != 429 {
		t.Fatalf("a fourth: %d", status)
	}
	if status, _ := call(t, local, "POST", "/v1/proposals", `{"path": "/srv/app"}`); status != 202 {
		t.Fatalf("another origin's: %d", status)
	}
	s.Decline(ids[0], "")
	if status, _ := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/appd"}`); status != 202 {
		t.Fatalf("after one was answered: %d", status)
	}
}

func TestAProposalIsOnlyItsOriginsToAskAbout(t *testing.T) {
	_, _, _, local, remote := newServer(t, true)
	_, out := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app"}`)
	if status, _ := call(t, local, "GET", "/v1/proposals/"+out["id"].(string), ""); status != 404 {
		t.Fatalf("local read mini's proposal: %d", status)
	}
}

func TestListenReplacesAStaleSocketAndStepsAsideForALiveOne(t *testing.T) {
	dir := shortDir(t)
	path := filepath.Join(dir, "sub", "k3f9q2.sock")
	// A socket file nothing listens on, as a crash leaves it.
	os.MkdirAll(filepath.Dir(path), 0o700)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()

	a := New(Options{Source: fakeSource{}})
	defer a.Close()
	if err := a.Listen("local", path); err != nil {
		t.Fatalf("over a stale socket: %v", err)
	}
	testutil.WantPerm(t, path, 0o600)
	testutil.WantPerm(t, filepath.Dir(path), 0o700)
	b := New(Options{Source: fakeSource{}})
	defer b.Close()
	if err := b.Listen("local", path); err != ErrInUse {
		t.Fatalf("over a live socket: %v", err)
	}
	if status, _ := call(t, path, "GET", "/v1", ""); status != 200 {
		t.Fatal("the first server lost its socket")
	}
	a.Unlisten("local")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("Unlisten left the socket: %v", err)
	}
}

func TestUnknownCallsSayWhatToDo(t *testing.T) {
	_, _, _, _, remote := newServer(t, true)
	status, out := call(t, remote, "GET", "/v2/projects", "")
	if status != 404 || !strings.Contains(out["error"].(string), "GET /v1") {
		t.Fatalf("%d %v", status, out)
	}
}

func TestTheResolvedPathAlsoFindsTheProject(t *testing.T) {
	_, r, _, _, remote := newServer(t, true)
	// The agent stands in a symlinked directory; the config holds the real one.
	status, out := call(t, remote, "GET", "/v1/projects?path=/home/dev/link/src&real=/home/dev/code/myapp/src", "")
	if status != 200 || out["name"] != "myapp" {
		t.Fatalf("status by real path: %d %v", status, out)
	}
	status, out = call(t, remote, "POST", "/v1/proposals", `{"path": "/home/dev/link", "real": "/home/dev/code/myapp"}`)
	if status != 200 || out["state"] != "exists" {
		t.Fatalf("propose by real path: %d %v", status, out)
	}
	if status, _ := call(t, remote, "POST", "/v1/proposals", `{"path": "/srv/app", "real": "srv/app"}`); status != 400 {
		t.Fatalf("a relative real path: %d", status)
	}
	if status, _ := call(t, remote, "GET", "/v1/projects?path=/srv/app&real=srv", ""); status != 400 {
		t.Fatalf("a relative real path in status: %d", status)
	}
	_, out = call(t, remote, "POST", "/v1/proposals", `{"path": "/home/dev/link2", "real": "/srv/elsewhere"}`)
	if seen := r.all(); len(seen) != 1 || seen[0].Path != "/home/dev/link2" {
		t.Fatalf("the proposal should carry the path the agent stands in: %+v %v", seen, out)
	}
}

// fakeDoctor records each call and answers with findings or err. When gate
// is set, a call waits for it to close, or for its context to end.
type fakeDoctor struct {
	mu       sync.Mutex
	calls    []string // origin|name|dir
	findings []doctor.Finding
	err      error
	gate     chan struct{}
}

func (f *fakeDoctor) Doctor(ctx context.Context, origin, name, dir string) ([]doctor.Finding, error) {
	f.mu.Lock()
	f.calls = append(f.calls, origin+"|"+name+"|"+dir)
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.findings, f.err
}

func (f *fakeDoctor) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// doctorServer is a server with d as its doctor, serving mini's socket.
func doctorServer(t *testing.T, d Doctor) string {
	t.Helper()
	return doctorServerAt(t, d, nil)
}

// doctorServerAt is doctorServer on c's time, or the real time when c is
// nil.
func doctorServerAt(t *testing.T, d Doctor, c *clock) string {
	t.Helper()
	opts := Options{Laptop: "dev@laptop", Source: fakeSource{"mini": mini}, Doctor: d}
	if c != nil {
		opts.Now = c.Now
	}
	s := New(opts)
	sock := filepath.Join(shortDir(t), "mini.sock")
	if err := s.Listen("mini", sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return sock
}

func TestHelloListsCapabilities(t *testing.T) {
	_, _, _, _, remote := newServer(t, true)
	_, out := call(t, remote, "GET", "/v1", "")
	if got, ok := out["capabilities"].([]any); !ok || len(got) != 0 || out["api"] != float64(1) {
		t.Fatalf("without a doctor: %v", out)
	}
	_, out = call(t, doctorServer(t, &fakeDoctor{}), "GET", "/v1", "")
	if got, ok := out["capabilities"].([]any); !ok || len(got) != 1 || got[0] != "doctor" || out["api"] != float64(1) {
		t.Fatalf("with a doctor: %v", out)
	}
}

func TestDoctorEndpointForAProject(t *testing.T) {
	d := &fakeDoctor{findings: []doctor.Finding{{
		ID: "routes.not-listening", Severity: doctor.SeverityWarning, Project: "myapp", Message: "nothing listens on 8080",
		Fix: doctor.Fix{Kind: doctor.FixManual, Text: "Start the dev server."},
	}}}
	status, out := call(t, doctorServer(t, d), "GET", "/v1/doctor?path=/home/dev/code/myapp/src", "")
	if status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	if got := d.all(); len(got) != 1 || got[0] != "mini|myapp|/home/dev/code/myapp" {
		t.Fatalf("doctor called with %v", got)
	}
	project, _ := out["project"].(map[string]any)
	findings, _ := out["findings"].([]any)
	if project["name"] != "myapp" || project["url"] != "https://myapp.test" || len(findings) != 1 {
		t.Fatalf("%v", out)
	}
	if f := findings[0].(map[string]any); f["id"] != "routes.not-listening" || f["fix"].(map[string]any)["kind"] != "manual" {
		t.Fatalf("finding %v", f)
	}
}

func TestDoctorEndpointForADirectoryNotAdded(t *testing.T) {
	d := &fakeDoctor{}
	status, out := call(t, doctorServer(t, d), "GET", "/v1/doctor?path=/home/dev/code/other/", "")
	if status != 200 {
		t.Fatalf("%d %v", status, out)
	}
	if got := d.all(); len(got) != 1 || got[0] != "mini||/home/dev/code/other" {
		t.Fatalf("doctor called with %v", got)
	}
	if p, ok := out["project"]; !ok || p != nil {
		t.Fatalf("project %v", out)
	}
	if f, ok := out["findings"].([]any); !ok || len(f) != 0 {
		t.Fatalf("findings %v", out)
	}
}

// waitCalls waits until d has had n calls.
func waitCalls(t *testing.T, d *fakeDoctor, n int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); len(d.all()) < n; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the doctor had %d calls, want %d", len(d.all()), n)
		}
	}
}

// tryCall is call for a goroutine other than the test's: it reports a
// failure instead of ending the test.
func tryCall(sock, method, path, body string) (int, map[string]any, error) {
	req, err := http.NewRequest(method, "http://nearhost"+path, strings.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	resp, err := client(sock).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return 0, nil, fmt.Errorf("%s %s: not JSON: %q", method, path, data)
	}
	return resp.StatusCode, out, nil
}

// callResult is what tryCall gave, sent back to the test's goroutine.
type callResult struct {
	st  int
	out map[string]any
	err error
}

// callAsync runs tryCall in a goroutine and sends its result on the
// channel it returns.
func callAsync(sock, method, path, body string) <-chan callResult {
	ch := make(chan callResult, 1)
	go func() {
		st, out, err := tryCall(sock, method, path, body)
		ch <- callResult{st, out, err}
	}()
	return ch
}

// Each run of the doctor on a server starts an ssh login from the laptop,
// so a server gets one at a time.
func TestDoctorRunsOneAtATimePerServer(t *testing.T) {
	d := &fakeDoctor{gate: make(chan struct{})}
	c := &clock{now: time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)}
	s := New(Options{Laptop: "dev@laptop", Source: fakeSource{"mini": mini, "apollo": apollo}, Doctor: d, Now: c.Now})
	dir := shortDir(t)
	sock, other := filepath.Join(dir, "mini.sock"), filepath.Join(dir, "apollo.sock")
	for origin, p := range map[string]string{"mini": sock, "apollo": other} {
		if err := s.Listen(origin, p); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(s.Close)

	first := callAsync(sock, "GET", "/v1/doctor?path=/home/dev/code/myapp", "")
	waitCalls(t, d, 1)
	st, out := call(t, sock, "GET", "/v1/doctor?path=/home/dev/code/myapp", "")
	if st != http.StatusTooManyRequests || out["error"] != "a doctor run is already going for this server" {
		t.Fatalf("a second run: %d %v", st, out)
	}
	if n := len(d.all()); n != 1 {
		t.Fatalf("the doctor ran %d times, want 1", n)
	}

	// Another server has its own run.
	second := callAsync(other, "GET", "/v1/doctor?path=/srv/app", "")
	waitCalls(t, d, 2)
	close(d.gate)
	if r := <-first; r.err != nil || r.st != 200 {
		t.Fatalf("the first run: %+v", r)
	}
	if r := <-second; r.err != nil || r.st != 200 {
		t.Fatalf("the other server's run: %+v", r)
	}
	// The run over, the next may start once doctorGap has passed.
	c.add(doctorGap)
	if st, out := call(t, sock, "GET", "/v1/doctor?path=/home/dev/code/myapp", ""); st != 200 {
		t.Fatalf("after the first: %d %v", st, out)
	}
}

// Runs one after another start an ssh login each too, so a server's runs
// start doctorGap apart.
func TestDoctorRunsStartApart(t *testing.T) {
	d := &fakeDoctor{}
	c := &clock{now: time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)}
	sock := doctorServerAt(t, d, c)
	if st, out := call(t, sock, "GET", "/v1/doctor?path=/home/dev/code/myapp", ""); st != 200 {
		t.Fatalf("the first run: %d %v", st, out)
	}
	c.add(2 * time.Second)
	req, _ := http.NewRequest("GET", "http://nearhost/v1/doctor?path=/home/dev/code/myapp", nil)
	resp, err := client(sock).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	// The skill reads the first "error" in the body.
	want := `{"error":"a doctor run for this server started moments ago; ask again in 3 s",`
	if resp.StatusCode != http.StatusTooManyRequests || !strings.HasPrefix(string(data), want) || resp.Header.Get("Retry-After") != "3" {
		t.Fatalf("at 2 s: %d %s, Retry-After %q", resp.StatusCode, data, resp.Header.Get("Retry-After"))
	}
	if n := len(d.all()); n != 1 {
		t.Fatalf("the doctor ran %d times, want 1", n)
	}
	c.add(4 * time.Second)
	if st, out := call(t, sock, "GET", "/v1/doctor?path=/home/dev/code/myapp", ""); st != 200 {
		t.Fatalf("at 6 s: %d %v", st, out)
	}
	if n := len(d.all()); n != 2 {
		t.Fatalf("the doctor ran %d times, want 2", n)
	}
}

// The read timeout bounds a slow request, but a long poll or a doctor run
// lasts past it, so it must not end them.
func TestReadTimeoutSparesLongCalls(t *testing.T) {
	old := readTimeout
	readTimeout = 300 * time.Millisecond
	defer func() { readTimeout = old }()
	const past = 900 * time.Millisecond

	d := &fakeDoctor{gate: make(chan struct{})}
	time.AfterFunc(past, func() { close(d.gate) })
	if st, out := call(t, doctorServer(t, d), "GET", "/v1/doctor?path=/home/dev/code/myapp", ""); st != 200 {
		t.Fatalf("the doctor: %d %v", st, out)
	}

	e := newDocServer(t, true)
	_, out := e.ask(t, docBody("plan.md", "claude-code", ""))
	id := out["id"].(string)
	time.AfterFunc(past, func() { e.s.AnswerDocument(context.Background(), id, AnswerYes) })
	if st, out := call(t, e.remote, "GET", "/v1/documents/"+id+"?wait=5", ""); st != 200 || out["state"] != "open" {
		t.Fatalf("a long poll: %d %v", st, out)
	}

	// A POST whose answer comes late.
	e.g.tokens[[2]string{"apollo", "claude-code"}] = "good"
	e.sh.mu.Lock()
	e.sh.gate = make(chan struct{})
	e.sh.mu.Unlock()
	time.AfterFunc(past, func() { close(e.sh.gate) })
	if st, out := e.ask(t, docBody("spec.md", "claude-code", `, "token": "good"`)); st != 201 {
		t.Fatalf("a slow open: %d %v", st, out)
	}
}

// A socket's server bounds a request's read and an idle connection, and
// leaves writes unbounded for the long polls.
func TestServerTimeouts(t *testing.T) {
	s, _, _, _, _ := newServer(t, true)
	s.mu.Lock()
	srv := s.listeners["mini"].srv
	s.mu.Unlock()
	if srv.ReadTimeout != 15*time.Second || srv.IdleTimeout != 2*time.Minute || srv.WriteTimeout != 0 {
		t.Fatalf("read %v, idle %v, write %v", srv.ReadTimeout, srv.IdleTimeout, srv.WriteTimeout)
	}
}

func TestDoctorEndpointMapsErrors(t *testing.T) {
	d := &fakeDoctor{}
	c := &clock{now: time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)}
	sock := doctorServerAt(t, d, c)
	if status, _ := call(t, sock, "GET", "/v1/doctor?path=code/myapp", ""); status != 400 {
		t.Fatalf("a relative path: %d", status)
	}
	if status, _ := call(t, sock, "GET", "/v1/doctor?path=/srv/app&real=srv", ""); status != 400 {
		t.Fatalf("a relative real: %d", status)
	}
	if len(d.all()) != 0 {
		t.Fatalf("a bad request reached the doctor: %v", d.all())
	}
	d.err = fmt.Errorf("/home/dev/gone: %w", fs.ErrNotExist)
	status, out := call(t, sock, "GET", "/v1/doctor?path=/home/dev/gone", "")
	if status != 404 || out["error"] != "/home/dev/gone is not a directory on mini" {
		t.Fatalf("a missing directory: %d %v", status, out)
	}
	c.add(doctorGap)
	d.err = errors.New("connect to mini.lan: no route to host")
	status, out = call(t, sock, "GET", "/v1/doctor?path=/home/dev/code/myapp", "")
	if status != 502 || out["error"] != "connect to mini.lan: no route to host" {
		t.Fatalf("a server not reached: %d %v", status, out)
	}

	_, _, _, local, _ := newServer(t, true)
	status, out = call(t, local, "GET", "/v1/doctor?path=/home/dev/app", "")
	if status != 404 || !strings.Contains(out["error"].(string), "no such call") {
		t.Fatalf("without a doctor: %d %v", status, out)
	}
}

func TestADirectoryMissingOnTheLaptopNamesIt(t *testing.T) {
	d := &fakeDoctor{err: fs.ErrNotExist}
	s := New(Options{Laptop: "dev@laptop", Source: fakeSource{}, Doctor: d})
	sock := filepath.Join(shortDir(t), "local.sock")
	if err := s.Listen("local", sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	status, out := call(t, sock, "GET", "/v1/doctor?path=/home/dev/gone", "")
	if status != 404 || out["error"] != "/home/dev/gone is not a directory on dev@laptop" {
		t.Fatalf("%d %v", status, out)
	}
}

// liveSource is a Source whose projects a test can change.
type liveSource struct {
	mu       sync.Mutex
	projects map[string][]Project
}

func (l *liveSource) Projects(origin string) []Project {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Project(nil), l.projects[origin]...)
}

func (l *liveSource) setState(origin, name, state string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := range l.projects[origin] {
		if l.projects[origin][i].Name == name {
			l.projects[origin][i].State = state
		}
	}
}

// fakeReloader records the projects it reloads and answers with got and err,
// calling then first when it is set. The change waiting is the one got
// found, unless wait sets another.
type fakeReloader struct {
	mu      sync.Mutex
	calls   []string
	got     Reloaded
	err     error
	then    func(name string)
	waiting *string
}

func (f *fakeReloader) Waiting(string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waiting != nil {
		return *f.waiting
	}
	return f.got.SHA256
}

// wait has sha be the change waiting for approval, "" for none.
func (f *fakeReloader) wait(sha string) {
	f.mu.Lock()
	f.waiting = &sha
	f.mu.Unlock()
}

func (f *fakeReloader) Reload(_ context.Context, name string) (Reloaded, error) {
	f.mu.Lock()
	f.calls = append(f.calls, name)
	got, err, then := f.got, f.err, f.then
	f.mu.Unlock()
	if then != nil {
		then(name)
	}
	return got, err
}

func (f *fakeReloader) answer(got Reloaded, err error) {
	f.mu.Lock()
	f.got, f.err = got, err
	f.mu.Unlock()
}

func (f *fakeReloader) all() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// reloadServer is a server with a fake Reloader, serving mini's socket.
// mini has a third project, so three reloads can wait at once.
func reloadServer(t *testing.T, review bool) (*Server, *fakeReviewer, *fakeReloader, *liveSource, string) {
	t.Helper()
	src := &liveSource{projects: map[string][]Project{"mini": append(append([]Project(nil), mini...),
		Project{Name: "third", Path: "/home/dev/code/third", URL: "https://third.test", State: "stopped"})}}
	rl := &fakeReloader{}
	c := &clock{now: time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)}
	s := New(Options{Laptop: "dev@laptop", Source: src, Reload: rl, Now: c.Now})
	r := &fakeReviewer{}
	if review {
		s.SetReviewer(r)
	}
	sock := filepath.Join(shortDir(t), "mini.sock")
	if err := s.Listen("mini", sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, r, rl, src, sock
}

var waiting = Reloaded{Items: []string{"app.example.com", "docker_clients"}, SHA256: "b"}

func TestReloadAnswers(t *testing.T) {
	_, _, _, _, remote := newServer(t, true)
	if status, out := call(t, remote, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`); status != 404 ||
		!strings.Contains(out["error"].(string), "no such call") {
		t.Fatalf("without a reloader: %d %v", status, out)
	}

	_, r, rl, src, sock := reloadServer(t, true)
	if _, out := call(t, sock, "GET", "/v1", ""); fmt.Sprint(out["capabilities"]) != "[reload]" {
		t.Fatalf("GET /v1: %v", out)
	}
	for name, body := range map[string]string{
		"relative": `{"path": "code/myapp"}`,
		"real":     `{"path": "/home/dev/code/myapp", "real": "code/myapp"}`,
		"json":     `{"path": `,
	} {
		if status, _ := call(t, sock, "POST", "/v1/projects/reload", body); status != 400 {
			t.Errorf("%s: %d", name, status)
		}
	}
	status, out := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/other/"}`)
	if status != 404 || out["error"] != "no project holds /home/dev/code/other; add it first" {
		t.Fatalf("no project: %d %v", status, out)
	}
	if len(rl.all()) != 0 {
		t.Fatalf("reloaded without a project: %v", rl.all())
	}

	rl.answer(Reloaded{}, errors.New("server \"mini\" is not connected"))
	status, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp/src"}`)
	if status != 502 || out["error"] != `server "mini" is not connected` {
		t.Fatalf("an error: %d %v", status, out)
	}
	if got := rl.all(); len(got) != 1 || got[0] != "myapp" {
		t.Fatalf("reloaded %v", got)
	}

	rl.answer(Reloaded{Problem: ".nearhostrc: line 3: unknown key \"hsts\""}, nil)
	status, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	if status != 422 || out["error"] != `.nearhostrc: line 3: unknown key "hsts"` {
		t.Fatalf("a problem: %d %v", status, out)
	}

	rl.answer(Reloaded{Declined: true}, nil)
	status, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	if status != 200 || out["state"] != "declined" || out["reason"] != "the user declined this change; change .nearhostrc to ask again" {
		t.Fatalf("declined: %d %v", status, out)
	}

	// The project answered is as it is after the reload.
	rl.answer(Reloaded{}, nil)
	rl.then = func(name string) { src.setState("mini", name, "starting") }
	status, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/link", "real": "/home/dev/code/myapp"}`)
	if p, _ := out["project"].(map[string]any); status != 200 || out["state"] != "applied" || p["name"] != "myapp" || p["state"] != "starting" {
		t.Fatalf("applied: %d %v", status, out)
	}
	rl.then = nil

	rl.answer(waiting, nil)
	status, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	if status != 202 || out["state"] != "pending" || out["id"] == nil || out["expires_at"] != "2026-10-15T12:10:00Z" ||
		fmt.Sprint(out["items"]) != "[app.example.com docker_clients]" {
		t.Fatalf("waiting: %d %v", status, out)
	}
	// It waits for the user.
	if _, out := call(t, sock, "GET", "/v1/proposals/"+out["id"].(string)+"?wait=1", ""); out["state"] != "pending" {
		t.Fatalf("before an answer: %v", out)
	}
	if len(r.all()) != 0 {
		t.Fatalf("the reviewer was shown a reload: %v", r.all())
	}

	_, _, rl, _, sock = reloadServer(t, false)
	rl.answer(waiting, nil)
	status, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	if status != 409 || out["error"] != noReviewerCopy ||
		fmt.Sprint(out["items"]) != "[app.example.com docker_clients]" {
		t.Fatalf("without the interface: %d %v", status, out)
	}
}

func TestReloadIsAnsweredByTheUser(t *testing.T) {
	s, r, rl, _, sock := reloadServer(t, true)
	rl.answer(waiting, nil)
	reload := func(path string) string {
		t.Helper()
		status, out := call(t, sock, "POST", "/v1/projects/reload", `{"path": "`+path+`"}`)
		if status != 202 {
			t.Fatalf("%s: %d %v", path, status, out)
		}
		return out["id"].(string)
	}
	myapp, inner, third := reload("/home/dev/code/myapp"), reload("/home/dev/code/myapp/packages/inner"), reload("/home/dev/code/third")

	// Waiting reloads are not proposals: an agent may still propose three.
	for i := range 3 {
		if status, out := call(t, sock, "POST", "/v1/proposals", `{"path": "/srv/app`+string(rune('a'+i))+`"}`); status != 202 {
			t.Fatalf("proposal %d: %d %v", i, status, out)
		}
	}
	if seen := r.all(); len(seen) != 3 {
		t.Fatalf("the reviewer saw %+v", seen)
	}

	go func() {
		time.Sleep(100 * time.Millisecond)
		s.ChangeAnswered("myapp", "b", true)
	}()
	_, out := call(t, sock, "GET", "/v1/proposals/"+myapp+"?wait=5", "")
	if p, _ := out["project"].(map[string]any); out["state"] != "accepted" || p["name"] != "myapp" || p["url"] != "https://myapp.test" {
		t.Fatalf("approved: %v", out)
	}

	s.ChangeAnswered("inner", "b", false)
	if _, out := call(t, sock, "GET", "/v1/proposals/"+inner+"?wait=5", ""); out["state"] != "declined" {
		t.Fatalf("declined: %v", out)
	}
	if _, out := call(t, sock, "GET", "/v1/proposals/"+third, ""); out["state"] != "pending" {
		t.Fatalf("an answer for another project ended it: %v", out)
	}
	if seen := r.all(); len(seen) != 3 {
		t.Fatalf("the reviewer was shown a reload: %+v", seen)
	}
}

func TestReloadReusesOrSupersedesItsRecord(t *testing.T) {
	_, _, rl, _, sock := reloadServer(t, true)
	rl.answer(waiting, nil)
	_, first := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	_, again := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp/src"}`)
	if first["id"] == nil || again["id"] != first["id"] {
		t.Fatalf("the same change twice: %v then %v", first, again)
	}

	rl.answer(Reloaded{Items: []string{"other.example.com"}, SHA256: "c"}, nil)
	status, changed := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	if status != 202 || changed["id"] == first["id"] || fmt.Sprint(changed["items"]) != "[other.example.com]" {
		t.Fatalf("a changed file: %d %v", status, changed)
	}
	if _, out := call(t, sock, "GET", "/v1/proposals/"+first["id"].(string), ""); out["state"] != "superseded" {
		t.Fatalf("the first: %v", out)
	}
	if _, out := call(t, sock, "GET", "/v1/proposals/"+changed["id"].(string), ""); out["state"] != "pending" {
		t.Fatalf("the second: %v", out)
	}
}

// The user answering a newer change of the file ends a reload waiting on an
// older one, which a reload again then finds as it is.
func TestAnAnswerToANewerChangeSupersedesTheReload(t *testing.T) {
	s, _, rl, _, sock := reloadServer(t, true)
	rl.answer(waiting, nil)
	_, out := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	myapp := out["id"].(string)
	_, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/third"}`)
	third := out["id"].(string)

	// Waiting still says "b": the answer alone ends it.
	go func() {
		time.Sleep(100 * time.Millisecond)
		s.ChangeAnswered("myapp", "c", true)
	}()
	if _, out := call(t, sock, "GET", "/v1/proposals/"+myapp+"?wait=5", ""); out["state"] != "superseded" {
		t.Fatalf("answered a newer change: %v", out)
	}
	if _, out := call(t, sock, "GET", "/v1/proposals/"+third, ""); out["state"] != "pending" {
		t.Fatalf("an answer for another project ended it: %v", out)
	}
}

// A reload whose change no longer waits, because the file changed back or
// was approved elsewhere, ends superseded rather than waiting until it
// expires.
func TestAReloadWhoseChangeNoLongerWaitsIsSuperseded(t *testing.T) {
	_, _, rl, _, sock := reloadServer(t, true)
	rl.answer(waiting, nil)
	_, out := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	id := out["id"].(string)
	if _, out := call(t, sock, "GET", "/v1/proposals/"+id, ""); out["state"] != "pending" {
		t.Fatalf("still waiting: %v", out)
	}
	rl.wait("")
	if _, out := call(t, sock, "GET", "/v1/proposals/"+id, ""); out["state"] != "superseded" {
		t.Fatalf("the file changed back: %v", out)
	}

	// A long poll asks again when it wakes.
	rl.answer(Reloaded{Items: []string{"other.example.com"}, SHA256: "c"}, nil)
	rl.wait("c")
	_, out = call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
	id = out["id"].(string)
	go func() {
		time.Sleep(100 * time.Millisecond)
		rl.wait("d")
	}()
	if _, out := call(t, sock, "GET", "/v1/proposals/"+id+"?wait=1", ""); out["state"] != "superseded" {
		t.Fatalf("the file changed during the poll: %v", out)
	}
}

// An answer to the change a reload waits on stands, though the change no
// longer waits once it is answered.
func TestAnAnsweredReloadStaysAnswered(t *testing.T) {
	for _, approved := range []bool{true, false} {
		s, _, rl, _, sock := reloadServer(t, true)
		rl.answer(waiting, nil)
		_, out := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
		id := out["id"].(string)
		s.ChangeAnswered("myapp", "b", approved)
		rl.wait("")
		want := "declined"
		if approved {
			want = "accepted"
		}
		if _, out := call(t, sock, "GET", "/v1/proposals/"+id+"?wait=5", ""); out["state"] != want {
			t.Fatalf("approved %v: %v", approved, out)
		}
	}
}

// While the user's approval of a change is saved, a re-read may find the
// change no longer waiting before the save returns. The reload waiting on
// it must not end superseded then: it ends accepted once the save does, and
// stays pending if the save fails.
func TestAReloadBeingAcceptedIsNotSuperseded(t *testing.T) {
	s, _, rl, _, sock := reloadServer(t, true)
	rl.answer(waiting, nil)
	reload := func() string {
		t.Helper()
		status, out := call(t, sock, "POST", "/v1/projects/reload", `{"path": "/home/dev/code/myapp"}`)
		if status != 202 {
			t.Fatalf("reload: %d %v", status, out)
		}
		return out["id"].(string)
	}
	poll := func(id string) any {
		t.Helper()
		_, out := call(t, sock, "GET", "/v1/proposals/"+id, "")
		return out["state"]
	}

	id := reload()
	done := s.Accepting("myapp", "b")
	rl.wait("")
	if got := poll(id); got != "pending" {
		t.Fatalf("while accepting: %v", got)
	}
	done(true)
	if got := poll(id); got != "accepted" {
		t.Fatalf("once saved: %v", got)
	}

	rl.wait("b")
	id = reload()
	done = s.Accepting("myapp", "b")
	rl.wait("")
	if got := poll(id); got != "pending" {
		t.Fatalf("while accepting again: %v", got)
	}
	done(false)
	if got := poll(id); got != "superseded" {
		t.Fatalf("after a failed save: %v", got)
	}

	// Nor does a reload that finds the file changed again meanwhile end it.
	rl.wait("b")
	id = reload()
	done = s.Accepting("myapp", "b")
	rl.answer(Reloaded{Items: []string{"other.example.com"}, SHA256: "c"}, nil)
	newer := reload()
	if got := poll(id); got != "pending" {
		t.Fatalf("after a newer change while accepting: %v", got)
	}
	rl.wait("c")
	done(true)
	if got := poll(id); got != "accepted" {
		t.Fatalf("once saved after a newer change: %v", got)
	}
	// The newer change still waits for the user; accepting the older one
	// does not answer it.
	if got := poll(newer); got != "pending" {
		t.Fatalf("the newer change once the older one is saved: %v", got)
	}
	rl.answer(waiting, nil)

	// A hold on another change, or another project, protects nothing.
	rl.wait("b")
	id = reload()
	done = s.Accepting("myapp", "c")
	defer done(false)
	other := s.Accepting("third", "b")
	defer other(false)
	rl.wait("")
	if got := poll(id); got != "superseded" {
		t.Fatalf("held for another change: %v", got)
	}
}

// A path past the socket limit fails with the limit named, not the bare
// "bind: invalid argument" the OS gives.
func TestListenNamesTheSocketPathLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), strings.Repeat("a", maxSocketPath), "x.sock")
	err := New(Options{Source: fakeSource{}}).Listen("local", path)
	want := fmt.Sprintf("socket path is too long (%d bytes; the limit is %d)", len(path), maxSocketPath)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got %v, want %q", err, want)
	}
}

func TestWaitQueryCapsHugeValues(t *testing.T) {
	for _, v := range []string{"51", "9223372036854775807", "18446744073s"} {
		r := httptest.NewRequest("GET", "/v1/proposals/x?wait="+v, nil)
		got, ok := waitQuery(httptest.NewRecorder(), r)
		if !ok || got != maxWait {
			t.Errorf("wait=%s: %v, %v; want %v", v, got, ok, maxWait)
		}
	}
}

// loopbackGet asks for path on the loopback listener at addr, with the
// token tok when it is not "", and returns the status and the decoded body.
func loopbackGet(t *testing.T, addr, tok, method, path, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if tok != "" {
		req.Header.Set("X-Nearhost-Token", tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s %s: not JSON: %q", method, path, data)
	}
	return resp.StatusCode, out
}

func TestLoopbackListenerServesOnlyWithTheToken(t *testing.T) {
	s, _, _, _, _ := newServer(t, false)
	addr, token, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") || len(token) != 64 {
		t.Fatalf("addr %q, token %q", addr, token)
	}
	get := func(tok string) int {
		req, _ := http.NewRequest("GET", "http://"+addr+"/v1", nil)
		if tok != "" {
			req.Header.Set("X-Nearhost-Token", tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := get(token); got != http.StatusOK {
		t.Fatalf("with the token: %d", got)
	}
	if got := get(strings.Repeat("0", len(token))); got != http.StatusUnauthorized {
		t.Fatalf("with a wrong token: %d", got)
	}
	if got := get(token[:10]); got != http.StatusUnauthorized {
		t.Fatalf("with part of the token: %d", got)
	}
}

func TestLoopbackListenerRefusesAMissingToken(t *testing.T) {
	s, _, _, _, _ := newServer(t, false)
	addr, _, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	status, out := loopbackGet(t, addr, "", "GET", "/v1", "")
	if status != http.StatusUnauthorized || out["error"] != "this request has no valid Nearhost token: update the Nearhost skill on this machine" {
		t.Fatalf("%d %v", status, out)
	}
}

func TestLoopbackListenerIsPerOriginAndStable(t *testing.T) {
	s, _, _, _, _ := newServer(t, false)
	addr, token, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	addr2, token2, err := s.ListenLoopback("leto")
	if err != nil || addr2 != addr || token2 != token {
		t.Fatalf("again: %q %q %v, first %q %q", addr2, token2, err, addr, token)
	}
	other, otherToken, err := s.ListenLoopback("hera")
	if err != nil || other == addr || otherToken == token {
		t.Fatalf("another origin: %q %q %v, leto's %q %q", other, otherToken, err, addr, token)
	}
	// Each listener takes only its own origin's token.
	if status, _ := loopbackGet(t, other, token, "GET", "/v1", ""); status != http.StatusUnauthorized {
		t.Fatalf("hera's listener with leto's token: %d", status)
	}
	if _, out := loopbackGet(t, other, otherToken, "GET", "/v1", ""); out["origin"] != "hera" {
		t.Fatalf("hera's listener: %v", out)
	}
	if !s.Listening("leto") || !s.Listening("hera") {
		t.Fatal("the loopback origins are not listed as listening")
	}
}

func TestLoopbackRequestsCarryTheirOrigin(t *testing.T) {
	s, r, _, _, _ := newServer(t, true)
	addr, token, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	status, out := loopbackGet(t, addr, token, "POST", "/v1/proposals", `{"path": "/srv/app"}`)
	if status != http.StatusAccepted {
		t.Fatalf("propose: %d %v", status, out)
	}
	if seen := r.all(); len(seen) != 1 || seen[0].Origin != "leto" {
		t.Fatalf("the reviewer saw %+v", seen)
	}
}

func TestListenLoopbackReplacesASocketForTheOrigin(t *testing.T) {
	s, _, _, _, remote := newServer(t, false)
	if _, _, err := s.ListenLoopback("mini"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(remote); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("mini's socket is still there: %v", err)
	}
}

func TestCloseStopsLoopbackListeners(t *testing.T) {
	s, _, _, _, _ := newServer(t, false)
	addr, _, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := s.ListenLoopback("hera")
	if err != nil {
		t.Fatal(err)
	}
	s.Unlisten("hera")
	if c, err := net.DialTimeout("tcp", other, time.Second); err == nil {
		c.Close()
		t.Fatal("hera's listener still answers after Unlisten")
	}
	s.Close()
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Fatal("leto's listener still answers after Close")
	}
	if _, _, err := s.ListenLoopback("leto"); err == nil {
		t.Fatal("listened after Close")
	}
}

// On a Windows laptop the agent sends its own projects' paths as drive
// paths, which Windows compares without regard to case. A server's
// requests keep to slash paths.
func TestProjectsTakeTheLaptopsDrivePathsOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("C:\\ paths are absolute only on Windows")
	}
	s := New(Options{Laptop: "dev@hera", Source: fakeSource{
		"local": {{Name: "app", Path: `C:\proj`, URL: "https://app.test"}},
		"leto":  {{Name: "srv", Path: "/srv/app", URL: "https://srv.test"}},
	}})
	r := &fakeReviewer{}
	s.SetReviewer(r)
	dir := shortDir(t)
	local, leto := filepath.Join(dir, "local.sock"), filepath.Join(dir, "leto.sock")
	for origin, sock := range map[string]string{"local": local, "leto": leto} {
		if err := s.Listen(origin, sock); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(s.Close)
	for _, p := range []string{`C:\proj`, `c:\PROJ\src\`, `C:\proj\src`} {
		if st, out := call(t, local, "GET", "/v1/projects?path="+url.QueryEscape(p), ""); st != 200 || out["name"] != "app" {
			t.Errorf("status of %s: %d %v", p, st, out)
		}
	}
	if st, out := call(t, local, "GET", "/v1/projects?path="+url.QueryEscape(`C:\project`), ""); st != 404 {
		t.Errorf("a sibling with the same prefix: %d %v", st, out)
	}
	if st, out := call(t, local, "POST", "/v1/proposals", `{"path": "C:\\proj\\src", "real": "C:\\proj\\src"}`); st != 200 || out["state"] != string(StateExists) {
		t.Errorf("propose: %d %v", st, out)
	}
	// leto's drive path is a Windows server's, /C:/srv/app, where leto has
	// no project.
	if st, out := call(t, leto, "GET", "/v1/projects?path="+url.QueryEscape(`C:\srv\app`), ""); st != 404 {
		t.Errorf("a server's drive path: %d %v", st, out)
	}
	// And proposed there, it is proposed in that form, not the laptop's.
	if st, out := call(t, leto, "POST", "/v1/proposals", `{"path": "C:\\srv\\app"}`); st != 202 {
		t.Fatalf("a server's drive path proposed: %d %v", st, out)
	}
	if seen := r.all(); len(seen) != 1 || seen[0].Origin != "leto" || seen[0].Path != "/C:/srv/app" {
		t.Errorf("proposed %+v, want leto's /C:/srv/app", seen)
	}
}

// windowsServer serves hera, a Windows server whose project is stored in
// the form its SFTP gives, and returns hera's socket and the reviewer.
func windowsServer(t *testing.T) (string, *fakeReviewer) {
	t.Helper()
	s := New(Options{Laptop: "dev@laptop", Source: fakeSource{
		"hera": {{Name: "proj", Path: "/C:/Users/ecs/proj", URL: "https://proj.test"}},
	}})
	r := &fakeReviewer{}
	s.SetReviewer(r)
	sock := filepath.Join(shortDir(t), "hera.sock")
	if err := s.Listen("hera", sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return sock, r
}

// An agent on a Windows server sends its folder as Windows writes it, in
// any case and with either separator.
func TestServerAgentInAWindowsProjectFindsIt(t *testing.T) {
	hera, _ := windowsServer(t)
	for _, p := range []string{`c:\users\ecs\proj\src`, `C:\Users\ecs\proj`, `C:/Users/ecs/proj/src/`, `/c:/Users/ecs/proj`} {
		if st, out := call(t, hera, "GET", "/v1/projects?path="+url.QueryEscape(p), ""); st != 200 || out["name"] != "proj" {
			t.Errorf("status of %s: %d %v", p, st, out)
		}
	}
	if st, out := call(t, hera, "POST", "/v1/proposals", `{"path": "c:\\users\\ecs\\proj\\src"}`); st != 200 || out["state"] != string(StateExists) {
		t.Errorf("propose: %d %v", st, out)
	}
	if st, out := call(t, hera, "POST", "/v1/proposals", `{"path": "/srv/x", "real": "C:\\Users\\ecs\\proj"}`); st != 200 || out["state"] != string(StateExists) {
		t.Errorf("propose with a drive real: %d %v", st, out)
	}
}

// A folder whose name starts with the project's is not in it, and a new
// one is proposed in the form a Windows server's project is stored in.
func TestServerAgentInASiblingFolderFindsNothing(t *testing.T) {
	hera, r := windowsServer(t)
	st, out := call(t, hera, "GET", "/v1/projects?path="+url.QueryEscape(`C:\Users\ecs\project2`), "")
	if st != 404 || out["code"] != "agent.no-project" {
		t.Errorf("status of a sibling: %d %v", st, out)
	}
	if st, out := call(t, hera, "POST", "/v1/proposals", `{"path": "c:\\Users\\ecs\\project2\\"}`); st != 202 {
		t.Fatalf("propose a sibling: %d %v", st, out)
	}
	if seen := r.all(); len(seen) != 1 || seen[0].Path != "/C:/Users/ecs/project2" {
		t.Errorf("proposed %+v, want /C:/Users/ecs/project2", seen)
	}
}

// A network or device path is named as one, as the documents call names
// it, by status, propose and reload alike, rather than called relative.
func TestProjectCallsNameNetworkAndDevicePaths(t *testing.T) {
	_, _, _, local, remote := newServer(t, true)
	for v, want := range map[string]string{
		`\\server\share\app`:       "network paths (\\\\server\\share) aren't supported yet",
		`\\?\UNC\server\share\app`: "network paths (\\\\server\\share) aren't supported yet",
		`\\.\pipe\app`:             "is a Windows device path",
	} {
		for _, sock := range []string{local, remote} {
			if st, out := call(t, sock, "GET", "/v1/projects?path="+url.QueryEscape(v), ""); st != 400 || !strings.Contains(fmt.Sprint(out["error"]), want) {
				t.Errorf("status of %s on %s: %d %v", v, sock, st, out)
			}
			body := fmt.Sprintf(`{"path": %q}`, v)
			if st, out := call(t, sock, "POST", "/v1/proposals", body); st != 400 || !strings.Contains(fmt.Sprint(out["error"]), want) {
				t.Errorf("propose %s on %s: %d %v", v, sock, st, out)
			}
			body = fmt.Sprintf(`{"path": "/srv/app", "real": %q}`, v)
			if st, out := call(t, sock, "POST", "/v1/proposals", body); st != 400 || !strings.Contains(fmt.Sprint(out["error"]), "real is a") {
				t.Errorf("propose with real %s on %s: %d %v", v, sock, st, out)
			}
		}
	}
	// A slash path that starts with two slashes is a path on a server.
	if msg := badPath("mini", "path", "//srv/app"); msg != "" {
		t.Errorf("badPath(mini, //srv/app) = %q", msg)
	}
	if msg := badPath("mini", "path", "srv/app"); msg != `path must be absolute, not "srv/app"` {
		t.Errorf("badPath(mini, srv/app) = %q", msg)
	}
}

// projectCalls makes each call that takes a project's path on sock, as path or
// as real beside an honest one, and gives the answers to check.
func projectCalls(t *testing.T, sock, v, honest string, check func(call string, status int, out map[string]any)) {
	t.Helper()
	for field, c := range map[string][2]string{"path": {v, ""}, "real": {honest, v}} {
		query := "?" + url.Values{"path": {c[0]}, "real": {c[1]}}.Encode()
		body := fmt.Sprintf(`{"path": %q, "real": %q}`, c[0], c[1])
		for _, r := range [][3]string{
			{"GET", "/v1/projects" + query, ""}, {"GET", "/v1/doctor" + query, ""},
			{"POST", "/v1/proposals", body}, {"POST", "/v1/projects/reload", body},
		} {
			st, out := call(t, sock, r[0], r[1], r[2])
			check(field+" of "+r[0]+" "+strings.TrimSuffix(r[1], query), st, out)
		}
	}
}

// A network or device path in any spelling is refused by every call for
// projects on a Windows laptop, before anything is opened or proposed.
func TestProjectCallsNeverTakeANetworkPath(t *testing.T) {
	d, rl, r := &fakeDoctor{}, &fakeReloader{}, &fakeReviewer{}
	s := New(Options{Laptop: "dev@hera", Source: fakeSource{"local": {{Name: "app", Path: "/"}}, "mini": mini}, Doctor: d, Reload: rl})
	s.SetReviewer(r)
	s.windows = true
	dir := shortDir(t)
	local, remote := filepath.Join(dir, "local.sock"), filepath.Join(dir, "mini.sock")
	for origin, sock := range map[string]string{"local": local, "mini": remote} {
		if err := s.Listen(origin, sock); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(s.Close)
	for want, forms := range map[string][]string{" is a network path: ": networkForms, " is a Windows device path ": deviceForms} {
		for _, v := range forms {
			projectCalls(t, local, v, "/srv/app", func(call string, st int, out map[string]any) {
				field, _, _ := strings.Cut(call, " ")
				if st != 400 || out["code"] != string(report.AgentBadPath) || !strings.HasPrefix(fmt.Sprint(out["error"]), field+want) {
					t.Errorf("%s %s: %d %v, want it refused", call, v, st, out)
				}
			})
		}
	}
	// As before, neither the long form of a drive path nor one with no drive
	// and a backslash first is taken.
	for v, want := range map[string]string{`\\?\C:\x`: " is a Windows device path ", `\srv\app`: ` must be absolute, not "\\srv\\app"`, `C:x`: ` must be absolute, not "C:x"`} {
		projectCalls(t, local, v, "/srv/app", func(call string, st int, out map[string]any) {
			if st != 400 || !strings.Contains(fmt.Sprint(out["error"]), want) {
				t.Errorf("%s %s: %d %v, want %q", call, v, st, out, want)
			}
		})
	}
	if len(d.all()) != 0 || len(rl.calls) != 0 || len(r.all()) != 0 {
		t.Fatalf("doctor ran for %v, reloaded %v, proposed %v", d.all(), rl.calls, r.all())
	}
	// On a server two slashes are one, and a backslash is part of a name.
	for v, want := range map[string]string{"//srv/app": "/srv/app", `/srv/./a\b`: `/srv/a\b`, `/srv/` + strings.Repeat("d", 1100): "/srv/" + strings.Repeat("d", 1100)} {
		if st, out := call(t, remote, "POST", "/v1/proposals", fmt.Sprintf(`{"path": %q}`, v)); st != 202 {
			t.Errorf("a server's %.40s: %d %v", v, st, out)
		}
		if seen := r.all(); len(seen) == 0 || seen[len(seen)-1].Path != want {
			t.Errorf("a server's %.40s: proposed %+v", v, seen)
		}
	}
}

// What is honest is taken as before on a Windows laptop: in Windows' form, by
// every call, and however long.
func TestProjectCallsKeepHonestDrivePathsOnWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("C:\\ paths are absolute only on Windows")
	}
	long := `C:\new\` + strings.Repeat(`d\`, 600) + "x"
	for v, want := range map[string]string{
		`C:\new\src`: `C:\new\src`, `c:/new//src/`: `c:\new\src`, `C:\\new\\src`: `C:\new\src`, `C:\new\..\src`: `C:\src`,
		`C:/new/../..//src`: `C:\src`, `C:\`: `C:\`, "/srv/app": "/srv/app", "/srv/../app/": "/app", long: long,
	} {
		c := &clock{now: time.Now()}
		d, r := &fakeDoctor{}, &fakeReviewer{}
		s := New(Options{Laptop: "dev@hera", Source: fakeSource{"local": {{Name: "app", Path: `C:\proj`}}}, Doctor: d, Reload: &fakeReloader{}, Now: c.Now})
		s.SetReviewer(r)
		local := filepath.Join(shortDir(t), "local.sock")
		if err := s.Listen("local", local); err != nil {
			t.Fatal(err)
		}
		query := "?path=" + url.QueryEscape(v)
		if st, out := call(t, local, "GET", "/v1/projects"+query, ""); st != 404 || out["error"] != "no project holds "+remotepath.Display(want) || fmt.Sprint(out["data"]) != fmt.Sprint(map[string]any{"path": want}) {
			t.Errorf("status of %.40s: %d %v", v, st, out)
		}
		body := fmt.Sprintf(`{"path": %q, "real": ""}`, v)
		if st, out := call(t, local, "POST", "/v1/projects/reload", body); st != 404 || out["error"] != "no project holds "+remotepath.Display(want)+"; add it first" {
			t.Errorf("reload of %.40s: %d %v", v, st, out)
		}
		if st, out := call(t, local, "GET", "/v1/doctor"+query, ""); st != 200 || !slices.Equal(d.all(), []string{"local||" + want}) {
			t.Errorf("doctor of %.40s: %d %v, called with %.80q", v, st, out, d.all())
		}
		if st, out := call(t, local, "POST", "/v1/proposals", body); st != 202 || len(r.all()) != 1 || r.all()[0].Path != want {
			t.Errorf("propose %.40s: %d %v, proposed %+v", v, st, out, r.all())
		}
		s.Close()
	}
}

// helloWith serves a hello with opts and returns the reply.
func helloWith(t *testing.T, opts Options) map[string]any {
	t.Helper()
	opts.Laptop = "dev@laptop"
	opts.Source = fakeSource{"mini": mini}
	s := New(opts)
	sock := filepath.Join(shortDir(t), "local.sock")
	if err := s.Listen("local", sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	_, out := call(t, sock, "GET", "/v1", "")
	return out
}

func TestHelloSaysWhetherAnInterfaceIsAttachedAndWhetherTheCoreIsNetworked(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name                string
		attached, networked func() bool
		wantAtt, wantNet    bool
	}{
		{"unset", nil, nil, false, false},
		{"false", func() bool { return off }, func() bool { return off }, false, false},
		{"true", func() bool { return on }, func() bool { return on }, true, true},
	} {
		out := helloWith(t, Options{Attached: tc.attached, Networked: tc.networked})
		if out["attached"] != tc.wantAtt || out["networked"] != tc.wantNet {
			t.Errorf("%s: attached %v networked %v, want %v %v", tc.name, out["attached"], out["networked"], tc.wantAtt, tc.wantNet)
		}
	}
}

func TestHelloAsksAttachedOnEachRequest(t *testing.T) {
	var yes atomic.Bool
	s := New(Options{Laptop: "dev@laptop", Source: fakeSource{"mini": mini}, Attached: yes.Load})
	sock := filepath.Join(shortDir(t), "local.sock")
	if err := s.Listen("local", sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, out := call(t, sock, "GET", "/v1", ""); out["attached"] != false {
		t.Fatalf("%v", out)
	}
	yes.Store(true)
	if _, out := call(t, sock, "GET", "/v1", ""); out["attached"] != true {
		t.Fatalf("%v", out)
	}
}

func TestHelloNamesTheMachine(t *testing.T) {
	if out := helloWith(t, Options{Machine: "devbox"}); out["machine"] != "devbox" {
		t.Errorf("machine %v", out["machine"])
	}
	if out := helloWith(t, Options{}); out["machine"] != "this machine" {
		t.Errorf("machine %v", out["machine"])
	}
}

// A Windows server's port is the forward's only while it is up: once it
// drops, another account there can bind it and catch the token the skill
// sends. Each connect renews the token, so one caught while the server was
// away is refused after the reconnect.
func TestRenewLoopbackRefusesTheOldToken(t *testing.T) {
	s, _, _, _, _ := newServer(t, false)
	addr, old, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	other, otherToken, err := s.ListenLoopback("hera")
	if err != nil {
		t.Fatal(err)
	}
	addr2, renewed, err := s.RenewLoopback("leto")
	if err != nil || addr2 != addr || renewed == old || len(renewed) != 64 {
		t.Fatalf("renewed: %q %q %v, first %q %q", addr2, renewed, err, addr, old)
	}
	if status, _ := loopbackGet(t, addr, old, "GET", "/v1", ""); status != http.StatusUnauthorized {
		t.Fatalf("the old token after a renewal: %d", status)
	}
	if status, out := loopbackGet(t, addr, renewed, "GET", "/v1", ""); status != http.StatusOK || out["origin"] != "leto" {
		t.Fatalf("the new token: %d %v", status, out)
	}
	// Each origin has its own listener and token: hera's is untouched.
	if status, _ := loopbackGet(t, other, otherToken, "GET", "/v1", ""); status != http.StatusOK {
		t.Fatalf("hera's token after leto's renewal: %d", status)
	}
	// ListenLoopback hands out the current token, not the first.
	if _, cur, _ := s.ListenLoopback("leto"); cur != renewed {
		t.Fatalf("ListenLoopback after a renewal: %q, want %q", cur, renewed)
	}
}

func TestRenewLoopbackListensForANewOrigin(t *testing.T) {
	s, _, _, _, _ := newServer(t, false)
	addr, token, err := s.RenewLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := loopbackGet(t, addr, token, "GET", "/v1", ""); status != http.StatusOK {
		t.Fatalf("a first renewal: %d", status)
	}
}
