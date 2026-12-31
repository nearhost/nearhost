package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/discovery"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/hosts"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/testutil"
)

// noRemote is an add backend for tests that must stay on this machine.
func noRemote(t *testing.T) addBackend {
	return addBackend{openRemote: func(context.Context, config.Server, string) (discovery.FileReader, string, func() error, error) {
		t.Error("a local add opened a remote session")
		return nil, "", nil, errors.New("unexpected")
	}}
}

func TestAddDiscoversLocalProjectAndSavesConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	dir := fixture(t, "sail-custom")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", dir, "--name", "myapp", "--web", "8080")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	p, ok := loadSaved(t, cfgPath).Project("myapp")
	if !ok || p.Server != config.LocalServer || p.Alias != "myapp.test" || p.Path != dir || !p.Enabled {
		t.Fatalf("project = %+v", p)
	}
	if web, ok := p.WebRoute(); !ok || web.Port != 8080 {
		t.Fatalf("web route = %+v %v", web, ok)
	}
	want := "No preset registries are trusted. To use the official presets: nearhost preset registry add nearhost/presets\n" +
		"\n" +
		"Routes found for myapp (local:" + dir + "):\n" +
		"  PORT  ROLE    LABEL\n" +
		"  3307  ignore  forward-db (FORWARD_DB_PORT)\n" +
		"  5174  ignore  vite (VITE_PORT)\n" +
		"  8080  web     app (APP_PORT)\n" +
		"\n" +
		"Added myapp on local at https://myapp.test\n" +
		"Start it with `nearhost up`.\n"
	if out != want {
		t.Fatalf("add printed:\n%s\nwant:\n%s", out, want)
	}
}

func TestAddDefaultsToTheCurrentDirectoryAndItsName(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	dir := fixture(t, "sail-custom")
	t.Chdir(dir)
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", "--disabled", "--web", "8080")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	p, ok := loadSaved(t, cfgPath).Project("sail-custom")
	if !ok || p.Alias != "sail-custom.test" || p.Enabled {
		t.Fatalf("project = %+v %v", p, ok)
	}
	if got, _ := filepath.EvalSymlinks(p.Path); got != dir {
		t.Fatalf("path = %q, want %q", p.Path, dir)
	}
	wantContains(t, out, "Added sail-custom on local at https://sail-custom.test", "Start it with `nearhost up sail-custom`.")
}

func TestAddWebFlagOverridesPick(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "lit", "--web", "9000")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	p, _ := loadSaved(t, cfgPath).Project("lit")
	webs := 0
	for _, r := range p.Routes {
		if r.Role == config.RoleWeb {
			webs++
		}
	}
	if web, _ := p.WebRoute(); web.Port != 9000 || webs != 1 {
		t.Fatalf("expected 9000 as the only web route, got %+v", p.Routes)
	}
	wantContains(t, out, "  8080  ignore  app (APP_PORT)\n", "  9000  web     web (--web)\n")

	out, err = execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "bad", "--web", "70000")
	if err == nil || !strings.Contains(err.Error(), "--web") {
		t.Fatalf("expected --web 70000 to be refused, got %v\n%s", err, out)
	}
}

func TestAddFailsWhenNoWebPortCanBePicked(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "empty"), "--name", "nothing")
	if err == nil || !strings.Contains(errText(err), "--web <port>") || !strings.Contains(errText(err), "nothing was saved") {
		t.Fatalf("expected guidance about --web, got %v\n%s", err, out)
	}
	wantContains(t, out, "No ports found")
	if _, statErr := os.Stat(cfgPath); statErr == nil {
		t.Fatal("config must not be written on failure")
	}
}

func TestAddLocalPathMustBeADirectory(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	missing := filepath.Join(t.TempDir(), "nope")
	if _, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", missing); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("expected an error naming the missing path, got %v", err)
	}
	file := filepath.Join(fixture(t, "sail-custom"), "artisan")
	if _, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", file); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected a not-a-directory error, got %v", err)
	}
	if _, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", "a", "b"); err == nil {
		t.Fatal("add must reject a second path")
	}
}

// existing is a config with one remote server and one enabled local project
// that forwards loopback port 5174 (as the sail-custom fixture does).
func existing(t *testing.T) (path string, before []byte) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, path, &config.Config{
		Servers: []config.Server{{Name: "mini", SSHHost: "mini.lan"}},
		Projects: []config.Project{{
			Name: "shop", Server: config.LocalServer, Path: "/srv/shop", Alias: "shop.test", Enabled: true,
			Routes: []config.Route{{Port: 8000, Role: config.RoleWeb}, {Port: 5174, Role: config.RoleLoopback}},
		}},
	})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, before
}

func TestAddUsesEnabledPresets(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	enablePresets(t, cfgPath, "stack", "bundler")
	dir := fixture(t, "sail-custom")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", dir, "--name", "myapp")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	want := "Routes found for myapp (local:" + dir + "):\n" +
		"  PORT  ROLE      LABEL\n" +
		"  1025  ignore    mailpit (FORWARD_MAILPIT_PORT)\n" +
		"  3307  ignore    Database (FORWARD_DB_PORT)\n" +
		"  5174  loopback  Assets (VITE_PORT)\n" +
		"  6379  ignore    redis (FORWARD_REDIS_PORT)\n" +
		"  8025  ignore    mailpit (FORWARD_MAILPIT_DASHBOARD_PORT)\n" +
		"  8080  web       App (APP_PORT)\n" +
		"\n" +
		"Advisory (app-url): APP_URL should be https://myapp.test.\n" +
		"  APP_URL=https://myapp.test\n" +
		"\n" +
		"Added myapp on local at https://myapp.test\n" +
		"Start it with `nearhost up`.\n"
	if out != want {
		t.Fatalf("add printed:\n%s\nwant:\n%s", out, want)
	}
	saved := loadSaved(t, cfgPath)
	if len(saved.Presets) != 2 {
		t.Errorf("adding a project lost the enabled presets: %+v", saved.Presets)
	}
}

// A preset that cannot be used is reported and the project is still added.
func TestAddCarriesOnPastABrokenPreset(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{Presets: []config.PresetRef{{Name: "gone"}}})
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "myapp", "--web", "8080")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, `Warning: preset "gone" is enabled but`, "  8080  web     app (APP_PORT)\n", "Added myapp on local")
}

func TestAddRefusesALoopbackClashAndSavesNothing(t *testing.T) {
	cfgPath, _ := existing(t)
	enablePresets(t, cfgPath, "stack", "bundler")
	before, _ := os.ReadFile(cfgPath)
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "second")
	if err == nil {
		t.Fatalf("add succeeded:\n%s", out)
	}
	for _, want := range []string{"loopback port 5174", `"shop"`, "--disabled"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if after, _ := os.ReadFile(cfgPath); string(after) != string(before) {
		t.Errorf("config changed:\n%s", after)
	}
}

func TestAddRefusesWhatWouldNotValidateAndSavesNothing(t *testing.T) {
	dir := fixture(t, "compose-literal")
	cases := []struct {
		name string
		args []string
		want []string // substrings of the error
	}{
		{"duplicate name", []string{"add", dir, "--name", "shop", "--web", "9000"}, []string{`A project called "shop" already exists.`, "Add this one under another name:", "--name <name>"}},
		{"duplicate alias", []string{"add", dir, "--name", "Shop", "--web", "9000"}, []string{"shop.test", `"shop"`, "--alias"}},
		{"duplicate alias given", []string{"add", dir, "--name", "other", "--alias", "shop.test", "--web", "9000"}, []string{"shop.test", "--alias"}},
		{"invalid alias", []string{"add", dir, "--name", "other", "--alias", "Other.example", "--web", "9000"}, []string{"Other.example", "lowercase domain name"}},
		{"alias is an IP address", []string{"add", dir, "--name", "other", "--alias", "127.0.0.1", "--web", "9000"}, []string{"127.0.0.1", "IP address"}},
		{"unknown server", []string{"add", "/srv/x", "--server", "nas", "--name", "x"}, []string{`Unknown server "nas"`, "servers:"}},
		{"remote without a path", []string{"add", "--server", "mini", "--name", "x"}, []string{"path"}},
		{"remote with a relative path", []string{"add", "code/x", "--server", "mini", "--name", "x"}, []string{"absolute path"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath, before := existing(t)
			out, err := execute(t, newAddCmd(noRemote(t)), append([]string{"--config", cfgPath}, tc.args...)...)
			if err == nil {
				t.Fatalf("add succeeded:\n%s", out)
			}
			for _, want := range tc.want {
				if !strings.Contains(errText(err), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
			if after, _ := os.ReadFile(cfgPath); string(after) != string(before) {
				t.Errorf("config changed:\n%s", after)
			}
		})
	}
}

func TestAddLoopbackClashIsAllowedWhenDisabled(t *testing.T) {
	cfgPath, _ := existing(t)
	enablePresets(t, cfgPath, "stack", "bundler")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "second", "--disabled")
	if err != nil {
		t.Fatalf("add --disabled: %v\n%s", err, out)
	}
	wantContains(t, out, "Advisory (loopback-clash): Port 5174 is also forwarded to this machine by project \"shop\".", "  VITE_PORT=5175\n")
	if p, ok := loadSaved(t, cfgPath).Project("second"); !ok || p.Enabled {
		t.Fatalf("project = %+v %v", p, ok)
	}
}

func TestAddRefusesToTouchAnInvalidConfig(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{Projects: []config.Project{{Name: "broken", Server: "gone", Alias: "broken.test"}}})
	before, _ := os.ReadFile(cfgPath)
	_, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "myapp")
	if err == nil || !strings.Contains(errText(err), cfgPath) || !strings.Contains(errText(err), `unknown server "gone"`) {
		t.Fatalf("expected the config's own error, got %v", err)
	}
	if after, _ := os.ReadFile(cfgPath); string(after) != string(before) {
		t.Fatalf("config changed:\n%s", after)
	}
}

