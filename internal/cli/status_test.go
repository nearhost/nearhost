package cli

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/nearhost/nearhost/internal/report"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/proxy"
)

// statusCore is a control backend that answers with a fixed status.
type statusCore struct {
	// The actions are the core's, which these tests never take: nil.
	*coreOps
	st control.Status
}

func (c statusCore) Info() control.Info               { return c.st.Info }
func (c statusCore) Status() control.Status           { return c.st }
func (c statusCore) State() control.State             { return control.State{Info: c.st.Info} }
func (c statusCore) Stop()                            {}
func (c statusCore) HostsChanged(ctx context.Context) {}

// PageKeyURL is the page's address with the core's key, which status
// prints on a terminal.
func (c statusCore) PageKeyURL() (string, error) {
	if c.st.Page == "" {
		return "", errors.New("Nearhost's page isn't served")
	}
	return c.st.Page + "/?k=the-core-s-key", nil
}

// serveStatus answers st on the control socket of the test's own config
// folder, where status looks.
func serveStatus(t *testing.T, st control.Status) {
	t.Helper()
	configHome(t)
	runDir, err := config.RunDir()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := control.Listen(control.SocketPath(runDir), statusCore{st: st}, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
}

var testStatus = control.Status{
	Info: control.Info{
		API: control.APIVersion, Version: "1.2.3", PID: 4242,
		Started:   time.Date(2026, 11, 20, 9, 30, 0, 0, time.UTC),
		StartedBy: control.StartedDetached, Reloads: true,
	},
	Servers: []control.ServerInfo{
		{Name: "local", State: "connected"},
		{Name: "mini", State: "connecting", Message: "ssh: connection refused"},
	},
	Projects: []control.ProjectInfo{
		{Name: "web", State: "running", URL: "https://web.test"},
		{Name: "api", State: "starting", Message: "waiting for mini"},
	},
}

func TestStatusPrints(t *testing.T) {
	serveStatus(t, testStatus)
	out, err := execute(t, newStatusCmd(nil), "status")
	if err != nil {
		t.Fatal(err)
	}
	started := testStatus.Info.Started.Local().Format("2006-01-02 15:04:05")
	want := "Nearhost 1.2.3 is running (pid 4242, started with nearhost -d at " + started + ").\n" +
		"\n" +
		"SERVER  STATE       MESSAGE\n" +
		"local   connected\n" +
		"mini    connecting  ssh: connection refused\n" +
		"\n" +
		"PROJECT  STATE     URL               MESSAGE\n" +
		"web      running   https://web.test\n" +
		"api      starting                    waiting for mini\n"
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}
}

func TestStatusSaysWhenItDoesNotReload(t *testing.T) {
	st := testStatus
	st.Info.Reloads = false
	st.Info.StartedBy = control.StartedForeground
	st.Projects = nil
	serveStatus(t, st)
	out, stderr, code := runRootSplit(t, statusRoot(), "status")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	wantContains(t, out, "started in a terminal")
	// Notes, not the output: no reload, then no projects with how to add one.
	if want := "Note: Nearhost serves the projects it was started with and does not reload the config. Note: No projects are being served. Enable one in the config, or add one: nearhost add <path>"; flat(stderr) != want || strings.Contains(out, "reload") || strings.Contains(out, "No projects") {
		t.Errorf("stderr %q, want %q", flat(stderr), want)
	}
}

func TestStatusJSON(t *testing.T) {
	serveStatus(t, testStatus)
	out, err := execute(t, newStatusCmd(nil), "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got control.Status
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if !got.Info.Started.Equal(testStatus.Info.Started) {
		t.Errorf("Started = %v", got.Info.Started)
	}
	got.Info.Started = testStatus.Info.Started
	if !reflect.DeepEqual(got, testStatus) {
		t.Errorf("got %+v\nwant %+v", got, testStatus)
	}
}

func TestStatusNotRunning(t *testing.T) {
	configHome(t)
	for _, args := range [][]string{{"status"}, {"status", "--json"}} {
		stdout, stderr, code := runRootSplit(t, statusRoot(), args...)
		// Said on stderr, so output with --json is JSON or nothing.
		want := "Error: Nearhost is not running.\n\nStart it in the background:\n\n  nearhost -d\n\nOr open its interface:\n\n  nearhost\n"
		if code != 3 || stderr != want || stdout != "" {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, stdout, stderr)
		}
	}
}

