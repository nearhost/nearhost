package setup

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
)

func web(port int, hosts ...string) []config.Route {
	return []config.Route{{Port: port, Role: config.RoleWeb, Hosts: hosts}}
}

// projectsCfg has two enabled projects on this machine, a and b.
func projectsCfg() *config.Config {
	return &config.Config{Projects: []config.Project{
		{Name: "a", Server: config.LocalServer, Path: "/a", Alias: "a.test", Enabled: true, Routes: web(3000)},
		{Name: "b", Server: config.LocalServer, Path: "/b", Alias: "b.test", Enabled: true, Routes: web(3001, "api.b.test")},
	}}
}

// An edit that renames a project of a pair the config already had is saved;
// one that brings in a new host under the other project's pattern is not.
func TestEditKeepsAPairTheConfigHad(t *testing.T) {
	cfg := &config.Config{Projects: []config.Project{
		{Name: "a", Alias: "myapp.test", Enabled: true, Routes: web(80, "*.myapp.test")},
		{Name: "b", Alias: "b.test", Enabled: true, Routes: web(81, "api.myapp.test")},
	}}
	before := append([]config.Project(nil), cfg.Projects...)
	renamed := cfg.Projects[1]
	renamed.Name = "b2"
	cfg.Projects[1] = renamed
	if err := HostClash(cfg, renamed, before...); err != nil {
		t.Errorf("renaming b: %v", err)
	}
	grown := renamed
	grown.Routes = web(81, "api.myapp.test", "www.myapp.test")
	cfg.Projects[1] = grown
	if err := HostClash(cfg, grown, before...); err == nil || !strings.Contains(err.Error(), `host www.myapp.test of project "b2" falls under *.myapp.test`) {
		t.Errorf("adding www.myapp.test: %v", err)
	}
}

func TestSaveProjectAdds(t *testing.T) {
	cfg := projectsCfg()
	p := config.Project{Name: "c", Server: config.LocalServer, Path: "/c", Alias: "c.test", Enabled: true, Routes: web(3002)}
	if err := SaveProject(cfg, p, ""); err != nil {
		t.Fatal(err)
	}
	if got, ok := cfg.Project("c"); !ok || !reflect.DeepEqual(*got, p) {
		t.Errorf("saved %+v", got)
	}
}

func TestSaveProjectRefusesTakenNamesAndClashes(t *testing.T) {
	for _, c := range []struct {
		name string
		p    config.Project
		code report.Code
		text string
	}{
		{"name", config.Project{Name: "a", Server: config.LocalServer, Path: "/c", Alias: "c.test", Enabled: true, Routes: web(3002)},
			report.SetupNameTaken, `a project called "a" already exists`},
		{"alias", config.Project{Name: "c", Server: config.LocalServer, Path: "/c", Alias: "a.test", Enabled: true, Routes: web(3002)},
			report.SetupNameTaken, `alias a.test is already used by project "a"`},
		{"bad alias", config.Project{Name: "c", Server: config.LocalServer, Path: "/c", Alias: "no spaces.test", Enabled: true, Routes: web(3002)},
			report.SetupInvalid, ""},
		{"host", config.Project{Name: "c", Server: config.LocalServer, Path: "/c", Alias: "c.test", Enabled: true, Routes: web(3002, "api.b.test")},
			report.SetupHostClash, `api.b.test`},
	} {
		cfg := projectsCfg()
		err := SaveProject(cfg, c.p, "")
		if codeOf(err) != c.code || !strings.Contains(err.Error(), c.text) {
			t.Errorf("%s: %v (%s)", c.name, err, codeOf(err))
		}
		if len(cfg.Projects) != 2 {
			t.Errorf("%s: saved anyway", c.name)
		}
	}
	// A disabled project serves nothing, so takes no host.
	cfg := projectsCfg()
	off := config.Project{Name: "c", Server: config.LocalServer, Path: "/c", Alias: "c.test", Routes: web(3002, "api.b.test")}
	if err := SaveProject(cfg, off, ""); err != nil {
		t.Errorf("a disabled project: %v", err)
	}
}

func TestSaveProjectRefusesALoopbackPortTaken(t *testing.T) {
	loop := []config.Route{{Port: 3000, Role: config.RoleWeb}, {Port: 5173, Role: config.RoleLoopback}}
	cfg := &config.Config{
		Servers:  []config.Server{{Name: "mini", SSHHost: "mini.lan"}},
		Projects: []config.Project{{Name: "a", Server: "mini", Path: "/a", Alias: "a.test", Enabled: true, Routes: loop}},
	}
	err := SaveProject(cfg, config.Project{Name: "c", Server: "mini", Path: "/c", Alias: "c.test", Enabled: true, Routes: loop}, "")
	var clash *LoopbackClashError
	if codeOf(err) != report.SetupPortClash || !errors.As(err, &clash) || clash.Port != 5173 || clash.Other != "a" ||
		!strings.Contains(err.Error(), "set this route to ignore") {
		t.Errorf("a loopback port taken: %v", err)
	}
	// The project itself, being edited, takes nothing from itself.
	edited := cfg.Projects[0]
	edited.Path = "/a2"
	if err := SaveProject(cfg, edited, "a"); err != nil {
		t.Errorf("editing a: %v", err)
	}
}

