package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/doctor"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/grants"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/transport"
	"github.com/nearhost/nearhost/internal/tui"
)

// agentHome is a home directory short enough for ~/.nearhost/<id>.sock.
func agentHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "nh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func fakeAgents(home string) agentsBackend {
	return agentsBackend{
		home:   func() (string, error) { return home, nil },
		id:     func() (string, error) { return "k3f9q2", nil },
		laptop: func() string { return "dev@laptop" },
	}
}

// agentClient is a client of the agent API where f reaches it: the socket
// f.Local, or, for a server's forward on Windows, the loopback port f.Local,
// whose requests must carry f.Token.
func agentClient(f transport.AgentForward) *http.Client {
	network := "unix"
	if f.Token != "" {
		network = "tcp"
	}
	var rt http.RoundTripper = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, f.Local)
	}}
	if f.Token != "" {
		rt = withToken{token: f.Token, next: rt}
	}
	return &http.Client{Transport: rt}
}

// withToken adds the agent API's token to each request, as the session's
// side of a loopback forward does.
type withToken struct {
	token string
	next  http.RoundTripper
}

func (w withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Nearhost-Token", w.token)
	return w.next.RoundTrip(r)
}

// getJSON asks the agent API on sock for path.
func getJSON(t *testing.T, sock, path string) map[string]any {
	t.Helper()
	return getAgentJSON(t, transport.AgentForward{Local: sock}, path)
}

// getAgentJSON asks the agent API where f reaches it for path.
func getAgentJSON(t *testing.T, f transport.AgentForward, path string) map[string]any {
	t.Helper()
	resp, err := agentClient(f).Get("http://nearhost" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAZeroAgentsBackendServesNone(t *testing.T) {
	var opts engine.Options
	a, note := serveAgents(agentsBackend{}, &opts, nil, "", 443, agentEnv{})
	if a != nil || note != "" || opts.Agent != nil {
		t.Fatalf("%v %q", a, note)
	}
	a.attach(nil) // nil agents do nothing
	a.close()
}

func TestAgentsListenOnTheLaptopsSocketAndForwardEachServer(t *testing.T) {
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, note := serveAgents(fakeAgents(home), &opts, nil, filepath.Join(home, "config.yaml"), 443, agentEnv{})
	if a == nil || note != "" {
		t.Fatalf("%v %q", a, note)
	}
	defer a.close()
	sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
	if out := getJSON(t, sock, "/v1"); out["origin"] != "local" || out["laptop"] != "dev@laptop" {
		t.Fatalf("GET /v1: %v", out)
	}
	f, ok := opts.Agent("mini")
	if !ok || f.Name != "k3f9q2.sock" || f.Own != sock {
		t.Fatalf("forward %+v %v", f, ok)
	}
	// A server's forward reaches a private socket in the run directory.
	// Windows' ssh cannot forward to a socket whose path holds a drive's
	// colon, so there it reaches a loopback port with a token, as
	// TestServersGetALoopbackAgentForwardOnWindows checks.
	if runtime.GOOS != "windows" && (!strings.HasPrefix(f.Local, opts.RunDir+"/agent-") || f.Token != "") {
		t.Fatalf("forward %+v", f)
	}
	if out := getAgentJSON(t, f, "/v1"); out["origin"] != "mini" {
		t.Fatalf("mini's socket: %v", out)
	}
	a.close()
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("close left the socket: %v", err)
	}
}

func TestASecondNearhostLeavesAgentsToTheFirst(t *testing.T) {
	home := agentHome(t)
	first, _ := serveAgents(fakeAgents(home), &engine.Options{RunDir: home}, nil, "", 443, agentEnv{})
	defer first.close()
	var opts engine.Options
	second, note := serveAgents(fakeAgents(home), &opts, nil, "", 443, agentEnv{})
	if second != nil || opts.Agent != nil || !strings.Contains(note, "Another Nearhost is already serving coding agents") {
		t.Fatalf("%v %q", second, note)
	}
}

func TestAgentStatusComesFromTheConfigFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.Config{
		Servers: []config.Server{{Name: "mini", SSHHost: "mini"}},
		Projects: []config.Project{
			{Name: "here", Server: config.LocalServer, Path: "/home/dev/here", Alias: "here.test", Enabled: true,
				Routes: []config.Route{{Port: 3000, Role: config.RoleWeb}}},
			{Name: "myapp", Server: "mini", Path: "/home/dev/code/myapp", Alias: "myapp.test", Enabled: true,
				Routes: []config.Route{{Port: 8080, Role: config.RoleWeb, Label: "app"}, {Port: 5432, Role: config.RoleIgnore}}},
		},
	}
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	src := &agentSource{cfgPath: path, httpsPort: 18443}
	got := src.Projects("mini")
	if len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	p := got[0]
	if p.Name != "myapp" || p.URL != "https://myapp.test:18443" || p.State != "stopped" || p.Web != 8080 ||
		len(p.Routes) != 2 || p.Routes[0].Applied || p.Routes[0].Label != "app" {
		t.Fatalf("%+v", p)
	}
	if got := src.Projects("local"); len(got) != 1 || got[0].URL != "https://here.test:18443" {
		t.Fatalf("local: %+v", got)
	}
	if siteURL("a.test", 443) != "https://a.test" {
		t.Fatal(siteURL("a.test", 443))
	}
}