func statusRoot() *cobra.Command {
	root := newRootCmd()
	root.AddCommand(newStatusCmd(nil))
	return root
}

// waitingStatus is testStatus with two requests waiting, and the page served.
func waitingStatus() control.Status {
	st := testStatus
	st.Page = "https://nearhost.localhost:6327"
	st.Approvals = []control.ApprovalInfo{
		{ID: "a1", Summary: "Claude Code on mini asks to open port 5173", URL: st.Page + "/approve/a1"},
		{ID: "web", Summary: "web's .nearhostrc asks for stripe.com", URL: st.Page + "/change/web"},
	}
	return st
}

// setStdoutTerminal makes status see stdout as a terminal, or not.
func setStdoutTerminal(t *testing.T, tty bool) {
	t.Helper()
	before := stdoutIsTerminal
	t.Cleanup(func() { stdoutIsTerminal = before })
	stdoutIsTerminal = func() bool { return tty }
}

func TestStatusListsApprovals(t *testing.T) {
	setStdoutTerminal(t, false)
	serveStatus(t, waitingStatus())
	out, err := execute(t, newStatusCmd(nil), "status")
	if err != nil {
		t.Fatal(err)
	}
	want := "\nWaiting for your answer:\n" +
		"  Claude Code on mini asks to open port 5173: https://nearhost.localhost:6327/approve/a1\n" +
		"  web's .nearhostrc asks for stripe.com: https://nearhost.localhost:6327/change/web\n"
	if !strings.Contains(out, want) {
		t.Errorf("output:\n%s\nwant it to contain:\n%s", out, want)
	}
	if strings.Contains(out, "?k=") {
		t.Errorf("a link carries the key:\n%s", out)
	}
}

func TestStatusApprovalWithoutPage(t *testing.T) {
	setStdoutTerminal(t, true)
	st := waitingStatus()
	st.Page = ""
	st.Approvals = []control.ApprovalInfo{{ID: "a1", Summary: "Claude Code on mini asks to open port 5173"}}
	serveStatus(t, st)
	out, err := execute(t, newStatusCmd(nil), "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Waiting for your answer:\n  Claude Code on mini asks to open port 5173\n") || strings.Contains(out, "Page:") {
		t.Errorf("output:\n%s", out)
	}
}

func TestStatusNoApprovalsNoHeading(t *testing.T) {
	setStdoutTerminal(t, false)
	serveStatus(t, testStatus)
	out, err := execute(t, newStatusCmd(nil), "status")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Waiting") || strings.Contains(out, "Page:") {
		t.Errorf("output:\n%s", out)
	}
}

func TestStatusPageKeyedOnTerminal(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	setStdoutTerminal(t, true)
	serveStatus(t, waitingStatus())
	out, err := execute(t, newStatusCmd(nil), "status")
	if err != nil {
		t.Fatal(err)
	}
	// The key is the core's, not one this process would find.
	if !strings.Contains(out, "\nPage: https://nearhost.localhost:6327/?k=the-core-s-key\n") {
		t.Errorf("output:\n%s", out)
	}
	// The approval links stay without the key.
	if strings.Count(out, "?k=") != 1 {
		t.Errorf("the key appears more than once:\n%s", out)
	}
}

func TestStatusPageUnkeyedInAPipe(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	setStdoutTerminal(t, false)
	serveStatus(t, waitingStatus())
	out, err := execute(t, newStatusCmd(nil), "status")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "\nPage: https://nearhost.localhost:6327\n") || strings.Contains(out, "?k=") {
		t.Errorf("output:\n%s", out)
	}
}