func TestSaveProjectEditsByTheOldName(t *testing.T) {
	cfg := projectsCfg()
	p := cfg.Projects[0]
	p.Name, p.Alias = "a2", "a2.test"
	if err := SaveProject(cfg, p, "a"); err != nil {
		t.Fatal(err)
	}
	if _, ok := cfg.Project("a"); ok {
		t.Error("the old name stayed")
	}
	if got, ok := cfg.Project("a2"); !ok || got.Alias != "a2.test" || cfg.Projects[0].Name != "a2" {
		t.Errorf("renamed: %+v", cfg.Projects)
	}
	// Its own name and alias are no clash.
	same := cfg.Projects[0]
	same.Path = "/elsewhere"
	if err := SaveProject(cfg, same, "a2"); err != nil {
		t.Errorf("saving a2 as it is: %v", err)
	}
	// Another's is.
	taken := cfg.Projects[0]
	taken.Name = "b"
	if err := SaveProject(cfg, taken, "a2"); codeOf(err) != report.SetupNameTaken {
		t.Errorf("renaming to b: %v", err)
	}
	clash := cfg.Projects[0]
	clash.Routes = web(3000, "api.b.test")
	err := SaveProject(cfg, clash, "a2")
	if codeOf(err) != report.SetupHostClash || !strings.Contains(err.Error(), `"b"`) {
		t.Errorf("a host clash names the other project: %v", err)
	}
}

func TestSaveProjectOfAProjectGoneIsNotFound(t *testing.T) {
	cfg := projectsCfg()
	p := config.Project{Name: "gone", Server: config.LocalServer, Path: "/g", Alias: "gone.test", Enabled: true, Routes: web(3009)}
	err := SaveProject(cfg, p, "gone")
	if codeOf(err) != report.ControlNotFound || err.Error() != "gone is no longer in the config" {
		t.Errorf("editing a project gone: %v", err)
	}
	if _, ok := cfg.Project("gone"); ok {
		t.Error("the project came back")
	}
}

func TestRemoveProject(t *testing.T) {
	cfg := projectsCfg()
	if err := RemoveProject(cfg, "a"); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Projects) != 1 || cfg.Projects[0].Name != "b" {
		t.Errorf("after removing a: %+v", cfg.Projects)
	}
	if err := RemoveProject(cfg, "a"); codeOf(err) != report.ControlNotFound {
		t.Errorf("removing a twice: %v", err)
	}
}

func TestUnapprovedIsWhatApproveLacks(t *testing.T) {
	items := []nearhostrc.Item{
		{Port: 8220, Host: "App.Example.com", Why: nearhostrc.WhyRealDomain},
		{Port: 5173, Option: nearhostrc.OptionLoopback},
	}
	got := Unapproved(items, []string{"host/8220/app.example.com", "something-else"})
	if len(got) != 1 || got[0].Option != nearhostrc.OptionLoopback {
		t.Errorf("Unapproved = %+v", got)
	}
	if got := Unapproved(items, []string{"host/8220/app.example.com", "loopback/5173"}); len(got) != 0 {
		t.Errorf("all approved: %+v", got)
	}
}

func TestConfigRoutesIsTheFormsRoutes(t *testing.T) {
	in := []control.SetupRoute{
		{Port: 3000, Role: config.RoleWeb, Label: "app", Hosts: []string{}},
		{Port: 5173, Role: config.RoleWeb, Hosts: []string{"vite.app.test"}},
	}
	want := []config.Route{
		{Port: 3000, Role: config.RoleWeb, Label: "app"},
		{Port: 5173, Role: config.RoleWeb, Hosts: []string{"vite.app.test"}},
	}
	if got := ConfigRoutes(in); !reflect.DeepEqual(got, want) {
		t.Errorf("ConfigRoutes = %+v", got)
	}
	if got := SetupRoutes(ConfigRoutes(in)); !reflect.DeepEqual(got, in) {
		t.Errorf("round trip = %+v", got)
	}
}

// An edit keeps the project enabled or disabled as it is, whatever p says:
// starting and stopping it change that, not the form. A new project is as
// p says.
func TestSaveProjectEditKeepsEnabledAndServer(t *testing.T) {
	cfg := projectsCfg()
	p := cfg.Projects[0]
	p.Enabled = false
	if err := SaveProject(cfg, p, "a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.Project("a"); !got.Enabled {
		t.Error("the edit disabled a")
	}
	cfg.Projects[0].Enabled = false // stopped while the form was open
	p.Enabled = true
	if err := SaveProject(cfg, p, "a"); err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.Project("a"); got.Enabled {
		t.Error("the edit enabled a")
	}
	moved := cfg.Projects[0]
	moved.Server = "mini"
	if err := SaveProject(cfg, moved, "a"); codeOf(err) != report.SetupInvalid || !strings.Contains(err.Error(), "another server") {
		t.Errorf("moving a to another server: %v", err)
	}
	off := config.Project{Name: "c", Server: config.LocalServer, Path: "/c", Alias: "c.test", Routes: web(3002)}
	if err := SaveProject(cfg, off, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := cfg.Project("c"); got.Enabled {
		t.Error("a new project saved disabled came out enabled")
	}
}