func TestAddRemoteReadsTheProjectThroughTheServerSession(t *testing.T) {
	cfgPath, _ := existing(t)
	var gotServer config.Server
	var gotPath string
	closed := 0
	b := addBackend{openRemote: func(_ context.Context, srv config.Server, projectPath string) (discovery.FileReader, string, func() error, error) {
		gotServer, gotPath = srv, projectPath
		return discovery.DirReader{Root: fixture(t, "compose-literal")}, projectPath, func() error { closed++; return nil }, nil
	}}
	out, err := execute(t, newAddCmd(b), "--config", cfgPath, "add", "/srv/www/blog", "--server", "mini", "--web", "9000")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if gotServer != (config.Server{Name: "mini", SSHHost: "mini.lan"}) || gotPath != "/srv/www/blog" || closed != 1 {
		t.Fatalf("openRemote got %+v %q, closed %d times", gotServer, gotPath, closed)
	}
	p, ok := loadSaved(t, cfgPath).Project("blog")
	if !ok || p.Server != "mini" || p.Path != "/srv/www/blog" || p.Alias != "blog.test" {
		t.Fatalf("project = %+v %v", p, ok)
	}
	wantContains(t, out, "Routes found for blog (mini:/srv/www/blog):", "Added blog on mini at https://blog.test")
}

// sessionReader reads from memory until its session is closed, as an SFTP
// client does.
type sessionReader struct {
	files  map[string]string
	closed bool
}

func (s *sessionReader) ReadFile(name string) ([]byte, error) {
	if s.closed {
		return nil, errors.New("use of closed network connection")
	}
	data, ok := s.files[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return []byte(data), nil
}

func (s *sessionReader) Exists(name string) (bool, error) {
	if s.closed {
		return false, errors.New("use of closed network connection")
	}
	_, ok := s.files[name]
	return ok, nil
}

// An advisory may read a file that discovery never did. The session must
// still be open when it does.
func TestAddRemoteAdvisoryReadsThroughAnOpenSession(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{
		Servers: []config.Server{{Name: "mini", SSHHost: "mini.lan"}},
		Presets: []config.PresetRef{{Name: "marker"}},
	})
	dir := filepath.Join(filepath.Dir(cfgPath), "presets")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "schema: 1\nname: marker\ntitle: Marker\ndetect: 'true'\nadvisories:\n  - {id: marker, when: 'file(\"marker\")', message: The marker is there.}\n"
	if err := os.WriteFile(filepath.Join(dir, "marker.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &sessionReader{files: map[string]string{"marker": "1"}}
	b := addBackend{openRemote: func(context.Context, config.Server, string) (discovery.FileReader, string, func() error, error) {
		return r, "/srv/www/blog", func() error { r.closed = true; return nil }, nil
	}}
	out, err := execute(t, newAddCmd(b), "--config", cfgPath, "add", "/srv/www/blog", "--server", "mini", "--web", "9000")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "Advisory (marker): The marker is there.\n")
	if !r.closed {
		t.Error("the session was left open")
	}
}

func TestAddRemoteFailureSavesNothing(t *testing.T) {
	cfgPath, before := existing(t)
	b := addBackend{openRemote: func(context.Context, config.Server, string) (discovery.FileReader, string, func() error, error) {
		return nil, "", nil, errors.New("ssh mini.lan failed: Permission denied (publickey).")
	}}
	_, err := execute(t, newAddCmd(b), "--config", cfgPath, "add", "/srv/www/blog", "--server", "mini")
	if err == nil || !strings.Contains(err.Error(), "Permission denied (publickey).") {
		t.Fatalf("expected the ssh error, got %v", err)
	}
	if after, _ := os.ReadFile(cfgPath); string(after) != string(before) {
		t.Fatalf("config changed:\n%s", after)
	}
}

// pflag takes a back-quoted word in a flag's usage as the name of its value,
// which turned --disabled into a flag that seemed to want an argument.
func TestAddHelpShowsDisabledAsASwitch(t *testing.T) {
	out, err := execute(t, newAddCmd(noRemote(t)), "add", "--help")
	if err != nil {
		t.Fatal(err)
	}
	wantContains(t, out, "      --disabled        ", "      --web int         ", "      --server string   ")
}

// The hint is a command to copy: a name that is not one plain word is quoted,
// and one that starts with a dash is kept from reading as a flag.
func TestAddQuotesTheProjectNameInTheStartHint(t *testing.T) {
	for name, want := range map[string]string{
		"my app":  "Start it with `nearhost up 'my app'`.\n",
		"it's":    `Start it with ` + "`" + `nearhost up 'it'\''s'` + "`.\n",
		"-x":      "Start it with `nearhost up -- -x`.\n",
		"shop.v2": "Start it with `nearhost up shop.v2`.\n",
	} {
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "compose-literal"), "--name="+name, "--alias", "x.test", "--disabled", "--web", "8080")
		if err != nil {
			t.Fatalf("add %q: %v\n%s", name, err, out)
		}
		if !strings.HasSuffix(out, want) {
			t.Errorf("add %q printed\n%s\nwant it to end with %s", name, out, want)
		}
	}
}

// --web can turn a port that was found as a loopback forward into the web
// route. The advisories are about the routes the project ends up with.
func TestAddAdvisesOnTheRolesAfterTheWebFlag(t *testing.T) {
	cfgPath, _ := existing(t)
	enablePresets(t, cfgPath, "stack", "bundler")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "second", "--web", "5174")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "  5174  web   ")
	if strings.Contains(out, "loopback-clash") {
		t.Errorf("advised on a loopback clash for a port that is the web route:\n%s", out)
	}
}

// The hosts file gets an alias without the blanks around it, so the config
// must hold the same: the proxy serves the alias exactly as configured.
func TestAddTrimsTheAlias(t *testing.T) {
	cfgPath, _ := existing(t)
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "compose-literal"), "--name", "padded", "--alias", " padded.test\t", "--web", "8080")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if p, _ := loadSaved(t, cfgPath).Project("padded"); p.Alias != "padded.test" {
		t.Errorf("saved the alias %q", p.Alias)
	}
	wantContains(t, out, "at https://padded.test\n")

	// Blanks do not hide a duplicate either.
	out, err = execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "compose-literal"), "--name", "again", "--alias", "shop.test ", "--web", "8080")
	if err == nil || !strings.Contains(err.Error(), `already used by project "shop"`) {
		t.Errorf("a padded duplicate alias: %v\n%s", err, out)
	}
}

// A main name typed with --alias is approved by being typed, as --host is, so
// a real domain needs neither a prompt nor a terminal.
func TestAddAliasFlagApprovesRealDomain(t *testing.T) {
	cfgPath, _ := existing(t)
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "compose-literal"), "--name", "real", "--alias", "app.local.x.io", "--web", "8080")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if p, _ := loadSaved(t, cfgPath).Project("real"); p.Alias != "app.local.x.io" {
		t.Errorf("saved the alias %q", p.Alias)
	}
	wantContains(t, out, "at https://app.local.x.io\n")
}

