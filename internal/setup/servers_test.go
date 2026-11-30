package setup

import (
	"testing"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

func codeOf(err error) report.Code {
	if m, ok := report.As(err); ok {
		return m.Code
	}
	return ""
}

func twoServers() *config.Config {
	return &config.Config{
		Servers: []config.Server{{Name: "mini", SSHHost: "mini.lan"}, {Name: "vps", SSHHost: "vps"}},
		Projects: []config.Project{
			{Name: "shop", Alias: "shop", Server: "mini", Path: "/srv/shop", Routes: []config.Route{{Port: 3000, Role: config.RoleWeb}}},
			{Name: "blog", Alias: "blog", Server: "vps", Path: "/srv/blog", Routes: []config.Route{{Port: 3001, Role: config.RoleWeb}}},
			{Name: "here", Alias: "here", Server: config.LocalServer, Path: "/tmp/here", Routes: []config.Route{{Port: 3002, Role: config.RoleWeb}}},
		},
	}
}

func TestAddServerRefusesATakenNameAndABadHost(t *testing.T) {
	cfg := twoServers()
	for name, tc := range map[string]struct {
		s    config.Server
		code report.Code
	}{
		"taken":   {config.Server{Name: "mini", SSHHost: "x"}, report.SetupNameTaken},
		"local":   {config.Server{Name: "local", SSHHost: "x"}, report.SetupNameTaken},
		"no name": {config.Server{SSHHost: "x"}, report.SetupInvalid},
		"option":  {config.Server{Name: "new", SSHHost: "-oProxyCommand=x"}, report.SetupInvalid},
		"spaces":  {config.Server{Name: "new", SSHHost: "a b"}, report.SetupInvalid},
		"no host": {config.Server{Name: "new"}, report.SetupInvalid},
	} {
		if err := AddServer(cfg, tc.s); codeOf(err) != tc.code {
			t.Errorf("%s: AddServer = %v (%q), want %q", name, err, codeOf(err), tc.code)
		}
	}
	if len(cfg.Servers) != 2 {
		t.Errorf("a refused add changed the servers: %+v", cfg.Servers)
	}
	if err := AddServer(cfg, config.Server{Name: "new", SSHHost: "new.lan"}); err != nil || len(cfg.Servers) != 3 {
		t.Errorf("AddServer = %v, servers %+v", err, cfg.Servers)
	}
}

func TestRenameServerCarriesToItsProjectsOnly(t *testing.T) {
	cfg := twoServers()
	if err := RenameServer(cfg, "mini", config.Server{Name: "build", SSHHost: "build.lan"}); err != nil {
		t.Fatal(err)
	}
	if s, _ := cfg.Server("build"); s.SSHHost != "build.lan" {
		t.Errorf("server = %+v", s)
	}
	for _, p := range cfg.Projects {
		want := map[string]string{"shop": "build", "blog": "vps", "here": config.LocalServer}[p.Name]
		if p.Server != want {
			t.Errorf("%s is on %q, want %q", p.Name, p.Server, want)
		}
	}
	if err := RenameServer(cfg, "gone", config.Server{Name: "x", SSHHost: "x"}); codeOf(err) != report.ControlNotFound {
		t.Errorf("rename of a missing server = %v", err)
	}
	if err := RenameServer(cfg, "build", config.Server{Name: "vps", SSHHost: "x"}); codeOf(err) != report.SetupNameTaken {
		t.Errorf("rename onto another server = %v", err)
	}
	if err := RenameServer(cfg, "build", config.Server{Name: "build", SSHHost: "other.lan"}); err != nil {
		t.Errorf("a host change keeping the name = %v", err)
	}
	if err := RenameServer(cfg, config.LocalServer, config.Server{Name: "x", SSHHost: "x"}); codeOf(err) != report.SetupLocalServer {
		t.Errorf("rename of local = %v", err)
	}
}

func TestRemoveServerDropsItsProjectsAndRefusesLocal(t *testing.T) {
	cfg := twoServers()
	if err := RemoveServer(cfg, "mini"); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Servers) != 1 || cfg.Servers[0].Name != "vps" {
		t.Errorf("servers = %+v", cfg.Servers)
	}
	if _, ok := cfg.Project("shop"); ok || len(cfg.Projects) != 2 {
		t.Errorf("projects = %+v", cfg.Projects)
	}
	if err := RemoveServer(cfg, config.LocalServer); codeOf(err) != report.SetupLocalServer {
		t.Errorf("remove local = %v", err)
	}
	if err := RemoveServer(cfg, "mini"); codeOf(err) != report.ControlNotFound {
		t.Errorf("remove twice = %v", err)
	}
}

func TestSplitAndJoinSSHHost(t *testing.T) {
	for _, tc := range []struct {
		in         string
		user, host string
		port       int
		join       string // what JoinSSHHost gives back, when not in
	}{
		{"dev@build.lan", "dev", "build.lan", 0, ""},
		{"build-box", "", "build-box", 0, ""},
		{"ssh://dev@build.lan:2222", "dev", "build.lan", 2222, ""},
		{"ssh://[::1]:2200", "", "::1", 2200, ""},
		{"ssh://build.lan", "", "build.lan", 0, "build.lan"},
		{"ssh://[fe80::1]", "", "fe80::1", 0, "fe80::1"},
		{"dev@build.lan:2222", "dev", "build.lan:2222", 0, ""},
	} {
		user, host, port := SplitSSHHost(tc.in)
		if user != tc.user || host != tc.host || port != tc.port {
			t.Errorf("SplitSSHHost(%q) = %q %q %d", tc.in, user, host, port)
		}
		want := tc.in
		if tc.join != "" {
			want = tc.join
		}
		if got := JoinSSHHost(user, host, port); got != want {
			t.Errorf("JoinSSHHost(%q, %q, %d) = %q, want %q", user, host, port, got, want)
		}
	}
	for _, tc := range []struct {
		user, host string
		port       int
		want       string
	}{
		{"dev", "build.lan", 22, "dev@build.lan"},
		{"dev", "build.lan", 2222, "ssh://dev@build.lan:2222"},
		{"", "::1", 2200, "ssh://[::1]:2200"},
	} {
		if got := JoinSSHHost(tc.user, tc.host, tc.port); got != tc.want {
			t.Errorf("JoinSSHHost(%q, %q, %d) = %q, want %q", tc.user, tc.host, tc.port, got, tc.want)
		}
	}
	if err := HostProblem("ssh://dev@build.lan:2222"); err != nil {
		t.Errorf("HostProblem refused the URI form: %v", err)
	}
}

func TestSSHFailureCode(t *testing.T) {
	for name, tc := range map[string]struct {
		stderr string
		want   report.Code
	}{
		"unknown key": {"Host key verification failed.\n", report.SSHHostKeyUnknown},
		"changed key": {"@@@@\n@    WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED!     @\n@@@@\nOffending ECDSA key in /h/.ssh/known_hosts:3\nHost key verification failed.\n", report.SSHHostKeyChanged},
		"refused":     {"dev@mini: Permission denied (publickey,password).\n", report.SSHAuthFailed},
		"too many":    {"Received disconnect: Too many authentication failures\n", report.SSHAuthFailed},
		"no route":    {"ssh: connect to host mini port 22: No route to host\n", report.SSHUnreachable},
		"dns":         {"ssh: Could not resolve hostname mini: Name or service not known\n", report.SSHUnreachable},
		"empty":       {"", report.SSHUnreachable},
	} {
		if got := SSHFailureCode(tc.stderr); got != tc.want {
			t.Errorf("%s: SSHFailureCode = %q, want %q", name, got, tc.want)
		}
	}
}