// A server's notice from before the engine is attached is held, sent once
// however often it was raised, and a notice after that goes straight to the
// log. The tests that raise it by blocking the run directory, which only a
// Unix socket needs, are in agents_unix_test.go.
func TestAgentNoticesAreHeldUntilTheEngineIsAttached(t *testing.T) {
	a := &agents{src: &agentSource{}}
	held := engine.Event{Server: "mini", Message: "mini: agents unavailable: held"}
	a.notice(held)
	a.notice(held)
	eng := engine.New(&config.Config{}, engine.Options{})
	a.attach(eng)
	events, unsubscribe := eng.Events().Subscribe(8)
	defer unsubscribe()
	a.publishHeld(eng)
	select {
	case ev := <-events:
		if ev.Server != held.Server || ev.Message != held.Message {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("nothing was logged on attach")
	}
	select {
	case ev := <-events:
		t.Fatalf("second event %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
	later := engine.Event{Server: "mini", Message: "mini: agents unavailable: later"}
	a.notice(later)
	select {
	case ev := <-events:
		if ev.Server != later.Server || ev.Message != later.Message {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("a notice after attach was not logged")
	}
}

func TestAServerThatIsGoneStopsBeingServed(t *testing.T) {
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, _ := serveAgents(fakeAgents(home), &opts, nil, filepath.Join(home, "config.yaml"), 443, agentEnv{})
	defer a.close()
	f, _ := opts.Agent("mini")
	opts.AgentDone("mini")
	if a.api.Listening("mini") {
		t.Fatal("still serving mini")
	}
	if _, err := os.Stat(f.Local); !os.IsNotExist(err) {
		t.Fatalf("mini's socket is still there: %v", err)
	}
}

func TestAgentProjectsListEveryURL(t *testing.T) {
	p := config.Project{Name: "dd", Server: config.LocalServer, Path: "/code/dd", Alias: "dd.test", Enabled: true,
		Routes: []config.Route{
			{Port: 8220, Role: config.RoleWeb, Label: "app", Hosts: []string{"app.local.dd.io", "*.status.local.dd.io"}},
			{Port: 8230, Role: config.RoleWeb, Label: "ws", Hosts: []string{"ws.local.dd.io"}},
			{Port: 5432, Role: config.RoleIgnore},
		}}
	st := engine.ProjectStatus{State: engine.StateRunning, WebLocalPort: 8220, WebLocalPorts: map[int]int{8220: 8220, 8230: 8230}}
	got := agentProject(p, st, 443)
	wantURLs := []string{"https://dd.test", "https://app.local.dd.io", "https://*.status.local.dd.io", "https://ws.local.dd.io"}
	if got.URL != "https://dd.test" || !reflect.DeepEqual(got.URLs, wantURLs) {
		t.Fatalf("url %q urls %v", got.URL, got.URLs)
	}
	if len(got.Routes) != 3 || !got.Routes[0].Applied || !got.Routes[1].Applied || got.Routes[2].Applied ||
		!reflect.DeepEqual(got.Routes[0].Hosts, []string{"dd.test", "app.local.dd.io", "*.status.local.dd.io"}) ||
		!reflect.DeepEqual(got.Routes[1].Hosts, []string{"ws.local.dd.io"}) || got.Routes[2].Hosts != nil {
		t.Fatalf("%+v", got.Routes)
	}
	// A second web route that is not serving is not applied.
	st.WebLocalPorts = map[int]int{8220: 8220}
	if got := agentProject(p, st, 18443); got.Routes[1].Applied || got.URLs[3] != "https://ws.local.dd.io:18443" {
		t.Fatalf("%+v %v", got.Routes, got.URLs)
	}
}

// A project in error carries its problem as a message beside the error
// text older skills read; a running one carries neither.
func TestAgentProjectCarriesItsProblem(t *testing.T) {
	p := config.Project{Name: "web", Server: config.LocalServer, Path: "/code/web", Alias: "web.test", Enabled: true,
		Routes: []config.Route{{Port: 8080, Role: config.RoleWeb}}}
	problem := report.Errorf(report.PortInUse, "port 8080 is in use").Because("Another program listens on it.").With("port", 8080)
	st := engine.ProjectStatus{State: engine.StateError, Message: "port 8080 is in use", Problem: problem}
	got := agentProject(p, st, 443)
	if got.Error != "port 8080 is in use" || got.Problem == nil || got.Problem.Code != report.PortInUse || got.Problem.Why != "Another program listens on it." {
		t.Fatalf("error %q problem %+v", got.Error, got.Problem)
	}
	st = engine.ProjectStatus{State: engine.StateRunning, WebLocalPort: 8080, WebLocalPorts: map[int]int{8080: 8080}}
	if got := agentProject(p, st, 443); got.Error != "" || got.Problem != nil {
		t.Fatalf("running: error %q problem %+v", got.Error, got.Problem)
	}
}

// fakeProjects is an engine that reports states and records rereads, stops
// and starts. A reread calls reread when it is set and finds review; Status
// shows pending and notice.
type fakeProjects struct {
	states  map[string]engine.State
	reread  func(name string)
	log     *[]string
	review  engine.Review
	pending *engine.Change
	notice  string
	// rereadErr fails each Reread, as for a server not connected.
	rereadErr error
}

func (f fakeProjects) Status(name string) engine.ProjectStatus {
	st := engine.ProjectStatus{State: engine.StateStopped, Pending: f.pending, Notice: f.notice}
	if s, ok := f.states[name]; ok {
		st.State = s
	}
	return st
}

func (f fakeProjects) Reread(_ context.Context, name string) (engine.Review, error) {
	*f.log = append(*f.log, "reread "+name)
	if f.reread != nil {
		f.reread(name)
	}
	return f.review, f.rereadErr
}

func (f fakeProjects) StopProject(ctx context.Context, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	*f.log = append(*f.log, "stop "+name)
	return nil
}

func (f fakeProjects) StartProject(ctx context.Context, name string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	*f.log = append(*f.log, "start "+name)
	return nil
}

// severities lists the id and severity of each finding.
func severities(findings []doctor.Finding) []string {
	var out []string
	for _, f := range findings {
		out = append(out, f.ID+" "+string(f.Severity))
	}
	return out
}

func TestAgentDoctorChecksLocalAndRemoteProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	here := localProject("here", 3000, true)
	here.Path = t.TempDir()
	myapp := config.Project{Name: "myapp", Server: "box", Path: "/srv/myapp", Alias: "myapp.test", Enabled: true}
	saveConfig(t, path, &config.Config{
		Servers:  []config.Server{{Name: "box", SSHHost: "box.lan"}},
		Projects: []config.Project{here, myapp},
	})
	box := &memFiles{dirs: map[string]map[string]string{"/srv/myapp": {}, "/srv/plain": {}}}
	var log []string
	src := &agentSource{
		cfgPath: path,
		env:     agentEnv{doctor: doctorEnv{listening: func(context.Context, int) bool { return false }, goos: "darwin"}},
		openFiles: func(_ context.Context, srv config.Server) (serverFiles, error) {
			log = append(log, "open "+srv.Name)
			if srv.Name == config.LocalServer {
				return localFiles{}, nil
			}
			return box, nil
		},
	}
	ctx := context.Background()

	// Without an engine yet, nothing is re-read and nothing runs.
	got, err := src.Doctor(ctx, config.LocalServer, "here", here.Path)
	if err != nil || !reflect.DeepEqual(severities(got), []string{"routes.not-listening info"}) {
		t.Fatalf("%v %+v", err, got)
	}

	// A running project's port that nothing listens on is a warning.
	src.projects = fakeProjects{states: map[string]engine.State{"here": engine.StateRunning}, log: &log,
		reread: func(name string) {
			if name == "myapp" {
				// A change the re-read finds is in the findings.
				box.dirs["/srv/myapp"][".nearhostrc"] = unknownKeyRc
			}
		}}
	log = nil
	got, err = src.Doctor(ctx, config.LocalServer, "here", here.Path)
	if err != nil || !reflect.DeepEqual(severities(got), []string{"routes.not-listening warning"}) {
		t.Fatalf("%v %+v", err, got)
	}
	if !reflect.DeepEqual(log, []string{"reread here", "open local"}) {
		t.Fatalf("log %v", log)
	}

	log = nil
	got, err = src.Doctor(ctx, "box", "myapp", "/srv/myapp")
	if err != nil || len(got) == 0 || got[0].ID != "nearhostrc.invalid" || got[0].Project != "myapp" {
		t.Fatalf("%v %+v", err, got)
	}
	if !reflect.DeepEqual(log, []string{"reread myapp", "open box"}) || box.closed != 1 {
		t.Fatalf("log %v, closed %d", log, box.closed)
	}

	// A directory not added is checked as it would be added, not re-read.
	log = nil
	got, err = src.Doctor(ctx, "box", "", "/srv/plain")
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %+v", err, got)
	}
	if !reflect.DeepEqual(log, []string{"open box"}) || box.closed != 2 {
		t.Fatalf("log %v, closed %d", log, box.closed)
	}

	_, err = src.Doctor(ctx, "box", "", "/srv/gone")
	if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), "/srv/gone: no such directory") || box.closed != 3 {
		t.Fatalf("a missing directory: %v, closed %d", err, box.closed)
	}
}