func TestAddRefusesWildcardAlias(t *testing.T) {
	cfgPath, _ := existing(t)
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "compose-literal"), "--name", "wild", "--alias", "*.x.io", "--web", "8080")
	want := `Invalid main name "*.x.io": must be a lowercase domain name, not a wildcard, localhost or an IP address.`
	if m, ok := report.As(err); !ok || m.Code != report.AddBadAlias || m.Title != want {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

// Advice can carry values from the project, such as its .env, and those
// must not reach the terminal as control characters.
func TestAddMakesRenderedAdviceSafeToPrint(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{Presets: []config.PresetRef{{Name: "echo"}}})
	dir := filepath.Join(filepath.Dir(cfgPath), "presets")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := "schema: 1\nname: echo\ntitle: Echo\ndetect: 'true'\nadvisories:\n" +
		"  - {id: echo, when: 'true', message: \"Name is {{ env.NAME }}.\\nSecond line.\", snippet: \"NAME={{ env.NAME }}\\n\\tindented\"}\n"
	if err := os.WriteFile(filepath.Join(dir, "echo.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, ".env"), []byte("NAME=a\x1b[2Jb\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", project, "--name", "echo", "--web", "9000")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if strings.Contains(out, "\x1b") {
		t.Errorf("output carries an escape character: %q", out)
	}
	wantContains(t, out, "Advisory (echo): Name is a[2Jb.\nSecond line.\n  NAME=a[2Jb\n  \tindented\n")
}

// envProject is a project directory holding only the given .env.
func envProject(t *testing.T, env string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(env), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// With no preset and no registry, the port variables in .env are routes.
func TestAddProposesEnvPortsWithoutPresets(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	dir := envProject(t, "APP_PORT=8080\nFORWARD_APP_PORT=8080\nREPORT_LIMIT=50\n")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", dir, "--name", "envapp")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "  8080  web   app (APP_PORT, FORWARD_APP_PORT)\n", "Added envapp on local")
	p, _ := loadSaved(t, cfgPath).Project("envapp")
	if len(p.Routes) != 1 || p.Routes[0].Label != "app (APP_PORT, FORWARD_APP_PORT)" {
		t.Fatalf("routes = %+v", p.Routes)
	}
}

// A project with only a Compose file has no routes until a preset asks for
// its published ports.
func TestAddReadsComposeOnlyThroughAPreset(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "compose-literal"), "--name", "plain", "--no-presets")
	if err == nil || !strings.Contains(errText(err), "--web <port>") {
		t.Fatalf("expected no routes without a preset, got %v\n%s", err, out)
	}
	wantContains(t, out, "No port variables found in the .env files of plain (local:", ").\nIts Compose file is read only when a preset asks for it with compose: ports.\n")
	if strings.Contains(out, "No ports found") {
		t.Errorf("a Compose-only project is not one without ports:\n%s", out)
	}
	enablePresets(t, cfgPath, "compose")
	out, err = execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "compose-literal"), "--name", "plain")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "  8080  web     web\n", "  8443  ignore  api\n", "  9000  ignore  api\n")
}

func TestAddRemoteNamesAProjectUnderTheServerHome(t *testing.T) {
	cfgPath, _ := existing(t)
	var gotPath string
	b := addBackend{openRemote: func(_ context.Context, _ config.Server, projectPath string) (discovery.FileReader, string, func() error, error) {
		gotPath = projectPath
		return discovery.DirReader{Root: fixture(t, "compose-literal")}, "/home/dev/code/blog", func() error { return nil }, nil
	}}
	out, err := execute(t, newAddCmd(b), "--config", cfgPath, "add", "~/code/blog/", "--server", "mini", "--web", "9000")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if gotPath != "~/code/blog" {
		t.Errorf("opened %q", gotPath)
	}
	if p, ok := loadSaved(t, cfgPath).Project("blog"); !ok || p.Path != "/home/dev/code/blog" {
		t.Fatalf("project = %+v %v", p, ok)
	}

	// The home directory itself has no name to give the project.
	_, err = execute(t, newAddCmd(b), "--config", cfgPath, "add", "~", "--server", "mini")
	if m, ok := report.As(err); !ok || m.Code != report.AddBadName || len(m.Fix) != 1 || !strings.Contains(m.Fix[0].Command, "--name <name>") {
		t.Fatalf("expected to be asked for a name, got %v", err)
	}
	// Other relative paths are still refused.
	_, err = execute(t, newAddCmd(b), "--config", cfgPath, "add", "code/blog", "--server", "mini")
	if err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Fatalf("expected a relative path to be refused, got %v", err)
	}
}

// rcProject is a project directory with APP_PORT=8220 in .env and the given
// .nearhostrc.
func rcProject(t *testing.T, rc string) string {
	t.Helper()
	dir := envProject(t, "APP_PORT=8220\n")
	if err := os.WriteFile(filepath.Join(dir, ".nearhostrc"), []byte(rc), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const rcRealDomain = "version: 1\nroutes:\n  - port: ${APP_PORT}\n    hosts: [app.local.dd.io]\n"

// rcBackend is a backend for a project on this machine that can (or cannot) ask
// questions, and finds no address for any host.
func rcBackend(t *testing.T, terminal bool) addBackend {
	b := noRemote(t)
	b.interactive = func() bool { return terminal }
	return b
}

func TestAddReadsNearhostrcAndAsks(t *testing.T) {
	dir := rcProject(t, rcRealDomain)

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, approvalNote, "app.local.dd.io on port 8220 (a real domain): approve? [y/N] ")
	p, ok := loadSaved(t, cfgPath).Project("rcapp")
	if !ok || len(p.Routes) == 0 {
		t.Fatalf("project = %+v %v", p, ok)
	}
	if r := p.Routes[0]; r.Port != 8220 || r.Role != config.RoleWeb || len(r.Hosts) != 1 || r.Hosts[0] != "app.local.dd.io" {
		t.Fatalf("first route = %+v", r)
	}
	if p.Nearhostrc == nil || p.Nearhostrc.SHA256 == "" {
		t.Fatalf("Nearhostrc = %+v", p.Nearhostrc)
	}

	// An empty answer and the end of input are both a no: the project is
	// added without the host.
	for _, answer := range []string{"\n", ""} {
		declined := filepath.Join(t.TempDir(), "config.yaml")
		out, err = executeWithInput(t, answer, newAddCmd(rcBackend(t, true)), "--config", declined, "add", dir, "--name", "rcapp", "--no-presets")
		if err != nil {
			t.Fatalf("answer %q: err = %v\n%s", answer, err, out)
		}
		wantContains(t, out, "Not approved, so left out: app.local.dd.io.\n")
		if p, ok := loadSaved(t, declined).Project("rcapp"); !ok || len(p.AllHosts()) != 1 {
			t.Fatalf("answer %q: project = %+v %v", answer, p, ok)
		}
	}

	declined := filepath.Join(t.TempDir(), "config.yaml")
	out, err = executeWithInput(t, "", newAddCmd(rcBackend(t, false)), "--config", declined, "add", dir, "--name", "rcapp", "--no-presets")
	if err == nil || !strings.Contains(err.Error(), "app.local.dd.io") || !strings.Contains(errText(err), "Run the add in a terminal") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if _, statErr := os.Stat(declined); !os.IsNotExist(statErr) {
		t.Fatalf("an add without a terminal wrote the config: %v", statErr)
	}
}

func TestAddWarnsWhenAHostResolvesOnTheInternet(t *testing.T) {
	dir := rcProject(t, rcRealDomain)
	b := rcBackend(t, true)
	b.lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("203.0.113.7")}, nil
	}
	out, err := executeWithInput(t, "n\n", newAddCmd(b), "--config", filepath.Join(t.TempDir(), "config.yaml"), "add", dir, "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "(a real domain, resolves to 203.0.113.7 on the internet): approve? [y/N] ")
}

