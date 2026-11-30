package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/testutil"
)

// serversCore is a core over a config file that holds one remote server and
// a project on it, with ssh as the fake, whose `ssh -G` says what gConfig
// says.
func serversCore(t *testing.T, gConfig string) (*coreOps, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.Config{
		Servers: []config.Server{{Name: "mini", SSHHost: "mini.lan"}},
		Projects: []config.Project{{
			Name: "shop", Alias: "shop", Server: "mini", Path: "/srv/shop",
			Routes: []config.Route{{Port: 3000, Role: config.RoleWeb}},
		}},
	}
	if err := config.Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded := loadSaved(t, path)
	o := &coreOps{
		eng:  engine.New(loaded, engine.Options{RunDir: t.TempDir()}),
		path: path,
		ssh: sshClient{path: testutil.FakeSSH(t), env: []string{
			"FAKE_SSH_LOG=" + filepath.Join(t.TempDir(), "ssh.log"),
			"FAKE_SSH_G_CONFIG=" + gConfig,
		}},
		sshHosts: func() ([]string, error) { return []string{"mini.lan", "vps", "build"}, nil },
	}
	return o, path
}

func savedServerNames(cfg *config.Config) []string {
	var names []string
	for _, s := range cfg.Servers {
		names = append(names, s.Name)
	}
	return names
}

func TestCoreAddsEditsAndRemovesServers(t *testing.T) {
	o, path := serversCore(t, "user dev\nport 2222")

	added, err := o.AddServer(controlServer("build", "build.lan"))
	if err != nil {
		t.Fatal(err)
	}
	if added.Name != "build" || added.User != "dev" || added.Port != 2222 || added.Host != "build.lan" {
		t.Errorf("AddServer = %+v", added)
	}
	if got := savedServerNames(loadSaved(t, path)); !slices.Equal(got, []string{"mini", "build"}) {
		t.Errorf("saved servers = %v", got)
	}
	if _, ok := o.eng.Config().Server("build"); !ok {
		t.Error("the engine did not reload after the add")
	}
	if _, err := o.AddServer(controlServer("build", "x")); codeIs(err) != report.SetupNameTaken {
		t.Errorf("a taken name: %v", err)
	}

	edited, err := o.EditServer("mini", controlServer("studio", "studio.lan"))
	if err != nil {
		t.Fatal(err)
	}
	if edited.Name != "studio" || !slices.Equal(edited.Projects, []string{"shop"}) {
		t.Errorf("EditServer = %+v", edited)
	}
	saved := loadSaved(t, path)
	if p, _ := saved.Project("shop"); p.Server != "studio" {
		t.Errorf("the rename did not reach the project: %+v", p)
	}
	if p, _ := o.eng.Config().Project("shop"); p.Server != "studio" {
		t.Errorf("the engine did not reload after the edit: %+v", p)
	}
	if _, err := o.EditServer("gone", controlServer("x", "x")); codeIs(err) != report.ControlNotFound {
		t.Errorf("editing a missing server: %v", err)
	}
	if _, err := o.EditServer(config.LocalServer, controlServer("x", "x")); codeIs(err) != report.SetupLocalServer {
		t.Errorf("editing local: %v", err)
	}

	got, err := o.ServerSetup("studio")
	if err != nil || got.SSHHost != "studio.lan" || got.Host != "studio.lan" {
		t.Errorf("ServerSetup = %+v, %v", got, err)
	}
	if _, err := o.ServerSetup("gone"); codeIs(err) != report.ControlNotFound {
		t.Errorf("ServerSetup of a missing server: %v", err)
	}

	if err := o.RemoveServer(config.LocalServer); codeIs(err) != report.SetupLocalServer {
		t.Errorf("removing local: %v", err)
	}
	if err := o.RemoveServer("studio"); err != nil {
		t.Fatal(err)
	}
	saved = loadSaved(t, path)
	if _, ok := saved.Project("shop"); ok || !slices.Equal(savedServerNames(saved), []string{"build"}) {
		t.Errorf("after the remove: servers %v, projects %+v", savedServerNames(saved), saved.Projects)
	}
	if _, ok := o.eng.Config().Project("shop"); ok {
		t.Error("the engine did not reload after the remove")
	}
	if err := o.RemoveServer("studio"); codeIs(err) != report.ControlNotFound {
		t.Errorf("removing twice: %v", err)
	}
}

func TestSSHHostsLeavesOutConfigured(t *testing.T) {
	o, _ := serversCore(t, "user dev\nport 2222\nhostname vps.example")
	hosts, err := o.SSHHosts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var aliases []string
	for _, h := range hosts {
		aliases = append(aliases, h.Alias)
		if h.Host != "vps.example" || h.User != "dev" || h.Port != 2222 {
			t.Errorf("%+v is not what ssh -G says", h)
		}
	}
	if !slices.Equal(aliases, []string{"vps", "build"}) {
		t.Errorf("aliases = %v, want the hosts that are not servers", aliases)
	}
}

func TestCheckServerNamesWhySSHRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		env  string
		want report.Code
	}{
		"login refused": {"FAKE_SSH_AUTH_FAIL=1", report.SSHAuthFailed},
		"unknown key":   {"FAKE_SSH_HOSTKEY_FAIL=1", report.SSHHostKeyUnknown},
	} {
		o, _ := serversCore(t, "")
		o.ssh.env = append(o.ssh.env, tc.env)
		err := o.CheckServer(context.Background(), "mini.lan")
		if got := codeIs(err); got != tc.want {
			t.Errorf("%s: CheckServer = %v (%q), want %q", name, err, got, tc.want)
		}
	}
}

func TestCheckServerPassesWhenSSHLogsIn(t *testing.T) {
	o, _ := serversCore(t, "")
	o.ssh = sshOnlySFTP(t, o.ssh)
	if err := o.CheckServer(context.Background(), "mini.lan"); err != nil {
		t.Errorf("CheckServer = %v", err)
	}
	if err := o.CheckServer(context.Background(), "-oProxyCommand=x"); codeIs(err) != report.SetupInvalid {
		t.Errorf("an option as the host: %v", err)
	}
}

func sshOnlySFTP(t *testing.T, c sshClient) sshClient {
	t.Helper()
	home := t.TempDir()
	c.env = append(slices.Clone(c.env), "FAKE_SSH_SFTP_SERVER="+testutil.SFTPServer(t), "FAKE_SSH_SFTP_HOME="+home)
	return c
}

func codeIs(err error) report.Code {
	if m, ok := report.As(err); ok {
		return m.Code
	}
	return ""
}

func controlServer(name, host string) control.ServerBody {
	return control.ServerBody{Name: name, SSHHost: host}
}

func TestCheckServerThatNeverAnswersIsUnreachable(t *testing.T) {
	o, _ := serversCore(t, "")
	o.ssh.env = append(o.ssh.env, "FAKE_SSH_HANG=1")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := o.CheckServer(ctx, "mini.lan")
	if got := codeIs(err); got != report.SSHUnreachable {
		t.Errorf("CheckServer = %v (%q), want %q", err, got, report.SSHUnreachable)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	if err := o.CheckServer(ctx, "mini.lan"); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled request = %v, want a cancellation", err)
	}
}

func TestChangedHostKeyFixIsToRemoveTheOldEntry(t *testing.T) {
	err := sshFailureFor("box", "box", "check again", errors.New("REMOTE HOST IDENTIFICATION HAS CHANGED"))
	m := messageIn(t, err)
	if m.Code != report.SSHHostKeyChanged {
		t.Fatalf("code %q", m.Code)
	}
	if len(m.Fix) < 1 || m.Fix[0].Command != "ssh-keygen -R box" {
		t.Errorf("fix = %+v", m.Fix)
	}
}

func TestKnownHostsEntryIsNamedAsSSHStoresIt(t *testing.T) {
	changed := errors.New("REMOTE HOST IDENTIFICATION HAS CHANGED")
	entry := func(err error) string {
		m := messageIn(t, err)
		if len(m.Fix) == 0 {
			return ""
		}
		return m.Fix[0].Command
	}
	if got := entry(sshFailureFor("ssh://dev@build.lan:2222", setup.ParseSSHConfig("", "ssh://dev@build.lan:2222").KnownHostsEntry(), "check again", changed)); got != "ssh-keygen -R [build.lan]:2222" {
		t.Errorf("with user and port: %q", got)
	}
	if got := entry(sshFailureFor("box", setup.ParseSSHConfig("", "box").KnownHostsEntry(), "check again", changed)); got != "ssh-keygen -R box" {
		t.Errorf("plain: %q", got)
	}
	c := sshClient{path: testutil.FakeSSH(t), env: []string{"FAKE_SSH_G_CONFIG=hostname build.lan\nport 22"}}
	if got := c.knownHostsEntryOf(context.Background(), "build-box"); got != "build.lan" {
		t.Errorf("alias: %q", got)
	}
	c.env = []string{"FAKE_SSH_G_CONFIG=hostname build.lan\nport 2200\nhostkeyalias vault"}
	if got := c.knownHostsEntryOf(context.Background(), "build-box"); got != "vault" { // ssh stores a key alias bare, whatever the port
		t.Errorf("key alias: %q", got)
	}
}

func TestCheckServerGivesAURIHostToSSHUnchanged(t *testing.T) {
	o, _ := serversCore(t, "")
	o.ssh = sshOnlySFTP(t, o.ssh)
	log := filepath.Join(t.TempDir(), "uri.log")
	o.ssh.env = append(o.ssh.env, "FAKE_SSH_LOG="+log)
	if err := o.CheckServer(context.Background(), "ssh://dev@build.lan:2222"); err != nil {
		t.Fatalf("CheckServer = %v", err)
	}
	b, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(b), "ssh://dev@build.lan:2222") {
		t.Errorf("ssh was not given the URI as it was: %q, %v", b, err)
	}
}