func TestAgentDoctorSaysWhyAServerCannotBeChecked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, path, &config.Config{Servers: []config.Server{{Name: "box", SSHHost: "box.lan"}}})
	src := &agentSource{cfgPath: path, openFiles: func(context.Context, config.Server) (serverFiles, error) {
		return nil, errors.New("connect to box.lan: no route to host")
	}}
	_, err := src.Doctor(context.Background(), "box", "", "/srv/plain")
	if err == nil || errors.Is(err, fs.ErrNotExist) || err.Error() != "connect to box.lan: no route to host" {
		t.Fatalf("%v", err)
	}
}

func TestAgentsOfferTheDoctorAndReload(t *testing.T) {
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, _ := serveAgents(fakeAgents(home), &opts, nil, filepath.Join(home, "config.yaml"), 443, agentEnv{})
	defer a.close()
	out := getJSON(t, filepath.Join(home, ".nearhost", "k3f9q2.sock"), "/v1")
	if caps, _ := out["capabilities"].([]any); len(caps) != 2 || caps[0] != "doctor" || caps[1] != "reload" {
		t.Fatalf("GET /v1: %v", out)
	}
}

func TestAgentDoctorGivesUpWhenTheCallEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, path, &config.Config{Servers: []config.Server{{Name: "box", SSHHost: "box.lan"}}})
	box := &memFiles{dirs: map[string]map[string]string{"/srv/plain": {}}, block: make(chan struct{})}
	defer close(box.block)
	src := &agentSource{cfgPath: path, openFiles: func(context.Context, config.Server) (serverFiles, error) { return box, nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := src.Doctor(ctx, "box", "", "/srv/plain")
	if !errors.Is(err, context.DeadlineExceeded) || box.closed != 1 {
		t.Fatalf("%v, closed %d", err, box.closed)
	}
}

// waitingChange is a change of p's .nearhostrc that waits for approval.
var waitingChange = &engine.Change{SHA256: "b", Items: []nearhostrc.Item{
	{Port: 3000, Host: "app.example.com", Why: "a real domain"}, {Option: "docker_clients"},
}}

func TestReloadReportsAChangeTheUserDeclined(t *testing.T) {
	var log []string
	src := &agentSource{projects: fakeProjects{log: &log, review: engine.Review{Pending: waitingChange}}}
	got, err := src.Reload(context.Background(), "p")
	if err != nil || !got.Declined || len(got.Items) != 0 || got.SHA256 != "" {
		t.Fatalf("%+v %v", got, err)
	}

	// The same change still waiting is what waits.
	src.projects = fakeProjects{log: &log, review: engine.Review{Pending: waitingChange}, pending: waitingChange}
	got, err = src.Reload(context.Background(), "p")
	if err != nil || got.Declined || !reflect.DeepEqual(got.Items, []string{"app.example.com", "docker_clients"}) || got.SHA256 != "b" {
		t.Fatalf("waiting: %+v %v", got, err)
	}

	src.projects = fakeProjects{log: &log, review: engine.Review{Problem: "bad"}, notice: "bad"}
	if got, err = src.Reload(context.Background(), "p"); err != nil || got.Problem != "bad" || got.Declined {
		t.Fatalf("a problem: %+v %v", got, err)
	}
	if !reflect.DeepEqual(log, []string{"reread p", "reread p", "reread p"}) {
		t.Fatalf("log %v", log)
	}

	if _, err := (&agentSource{}).Reload(context.Background(), "p"); err == nil {
		t.Fatal("reloaded without an engine")
	}
}

func TestWaitingIsTheHashOfTheChangeThatWaits(t *testing.T) {
	src := &agentSource{}
	if got := src.Waiting("p"); got != "" {
		t.Fatalf("without an engine: %q", got)
	}
	src.projects = fakeProjects{pending: waitingChange}
	if got := src.Waiting("p"); got != "b" {
		t.Fatalf("waiting: %q", got)
	}
	src.projects = fakeProjects{}
	if got := src.Waiting("p"); got != "" {
		t.Fatalf("nothing waiting: %q", got)
	}
}

func TestReloadAsksTheInterfaceToShowTheChange(t *testing.T) {
	var log []string
	eng := engine.New(&config.Config{}, engine.Options{})
	events, unsubscribe := eng.Events().Subscribe(8)
	defer unsubscribe()
	src := &agentSource{projects: fakeProjects{log: &log, review: engine.Review{Pending: waitingChange}, pending: waitingChange}}
	src.eng.Store(eng)

	// Under nearhost up nothing can show it.
	if _, err := src.Reload(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		t.Fatalf("without the interface: %+v", ev)
	default:
	}

	src.reviewed.Store(true)
	if _, err := src.Reload(context.Background(), "p"); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Project != "p" || ev.Message != "A coding agent asks you to approve what its .nearhostrc asks for: select p and press a." {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("the interface was not asked")
	}
}

func TestReloadRestartsUnderUp(t *testing.T) {
	updated := engine.Review{Updated: &config.Project{Name: "p"}}
	running := map[string]engine.State{"p": engine.StateRunning}
	for _, c := range []struct {
		name    string
		restart bool
		states  map[string]engine.State
		review  engine.Review
		want    []string
	}{
		{"up", true, running, updated, []string{"reread p", "stop p", "start p"}},
		{"the interface", false, running, updated, []string{"reread p"}},
		{"stopped", true, nil, updated, []string{"reread p"}},
		{"unchanged", true, running, engine.Review{}, []string{"reread p"}},
	} {
		var log []string
		src := &agentSource{env: agentEnv{restart: c.restart}, projects: fakeProjects{log: &log, states: c.states, review: c.review}}
		got, err := src.Reload(context.Background(), "p")
		if err != nil || got.Declined || len(got.Items) != 0 || !reflect.DeepEqual(log, c.want) {
			t.Errorf("%s: %+v %v, log %v", c.name, got, err, log)
		}
	}
}

// Under up a change saved by the doctor's re-read is served at once, as a
// reload's is, so the findings are about what runs.
func TestDoctorRestartsUnderUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	p := localProject("p", 3000, true)
	p.Path = t.TempDir()
	saveConfig(t, path, &config.Config{Projects: []config.Project{p}})
	updated := engine.Review{Updated: &config.Project{Name: "p"}}
	running := map[string]engine.State{"p": engine.StateRunning}
	for _, c := range []struct {
		name    string
		restart bool
		states  map[string]engine.State
		review  engine.Review
		want    []string
	}{
		{"up", true, running, updated, []string{"reread p", "stop p", "start p", "open local"}},
		{"the interface", false, running, updated, []string{"reread p", "open local"}},
		{"stopped", true, nil, updated, []string{"reread p", "open local"}},
		{"unchanged", true, running, engine.Review{}, []string{"reread p", "open local"}},
	} {
		var log []string
		src := &agentSource{
			cfgPath:  path,
			env:      agentEnv{restart: c.restart, doctor: doctorEnv{listening: func(context.Context, int) bool { return true }, goos: "darwin"}},
			projects: fakeProjects{log: &log, states: c.states, review: c.review},
			openFiles: func(_ context.Context, srv config.Server) (serverFiles, error) {
				log = append(log, "open "+srv.Name)
				return localFiles{}, nil
			},
		}
		if _, err := src.Doctor(context.Background(), config.LocalServer, "p", p.Path); err != nil || !reflect.DeepEqual(log, c.want) {
			t.Errorf("%s: %v, log %v", c.name, err, log)
		}
	}
}