func TestAddHostFlagIsApprovedByTyping(t *testing.T) {
	dir := envProject(t, "APP_PORT=8080\n")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", dir, "--name", "typed", "--web", "3000", "--host", "api.local.x.io", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if strings.Contains(out, "approve? [y/N]") {
		t.Fatalf("asked about a typed host:\n%s", out)
	}
	p, _ := loadSaved(t, cfgPath).Project("typed")
	web, ok := p.WebRoute()
	if !ok || web.Port != 3000 || len(web.Hosts) != 1 || web.Hosts[0] != "api.local.x.io" {
		t.Fatalf("web route = %+v %v", web, ok)
	}

	out, err = execute(t, newAddCmd(noRemote(t)), "--config", filepath.Join(t.TempDir(), "config.yaml"), "add", dir, "--web", "3000", "--host", "*.com", "--no-presets")
	if err == nil || !strings.Contains(err.Error(), "*.com") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	out, err = execute(t, newAddCmd(noRemote(t)), "--config", filepath.Join(t.TempDir(), "config.yaml"), "add", dir, "--web", "3000", "--host", "Nearhost.localhost", "--no-presets")
	if err == nil || err.Error() != "nearhost.localhost is Nearhost's own page" {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

func TestAddRefusesAHostAnotherProjectServes(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{Projects: []config.Project{{
		Name: "one", Server: config.LocalServer, Path: "/srv/one", Alias: "one.test", Enabled: true,
		Routes: []config.Route{{Port: 8000, Role: config.RoleWeb, Hosts: []string{"x.local.example.io"}}},
	}}})
	before, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", envProject(t, ""), "--web", "3000", "--host", "x.local.example.io", "--no-presets")
	want := `host x.local.example.io is already served by project "one"`
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q\n%s", err, want, out)
	}
	if after, _ := os.ReadFile(cfgPath); string(after) != string(before) {
		t.Fatalf("config changed:\n%s", after)
	}
}

// An exact host under another enabled project's pattern is refused, whether
// the exact host or the pattern comes second, and the error names both
// projects and what to do. A disabled project claims nothing.
func TestAddRefusesAnExactHostUnderAnotherProjectsPattern(t *testing.T) {
	shop := config.Project{Name: "shop", Server: config.LocalServer, Alias: "shop.test", Enabled: true,
		Routes: []config.Route{{Port: 8000, Role: config.RoleWeb, Hosts: []string{"*.shop.test"}}}}
	api := config.Project{Name: "api", Server: config.LocalServer, Alias: "api.test", Enabled: true,
		Routes: []config.Route{{Port: 8001, Role: config.RoleWeb, Hosts: []string{"api.shop.test"}}}}
	cases := []struct {
		have, add config.Project
		want      string
	}{
		{shop, api, `host api.shop.test of project "api" falls under *.shop.test, which project "shop" serves, so "api" would take requests and cookies meant for "shop"; serve api.shop.test from "shop", or remove it from "api"`},
		{api, shop, `pattern *.shop.test of project "shop" covers api.shop.test, which project "api" serves, so "api" would take requests and cookies meant for "shop"; remove api.shop.test from "api", or give "shop" a pattern that does not cover it`},
	}
	for _, c := range cases {
		cfg := &config.Config{Projects: []config.Project{c.have}}
		if err := setup.AddProject(cfg, c.add); err == nil || err.Error() != c.want {
			t.Errorf("adding %s: err = %v\nwant %s", c.add.Name, err, c.want)
		}
		off := c.have
		off.Enabled = false
		if err := setup.AddProject(&config.Config{Projects: []config.Project{off}}, c.add); err != nil {
			t.Errorf("adding %s beside a disabled project: %v", c.add.Name, err)
		}
	}
	both := shop
	both.Name, both.Alias = "both", "both.test"
	both.Routes = []config.Route{{Port: 8002, Role: config.RoleWeb, Hosts: []string{"*.both.test", "api.both.test"}}}
	if err := setup.AddProject(&config.Config{}, both); err != nil {
		t.Errorf("a pattern and an exact host of one project: %v", err)
	}
}

// An inferred host under another project's pattern is left out with a note,
// as an inferred host the other project serves is.
func TestWithoutTakenHostsUnderAPattern(t *testing.T) {
	cfg := &config.Config{Projects: []config.Project{
		{Name: "shop", Alias: "shop.test", Enabled: true, Routes: []config.Route{{Port: 80, Role: config.RoleWeb, Hosts: []string{"*.shop.test", "app.y.io"}}}},
	}}
	p := config.Project{Name: "mine", Alias: "mine.test", Routes: []config.Route{
		{Port: 80, Role: config.RoleWeb, Hosts: []string{"api.shop.test", "*.y.io", "kept.shop.test"}},
	}}
	inferred := map[string]bool{"api.shop.test": true, "*.y.io": true}
	routes, notes := withoutTakenHosts(cfg, p, inferred)
	if want := []string{"kept.shop.test"}; !reflect.DeepEqual(routes[0].Hosts, want) {
		t.Errorf("hosts = %q, want %q", routes[0].Hosts, want)
	}
	wantNotes := []string{
		`Not serving api.shop.test: it falls under *.shop.test, which project "shop" serves.`,
		`Not serving *.y.io: it covers app.y.io, which project "shop" serves.`,
	}
	if !reflect.DeepEqual(titles(notes), wantNotes) {
		t.Errorf("notes = %q", titles(notes))
	}
}

func TestAddHostFlagApprovesAHostTheFileLists(t *testing.T) {
	dir := rcProject(t, rcRealDomain)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--host", "app.local.dd.io", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if strings.Contains(out, "approve? [y/N]") {
		t.Fatalf("asked about a typed host:\n%s", out)
	}
	p, _ := loadSaved(t, cfgPath).Project("rcapp")
	if got := p.AllHosts(); strings.Count(strings.Join(got, " "), "app.local.dd.io") != 1 {
		t.Fatalf("hosts = %v", got)
	}
}

func TestAddHostFlagTypedTwiceIsServedOnce(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", envProject(t, ""), "--name", "twice", "--web", "3000", "--host", "a.local.x.io", "--host", "A.local.x.io", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	p, _ := loadSaved(t, cfgPath).Project("twice")
	if web, _ := p.WebRoute(); len(web.Hosts) != 1 || web.Hosts[0] != "a.local.x.io" {
		t.Fatalf("hosts = %v", web.Hosts)
	}
}

const rcDockerClients = "version: 1\ndocker_clients: true\nroutes:\n  - port: ${APP_PORT}\n    hosts: [app.test]\n"

// docker_clients is asked about like a host, and saved only on a yes.
func TestAddAsksBeforeDockerClients(t *testing.T) {
	dir := rcProject(t, rcDockerClients)

	declined := filepath.Join(t.TempDir(), "config.yaml")
	out, err := executeWithInput(t, "n\n", newAddCmd(rcBackend(t, true)), "--config", declined, "add", dir, "--name", "rcapp", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "docker_clients (lets local Docker containers reach this project): approve? [y/N] ")
	if p, ok := loadSaved(t, declined).Project("rcapp"); !ok || p.DockerClients() {
		t.Fatalf("declined: project = %+v %v, want it without docker_clients", p, ok)
	}

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if out, err = executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--no-presets"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if p, ok := loadSaved(t, cfgPath).Project("rcapp"); !ok || !p.DockerClients() {
		t.Fatalf("project = %+v %v, want docker_clients", p, ok)
	}
}