// JSON carries the new fields and never the key.
func TestStatusJSONHasApprovalsAndPage(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	setStdoutTerminal(t, true)
	serveStatus(t, waitingStatus())
	out, err := execute(t, newStatusCmd(nil), "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var got control.Status
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Page != "https://nearhost.localhost:6327" || len(got.Approvals) != 2 || got.Approvals[0].ID != "a1" {
		t.Errorf("status: %+v", got)
	}
	if strings.Contains(out, "?k=") {
		t.Errorf("JSON carries the key:\n%s", out)
	}
}

// failingWriter fails each write that contains bad.
type failingWriter struct{ bad string }

var errClosedPipe = errors.New("closed pipe")

func (f failingWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), f.bad) {
		return 0, errClosedPipe
	}
	return len(b), nil
}

// A write that fails, as to a closed pipe, is printStatus's error wherever
// it falls.
func TestPrintStatusReturnsAFailedWrite(t *testing.T) {
	for _, c := range []struct {
		name string
		st   control.Status
		bad  string
	}{
		{"approvals", waitingStatus(), "Waiting"},
		{"page", waitingStatus(), "Page:"},
	} {
		if err := printStatus(failingWriter{c.bad}, c.st, "", &report.Collector{}); !errors.Is(err, errClosedPipe) {
			t.Errorf("%s: printStatus = %v", c.name, err)
		}
	}
}

// A release newer than the core's is said after the core line, and only then.
func TestStatusShowsUpdate(t *testing.T) {
	st := testStatus
	st.Update = "0.16.0"
	serveStatus(t, st)
	out, stderr, _ := runRootSplit(t, statusRoot(), "status")
	if !strings.Contains(out, "is running") || stderr != "Note: Nearhost 0.16.0 is available.\n\nTo update, run:\n\n  nearhost update\n" {
		t.Errorf("the update is not a note:\n%s\nstderr %q", out, stderr)
	}

	serveStatus(t, testStatus)
	out, err := execute(t, newStatusCmd(nil), "status")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "is available") {
		t.Errorf("an update is said with none known:\n%s", out)
	}
}

// A core that knows of a release this copy already is, as after brew
// upgrade, is to be restarted rather than updated.
func TestStatusUpdateThisCopyHas(t *testing.T) {
	orig := Version
	t.Cleanup(func() { Version = orig })
	st := testStatus
	st.Update = "0.16.0"
	for v, want := range map[string]string{
		"0.16.0":  "This copy is 0.16.0; restart Nearhost to run it. Stop it: nearhost stop Then start it again: nearhost -d",
		"v0.17.0": "This copy is 0.17.0; restart Nearhost to run it. Stop it: nearhost stop Then start it again: nearhost -d",
		"0.15.0":  "Nearhost 0.16.0 is available. To update, run: nearhost update",
		"dev":     "Nearhost 0.16.0 is available. To update, run: nearhost update",
	} {
		Version = v
		serveStatus(t, st)
		out, stderr, _ := runRootSplit(t, statusRoot(), "status")
		if flat(stderr) != "Note: "+want {
			t.Errorf("this copy %s: the note is not %q:\n%s\nstderr %q", v, want, out, stderr)
		}
	}
}