// A re-read that fails, as for a server not connected, still leaves the
// doctor to report what is in the project's files.
func TestDoctorToleratesAFailedReread(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	p := localProject("p", 3000, true)
	p.Path = t.TempDir()
	writeFiles(t, p.Path, map[string]string{".nearhostrc": unknownKeyRc})
	saveConfig(t, path, &config.Config{Projects: []config.Project{p}})
	var log []string
	src := &agentSource{
		cfgPath: path,
		env:     agentEnv{restart: true, doctor: doctorEnv{listening: func(context.Context, int) bool { return true }, goos: "darwin"}},
		projects: fakeProjects{log: &log, states: map[string]engine.State{"p": engine.StateRunning},
			review: engine.Review{Updated: &config.Project{Name: "p"}}, rereadErr: errors.New(`server "local" is not connected`)},
		openFiles: func(context.Context, config.Server) (serverFiles, error) { return localFiles{}, nil },
	}
	got, err := src.Doctor(context.Background(), config.LocalServer, "p", p.Path)
	if err != nil {
		t.Fatalf("Doctor: %v", err)
	}
	if !slices.ContainsFunc(got, func(f doctor.Finding) bool { return f.ID == "nearhostrc.invalid" }) {
		t.Errorf("findings %+v, want the broken .nearhostrc", got)
	}
	if !reflect.DeepEqual(log, []string{"reread p"}) {
		t.Errorf("log %v, want one re-read and no restart", log)
	}
}

// An agent is told what to do once ssh lets Nearhost in, in its own words.
func TestAgentDoctorTellsTheAgentToRunItAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, path, &config.Config{Servers: []config.Server{{Name: "box", SSHHost: "box.lan"}}})
	ssh, _ := fakeClient(t, "FAKE_SSH_AUTH_FAIL=1")
	src := &agentSource{cfgPath: path, env: agentEnv{ssh: ssh}}
	_, err := src.Doctor(context.Background(), "box", "", "/srv/plain")
	if err == nil || !strings.Contains(err.Error(), "run `ssh box.lan` once in a terminal to fix access, then run /nearhost doctor again") {
		t.Fatalf("%v", err)
	}
}

// postJSON posts body to path on the agent API on sock.
func postJSON(t *testing.T, sock, path, body string) (int, map[string]any) {
	t.Helper()
	return postAgentJSON(t, transport.AgentForward{Local: sock}, path, body)
}