// A loopback port the file lists binds localhost on this machine, so it is
// asked about by the address it binds.
func TestAddAsksBeforeLoopbackPort(t *testing.T) {
	dir := rcProject(t, "version: 1\nroutes:\n  - port: ${APP_PORT}\n    hosts: [app.test]\n  - port: 5173\n    role: loopback\n")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := executeWithInput(t, "n\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "localhost:5173 (binds localhost:5173 on this machine): approve? [y/N] ")
	// The note is about names, and this prompt asks about none.
	if strings.Contains(out, approvalNote) {
		t.Errorf("the note on approving names came with a loopback port only:\n%s", out)
	}
}

// Each item is asked about on its own, after one note on what approving
// does; a no leaves that item out and the rest are added.
func TestAddAsksAboutEachItem(t *testing.T) {
	dir := rcProject(t, "version: 1\ndocker_clients: true\nroutes:\n  - port: ${APP_PORT}\n    hosts: [app.local.dd.io]\n")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := executeWithInput(t, "y\nn\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if strings.Count(out, approvalNote) != 1 {
		t.Errorf("the note on approving is not said once:\n%s", out)
	}
	wantContains(t, out,
		approvalNote+"\napp.local.dd.io on port 8220 (a real domain): approve? [y/N] ",
		"docker_clients (lets local Docker containers reach this project): approve? [y/N] ",
		"Not approved, so left out: docker_clients.\n")
	p, ok := loadSaved(t, cfgPath).Project("rcapp")
	if !ok {
		t.Fatalf("the project was not added:\n%s", out)
	}
	if web, _ := p.WebRoute(); !reflect.DeepEqual(web.Hosts, []string{"app.local.dd.io"}) {
		t.Errorf("web hosts = %v", web.Hosts)
	}
	if p.DockerClients() {
		t.Error("docker_clients was saved on a no")
	}
}

// A project whose every item is refused is added without them, and the end
// of input refuses what is left.
func TestAddRefusingEveryItemAddsTheRest(t *testing.T) {
	dir := rcProject(t, "version: 1\nalias: local.rcapp.com\ndocker_clients: true\nroutes:\n  - port: ${APP_PORT}\n    hosts: [app.local.dd.io]\n  - port: 5173\n    role: loopback\n")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := executeWithInput(t, "n\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "Added rcapp on local at https://rcapp.test\n",
		"Not approved, so left out: app.local.dd.io, local.rcapp.com, localhost:5173, docker_clients.\n")
	p, ok := loadSaved(t, cfgPath).Project("rcapp")
	if !ok {
		t.Fatalf("the project was not added:\n%s", out)
	}
	if p.Alias != "rcapp.test" || len(p.AllHosts()) != 1 || p.DockerClients() {
		t.Errorf("alias %q, hosts %v, docker_clients %v", p.Alias, p.AllHosts(), p.DockerClients())
	}
	for _, r := range p.Routes {
		if r.Port == 5173 && r.Role != config.RoleIgnore {
			t.Errorf("route 5173 = %+v, want ignore", r)
		}
	}

	// The next review of the file asks about every refused item again.
	c := classifySaved(t, cfgPath, "rcapp", dir)
	names := make([]string, len(c.Items))
	for i, it := range c.Items {
		names[i] = it.Name()
	}
	if want := []string{"app.local.dd.io", "local.rcapp.com", "localhost:5173", "docker_clients"}; c.Kind != nearhostrc.Pending || !reflect.DeepEqual(names, want) {
		t.Errorf("review: kind %v, items %v, want pending %v", c.Kind, names, want)
	}

	// A project with every item approved has nothing waiting.
	approved := filepath.Join(t.TempDir(), "config.yaml")
	if out, err := executeWithInput(t, "y\ny\ny\ny\n", newAddCmd(rcBackend(t, true)), "--config", approved, "add", dir, "--name", "rcapp", "--no-presets"); err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	if c := classifySaved(t, approved, "rcapp", dir); c.Kind != nearhostrc.Nothing {
		t.Errorf("review after approving everything: kind %v, items %+v", c.Kind, c.Items)
	}
}

// classifySaved is how the project named name, as saved in the config at
// cfgPath, stands against the .nearhostrc in dir.
func classifySaved(t *testing.T, cfgPath, name, dir string) nearhostrc.Class {
	t.Helper()
	p, ok := loadSaved(t, cfgPath).Project(name)
	if !ok {
		t.Fatalf("project %s was not saved", name)
	}
	f, found, err := nearhostrc.Read(discovery.DirReader{Root: dir})
	return nearhostrc.Classify(*p, f, found, err)
}

// A host whose DNS lookup fails says so, as the user cannot tell from it
// whether serving the host hides a real site.
// A resolver with no upstream nameserver to ask, as behind a
// systemd-resolved stub that lists none, reads the same.
func TestAddSaysWhenDNSCouldNotBeChecked(t *testing.T) {
	for _, lookupErr := range []error{errors.New("no nameserver"), hosts.ErrNoUpstream} {
		dir := rcProject(t, rcRealDomain)
		b := rcBackend(t, true)
		b.lookup = func(context.Context, string) ([]netip.Addr, error) {
			return nil, lookupErr
		}
		out, err := executeWithInput(t, "n\n", newAddCmd(b), "--config", filepath.Join(t.TempDir(), "config.yaml"), "add", dir, "--no-presets")
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		wantContains(t, out, "app.local.dd.io on port 8220 (a real domain, could not check DNS): approve? [y/N] ")
	}
}

func TestAddWithoutTerminalNamesDockerClients(t *testing.T) {
	dir := rcProject(t, rcDockerClients)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := executeWithInput(t, "", newAddCmd(rcBackend(t, false)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--no-presets")
	if err == nil || err.Error() != "Not added: this project asks for things that need your approval (docker_clients)." {
		t.Fatalf("err = %v\n%s", err, out)
	}
}

// Containers cannot reach Nearhost from a server, so the file's request is
// refused rather than approved.
func TestAddRefusesDockerClientsOnAServer(t *testing.T) {
	cfgPath, before := existing(t)
	dir := rcProject(t, rcDockerClients)
	b := addBackend{openRemote: func(_ context.Context, _ config.Server, projectPath string) (discovery.FileReader, string, func() error, error) {
		return discovery.DirReader{Root: dir}, projectPath, func() error { return nil }, nil
	}}
	out, err := executeWithInput(t, "y\n", newAddCmd(b), "--config", cfgPath, "add", "/srv/www/blog", "--server", "mini", "--name", "blog", "--no-presets")
	want := `.nearhostrc: docker_clients works only for projects on this machine; containers can't reach Nearhost from server "mini"`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if after, _ := os.ReadFile(cfgPath); string(after) != string(before) {
		t.Fatalf("a refused add changed the config:\n%s", after)
	}
}

// A .nearhostrc's alias is the project's main name unless --alias gives one,
// and a real domain from the file is asked about like the file's hosts.
func TestAddTakesAliasFromNearhostrc(t *testing.T) {
	dir := rcProject(t, "version: 1\nalias: ${APP_HOST:-rc.test}\nroutes:\n  - port: ${APP_PORT}\n")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	out, err := execute(t, newAddCmd(rcBackend(t, false)), "--config", cfgPath, "add", dir, "--name", "rcapp", "--no-presets")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	p, _ := loadSaved(t, cfgPath).Project("rcapp")
	if p.Alias != "rc.test" || p.Nearhostrc == nil || p.Nearhostrc.Alias != "rc.test" {
		t.Fatalf("saved alias %q, snapshot %+v", p.Alias, p.Nearhostrc)
	}
	wantContains(t, out, "at https://rc.test\n")

	flagged := filepath.Join(t.TempDir(), "config.yaml")
	out, err = execute(t, newAddCmd(rcBackend(t, false)), "--config", flagged, "add", dir, "--name", "rcapp", "--alias", "mine.test", "--no-presets")
	if err != nil {
		t.Fatalf("add --alias: %v\n%s", err, out)
	}
	p, _ = loadSaved(t, flagged).Project("rcapp")
	if p.Alias != "mine.test" || p.Nearhostrc.Alias != "rc.test" {
		t.Fatalf("--alias: saved alias %q, snapshot %+v", p.Alias, p.Nearhostrc)
	}

	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("APP_PORT=8220\nAPP_HOST=app.local.x.io\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(t.TempDir(), "config.yaml")
	out, err = executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", real, "add", dir, "--name", "rcapp", "--no-presets")
	if err != nil {
		t.Fatalf("add a real domain: %v\n%s", err, out)
	}
	wantContains(t, out, approvalNote, "app.local.x.io on port 8220 (a real domain): approve? [y/N] ")
	if p, _ := loadSaved(t, real).Project("rcapp"); p.Alias != "app.local.x.io" {
		t.Fatalf("saved alias %q", p.Alias)
	}

	// The file's alias must be free, as a typed one must.
	saveConfig(t, real, &config.Config{Projects: []config.Project{{Name: "other", Server: config.LocalServer, Path: "/o", Alias: "app.local.x.io", Routes: []config.Route{{Port: 9000, Role: config.RoleWeb}}}}})
	out, err = executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", real, "add", dir, "--name", "rcapp", "--no-presets")
	if err == nil || !strings.Contains(err.Error(), `already used by project "other"`) {
		t.Fatalf("a taken file alias: %v\n%s", err, out)
	}
}

// enableHostedPreset installs the schema 2 preset that infers a web host from
// APP_URL, beside the config, and enables it.
func enableHostedPreset(t *testing.T, cfgPath string) {
	t.Helper()
	enableTestPreset(t, cfgPath, filepath.Join("testdata", "presets-hosts"), "hosted")
}

// enableReverbPreset installs the schema 2 preset with an App route on
// APP_PORT and a Reverb route whose host comes from REVERB_URL, beside the
// config, and enables it.
func enableReverbPreset(t *testing.T, cfgPath string) {
	t.Helper()
	enableTestPreset(t, cfgPath, filepath.Join("testdata", "presets-reverb"), "reverb")
}

// enableTestPreset installs the preset name from dir beside the config and
// enables it.
func enableTestPreset(t *testing.T, cfgPath, dir, name string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name+".yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(presetsDir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(presetPath(cfgPath, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := loadSaved(t, cfgPath)
	cfg.UpsertPreset(config.PresetRef{Name: name})
	off := false
	cfg.RegistryPrompt = &off
	saveConfig(t, cfgPath, cfg)
}

const hostedEnv = "APP_URL=https://app.local.x.io:8220\nAPP_PORT=8220\n"

func TestAddNearhostrcBeatsInferredHosts(t *testing.T) {
	dir := envProject(t, hostedEnv)
	rc := "version: 1\nroutes:\n  - port: ${APP_PORT}\n    hosts: [auth.local.x.io]\n"
	if err := os.WriteFile(filepath.Join(dir, ".nearhostrc"), []byte(rc), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{})
	enableHostedPreset(t, cfgPath)
	out, err := executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "rcapp")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, "auth.local.x.io on port 8220")
	if strings.Contains(out, "app.local.x.io on port") {
		t.Errorf("the inferred host was asked about:\n%s", out)
	}
	p, _ := loadSaved(t, cfgPath).Project("rcapp")
	found := false
	for _, r := range p.Routes {
		if r.Port == 8220 {
			found = true
			if !reflect.DeepEqual(r.Hosts, []string{"auth.local.x.io"}) {
				t.Errorf("route 8220 hosts = %v", r.Hosts)
			}
		}
	}
	if !found {
		t.Fatalf("no route on 8220: %+v", p.Routes)
	}
}

func TestAddApprovesInferredHosts(t *testing.T) {
	dir := envProject(t, hostedEnv)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{})
	enableHostedPreset(t, cfgPath)
	out, err := executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "hostapp")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, approvalNote, "app.local.x.io on port 8220 (a real domain): approve? [y/N] ")

	other := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, other, &config.Config{})
	enableHostedPreset(t, other)
	_, err = execute(t, newAddCmd(rcBackend(t, false)), "--config", other, "add", dir, "--name", "hostapp")
	if err == nil || err.Error() != "Not added: this project asks for things that need your approval (app.local.x.io)." {
		t.Fatalf("err = %v", err)
	}

	typed := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, typed, &config.Config{})
	enableHostedPreset(t, typed)
	out, err = execute(t, newAddCmd(rcBackend(t, false)), "--config", typed, "add", dir, "--name", "hostapp", "--host", "app.local.x.io")
	if err != nil {
		t.Fatalf("add --host: %v\n%s", err, out)
	}
	if strings.Contains(out, "approve? [y/N]") {
		t.Errorf("--host still prompted:\n%s", out)
	}
}

