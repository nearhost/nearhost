package cli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/tui"
)

// projectsCore is setupCore with an engine over its config, which saves
// apply to, and a folder app in its home with rc as its .nearhostrc ("" for
// none).
func projectsCore(t *testing.T, rc string) (o *coreOps, dir string) {
	t.Helper()
	o, home, _, _ := setupCore(t)
	o.eng = engine.New(loadSaved(t, o.path), engine.Options{RunDir: t.TempDir()})
	dir = filepath.Join(home, "app")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if rc != "" {
		if err := os.WriteFile(filepath.Join(dir, ".nearhostrc"), []byte(rc), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return o, dir
}

// appBody is a body that saves the folder dir as the project app.
func appBody(dir string) control.ProjectBody {
	return control.ProjectBody{
		Name: "app", Server: config.LocalServer, Path: dir, Alias: "app.test", Enabled: true,
		Routes: []control.SetupRoute{{Port: 3000, Role: config.RoleWeb, Hosts: []string{}}},
	}
}

func TestCoreSaveProjectAddsIt(t *testing.T) {
	o, dir := projectsCore(t, "")
	got, err := o.AddProject(context.Background(), appBody(dir))
	if err != nil {
		t.Fatal(err)
	}
	want := control.ProjectSetup{
		Name: "app", Server: config.LocalServer, Path: dir, Alias: "app.test", Enabled: true,
		Routes: []control.SetupRoute{{Port: 3000, Role: config.RoleWeb, Hosts: []string{}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("AddProject = %+v", got)
	}
	if p, ok := loadSaved(t, o.path).Project("app"); !ok || p.Path != dir || !p.Enabled {
		t.Errorf("saved %+v", p)
	}
	if _, ok := o.eng.Config().Project("app"); !ok {
		t.Error("the engine did not reload after the add")
	}
	if again, err := o.ProjectSetup("app"); err != nil || !reflect.DeepEqual(again, want) {
		t.Errorf("ProjectSetup = %+v, %v", again, err)
	}
	if _, err := o.ProjectSetup("gone"); codeIs(err) != report.ControlNotFound {
		t.Errorf("ProjectSetup of a project not there: %v", err)
	}
	if _, err := o.AddProject(context.Background(), appBody(dir)); codeIs(err) != report.SetupNameTaken {
		t.Errorf("adding it twice: %v", err)
	}
}

// What the folder's .nearhostrc asks for must be approved by key: the core
// reads the file itself, and records the snapshot it read.
func TestCoreSaveProjectNeedsApproval(t *testing.T) {
	rc := "version: 1\nroutes:\n  - port: 8220\n    hosts: [app.example.com]\n"
	o, dir := projectsCore(t, rc)
	body := appBody(dir)
	body.Routes = []control.SetupRoute{{Port: 8220, Role: config.RoleWeb, Hosts: []string{"app.example.com"}}}

	_, err := o.AddProject(context.Background(), body)
	m, ok := report.As(err)
	if !ok || m.Code != report.SetupNeedsApproval {
		t.Fatalf("unapproved: %v", err)
	}
	items, _ := m.Data["approvals"].([]control.ApprovalItem)
	if len(items) != 1 || items[0].Key != "host/8220/app.example.com" || items[0].PublicAddress != "203.0.113.7" {
		t.Errorf("approvals = %+v", m.Data["approvals"])
	}
	if _, ok := loadSaved(t, o.path).Project("app"); ok {
		t.Fatal("saved without the approval")
	}

	body.Approve = []string{"host/8220/app.example.com"}
	if _, err := o.AddProject(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	p, _ := loadSaved(t, o.path).Project("app")
	if p.Nearhostrc == nil || p.Nearhostrc.SHA256 == "" || len(p.Nearhostrc.Routes) != 1 || p.Nearhostrc.Routes[0].Hosts[0] != "app.example.com" {
		t.Errorf("snapshot = %+v", p.Nearhostrc)
	}
}

// A host typed in the app is a host to approve too: the core cannot tell it
// from one a .nearhostrc gave.
func TestCoreSaveProjectAsksAboutTypedHostsAndAlias(t *testing.T) {
	o, dir := projectsCore(t, "")
	body := appBody(dir)
	body.Alias = "app.example.com"
	_, err := o.AddProject(context.Background(), body)
	m, ok := report.As(err)
	if !ok || m.Code != report.SetupNeedsApproval {
		t.Fatalf("a real domain as the alias: %v", err)
	}
	body.Approve = []string{"host/3000/app.example.com"}
	if _, err := o.AddProject(context.Background(), body); err != nil {
		t.Fatal(err)
	}
}

func TestCoreEditProjectRenamesAndKeepsWhatItHad(t *testing.T) {
	rc := "version: 1\nroutes:\n  - port: 8220\n    hosts: [app.example.com]\n"
	o, dir := projectsCore(t, rc)
	body := appBody(dir)
	body.Routes = []control.SetupRoute{{Port: 8220, Role: config.RoleWeb, Hosts: []string{"app.example.com"}}}
	body.Approve = []string{"host/8220/app.example.com"}
	if _, err := o.AddProject(context.Background(), body); err != nil {
		t.Fatal(err)
	}

	// The host was approved before, so the edit asks nothing again.
	body.Name, body.Alias, body.Approve = "shop", "shop.test", nil
	got, err := o.EditProject(context.Background(), "app", body)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "shop" || got.Alias != "shop.test" {
		t.Errorf("EditProject = %+v", got)
	}
	saved := loadSaved(t, o.path)
	if _, ok := saved.Project("app"); ok {
		t.Error("the old name stayed")
	}
	if p, ok := saved.Project("shop"); !ok || p.Nearhostrc == nil {
		t.Errorf("renamed: %+v", p)
	}
	if _, ok := o.eng.Config().Project("shop"); !ok {
		t.Error("the engine did not reload after the edit")
	}

	// An edit keeps Enabled as it is: starting and stopping change it, and
	// the body's word would undo one made while the form was open.
	body.Enabled = false
	if got, err := o.EditProject(context.Background(), "shop", body); err != nil || !got.Enabled {
		t.Errorf("an edit saying disabled: %+v, %v", got, err)
	}
	if err := o.edit(func(cfg *config.Config) error {
		cfg.Projects[0].Enabled = false // stopped meanwhile
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	body.Enabled = true
	if got, err := o.EditProject(context.Background(), "shop", body); err != nil || got.Enabled {
		t.Errorf("an edit saying enabled: %+v, %v", got, err)
	}
	if p, _ := loadSaved(t, o.path).Project("shop"); p.Enabled {
		t.Error("the edit started the project")
	}

	// It stays on its server.
	body.Server = "mini"
	if _, err := o.EditProject(context.Background(), "shop", body); codeIs(err) != report.SetupInvalid || !strings.Contains(err.Error(), "another server") {
		t.Errorf("moving to mini: %v", err)
	}
}

// A project on this machine saved outside home, as `nearhost add` allows,
// can be detected for an edit and edited in place; pointing it at another
// folder outside home is still refused, as adding one is.
func TestCoreEditKeepsASavedFolderOutsideHome(t *testing.T) {
	o, _ := projectsCore(t, "")
	outside := t.TempDir() // not under the core's home
	if err := os.WriteFile(filepath.Join(outside, ".nearhostrc"), []byte("version: 1\nroutes:\n  - port: 3000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := o.edit(func(cfg *config.Config) error {
		cfg.Projects = append(cfg.Projects, config.Project{Name: "app", Server: config.LocalServer, Path: outside, Alias: "app.test", Enabled: true,
			Routes: []config.Route{{Port: 3000, Role: config.RoleWeb}}})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	d, err := o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: outside, Project: "app"})
	if err != nil || d.Path != outside || !d.Nearhostrc.Found {
		t.Fatalf("Detect for the edit: %+v, %v", d, err)
	}
	if _, err := o.Detect(context.Background(), control.DetectBody{Server: config.LocalServer, Path: outside}); codeIs(err) != report.SetupFolderOutsideHome {
		t.Errorf("Detect for a new project there: %v", err)
	}

	body := appBody(outside)
	body.Name, body.Alias = "renamed", "renamed.test"
	got, err := o.EditProject(context.Background(), "app", body)
	if err != nil || got.Name != "renamed" || got.Path != outside || got.Alias != "renamed.test" {
		t.Fatalf("EditProject = %+v, %v", got, err)
	}
	if p, _ := loadSaved(t, o.path).Project("renamed"); p.Nearhostrc == nil {
		t.Errorf("the snapshot was not read: %+v", p)
	}

	elsewhere := t.TempDir()
	body.Path = elsewhere
	if _, err := o.EditProject(context.Background(), "renamed", body); codeIs(err) != report.SetupFolderOutsideHome {
		t.Errorf("moving it to another folder outside home: %v", err)
	}
	if _, err := o.AddProject(context.Background(), appBody(outside)); codeIs(err) != report.SetupFolderOutsideHome {
		t.Errorf("adding a new project at the folder: %v", err)
	}
}

func TestCoreEditProjectHostClashNamesTheOther(t *testing.T) {
	o, dir := projectsCore(t, "")
	if _, err := o.AddProject(context.Background(), appBody(dir)); err != nil {
		t.Fatal(err)
	}
	other := appBody(dir)
	other.Name, other.Alias = "other", "other.test"
	other.Routes = []control.SetupRoute{{Port: 3001, Role: config.RoleWeb, Hosts: []string{"api.app.test"}}}
	if _, err := o.AddProject(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	body := appBody(dir)
	body.Routes = []control.SetupRoute{{Port: 3000, Role: config.RoleWeb, Hosts: []string{"api.app.test"}}}
	_, err := o.EditProject(context.Background(), "app", body)
	if codeIs(err) != report.SetupHostClash || !strings.Contains(err.Error(), `"other"`) {
		t.Errorf("a host clash: %v", err)
	}
}

func TestCoreEditOrRemoveAProjectGoneIsNotFound(t *testing.T) {
	o, dir := projectsCore(t, "")
	if _, err := o.EditProject(context.Background(), "app", appBody(dir)); codeIs(err) != report.ControlNotFound {
		t.Errorf("editing a project not there: %v", err)
	}
	if _, ok := loadSaved(t, o.path).Project("app"); ok {
		t.Error("the edit added the project")
	}
	if err := o.RemoveProject("app"); codeIs(err) != report.ControlNotFound {
		t.Errorf("removing a project not there: %v", err)
	}
	if _, err := o.AddProject(context.Background(), appBody(dir)); err != nil {
		t.Fatal(err)
	}
	if err := o.RemoveProject("app"); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadSaved(t, o.path).Project("app"); ok {
		t.Error("the project stayed")
	}
	if _, ok := o.eng.Config().Project("app"); ok {
		t.Error("the engine did not reload after the remove")
	}
}

// A save with proposal accepts the agent's proposal under the saved name. A
// proposal no longer waiting leaves the save standing, with a warning.
func TestCoreSaveProjectAcceptsTheProposal(t *testing.T) {
	o, dir := projectsCore(t, "")
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run")}
	a, note := serveAgents(fakeAgents(home), &opts, nil, o.path, 443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	a.review(reviewer{&tui.Proposals{}})
	o.agents = a
	sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
	status, out := postJSON(t, sock, "/v1/proposals", `{"path": "/srv/app", "name": "app"}`)
	if status != 202 {
		t.Fatalf("propose: %d %v", status, out)
	}
	id := out["id"].(string)

	body := appBody(dir)
	body.Name, body.Alias, body.Proposal = "storefront", "storefront.test", id
	got, err := o.AddProject(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Warnings) != 0 {
		t.Errorf("warnings %v", got.Warnings)
	}
	if out := getJSON(t, sock, "/v1/proposals/"+id); out["state"] != "accepted" || out["project"].(map[string]any)["name"] != "storefront" {
		t.Errorf("the proposal: %v", out)
	}

	// Answered already: the save stands, and says so.
	body.Name, body.Alias = "second", "second.test"
	got, err = o.AddProject(context.Background(), body)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Warnings) != 1 || got.Warnings[0].Code != report.SetupProposalEnded || !strings.Contains(got.Warnings[0].Title, "no longer waiting") {
		t.Errorf("warnings %+v", got.Warnings)
	}
	if _, ok := loadSaved(t, o.path).Project("second"); !ok {
		t.Error("the save did not stand")
	}

	// Unknown: the same.
	body.Name, body.Alias, body.Proposal = "third", "third.test", "nope"
	got, err = o.AddProject(context.Background(), body)
	if err != nil || len(got.Warnings) != 1 || got.Warnings[0].Code != report.SetupProposalEnded {
		t.Errorf("an unknown proposal: %+v, %v", got, err)
	}
}

// Two saves racing both land, or one is refused with a problem: never a
// write lost.
func TestCoreSaveProjectRacesLoseNothing(t *testing.T) {
	o, dir := projectsCore(t, "")
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Go(func() {
			body := appBody(dir)
			body.Name = "app" + string(rune('a'+i))
			body.Alias = body.Name + ".test"
			body.Routes[0].Port = 3000 + i
			_, errs[i] = o.AddProject(context.Background(), body)
		})
	}
	wg.Wait()
	saved := loadSaved(t, o.path)
	for i, err := range errs {
		name := "app" + string(rune('a'+i))
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if _, ok := saved.Project(name); !ok {
			t.Errorf("%s was lost", name)
		}
	}

	// Two renames of one project: one lands, the other finds it gone.
	if _, err := o.AddProject(context.Background(), appBody(dir)); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"left", "right"} {
		wg.Go(func() {
			body := appBody(dir)
			body.Name, body.Alias = to, to+".test"
			_, err := o.EditProject(context.Background(), "app", body)
			if err != nil && codeIs(err) != report.ControlNotFound {
				t.Errorf("renaming to %s: %v", to, err)
			}
		})
	}
	wg.Wait()
	saved = loadSaved(t, o.path)
	_, left := saved.Project("left")
	_, right := saved.Project("right")
	if _, app := saved.Project("app"); app || left == right {
		t.Errorf("after two renames: app %v, left %v, right %v", app, left, right)
	}
}

// On a core that is not networked, a project whose alias needs the hosts
// file still saves, and its state says to update the file from a terminal.
func TestCoreSaveProjectThatNeedsTheHostsFile(t *testing.T) {
	o, dir := projectsCore(t, "")
	httpsPort, httpPort := testutil.ProxyPorts(t)
	eng := engine.New(loadSaved(t, o.path), engine.Options{
		RunDir: testutil.TempDir(t, "nh-run-"), StorageRoot: testutil.TempDir(t, "nh-caddy-"),
		HTTPSPort: httpsPort, HTTPPort: httpPort, WebPort: testutil.ProxyPort(t),
		EnsureHosts: func(context.Context, []string) error { return errHostsNeedTerminal },
	})
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Shutdown(context.Background()) })
	o.eng = eng
	body := appBody(dir)
	body.Routes[0].Port = testutil.Upstream(t, "web")
	if _, err := o.AddProject(context.Background(), body); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		p := eng.Status("app").Problem
		if p != nil && p.Code == report.HostsNeedsUpdate {
			found := false
			for _, s := range p.Fix {
				found = found || s.Command == "nearhost hosts update"
			}
			if !found {
				t.Errorf("steps %+v", p.Fix)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("status %+v", eng.Status("app"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