// postAgentJSON posts body to path on the agent API where f reaches it.
func postAgentJSON(t *testing.T, f transport.AgentForward, path, body string) (int, map[string]any) {
	t.Helper()
	resp, err := agentClient(f).Post("http://nearhost"+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, out
}

// A reload waiting on a change ends when the user answers it in the
// interface.
func TestAnsweringAChangeTellsTheAgents(t *testing.T) {
	for _, accept := range []bool{true, false} {
		u, path := pendingOps(t, []string{"app.local.example.io"})
		home := agentHome(t)
		opts := engine.Options{RunDir: filepath.Join(home, "run")}
		a, note := serveAgents(fakeAgents(home), &opts, nil, path, 443, agentEnv{})
		if a == nil {
			t.Fatal(note)
		}
		defer a.close()
		a.attach(u.eng)
		a.review(reviewer{&tui.Proposals{}})
		u.agents = a
		sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
		status, out := postJSON(t, sock, "/v1/projects/reload", `{"path": "/tmp/two"}`)
		if status != 202 {
			t.Fatalf("reload: %d %v", status, out)
		}
		id := out["id"].(string)
		want := "declined"
		if accept {
			want = "accepted"
			if err := u.AcceptChange("two", "new"); err != nil {
				t.Fatal(err)
			}
		} else {
			u.DeclineChange("two", "new")
		}
		if out := getJSON(t, sock, "/v1/proposals/"+id+"?wait=5"); out["state"] != want {
			t.Fatalf("accept %v: %v", accept, out)
		}
	}
}

// A re-read while the user's approval is saved can clear the engine's
// pending change before the save returns. An agent polling then still sees
// its reload waiting, and then accepted.
func TestAcceptingAChangeHoldsItsReloadsWhileSaving(t *testing.T) {
	u, path := pendingOps(t, []string{"app.local.example.io"})
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, note := serveAgents(fakeAgents(home), &opts, nil, path, 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	a.attach(u.eng)
	a.review(reviewer{&tui.Proposals{}})
	u.agents = a
	sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
	status, out := postJSON(t, sock, "/v1/projects/reload", `{"path": "/tmp/two"}`)
	if status != 202 {
		t.Fatalf("reload: %d %v", status, out)
	}
	id := out["id"].(string)

	var during any
	u.acceptSaving = func() {
		// What a re-read in another goroutine could do meanwhile.
		u.eng.DeclineChange("two", "new")
		during = getJSON(t, sock, "/v1/proposals/"+id)["state"]
	}
	if err := u.AcceptChange("two", "new"); err != nil {
		t.Fatal(err)
	}
	if during != "pending" {
		t.Errorf("polled during the save: %v", during)
	}
	if out := getJSON(t, sock, "/v1/proposals/"+id+"?wait=5"); out["state"] != "accepted" {
		t.Fatalf("after the save: %v", out)
	}
}

// AcceptChange holds a change before it reads whether the change still
// waits, and lets go of it when it no longer does, so that the reload
// waiting on it then ends superseded.
func TestAcceptingAChangeThatNoLongerWaitsReleasesItsReloads(t *testing.T) {
	u, path := pendingOps(t, []string{"app.local.example.io"})
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, note := serveAgents(fakeAgents(home), &opts, nil, path, 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	a.attach(u.eng)
	a.review(reviewer{&tui.Proposals{}})
	u.agents = a
	sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
	status, out := postJSON(t, sock, "/v1/projects/reload", `{"path": "/tmp/two"}`)
	if status != 202 {
		t.Fatalf("reload: %d %v", status, out)
	}
	id := out["id"].(string)

	u.eng.DeclineChange("two", "new")
	if err := u.AcceptChange("two", "new"); err == nil {
		t.Fatal("accepted a change that no longer waits")
	}
	if out := getJSON(t, sock, "/v1/proposals/"+id); out["state"] != "superseded" {
		t.Fatalf("after the refused accept: %v", out)
	}
}

// withGrants has b keep grants in a file in dir.
func withGrants(b agentsBackend, dir string) agentsBackend {
	b.grants = func() (string, error) { return filepath.Join(dir, "grants.json"), nil }
	return b
}

// postPass posts a passthrough request to the agent API on sock, with token
// when it is not empty.
func postPass(t *testing.T, f transport.AgentForward, token string) (int, map[string]any) {
	t.Helper()
	body := `{"port": 5173, "requester": "claude-code", "session": "s1", "label": "vite"`
	if token != "" {
		body += `, "token": "` + token + `"`
	}
	return postAgentJSON(t, f, "/v1/passthroughs", body+"}")
}

func TestAgentsAdvertisePassthrough(t *testing.T) {
	home := agentHome(t)
	a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, nil, "", 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	out := getJSON(t, filepath.Join(home, ".nearhost", "k3f9q2.sock"), "/v1")
	if !slices.Contains(out["capabilities"].([]any), any("passthrough")) || out["id"] != "k3f9q2" {
		t.Fatalf("GET /v1: %v", out)
	}

	b, _ := serveAgents(fakeAgents(agentHome(t)), &engine.Options{}, nil, "", 443, agentEnv{})
	defer b.close()
	out = getJSON(t, b.sock, "/v1")
	if _, has := out["id"]; has || slices.Contains(out["capabilities"].([]any), any("passthrough")) {
		t.Fatalf("without a grants file: %v", out)
	}
}

func TestPasserMapsNotConnected(t *testing.T) {
	var eng atomic.Pointer[engine.Engine]
	p := passer{eng: &eng}
	spec := agentapi.Passthrough{ID: "a", Origin: "mini", Requester: "claude-code", Remote: 5173}
	if _, _, err := p.Open(context.Background(), spec); !errors.Is(err, agentapi.ErrNotConnected) {
		t.Fatalf("no engine: %v", err)
	}
	cfg := &config.Config{Servers: []config.Server{{Name: "mini", SSHHost: "mini"}}}
	eng.Store(engine.New(cfg, engine.Options{}))
	if _, _, err := p.Open(context.Background(), spec); !errors.Is(err, agentapi.ErrNotConnected) {
		t.Fatalf("no session: %v", err)
	}
	if got := p.List("mini"); len(got) != 0 {
		t.Fatalf("list %v", got)
	}
}

// A passthrough of this machine's own port on a core that is not networked
// (it left the network after the handler's check, or before a prompted
// request was approved) is the agent API's local-passthrough refusal.
func TestPasserMapsLocalPassthrough(t *testing.T) {
	var eng atomic.Pointer[engine.Engine]
	p := passer{eng: &eng}
	eng.Store(engine.New(&config.Config{}, engine.Options{}))
	spec := agentapi.Passthrough{ID: "a", Origin: config.LocalServer, Requester: "claude-code", Remote: 5173}
	if _, _, err := p.Open(context.Background(), spec); !errors.Is(err, agentapi.ErrLocalPassthrough) {
		t.Fatalf("not networked: %v", err)
	}
}

func TestUpHonoursGrants(t *testing.T) {
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, note := serveAgents(withGrants(fakeAgents(home), home), &opts, nil, "", 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close() // no a.review: this is `nearhost up`
	f, _ := opts.Agent("mini")

	if status, out := postPass(t, f, ""); status != 409 || !strings.Contains(out["error"].(string), "has no page or window to ask you in") {
		t.Fatalf("no token: %d %v", status, out)
	}
	token, err := a.grants.Allow("mini", "claude-code", grants.KindPassthrough)
	if err != nil {
		t.Fatal(err)
	}
	// The grant is honoured: the request reaches the engine, which is not
	// attached, rather than being refused for want of a prompt.
	if status, out := postPass(t, f, token); status != 409 || !strings.Contains(out["error"].(string), "isn't connected to mini") {
		t.Fatalf("token: %d %v", status, out)
	}
	if status, out := postPass(t, f, "not-the-token"); status != 401 {
		t.Fatalf("wrong token: %d %v", status, out)
	}
}

func TestReviewerForwardsPassRequest(t *testing.T) {
	var to tui.Proposals
	r := reviewer{&to}
	expires := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	r.ReviewPassthrough(agentapi.PassRequest{ID: "r1", Origin: "mini", Requester: "claude-code", Session: "s1",
		Label: "vite", Remote: 5173, LocalTaken: true, CanAlways: true, Expires: expires})

	props, passes, opened, _, _ := to.Waiting()
	if len(props) != 0 || len(passes) != 1 || len(opened) != 0 {
		t.Fatalf("waiting: %d proposals, %d requests, %d opened", len(props), len(passes), len(opened))
	}
	got := passes[0]
	if got.ID != "r1" || got.Origin != "mini" || got.Requester != "claude-code" || got.Session != "s1" ||
		got.Label != "vite" || got.Remote != 5173 || !got.LocalTaken || !got.CanAlways || !got.Expires.Equal(expires) {
		t.Fatalf("request: %#v", got)
	}
}

func TestReviewerForwardsOpened(t *testing.T) {
	var to tui.Proposals
	r := reviewer{&to}
	r.Opened(agentapi.Passthrough{Origin: "mini", Requester: "claude-code", Remote: 5173, Local: 5174})

	props, passes, opened, _, _ := to.Waiting()
	if len(props) != 0 || len(passes) != 0 || len(opened) != 1 {
		t.Fatalf("waiting: %d proposals, %d requests, %d opened", len(props), len(passes), len(opened))
	}
	if got := opened[0]; got.Origin != "mini" || got.Requester != "claude-code" || got.Remote != 5173 {
		t.Fatalf("opened: %#v", got)
	}
}

func TestGrantsErrorWithoutAgents(t *testing.T) {
	var none *agents // this run serves no coding agents
	if _, err := none.grantsOf("mini"); err == nil || !strings.Contains(err.Error(), "isn't serving coding agents") {
		t.Fatalf("grants: %v", err)
	}
	if err := none.revokeGrant("mini", "claude-code", grants.KindPassthrough); err == nil || !strings.Contains(err.Error(), "isn't serving coding agents") {
		t.Fatalf("revoke: %v", err)
	}
	// Agents without a grants file keep no grants, which is no empty list.
	a, _ := serveAgents(fakeAgents(agentHome(t)), &engine.Options{}, nil, "", 443, agentEnv{})
	defer a.close()
	if _, err := a.grantsOf("mini"); err == nil {
		t.Fatal("listed grants without a store")
	}
	if err := a.revokeGrant("mini", "claude-code", grants.KindPassthrough); err == nil {
		t.Fatal("revoked a grant without a store")
	}
}

func TestAgentsServeWithoutPassthroughsWhenGrantsFail(t *testing.T) {
	home := agentHome(t)
	b := fakeAgents(home)
	b.grants = func() (string, error) { return "", errors.New("no home directory") }
	a, note := serveAgents(b, &engine.Options{RunDir: home}, nil, "", 443, agentEnv{})
	if a == nil {
		t.Fatalf("agents are off: %s", note)
	}
	defer a.close()
	if !strings.Contains(note, "no home directory") || !strings.Contains(note, "passthroughs") {
		t.Fatalf("note %q", note)
	}
	out := getJSON(t, a.sock, "/v1")
	if slices.Contains(out["capabilities"].([]any), any("passthrough")) {
		t.Fatalf("advertises passthrough: %v", out)
	}
}

func TestAnswerPassthroughMarksAnEndedRequest(t *testing.T) {
	home := agentHome(t)
	a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, nil, "", 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	err := a.answerPassthrough(context.Background(), "gone", tui.AnswerYes)
	if !errors.Is(err, tui.ErrRequestEnded) || !strings.Contains(err.Error(), "no passthrough request gone") {
		t.Fatalf("yes: %v", err)
	}
	if err := a.answerPassthrough(context.Background(), "gone", tui.AnswerNo); err != nil {
		t.Fatalf("no: %v", err)
	}
}

// grantFile is the grants file of a run with home.
func grantFile(home string) string { return filepath.Join(home, "grants.json") }

// grantedServers are the servers that have a grant in the file at path.
func grantedServers(t *testing.T, path string, servers ...string) []string {
	t.Helper()
	st := grants.Open(path)
	var out []string
	for _, s := range servers {
		gs, err := st.List(s)
		if err != nil {
			t.Fatal(err)
		}
		if len(gs) > 0 {
			out = append(out, s)
		}
	}
	return out
}

// grantTo gives claude-code a passthrough grant on each of servers.
func grantTo(t *testing.T, path string, servers ...string) {
	t.Helper()
	st := grants.Open(path)
	for _, s := range servers {
		if _, err := st.Allow(s, "claude-code", grants.KindPassthrough); err != nil {
			t.Fatal(err)
		}
	}
}

// configWith saves a config with servers and returns its path.
func configWith(t *testing.T, dir string, servers ...string) string {
	t.Helper()
	cfg := &config.Config{}
	for _, s := range servers {
		cfg.Servers = append(cfg.Servers, config.Server{Name: s, SSHHost: s + ".example"})
	}
	path := filepath.Join(dir, "config.yaml")
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	return path
}

// useDefaultConfig makes path the default config path for the test.
func useDefaultConfig(t *testing.T, path string) {
	t.Helper()
	old := defaultConfigPath
	defaultConfigPath = func() (string, error) { return path, nil }
	t.Cleanup(func() { defaultConfigPath = old })
}

func TestCorruptGrantsServesAgentsWithoutPassthrough(t *testing.T) {
	home := agentHome(t)
	if err := os.WriteFile(grantFile(home), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, nil, "", 443, agentEnv{})
	if a == nil {
		t.Fatalf("agents are off: %s", note)
	}
	defer a.close()
	a.review(reviewer{&tui.Proposals{}})
	if !strings.Contains(note, grantFile(home)) || !strings.Contains(note, "passthrough, documents and media are off") {
		t.Fatalf("note %q", note)
	}
	out := getJSON(t, a.sock, "/v1")
	if slices.Contains(out["capabilities"].([]any), any("passthrough")) {
		t.Fatalf("advertises passthrough: %v", out)
	}
	if out["interface"] != true {
		t.Fatalf("proposals are off: %v", out)
	}
	if err := a.grantsErr(); err == nil || !strings.Contains(err.Error(), grantFile(home)) {
		t.Fatalf("grants error: %v", err)
	}
}

func TestStartPrunesRemovedServers(t *testing.T) {
	home := agentHome(t)
	grantTo(t, grantFile(home), "apollo", "gone")
	cfgPath := configWith(t, home, "apollo")
	useDefaultConfig(t, cfgPath)
	a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, loaded(t, cfgPath), cfgPath, 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	if got := grantedServers(t, grantFile(home), "apollo", "gone"); !slices.Equal(got, []string{"apollo"}) {
		t.Fatalf("grants left on %v", got)
	}
	if !strings.Contains(note, "Removed 1 Always allow grant") {
		t.Fatalf("note %q", note)
	}
}

// Start-up prunes against the config the run loaded and validated, not a
// second read of the file, which may have changed or broken since.
func TestStartPrunesAgainstTheLoadedConfig(t *testing.T) {
	for name, file := range map[string]string{
		"changed": "servers:\n  - name: apollo\n    ssh_host: apollo.example\n",
		"broken":  "servers: [\n",
	} {
		t.Run(name, func(t *testing.T) {
			home := agentHome(t)
			grantTo(t, grantFile(home), "apollo", "gone")
			cfgPath := configWith(t, home, "apollo", "gone")
			useDefaultConfig(t, cfgPath)
			cfg := loaded(t, cfgPath)
			if err := os.WriteFile(cfgPath, []byte(file), 0o600); err != nil {
				t.Fatal(err)
			}
			a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, cfg, cfgPath, 443, agentEnv{})
			if a == nil {
				t.Fatal(note)
			}
			defer a.close()
			if got := grantedServers(t, grantFile(home), "apollo", "gone"); !slices.Equal(got, []string{"apollo", "gone"}) {
				t.Fatalf("grants left on %v", got)
			}
		})
	}
}

// A run that passes no config prunes nothing.
func TestStartPrunesNothingWithoutAConfig(t *testing.T) {
	home := agentHome(t)
	grantTo(t, grantFile(home), "apollo", "gone")
	cfgPath := configWith(t, home, "apollo")
	useDefaultConfig(t, cfgPath)
	a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, nil, cfgPath, 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	if got := grantedServers(t, grantFile(home), "apollo", "gone"); !slices.Equal(got, []string{"apollo", "gone"}) {
		t.Fatalf("grants left on %v", got)
	}
}

// loaded loads and validates the config at path, as a run does at its start.
func loaded(t *testing.T, path string) *config.Config {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// applyRun is the core's side of a running interface, with grants on apollo
// and mini.
func applyRun(t *testing.T) (u *coreOps, home string) {
	t.Helper()
	home = agentHome(t)
	grantTo(t, grantFile(home), "apollo", "mini")
	cfgPath := configWith(t, home, "apollo", "mini")
	useDefaultConfig(t, cfgPath)
	cfg := loaded(t, cfgPath)
	a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, cfg, cfgPath, 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	t.Cleanup(a.close)
	eng := engine.New(cfg, engine.Options{RunDir: home})
	return &coreOps{eng: eng, agents: a, path: cfgPath}, home
}

func TestApplyPrunesRemovedServers(t *testing.T) {
	u, home := applyRun(t)
	events, unsubscribe := u.eng.Events().Subscribe(16)
	defer unsubscribe()
	next := &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo.example"}}}
	if err := u.Apply(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := grantedServers(t, grantFile(home), "apollo", "mini"); !slices.Equal(got, []string{"apollo"}) {
		t.Fatalf("grants left on %v", got)
	}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-events:
			if strings.Contains(ev.Message, "Removed 1 Always allow grant") {
				return
			}
		case <-timeout:
			t.Fatal("no event that says the grant was removed")
		}
	}
}

// A config file that is missing when Apply starts loads as no servers; it
// may be back by the time the apply ends, and that must not prune the grants.
func TestApplyPrunesNothingWhenTheFileWasMissingAtTheStart(t *testing.T) {
	u, home := applyRun(t)
	data, err := os.ReadFile(u.path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(u.path); err != nil {
		t.Fatal(err)
	}
	u.applied = func() {
		if err := os.WriteFile(u.path, data, 0o600); err != nil {
			t.Error(err)
		}
	}
	if err := u.Apply(context.Background(), &config.Config{}); err != nil {
		t.Fatal(err)
	}
	if got := grantedServers(t, grantFile(home), "apollo", "mini"); !slices.Equal(got, []string{"apollo", "mini"}) {
		t.Fatalf("grants left on %v", got)
	}
}

func TestFailedApplyPrunesNothing(t *testing.T) {
	u, home := applyRun(t)
	// A server without an ssh_host does not validate, so the engine refuses it.
	bad := &config.Config{Servers: []config.Server{{Name: "apollo"}}}
	if err := u.Apply(context.Background(), bad); err == nil {
		t.Fatal("applied a bad config")
	}
	if got := grantedServers(t, grantFile(home), "apollo", "mini"); !slices.Equal(got, []string{"apollo", "mini"}) {
		t.Fatalf("grants left on %v", got)
	}
}

func TestRenamedServerLosesGrant(t *testing.T) {
	u, home := applyRun(t)
	next := &config.Config{Servers: []config.Server{
		{Name: "apollo2", SSHHost: "apollo.example"}, {Name: "mini", SSHHost: "mini.example"},
	}}
	if err := u.Apply(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	if got := grantedServers(t, grantFile(home), "apollo", "apollo2", "mini"); !slices.Equal(got, []string{"mini"}) {
		t.Fatalf("grants left on %v", got)
	}
}

func TestAnswerMapsAllowNotSaved(t *testing.T) {
	saved := fmt.Errorf("%w: disk full", agentapi.ErrAllowNotSaved)
	err := answerError(saved)
	if !errors.Is(err, tui.ErrAllowNotSaved) || errors.Is(err, tui.ErrRequestEnded) || err.Error() != saved.Error() {
		t.Fatalf("not saved: %v", err)
	}
	// An Always allow whose request ended too carries both marks.
	both := fmt.Errorf("%w: %w", agentapi.ErrAllowNotSaved, agentapi.ErrPassEnded)
	if err := answerError(both); !errors.Is(err, tui.ErrAllowNotSaved) || !errors.Is(err, tui.ErrRequestEnded) {
		t.Fatalf("both: %v", err)
	}
	if err := answerError(nil); err != nil {
		t.Fatalf("nil: %v", err)
	}
}

func TestStartPrunesNothingWithoutTheDefaultConfigFile(t *testing.T) {
	for name, setup := range map[string]func(home string) (cfgPath string){
		"missing file": func(home string) string {
			p := filepath.Join(home, "config.yaml")
			useDefaultConfig(t, p)
			return p
		},
		"another config": func(home string) string {
			useDefaultConfig(t, filepath.Join(home, "other.yaml"))
			return configWith(t, home, "apollo")
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := agentHome(t)
			grantTo(t, grantFile(home), "apollo", "gone")
			cfgPath := setup(home)
			// The config the run loaded names only apollo, so any prune
			// would remove the grant on gone.
			cfg := &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo.example"}}}
			a, note := serveAgents(withGrants(fakeAgents(home), home), &engine.Options{RunDir: home}, cfg, cfgPath, 443, agentEnv{})
			if a == nil {
				t.Fatal(note)
			}
			defer a.close()
			if got := grantedServers(t, grantFile(home), "apollo", "gone"); !slices.Equal(got, []string{"apollo", "gone"}) {
				t.Fatalf("grants left on %v", got)
			}
		})
	}
}

func TestApplyPrunesNothingWithoutTheDefaultConfigFile(t *testing.T) {
	empty := &config.Config{}
	u, home := applyRun(t)
	if err := os.Remove(u.path); err != nil {
		t.Fatal(err)
	}
	if err := u.Apply(context.Background(), empty); err != nil {
		t.Fatal(err)
	}
	if got := grantedServers(t, grantFile(home), "apollo", "mini"); !slices.Equal(got, []string{"apollo", "mini"}) {
		t.Fatalf("missing file: grants left on %v", got)
	}
	u, home = applyRun(t)
	u.path = filepath.Join(home, "other.yaml")
	if err := os.WriteFile(u.path, []byte("servers: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := u.Apply(context.Background(), empty); err != nil {
		t.Fatal(err)
	}
	if got := grantedServers(t, grantFile(home), "apollo", "mini"); !slices.Equal(got, []string{"apollo", "mini"}) {
		t.Fatalf("another config: grants left on %v", got)
	}
}

// instanceHeld is false when the run directory is unknown or no engine has
// locked it, so the caller asks the agent socket next.
func TestInstanceHeldWithNoLock(t *testing.T) {
	if instanceHeld(func() (string, error) { return "", errors.New("no home") }) {
		t.Error("an unknown run directory counted as held")
	}
	dir := t.TempDir()
	if instanceHeld(func() (string, error) { return dir, nil }) {
		t.Error("an empty run directory counted as held")
	}
}

// A server that turns out to run Windows is forwarded a loopback port of
// this machine, which any account there can connect to through the
// forward: a request without the token is refused, one with it served.
func TestWindowsForwardRefusesARequestWithoutTheToken(t *testing.T) {
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, _ := serveAgents(fakeAgents(home), &opts, nil, filepath.Join(home, "config.yaml"), 443, agentEnv{})
	defer a.close()
	f, ok := opts.Agent("mini")
	if !ok || f.Loopback == nil {
		t.Fatalf("forward %+v, %v: no Loopback", f, ok)
	}
	local, token, err := f.Loopback()
	if err != nil || !strings.HasPrefix(local, "127.0.0.1:") || token == "" {
		t.Fatalf("Loopback = %q, %q, %v", local, token, err)
	}
	get := func(tok string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://"+local+"/v1", nil)
		if tok != "" {
			req.Header.Set("X-Nearhost-Token", tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Code string }
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Code
	}
	if status, code := get(""); status != http.StatusUnauthorized || code != string(report.AgentNoToken) {
		t.Fatalf("without the token: %d %q", status, code)
	}
	if status, _ := get(token); status != http.StatusOK {
		t.Fatalf("with the token: %d", status)
	}
	// Each connect asks again, and gets the same listener with a fresh
	// token: one caught on the server's port while it was away is refused.
	again, againToken, err := f.Loopback()
	if err != nil || again != local || againToken == token || againToken == "" {
		t.Fatalf("again: %q, %q, %v", again, againToken, err)
	}
	if status, _ := get(token); status != http.StatusUnauthorized {
		t.Fatalf("with the last connect's token: %d", status)
	}
	if status, _ := get(againToken); status != http.StatusOK {
		t.Fatalf("with this connect's token: %d", status)
	}
}