func TestForceWebKeepsHostedRoutes(t *testing.T) {
	in := []config.Route{
		{Port: 80, Role: config.RoleWeb, Hosts: []string{"app.x.io"}},
		{Port: 6001, Role: config.RoleWeb, Hosts: []string{"ws.x.io"}},
		{Port: 3306, Role: config.RoleIgnore},
		{Port: 9000, Role: config.RoleWeb},
	}
	got := forceWeb(in, 6001)
	want := []config.Route{
		{Port: 6001, Role: config.RoleWeb, Hosts: []string{"ws.x.io"}},
		{Port: 80, Role: config.RoleWeb, Hosts: []string{"app.x.io"}},
		{Port: 3306, Role: config.RoleIgnore},
		{Port: 9000, Role: config.RoleIgnore},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("forceWeb = %+v\nwant %+v", got, want)
	}
	added := forceWeb([]config.Route{{Port: 80, Role: config.RoleWeb, Hosts: []string{"app.x.io"}}, {Port: 3306, Role: config.RoleIgnore}}, 4000)
	if len(added) != 3 || added[0].Port != 4000 || added[0].Role != config.RoleWeb || added[1].Port != 80 || added[1].Role != config.RoleWeb {
		t.Errorf("added = %+v", added)
	}
}

func TestAddDecliningInferredHostsLeavesThemOut(t *testing.T) {
	dir := envProject(t, hostedEnv)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{})
	enableHostedPreset(t, cfgPath)
	out, err := executeWithInput(t, "n\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "hostapp")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	p, ok := loadSaved(t, cfgPath).Project("hostapp")
	if !ok {
		t.Fatalf("the project was not saved:\n%s", out)
	}
	if hosts := p.AllHosts(); !reflect.DeepEqual(hosts, []string{"hostapp.test"}) {
		t.Errorf("serves %v", hosts)
	}
}

// reverbEnv names the alias rapp.test as the Reverb route's host, as a Laravel
// app whose REVERB_HOST is its own name does.
const reverbEnv = "APP_PORT=8220\nREVERB_PORT=8230\nREVERB_URL=https://rapp.test\n"

// wantAliasHostDropped fails unless routes have 8220 web and 8230 ignored
// without hosts: the alias is served on the primary, so the Reverb route
// has nothing of its own to serve.
func wantAliasHostDropped(t *testing.T, routes []config.Route) {
	t.Helper()
	found := 0
	for _, r := range routes {
		switch r.Port {
		case 8220:
			found++
			if r.Role != config.RoleWeb {
				t.Errorf("route 8220 = %+v, want web", r)
			}
		case 8230:
			found++
			if r.Role != config.RoleIgnore || len(r.Hosts) != 0 {
				t.Errorf("route 8230 = %+v, want ignore without hosts", r)
			}
		}
	}
	if found != 2 {
		t.Errorf("routes = %+v, want 8220 and 8230", routes)
	}
}

func TestAddDropsTheAliasFromSecondaryRoutes(t *testing.T) {
	dir := envProject(t, reverbEnv)
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{})
	enableReverbPreset(t, cfgPath)
	out, err := execute(t, newAddCmd(rcBackend(t, false)), "--config", cfgPath, "add", dir, "--name", "rapp")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	p, _ := loadSaved(t, cfgPath).Project("rapp")
	wantAliasHostDropped(t, p.Routes)
}

// Two checkouts of one app infer the same host. The second is added without
// it, saying why, rather than failed; a host typed with --host still fails.
func TestAddSkipsInferredHostsAnotherProjectServes(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{})
	enableHostedPreset(t, cfgPath)
	if out, err := executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", envProject(t, hostedEnv), "--name", "first"); err != nil {
		t.Fatalf("first add: %v\n%s", err, out)
	}

	var stdout, stderr syncBuffer
	root := newRootCmd()
	root.AddCommand(newAddCmd(rcBackend(t, true)))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetIn(strings.NewReader("y\n"))
	root.SetArgs([]string{"--config", cfgPath, "add", envProject(t, hostedEnv), "--name", "second"})
	if err := root.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("second add: %v\n%s%s", err, stdout.String(), stderr.String())
	}
	if want := "Not serving app.local.x.io: project \"first\" already serves it.\n"; !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want %q", stderr.String(), want)
	}
	if strings.Contains(stdout.String(), "approve? [y/N]") {
		t.Errorf("asked about the host:\n%s", stdout.String())
	}
	p, ok := loadSaved(t, cfgPath).Project("second")
	if !ok {
		t.Fatal("second was not saved")
	}
	if hosts := p.AllHosts(); !reflect.DeepEqual(hosts, []string{"second.test"}) {
		t.Errorf("second serves %v", hosts)
	}

	out, err := execute(t, newAddCmd(rcBackend(t, false)), "--config", cfgPath, "add", envProject(t, hostedEnv), "--name", "third", "--host", "app.local.x.io")
	if err == nil || err.Error() != `host app.local.x.io is already served by project "first"` {
		t.Fatalf("typed host: %v\n%s", err, out)
	}
}

// A disabled project serves nothing, so it keeps an inferred host another
// project serves; the clash comes up only when it is enabled.
func TestAddDisabledKeepsInferredHostsAnotherProjectServes(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{})
	enableHostedPreset(t, cfgPath)
	if out, err := executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", envProject(t, hostedEnv), "--name", "first"); err != nil {
		t.Fatalf("first add: %v\n%s", err, out)
	}
	out, err := executeWithInput(t, "y\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", envProject(t, hostedEnv), "--name", "second", "--disabled")
	if err != nil {
		t.Fatalf("second add: %v\n%s", err, out)
	}
	if strings.Contains(out, "Not serving") {
		t.Errorf("left out a host:\n%s", out)
	}
	p, ok := loadSaved(t, cfgPath).Project("second")
	if !ok {
		t.Fatal("second was not saved")
	}
	if hosts := p.AllHosts(); !reflect.DeepEqual(hosts, []string{"second.test", "app.local.x.io"}) {
		t.Errorf("second serves %v", hosts)
	}
}