// Main's notice of a new release is dropped when the core's status has said
// one, so status says it once; with no core to say it, Main's stays.
func TestStatusSaysOneUpdateNotice(t *testing.T) {
	check := func(t *testing.T) *backgroundCheck {
		t.Helper()
		orig := updates
		t.Cleanup(func() { updates = orig })
		c := startBackgroundCheck("1.2.3", func(context.Context) (string, error) { return "1.3.0", nil })
		<-c.done
		updates = c
		return c
	}
	t.Run("the core says it", func(t *testing.T) {
		check(t)
		st := testStatus
		st.Update = "1.3.0"
		serveStatus(t, st)
		out, err := execute(t, newStatusCmd(nil), "status")
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(out, "1.3.0"); n != 1 {
			t.Errorf("status names the release %d times, want once:\n%s", n, out)
		}
		if n := updates.notice(0); n != nil {
			t.Errorf("Main's notice is still given: %q", n)
		}
	})
	t.Run("the core knows of none", func(t *testing.T) {
		c := check(t)
		serveStatus(t, testStatus)
		if _, err := execute(t, newStatusCmd(nil), "status"); err != nil {
			t.Fatal(err)
		}
		if updates != c {
			t.Error("Main's notice was dropped, though the core said none")
		}
	})
	t.Run("no core", func(t *testing.T) {
		c := check(t)
		configHome(t)
		_, _ = execute(t, newStatusCmd(nil), "status")
		if updates != c || !strings.Contains(noticeText(updates.notice(0)), "1.3.0") {
			t.Error("Main's notice was dropped with no core running")
		}
	})
}

// Projects the core left stopped until the hosts file is updated have a
// warning with the command that updates it, as a step: the table's message
// says why, without the command.
func TestStatusSaysHowToUpdateTheHostsFile(t *testing.T) {
	waiting := hostsNotFixed("web", errHostsNeedTerminal)
	st := control.Status{Projects: []control.ProjectInfo{
		{Name: "web", State: "stopped", Message: waiting.Title, Problem: waiting},
		{Name: "api", State: "running"},
		{Name: "blog", State: "stopped", Message: waiting.Title, Problem: hostsNotFixed("blog", errHostsNeedTerminal)},
	}}
	var notes report.Collector
	var out strings.Builder
	if err := printStatus(&out, st, "", &notes); err != nil {
		t.Fatal(err)
	}
	var got *report.Message
	for _, m := range notes.Messages() {
		if m.Code == report.HostsNeedsUpdate {
			got = m
		}
	}
	if got == nil || got.Level != report.Warning || got.Title != "web and blog wait for the hosts file to be updated." {
		t.Fatalf("notes %+v", notes.Messages())
	}
	wantSteps(t, got, report.Step{Text: "Update it from a terminal, and Nearhost starts them:", Command: "nearhost hosts update"})
}