func TestWithoutTakenHosts(t *testing.T) {
	cfg := &config.Config{Projects: []config.Project{
		{Name: "other", Alias: "other.test", Enabled: true, Routes: []config.Route{{Port: 80, Role: config.RoleWeb, Hosts: []string{"app.x.io", "ws.x.io", "typed.x.io"}}}},
		{Name: "off", Alias: "off.test", Routes: []config.Route{{Port: 80, Role: config.RoleWeb, Hosts: []string{"files.x.io"}}}},
	}}
	p := config.Project{Name: "mine", Alias: "mine.test", Routes: []config.Route{
		{Port: 80, Role: config.RoleWeb, Hosts: []string{"App.x.io", "typed.x.io"}},
		{Port: 6001, Role: config.RoleWeb, Hosts: []string{"ws.x.io"}},
		{Port: 9000, Role: config.RoleWeb, Hosts: []string{"files.x.io"}},
	}}
	inferred := map[string]bool{"app.x.io": true, "ws.x.io": true, "files.x.io": true}
	routes, notes := withoutTakenHosts(cfg, p, inferred)
	want := []config.Route{
		{Port: 80, Role: config.RoleWeb, Hosts: []string{"typed.x.io"}},
		{Port: 6001, Role: config.RoleIgnore},
		{Port: 9000, Role: config.RoleWeb, Hosts: []string{"files.x.io"}},
	}
	if !reflect.DeepEqual(routes, want) {
		t.Errorf("routes = %+v\nwant %+v", routes, want)
	}
	wantNotes := []string{
		`Not serving App.x.io: project "other" already serves it.`,
		`Not serving ws.x.io: project "other" already serves it.`,
	}
	if !reflect.DeepEqual(titles(notes), wantNotes) {
		t.Errorf("notes = %q", titles(notes))
	}
}

// A .nearhostrc that only sets the main name leaves the routes to discovery,
// so an inferred host is still served; the name and the host are both asked
// about.
func TestAddNearhostrcWithOnlyAnAlias(t *testing.T) {
	dir := envProject(t, hostedEnv)
	if err := os.WriteFile(filepath.Join(dir, ".nearhostrc"), []byte("version: 1\nalias: local.myapp.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	saveConfig(t, cfgPath, &config.Config{})
	enableHostedPreset(t, cfgPath)
	out, err := executeWithInput(t, "y\ny\n", newAddCmd(rcBackend(t, true)), "--config", cfgPath, "add", dir, "--name", "aliasapp")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	wantContains(t, out, approvalNote, "local.myapp.com on port 8220 (a real domain): approve? [y/N] ", "app.local.x.io on port 8220 (a real domain): approve? [y/N] ")
	p, _ := loadSaved(t, cfgPath).Project("aliasapp")
	if p.Alias != "local.myapp.com" {
		t.Errorf("alias = %q", p.Alias)
	}
	if hosts := p.AllHosts(); !reflect.DeepEqual(hosts, []string{"local.myapp.com", "app.local.x.io"}) {
		t.Errorf("serves %v", hosts)
	}
}

func TestAddExplainsABadWebPortNameOrPath(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	dir := fixture(t, "sail-custom")
	missing := filepath.Join(t.TempDir(), "missing")
	// A directory whose name becomes the project's.
	uni := filepath.Join(t.TempDir(), "ünï")
	if err := os.Mkdir(uni, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{dir, "--name", "w", "--web", "abc"}, `--web must be a port number, not "abc"`},
		{[]string{dir, "--name", "w", "--web", "70000"}, "--web must be a port between 1 and 65535, not 70000"},
		{[]string{missing}, "no directory at " + missing},
		{[]string{dir, "--name", "ünï"}, `The name "ünï" holds characters a .test name cannot use. Pass a name with a-z, 0-9 and -: nearhost add`},
		{[]string{dir, "--name", "café"}, `The name "café" holds characters a .test name cannot use.`},
		{[]string{dir, "--name", "foo™"}, `The name "foo™" holds characters a .test name cannot use.`},
		{[]string{dir, "--name", "foo\u0301"}, `holds characters a .test name cannot use`},
		{[]string{uni}, `The name "ünï" holds characters a .test name cannot use. Pass a name with a-z, 0-9 and -:`},
	} {
		out, err := execute(t, newAddCmd(noRemote(t)), append([]string{"--config", cfgPath, "add"}, c.args...)...)
		if err == nil || !strings.Contains(errText(err), c.want) {
			t.Errorf("add %v: err = %v, want %q\n%s", c.args, err, c.want, out)
		}
	}
	// A directory with a non-ASCII name whose .nearhostrc names the alias.
	named := filepath.Join(t.TempDir(), "café-app")
	if err := os.Mkdir(named, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(named, ".env"), []byte("APP_PORT=8080\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(named, ".nearhostrc"), []byte("version: 1\nalias: cafe.test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", named, "--web", "8080"); err != nil {
		t.Errorf("add with the alias in .nearhostrc: %v\n%s", err, out)
	} else if p, _ := loadSaved(t, cfgPath).Project("café-app"); p == nil || p.Alias != "cafe.test" {
		t.Errorf("saved %+v, want alias cafe.test", p)
	}
	// An ASCII name that needs tidying, and a non-ASCII name with its own alias, still work.
	for _, args := range [][]string{{dir, "--name", "My App", "--web", "8080"}, {dir, "--name", "ünï", "--alias", "uni.test", "--web", "8080"}, {dir, "--name", "web–shop", "--web", "8080"}, {dir, "--name", "big\u00a0shop", "--web", "8080"}} {
		if out, err := execute(t, newAddCmd(noRemote(t)), append([]string{"--config", cfgPath, "add"}, args...)...); err != nil {
			t.Errorf("add %v: %v\n%s", args, err, out)
		}
	}
	// An en dash separates words as a hyphen does.
	if p, ok := loadSaved(t, cfgPath).Project("web–shop"); !ok || p.Alias != "web-shop.test" {
		t.Errorf("saved %+v, want alias web-shop.test", p)
	}
	// So does a non-breaking space.
	if p, ok := loadSaved(t, cfgPath).Project("big\u00a0shop"); !ok || p.Alias != "big-shop.test" {
		t.Errorf("saved %+v, want alias big-shop.test", p)
	}
}

// A lone port variable is the web route, and add says so in a warning line
// as it does for other notes, unless --web already named the app's port.
func TestAddNotesALonePortVariable(t *testing.T) {
	note := "Warning: DB_PORT is the only port Nearhost found, so it is the web route. Pass --web <port> if your app listens elsewhere.\n"
	cases := []struct {
		env  string
		args []string
		want bool
	}{
		{"DB_PORT=5432\n", nil, true},
		{"DB_PORT=5432\n", []string{"--web", "5432"}, false},
		{"DB_PORT=5432\nAPP_PORT=8080\n", []string{"--web", "8080"}, false},
	}
	for _, c := range cases {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(c.env), 0o600); err != nil {
			t.Fatal(err)
		}
		cfgPath := filepath.Join(t.TempDir(), "config.yaml")
		args := append([]string{"--config", cfgPath, "add", dir, "--name", "myapp"}, c.args...)
		out, err := execute(t, newAddCmd(noRemote(t)), args...)
		if err != nil {
			t.Fatalf("add: %v\n%s", err, out)
		}
		if got := strings.Contains(flat(out), flat(note)); got != c.want {
			t.Errorf("%q %v: note printed = %v, want %v\n%s", c.env, c.args, got, c.want, out)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("APP_PORT=8080\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := execute(t, newAddCmd(noRemote(t)), "--config", filepath.Join(t.TempDir(), "config.yaml"), "add", dir, "--name", "myapp")
	if err != nil || !strings.Contains(out, "Warning: APP_PORT is the only port Nearhost found") {
		t.Errorf("APP_PORT alone: %v\n%s", err, out)
	}
}

// addEnding runs `add` with the given running-Nearhost probe and returns the
// last line it printed.
func addEnding(t *testing.T, running func() runMode, extra ...string) string {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	b := noRemote(t)
	b.running = running
	args := append([]string{"--config", cfgPath, "add", fixture(t, "sail-custom"), "--name", "myapp", "--web", "8080"}, extra...)
	out, err := execute(t, newAddCmd(b), args...)
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	return lines[len(lines)-1]
}

// serveRunning starts an agent API as a run of nearhost does, with or without
// the interface, and returns the socket it listens on.
func serveRunning(t *testing.T, withInterface bool) string {
	t.Helper()
	home := agentHome(t)
	a, note := serveAgents(fakeAgents(home), &engine.Options{RunDir: home}, nil, "", 443, agentEnv{})
	if a == nil {
		t.Fatalf("agents not served: %s", note)
	}
	t.Cleanup(a.close)
	if withInterface {
		a.api.SetReviewer(nopReviewer{})
	}
	return agentSocket(home, "k3f9q2")
}

// serveCore answers info on a control socket, as a running core does, and
// returns its run directory.
func serveCore(t *testing.T, info control.Info) string {
	t.Helper()
	runDir := testutil.TempDir(t, "nhc")
	srv, err := control.Listen(control.SocketPath(runDir), infoCore{info: info}, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return runDir
}

// probe is the running-Nearhost probe of runDir's control socket and the
// agent socket at agentSock; an empty one is not asked.
func probe(runDir, agentSock string) func() runMode {
	return func() runMode { return runModeAt(runDir, agentSock) }
}

// A core that reloads, as `nearhost -d` is.
var reloadingCore = control.Info{API: control.APIVersion, PID: 1, StartedBy: control.StartedDetached, Reloads: true}

// `nearhost up` with projects named, which does not reload.
var upCore = control.Info{API: control.APIVersion, PID: 1, StartedBy: control.StartedForeground}

// nopReviewer is a reviewer that reviews nothing; it makes the API say it has
// an interface.
type nopReviewer struct{}

func (nopReviewer) Review(agentapi.Proposal)               {}
func (nopReviewer) ReviewPassthrough(agentapi.PassRequest) {}
func (nopReviewer) Opened(agentapi.Passthrough)            {}
func (nopReviewer) ReviewDocument(agentapi.DocRequest)     {}
func (nopReviewer) Shown(string, string, string, string)   {}
func (nopReviewer) ReviewMedia(agentapi.MediaRequest)      {}
func (nopReviewer) ShownMedia(agentapi.ShownMedia)         {}
func (nopReviewer) Ended(string)                           {}

func TestAddWhenNothingRunsSaysToStartIt(t *testing.T) {
	home := agentHome(t)
	got := addEnding(t, probe(testutil.TempDir(t, "nhc"), agentSocket(home, "k3f9q2")))
	if want := "Start it with `nearhost up`."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

func TestAddWithACoreThatReloadsSaysItPicksTheProjectUp(t *testing.T) {
	got := addEnding(t, probe(serveCore(t, reloadingCore), ""))
	if want := "The running Nearhost picks it up in a moment."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

// A core that bare nearhost started runs in the background, as one -d
// started does, and serves only enabled projects: the interface that
// started it may have quit.
func TestAddWithACoreTheInterfaceStartedIsACore(t *testing.T) {
	tuiCore := reloadingCore
	tuiCore.StartedBy = control.StartedTUI
	got := addEnding(t, probe(serveCore(t, tuiCore), ""), "--disabled")
	if want := "The running Nearhost serves it once it is enabled in the config."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

// The control socket is asked first: what the core says there is what it
// does, whatever its agent socket says.
func TestAddAsksTheCoreBeforeTheAgentSocket(t *testing.T) {
	got := addEnding(t, probe(serveCore(t, reloadingCore), serveRunning(t, false)))
	if want := "The running Nearhost picks it up in a moment."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

func TestAddWithUpRunningSaysToRestartIt(t *testing.T) {
	got := addEnding(t, probe(serveCore(t, upCore), ""))
	if want := "nearhost up is running and does not reload. Stop it and start it again to serve this project."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

// The interface answers on the agent socket only.
func TestAddWithTheInterfaceRunningSaysItPicksTheProjectUp(t *testing.T) {
	got := addEnding(t, probe(testutil.TempDir(t, "nhc"), serveRunning(t, true)))
	if want := "The running Nearhost picks it up in a moment."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

func TestAddWithAnOlderNearhostRunningSaysSomethingTrueForBoth(t *testing.T) {
	home := agentHome(t)
	sock := agentSocket(home, "k3f9q2")
	if err := os.MkdirAll(filepath.Dir(sock), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"api":1,"origin":"local"}`)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	got := addEnding(t, probe("", sock))
	if want := "Nearhost is running. If it does not pick the project up in a moment, stop it and start it again."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

func TestAddDisabledWithTheInterfaceRunningSaysToStartItThere(t *testing.T) {
	got := addEnding(t, probe("", serveRunning(t, true)), "--disabled")
	if want := "The running Nearhost lists it in a moment. Start it there."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

// A core with no interface lists only the projects it serves.
func TestAddDisabledWithACoreThatReloadsSaysToEnableIt(t *testing.T) {
	got := addEnding(t, probe(serveCore(t, reloadingCore), ""), "--disabled")
	if want := "The running Nearhost serves it once it is enabled in the config."; got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

func TestAddDisabledWithUpRunningSaysHowToStartIt(t *testing.T) {
	got := addEnding(t, probe(serveCore(t, upCore), ""), "--disabled")
	want := "nearhost up is running and does not reload. Stop it and start it again with `" + config.UpCommand("myapp") + "` to serve this project."
	if got != want {
		t.Fatalf("ending = %q, want %q", got, want)
	}
}

// A config that cannot be loaded is named with the load's own sentence and
// what to do, with one full stop between them.
func TestAddOverABrokenConfigPunctuatesOnce(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := execute(t, newAddCmd(noRemote(t)), "--config", cfgPath, "add", fixture(t, "sail-custom"))
	want := "Error: " + cfgPath + " is empty. Restore it from a backup, or delete it to start afresh. Fix the config before adding to it."
	if err == nil || errText(err) != want {
		t.Fatalf("add = %v, want %q", err, want)
	}
}

// addUnderCore runs `add` of a new enabled project while a core that reloads
// answers on the control socket of h's run directory, with the hosts update
// add runs pointed at h. It returns add's output and the core.
func addUnderCore(t *testing.T, h *updateHarness) (string, *fakeCore) {
	t.Helper()
	core := &fakeCore{info: reloadingCore}
	runDir := filepath.Join(filepath.Dir(h.cfgPath), "run")
	srv, err := control.Listen(control.SocketPath(runDir), core, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	b := noRemote(t)
	b.running = probe(runDir, "")
	b.updateHosts = func(cmd *cobra.Command) error { return runHostsUpdate(cmd, nil) }
	out, err := execute(t, newAddCmd(b), "--config", h.cfgPath, "add", fixture(t, "sail-custom"), "--name", "myapp", "--web", "8080")
	if err != nil {
		t.Fatalf("add: %v\n%s", err, out)
	}
	return out, core
}

// A core in the background never elevates, so add, in a terminal, brings the
// hosts block up to date for the new project and tells the core.
func TestAddWithACoreThatReloadsUpdatesTheHostsFile(t *testing.T) {
	h := newUpdateHarness(t, updateConfig(), "127.0.0.1 localhost\n")
	out, core := addUnderCore(t, h)
	if b, _ := os.ReadFile(h.hostsTo); !strings.Contains(string(b), "myapp.test") {
		t.Errorf("the hosts file lacks myapp.test:\n%s", b)
	}
	if core.changed != 1 {
		t.Errorf("HostsChanged called %d times, want once", core.changed)
	}
	if !strings.Contains(out, "Updated "+h.hostsTo+".\n") {
		t.Errorf("add did not say it updated the hosts file:\n%s", out)
	}
	if want := "The running Nearhost picks it up in a moment.\n"; !strings.HasSuffix(out, want) {
		t.Errorf("add ended:\n%s\nwant %q", out, want)
	}
}

// With no terminal to ask for sudo in, or a hosts update that fails, add
// does not claim the core picks the project up: it says what to run.
func TestAddWithACoreThatReloadsSaysToUpdateTheHostsFile(t *testing.T) {
	for name, applyErr := range map[string]error{"no terminal": errNoTerminal, "refused": errors.New("sudo: no")} {
		t.Run(name, func(t *testing.T) {
			h := newUpdateHarness(t, updateConfig(), "127.0.0.1 localhost\n")
			h.terminal = applyErr != errNoTerminal
			h.applyErr = applyErr
			out, core := addUnderCore(t, h)
			if core.changed != 0 {
				t.Errorf("the core was told after a failed update")
			}
			if want := "Update it in a terminal:\n\n  nearhost hosts update\n"; !strings.HasSuffix(out, want) || !strings.Contains(flat(out), "Warning: The running Nearhost serves the project once the hosts file is up to date.") {
				t.Errorf("add ended:\n%s\nwant %q", out, want)
			}
			if strings.Contains(out, "picks it up") {
				t.Errorf("add claimed the core picks the project up:\n%s", out)
			}
			if applyErr != errNoTerminal && !strings.Contains(out, "sudo: no") {
				t.Errorf("add did not say why the update failed:\n%s", out)
			}
		})
	}
}