func TestPrintStatusShowsNetwork(t *testing.T) {
	var out strings.Builder
	st := control.Status{
		Info:     testStatus.Info,
		Projects: []control.ProjectInfo{{Name: "web", State: "running", URL: "https://web.test", NetworkURL: "https://web.lab.example.dev"}},
		Network:  &control.NetworkInfo{On: true, URL: "https://nearhost.x", Certificates: "acme"},
	}
	if err := printStatus(&out, st, "", &report.Collector{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Network: https://nearhost.x (Let's Encrypt)\n") {
		t.Errorf("no network line:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "https://web.lab.example.dev") {
		t.Errorf("no project network address:\n%s", out.String())
	}
	for _, tc := range []struct {
		n    control.NetworkInfo
		want string
	}{
		{control.NetworkInfo{On: true, URL: "https://nearhost.x", Certificates: "ca", Problem: "no DNS token"}, "Network: https://nearhost.x (local CA) (warning: no DNS token)\n"},
		{control.NetworkInfo{Problem: "networked mode couldn't stop: boom"}, "Network: off (networked mode couldn't stop: boom)\n"},
	} {
		out.Reset()
		st.Network = &tc.n
		if err := printStatus(&out, st, "", &report.Collector{}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), tc.want) {
			t.Errorf("want %q in:\n%s", tc.want, out.String())
		}
	}
	out.Reset()
	st.Network = nil
	printStatus(&out, st, "", &report.Collector{})
	if strings.Contains(out.String(), "Network:") {
		t.Errorf("a network line without a network:\n%s", out.String())
	}
}

// Sites are served on the https port, not the page's web port.
func TestNetworkSiteURLUsesTheHTTPSPort(t *testing.T) {
	ns := engine.NetworkState{On: true, URL: "https://nearhost.homelab.ecs.dev:9444", Certificates: "acme"}
	sites := []proxy.Site{{Project: "demo", Port: 3000, Hosts: []string{"demo.test", "demo.homelab.ecs.dev"}}}
	if got, want := networkSiteURL(ns, sites, "demo", 3000, 9443), "https://demo.homelab.ecs.dev:9443"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := networkSiteURL(ns, sites, "demo", 3000, 443), "https://demo.homelab.ecs.dev"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := networkSiteURL(ns, sites, "other", 3000, 9443); got != "" {
		t.Errorf("a project with no site: %q", got)
	}
}

// Status gives a project's primary route's network address, never another
// route's, though the proxy's sites list that one first.
func TestNetworkSiteURLIsThePrimarys(t *testing.T) {
	ns := engine.NetworkState{On: true, URL: "https://nearhost.lab.dev:9444"}
	sites := []proxy.Site{
		{Project: "shop", Port: 4000, Hosts: []string{"mail.shop.test", "mail-shop.lab.dev"}},
		{Project: "shop", Port: 3000, Hosts: []string{"shop.test", "shop.lab.dev"}},
	}
	p := config.Project{Name: "shop", Alias: "shop.test", Routes: []config.Route{
		{Port: 3000, Role: config.RoleWeb}, {Port: 4000, Role: config.RoleWeb, Hosts: []string{"mail.shop.test"}},
	}}
	url := networkSiteURLs(ns, func() []proxy.Site { return sites }, 9443)
	if got := url(p); got != "https://shop.lab.dev:9443" {
		t.Errorf("status network URL = %q, want the primary's", got)
	}
	// With no primary site under the domain, it gives none.
	sites[1].Hosts = []string{"shop.test"}
	if got := networkSiteURLs(ns, func() []proxy.Site { return sites }, 9443)(p); got != "" {
		t.Errorf("status network URL = %q, want none", got)
	}
}

// Status reads the sites once, and only while the core serves to the
// network: a core that is not networked does no extra work per project.
func TestNetworkSiteURLsReadSitesOnlyWhenOn(t *testing.T) {
	calls := 0
	sites := func() []proxy.Site {
		calls++
		return []proxy.Site{{Project: "demo", Port: 3000, Hosts: []string{"demo.homelab.ecs.dev"}}}
	}
	url := networkSiteURLs(engine.NetworkState{}, sites, 9443)
	project := func(name string) config.Project {
		return config.Project{Name: name, Routes: []config.Route{{Port: 3000, Role: config.RoleWeb}}}
	}
	for _, p := range []string{"demo", "other", "third"} {
		if got := url(project(p)); got != "" {
			t.Errorf("off: %s = %q", p, got)
		}
	}
	if calls != 0 {
		t.Errorf("off: sites read %d times, want none", calls)
	}
	url = networkSiteURLs(engine.NetworkState{On: true, URL: "https://nearhost.homelab.ecs.dev:9444"}, sites, 9443)
	if got := url(project("demo")); got != "https://demo.homelab.ecs.dev:9443" {
		t.Errorf("on: demo = %q", got)
	}
	url(project("other"))
	url(project("third"))
	if calls != 1 {
		t.Errorf("on: sites read %d times, want once", calls)
	}
}

// A passthrough's site may be named like a project and share its port; it is
// never taken for the project's site.
func TestNetworkSiteURLIgnoresPassthroughSites(t *testing.T) {
	ns := engine.NetworkState{On: true, URL: "https://nearhost.lab.dev:9444"}
	sites := []proxy.Site{{Alias: "passthrough:p1", Project: "web", Port: 5173, Hosts: []string{"p5173-hera.lab.dev"}}}
	if got := networkSiteURL(ns, sites, "web", 5173, 443); got != "" {
		t.Errorf("got %q for a stopped project", got)
	}
}
