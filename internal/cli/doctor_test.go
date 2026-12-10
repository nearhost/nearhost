package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/hosts"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/transport"
)

// fakeMachine is a machine on which every doctor check passes; tests break
// one thing at a time.
type fakeMachine struct {
	trust     *fakeTrust
	portErr   map[string]error // "tcp 443" -> what binding it returns
	holders   map[int]string
	hosts     string
	hostsErr  error
	serverErr map[string]error
	goos      string
	lowLevel  level
	lowDetail string
	exe       string
	running   bool // a Nearhost answers on the agent socket

	probed      []string
	hostsReads  int
	lookup      hosts.Lookup
	serverCalls []string
	lowAsked    []int
}

func healthy() *fakeMachine {
	f := newFake()
	f.trusted = true
	f.nss = proxy.NSSStatus{State: proxy.NSSCovered}
	return &fakeMachine{
		trust:    f,
		hosts:    "127.0.0.1 localhost\n# nearhost:start\n127.0.0.1 api.test\n::1 api.test\n127.0.0.1 web.test\n::1 web.test\n# nearhost:end\n",
		goos:     "darwin",
		lowLevel: levelOK, lowDetail: "has cap_net_bind_service",
	}
}

func (f *fakeMachine) backend() doctorBackend {
	return doctorBackend{
		trust: f.trust.backend(),
		probePort: func(network string, port int) error {
			key := fmt.Sprintf("%s %d", network, port)
			f.probed = append(f.probed, key)
			return f.portErr[key]
		},
		env: doctorEnv{
			lookup:    f.lookup,
			readHosts: func() (string, error) { f.hostsReads++; return f.hosts, f.hostsErr },
			goos:      f.goos,
		},
		holderOf: func(_ context.Context, port int) string { return f.holders[port] },
		running:  func() bool { return f.running },
		checkServer: func(_ context.Context, srv config.Server) error {
			f.serverCalls = append(f.serverCalls, srv.SSHHost)
			return f.serverErr[srv.Name]
		},
		goos: f.goos,
		exe:  f.exe,
		lowPorts: func(port int) (level, string) {
			f.lowAsked = append(f.lowAsked, port)
			return f.lowLevel, f.lowDetail
		},
	}
}

// doctorConfig is two projects, one of them on the server "mini".
func doctorConfig(t *testing.T) string {
	t.Helper()
	path := configHome(t)
	saveConfig(t, path, &config.Config{Servers: mini, Projects: []config.Project{
		localProject("web", 8000, true), remoteProject("api"),
	}})
	return path
}

// --web-port 0 serves no web port, so there is none to check.
func TestDoctorSkipsTheWebPortWhenThereIsNone(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--web-port", "0")
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	// The check's own line, not the bare number, which the temporary
	// config path printed above can hold.
	if strings.Contains(out, "port 6327") || strings.Join(f.probed, "; ") != "tcp 443; udp 443; tcp 80" {
		t.Errorf("ports probed: %v\n%s", f.probed, out)
	}
}

func TestDoctorReportsEveryCheckPassing(t *testing.T) {
	path := doctorConfig(t)
	f := healthy()
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	want := "" +
		"ok    config           " + path + "\n" +
		"ok    port 443         free\n" +
		"ok    port 80          free\n" +
		"ok    port 6327        free\n" +
		"ok    local CA         trusted by " + trustStore + "\n" +
		"ok    browser stores   the NSS stores trust the CA\n" +
		"ok    hosts block      2 names\n" +
		"ok    server mini      ssh mini.lan works without a prompt\n" +
		"\n" +
		"All checks passed.\n"
	if out != want {
		t.Fatalf("doctor printed:\n%s\nwant:\n%s", out, want)
	}
	if strings.Join(f.probed, "; ") != "tcp 443; udp 443; tcp 80; tcp 6327" {
		t.Errorf("ports probed: %v", f.probed)
	}
	// The CA lives in the data directory, not beside the config.
	data, err := config.DataDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(data, "caddy"); len(f.trust.rootDirs) != 1 || f.trust.rootDirs[0] != want {
		t.Errorf("CA looked up in %v, want %s", f.trust.rootDirs, want)
	}
	if f.trust.installs+f.trust.nssInstalls+f.trust.uninstall+len(f.trust.ensured) != 0 {
		t.Error("doctor changed the trust stores or created the CA")
	}
	if len(f.lowAsked) != 0 {
		t.Error("the Linux privileged-port check ran on another system")
	}
}

func TestDoctorFailsOnATakenPortAndNamesTheHolder(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.portErr = map[string]error{"tcp 8443": syscall.EADDRINUSE, "udp 8443": syscall.EADDRINUSE, "tcp 8080": syscall.EADDRINUSE}
	f.holders = map[int]string{8443: "nginx (pid 12)"}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err == nil || err.Error() != "2 checks failed" {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantContains(t, out,
		"FAIL  port 8443        in use by nginx (pid 12); UDP (for HTTP/3): address already in use\n"+
			"      fix: Stop that process (expected while `nearhost up` is running), or give `nearhost up` another --https-port\n",
		"FAIL  port 8080        address already in use\n"+
			"      fix: Stop the process using it (expected while `nearhost up` is running), or give `nearhost up` another --http-port\n",
		"\n2 checks failed.\n")

	// Taken on UDP alone: the report says so instead of blaming TCP.
	f = healthy()
	f.portErr = map[string]error{"udp 8443": syscall.EADDRINUSE}
	f.holders = map[int]string{8443: "a TCP listener nobody asked about"}
	out, err = execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err == nil || err.Error() != "1 check failed" {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantContains(t, out, "FAIL  port 8443        UDP (for HTTP/3): address already in use\n"+
		"      fix: Stop the process using it (expected while `nearhost up` is running), or give `nearhost up` another --https-port\n",
		"ok    port 8080        free\n")
}

func TestDoctorChecksPrivilegedPortsOnLinuxOnly(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.goos = "linux"
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	wantContains(t, out, "ok    privileged ports has cap_net_bind_service\n")
	if len(f.lowAsked) != 1 || f.lowAsked[0] != 80 {
		t.Errorf("asked about ports %v, want the lower one", f.lowAsked)
	}

	f = healthy()
	f.goos = "linux"
	f.lowLevel, f.lowDetail = levelFail, "not root and the binary lacks cap_net_bind_service"
	f.portErr = map[string]error{"tcp 443": syscall.EACCES, "udp 443": syscall.EACCES, "tcp 80": syscall.EACCES}
	out, err = execute(t, newDoctorCmd(f.backend()), "doctor")
	if err == nil || err.Error() != "3 checks failed" {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantContains(t, out,
		"FAIL  port 443         permission denied\n      fix: `sudo setcap cap_net_bind_service=+ep \"$(command -v nearhost)\"`\n",
		"FAIL  privileged ports not root and the binary lacks cap_net_bind_service\n      fix: `sudo setcap cap_net_bind_service=+ep \"$(command -v nearhost)\"`\n")

	// Installed from npm, `command -v nearhost` is the Node launcher, and a
	// capability on a script does nothing: the fix names the binary itself.
	f = healthy()
	f.goos = "linux"
	f.exe = "/home/me/.npm/_npx/1a2b/node_modules/@nearhost/cli-linux-x64/bin/nearhost"
	f.lowLevel, f.lowDetail = levelFail, "not root and the binary lacks cap_net_bind_service"
	out, _ = execute(t, newDoctorCmd(f.backend()), "doctor")
	wantContains(t, out, "      fix: `sudo setcap cap_net_bind_service=+ep '/home/me/.npm/_npx/1a2b/node_modules/@nearhost/cli-linux-x64/bin/nearhost'`\n")

	// Ports above 1023 need no privilege, so there is nothing to check.
	f = healthy()
	f.goos = "linux"
	out, err = execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err != nil || strings.Contains(out, "privileged") || len(f.lowAsked) != 0 {
		t.Fatalf("unexpected privileged-port check: %v\n%s", err, out)
	}
}

func TestDoctorReportsTheCAAndTheBrowserStoresSeparately(t *testing.T) {
	const trustFix = "      fix: Run `nearhost trust`\n"
	cases := []struct {
		name    string
		mutate  func(*fakeTrust)
		want    []string
		absent  string
		failure string
	}{
		{"no CA yet", func(f *fakeTrust) { f.rootErr = fmt.Errorf("open root.crt: %w", fs.ErrNotExist) },
			[]string{"FAIL  local CA         not created yet\n" + trustFix}, "browser stores", "1 check failed"},
		{"unreadable CA", func(f *fakeTrust) { f.rootErr = errors.New("root.crt is not PEM") },
			[]string{"FAIL  local CA         root.crt is not PEM\n"}, "browser stores", "1 check failed"},
		{"CA not trusted", func(f *fakeTrust) { f.trusted = false },
			[]string{"FAIL  local CA         exists, but " + trustStore + " does not trust it\n" + trustFix,
				"ok    browser stores   the NSS stores trust the CA\n"}, "", "1 check failed"},
		{"browser stores lack it", func(f *fakeTrust) { f.nss = proxy.NSSStatus{State: proxy.NSSMissing} },
			[]string{"ok    local CA         trusted by " + trustStore + "\n",
				"warn  browser stores   the NSS stores (Firefox, and on Linux the shared database Chromium-family browsers use) do not trust the CA\n" + trustFix,
				"\nNo failures, 1 warning.\n"}, "", ""},
		{"browser stores unknown", func(f *fakeTrust) {
			f.nss = proxy.NSSStatus{State: proxy.NSSUnavailable, Detail: `"certutil" not found (install it with "brew install nss")`}
		},
			[]string{"warn  browser stores   not checked: \"certutil\" not found (install it with \"brew install nss\")\n" +
				"      fix: Only Firefox (and on Linux Chromium-family browsers) need this; set them up, then run `nearhost trust`\n"}, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doctorConfig(t)
			f := healthy()
			tc.mutate(f.trust)
			out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
			if got := fmt.Sprint(err); (tc.failure == "" && err != nil) || (tc.failure != "" && got != tc.failure) {
				t.Errorf("err = %v, want %q", err, tc.failure)
			}
			wantContains(t, out, tc.want...)
			if tc.absent != "" && strings.Contains(out, tc.absent) {
				t.Errorf("output mentions %q:\n%s", tc.absent, out)
			}
		})
	}
}

func TestDoctorComparesTheHostsBlockWithTheConfiguredAliases(t *testing.T) {
	fix := "      fix: R" + hostsFix[1:] + "\n" // doctor capitalises the fix
	cases := []struct {
		name  string
		hosts string
		err   error
		want  string
	}{
		{"no block", "127.0.0.1 localhost\n", nil, "FAIL  hosts block      missing api.test, web.test\n" + fix},
		{"one missing, one stale", "# nearhost:start\n127.0.0.1 old.test\n::1 old.test\n127.0.0.1 web.test\n::1 web.test\n# nearhost:end\n", nil,
			"FAIL  hosts block      missing api.test; no longer configured: old.test\n" + fix},
		{"right aliases, block not as nearhost writes it", "# nearhost:start\n127.0.0.1 web.test\n::1 web.test\n127.0.0.1 api.test\n::1 api.test\n# nearhost:end\n", nil,
			"FAIL  hosts block      the block is not in the form nearhost writes\n" + fix},
		{"unreadable", "", errors.New("open /etc/hosts: permission denied"), "FAIL  hosts block      open /etc/hosts: permission denied\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doctorConfig(t)
			f := healthy()
			f.hosts, f.hostsErr = tc.hosts, tc.err
			out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
			if err == nil || err.Error() != "1 check failed" {
				t.Errorf("err = %v", err)
			}
			wantContains(t, out, tc.want)
		})
	}

	t.Run("a block from 0.7.x without ::1 rows warns", func(t *testing.T) {
		doctorConfig(t)
		f := healthy()
		f.hosts = "127.0.0.1 localhost\n# nearhost:start\n127.0.0.1 api.test\n127.0.0.1 web.test\n# nearhost:end\n"
		out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
		if err != nil {
			t.Errorf("err = %v", err)
		}
		wantContains(t, out, "warn  hosts block      the block was written by an older Nearhost and has no IPv6 (::1) entries\n"+fix)
	})

	// The page's line is no problem whether the block holds it or not.
	for name, page := range map[string]string{
		"a block with the page's line":    "127.0.0.1 nearhost.localhost\n::1 nearhost.localhost\n",
		"a block without the page's line": "",
	} {
		t.Run(name, func(t *testing.T) {
			doctorConfig(t)
			f := healthy()
			f.hosts = "127.0.0.1 localhost\n# nearhost:start\n127.0.0.1 api.test\n::1 api.test\n" + page +
				"127.0.0.1 web.test\n::1 web.test\n# nearhost:end\n"
			out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
			if err != nil {
				t.Errorf("err = %v", err)
			}
			wantContains(t, out, "ok    hosts block      2 names\n")
		})
	}

	t.Run("a CRLF block with no final newline is current", func(t *testing.T) {
		doctorConfig(t)
		f := healthy()
		f.hosts = "127.0.0.1 localhost\r\n# nearhost:start\r\n127.0.0.1 api.test\r\n::1 api.test\r\n127.0.0.1 web.test\r\n::1 web.test\r\n# nearhost:end"
		out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
		if err != nil {
			t.Fatalf("doctor: %v\n%s", err, out)
		}
		wantContains(t, out, "ok    hosts block      2 names\n")
	})

	t.Run("--no-hosts skips the check", func(t *testing.T) {
		doctorConfig(t)
		f := healthy()
		f.hosts = ""
		out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--no-hosts")
		if err != nil || strings.Contains(out, "hosts block") || f.hostsReads != 0 {
			t.Fatalf("err = %v, hosts read %d times\n%s", err, f.hostsReads, out)
		}
	})

	t.Run("nothing configured needs no block", func(t *testing.T) {
		configHome(t)
		f := healthy()
		f.hosts = "127.0.0.1 localhost\n"
		out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
		if err != nil {
			t.Fatalf("doctor: %v\n%s", err, out)
		}
		wantContains(t, out, "ok    hosts block      no names configured\n")
	})
}

func TestDoctorShowsTheSSHErrorVerbatimWithTheHint(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.serverErr = map[string]error{"mini": &transport.CheckError{Host: "mini.lan", Stderr: "Host key verification failed.\nssh: second line"}}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err == nil || err.Error() != "1 check failed" {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantContains(t, out, ""+
		"FAIL  server mini      Host key verification failed.\n"+
		"                       ssh: second line\n"+
		"      fix: Fix access by running ssh once in a terminal:\n"+
		"             ssh mini.lan\n"+
		"           Then run doctor again:\n"+
		"             nearhost doctor\n")
	if len(f.serverCalls) != 1 || f.serverCalls[0] != "mini.lan" {
		t.Errorf("servers checked: %v", f.serverCalls)
	}
}

func TestDoctorKeepsCheckingAfterAnInvalidConfig(t *testing.T) {
	path := configHome(t)
	saveConfig(t, path, &config.Config{Projects: []config.Project{{Name: "broken", Server: "gone", Alias: "broken.test"}}})
	f := healthy() // its hosts file has a block, which nothing can be compared with
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err == nil || err.Error() != "1 check failed" {
		t.Fatalf("err = %v\n%s", err, out)
	}
	const unread = "not checked: the config could not be read\n      fix: Correct the config (see above), then run `nearhost doctor` again\n"
	want := "" +
		"FAIL  config           " + path + ": project \"broken\" uses unknown server \"gone\"\n      fix: Edit " + path + "\n" +
		"ok    port 443         free\n" +
		"ok    port 80          free\n" +
		"ok    port 6327        free\n" +
		"ok    local CA         trusted by " + trustStore + "\n" +
		"ok    browser stores   the NSS stores trust the CA\n" +
		"warn  hosts block      " + unread +
		"warn  servers          " + unread +
		"\n" +
		"1 check failed.\n"
	if out != want {
		t.Fatalf("doctor printed:\n%s\nwant:\n%s", out, want)
	}
	if f.hostsReads != 0 || len(f.serverCalls) != 0 {
		t.Errorf("checked the hosts file %d times and servers %v without a config", f.hostsReads, f.serverCalls)
	}

	// --no-hosts still leaves the hosts block out altogether.
	out, err = execute(t, newDoctorCmd(f.backend()), "doctor", "--no-hosts")
	if err == nil || strings.Contains(out, "hosts block") || !strings.Contains(out, "warn  servers          not checked") {
		t.Fatalf("err = %v\n%s", err, out)
	}
	if _, err := execute(t, newDoctorCmd(f.backend()), "doctor", "extra"); err == nil {
		t.Error("doctor must reject positional arguments")
	}
}

// `nearhost up` does not start a project whose alias is not a valid .test
// name. doctor must say so rather than leave the alias out and report the
// hosts block as fine.
func TestDoctorFailsOnAnInvalidAlias(t *testing.T) {
	path := configHome(t)
	bad := localProject("legacy", 8001, true)
	bad.Alias = "Legacy.example"
	saveConfig(t, path, &config.Config{Projects: []config.Project{bad}})
	f := healthy()
	f.hosts = "127.0.0.1 localhost\n"
	for _, args := range [][]string{{"doctor"}, {"doctor", "--no-hosts"}} {
		out, err := execute(t, newDoctorCmd(f.backend()), args...)
		if err == nil || err.Error() != "1 check failed" {
			t.Errorf("%v: err = %v\n%s", args, err, out)
		}
		wantContains(t, out, "FAIL  aliases          project \"legacy\": invalid main name \"Legacy.example\": must be a lowercase domain name, not a wildcard, localhost or an IP address\n"+
			"      fix: Correct the alias in "+path+"; `nearhost up` does not start a project with such an alias\n")
	}

	// The hosts block is still compared with the aliases that are valid.
	saveConfig(t, path, &config.Config{Projects: []config.Project{bad, localProject("web", 8000, true)}})
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err == nil || err.Error() != "2 checks failed" {
		t.Errorf("err = %v\n%s", err, out)
	}
	wantContains(t, out, "FAIL  aliases          project \"legacy\": invalid main name", "FAIL  hosts block      missing web.test\n")
}

// A config saved before an exact host under another project's pattern was
// refused still loads; doctor warns about the pair and says which project
// gets the requests. A loopback route on Nearhost's own port fails, as
// `nearhost up` does not forward it.
func TestDoctorReportsPatternConflictsAndOwnPortLoopbacks(t *testing.T) {
	path := configHome(t)
	shop := localProject("shop", 8000, true)
	shop.Routes[0].Hosts = []string{"*.shop.test"}
	api := localProject("api", 8001, true)
	api.Routes[0].Hosts = []string{"api.shop.test"}
	db := localProject("db", 8002, true)
	db.Routes = append(db.Routes, config.Route{Port: 6327, Role: config.RoleLoopback})
	off := localProject("off", 8003, false)
	off.Routes = append(off.Routes, config.Route{Port: 443, Role: config.RoleLoopback})
	saveConfig(t, path, &config.Config{Projects: []config.Project{shop, api, db, off}})
	f := healthy()
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--no-hosts")
	if err == nil || err.Error() != "1 check failed" {
		t.Errorf("err = %v\n%s", err, out)
	}
	wantContains(t, out,
		"warn  host patterns    project \"api\" serves api.shop.test, under the pattern *.shop.test of project \"shop\": requests for api.shop.test go to \"api\", not \"shop\"\n"+
			"      fix: To end the overlap, remove the exact host from the project that gets its requests, or move it to the pattern's project, in "+path+"\n",
		"FAIL  loopback ports   project \"db\": loopback port 6327 is Nearhost's own port\n")
	if strings.Contains(out, `"off"`) {
		t.Errorf("a disabled project was reported:\n%s", out)
	}

	// The page port is not Nearhost's when it serves no page.
	out, err = execute(t, newDoctorCmd(f.backend()), "doctor", "--no-hosts", "--web-port", "0")
	if err != nil || strings.Contains(out, "loopback ports") {
		t.Errorf("--web-port 0: err = %v\n%s", err, out)
	}
}

// doctor says when the local CA expires.
func TestDoctorSaysWhenTheCAExpires(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.trust.cert.NotAfter = time.Date(2036, 10, 13, 0, 0, 0, 0, time.UTC)
	out, _ := execute(t, newDoctorCmd(f.backend()), "doctor")
	if !strings.Contains(out, "ok    local CA         trusted by "+trustStore+"; expires 2036-10-13\n") {
		t.Errorf("doctor printed:\n%s", out)
	}
}

func TestDoctorChecksThatAgentsReachNearhostFromEachServer(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	b := f.backend()
	var asked []string
	refusal := errors.New("the server refused to forward /home/dev/.nearhost/doctor-1.sock: remote port forwarding failed")
	b.checkAgents = func(_ context.Context, srv config.Server) (bool, error) {
		asked = append(asked, srv.Name)
		return false, nil
	}
	out, err := execute(t, newDoctorCmd(b), "doctor")
	if err != nil || !strings.Contains(out, "ok    agents on mini   can reach Nearhost through ~/.nearhost\n") {
		t.Fatalf("err %v:\n%s", err, out)
	}

	b.checkAgents = func(context.Context, config.Server) (bool, error) { return false, refusal }
	out, err = execute(t, newDoctorCmd(b), "doctor")
	if err != nil {
		t.Fatalf("a refusal failed doctor: %v", err)
	}
	if !strings.Contains(out, "warn  agents on mini   "+refusal.Error()+"\n") ||
		!strings.Contains(out, "fix: Set AllowStreamLocalForwarding yes in the sshd_config of mini.lan") {
		t.Fatalf("doctor printed:\n%s", out)
	}

	// A server ssh cannot reach is not asked about agents.
	f.serverErr = map[string]error{"mini": errors.New("no route to host")}
	asked = nil
	b = f.backend()
	b.checkAgents = func(_ context.Context, srv config.Server) (bool, error) {
		asked = append(asked, srv.Name)
		return false, nil
	}
	execute(t, newDoctorCmd(b), "doctor")
	if len(asked) != 0 {
		t.Fatalf("asked %v", asked)
	}
}

func TestDoctorSuitsTheAgentsFixToTheProblem(t *testing.T) {
	doctorConfig(t)
	b := healthy().backend()
	b.checkAgents = func(context.Context, config.Server) (bool, error) {
		return false, &transport.AgentError{Problem: transport.AgentNotReady, Msg: "make /home/dev/.nearhost: permission denied"}
	}
	out, _ := execute(t, newDoctorCmd(b), "doctor")
	if !strings.Contains(out, "warn  agents on mini   make /home/dev/.nearhost: permission denied") ||
		!strings.Contains(out, "can write ~/.nearhost") || strings.Contains(out, "AllowStreamLocalForwarding") {
		t.Fatalf("doctor printed:\n%s", out)
	}
}

// A Windows server that refuses the loopback forward is told to allow TCP
// forwarding, not stream-local.
func TestDoctorAdvisesTcpForwardingForAWindowsServer(t *testing.T) {
	got := checkAgents(context.Background(), doctorBackend{checkAgents: func(context.Context, config.Server) (bool, error) {
		return false, &transport.AgentError{Problem: transport.AgentRefused, Msg: "refused", Loopback: true}
	}}, config.Server{Name: "mini", SSHHost: "mini.lan"})
	if got.level != levelWarn || !strings.Contains(got.fix, "AllowTcpForwarding") || strings.Contains(got.fix, "StreamLocal") {
		t.Errorf("check = %+v", got)
	}
}

// A Windows server is checked as any other: the check's command is `exit`,
// which its shell runs, the server row passes, and the agents row says they
// reach Nearhost through a loopback port.
func TestDoctorPassesAWindowsServer(t *testing.T) {
	home := t.TempDir()
	c, _ := fakeClient(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5",
		"FAKE_SSH_SFTP_SERVER="+testutil.SFTPServer(t), "FAKE_SSH_SFTP_HOME="+home, "FAKE_SSH_SFTP_WRITE=1")
	srv := config.Server{Name: "mini", SSHHost: "mini.lan"}
	b := doctorBackend{checkServer: c.check, checkAgents: c.checkAgents}
	if got := checkServer(context.Background(), b, srv); got.level != levelOK {
		t.Errorf("server row = %+v", got)
	}
	got := checkAgents(context.Background(), b, srv)
	if got.level != levelOK || got.detail != "can reach Nearhost through ~/.nearhost (loopback port)" {
		t.Errorf("agents row = %+v", got)
	}
}

// The check leaves neither its address file nor its token on the server. The
// files are there while the check holds the forward, so their going is
// removeDoctorAddr's doing: a run that skips it leaves both.
func TestDoctorRemovesItsAddrFiles(t *testing.T) {
	home := t.TempDir()
	c, _ := fakeClient(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5",
		"FAKE_SSH_SFTP_SERVER="+testutil.SFTPServer(t), "FAKE_SSH_SFTP_HOME="+home, "FAKE_SSH_SFTP_WRITE=1")
	dir := filepath.Join(home, transport.AgentDir)
	// A session of an install on the same server keeps its files.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "k3f9q2.addr")
	if err := os.WriteFile(keep, []byte("127.0.0.1:1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.checkAgents(context.Background(), config.Server{Name: "mini", SSHHost: "mini.lan"}); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "0*"))
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("another install's file went: %v", err)
	}
}

// A Windows server whose sshd refuses the loopback forward is a warning that
// names AllowTcpForwarding, as the real check meets it.
func TestDoctorAdvisesTcpForwardingWhenAWindowsServerRefuses(t *testing.T) {
	home := t.TempDir()
	c, _ := fakeClient(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5", "FAKE_SSH_RFORWARD_FAIL=remote port forwarding failed",
		"FAKE_SSH_SFTP_SERVER="+testutil.SFTPServer(t), "FAKE_SSH_SFTP_HOME="+home, "FAKE_SSH_SFTP_WRITE=1")
	got := checkAgents(context.Background(), doctorBackend{checkAgents: c.checkAgents}, config.Server{Name: "mini", SSHHost: "mini.lan"})
	if got.level != levelWarn || !strings.Contains(got.fix, "AllowTcpForwarding") || strings.Contains(got.fix, "StreamLocal") {
		t.Errorf("check = %+v", got)
	}
}

func TestDoctorsSocketIsAsLongAsAnInstallsAndNeverOne(t *testing.T) {
	for range 20 {
		name := doctorSocketName()
		if len(name) != len("k3f9q2.sock") || name[0] != '0' || !strings.HasSuffix(name, ".sock") {
			t.Fatalf("doctor's socket %q", name)
		}
	}
}

// The hosts check applies hosts.Wanted with the backend's lookup to the
// config's hosts file names. A .test alias is never looked up and is always
// expected in the block.
func TestDoctorHostsCheckFiltersCandidatesThroughTheLookup(t *testing.T) {
	path := configHome(t)
	other := localProject("app", 8001, true)
	other.Alias = "App.local.example.io" // not a valid project alias: never a candidate
	saveConfig(t, path, &config.Config{Projects: []config.Project{localProject("api", 8000, true), other}})
	f := healthy()
	f.hosts = "127.0.0.1 localhost\n"
	var asked []string
	f.lookup = func(_ context.Context, name string) ([]netip.Addr, error) {
		asked = append(asked, name)
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	out, _ := execute(t, newDoctorCmd(f.backend()), "doctor")
	wantContains(t, out, "FAIL  aliases", "FAIL  hosts block      missing api.test\n")
	if len(asked) != 0 {
		t.Errorf("looked up %v; .test names need no lookup", asked)
	}
}

// A real-domain host of a web route is a hosts file name too, but only while
// DNS does not already send it to this machine.
func TestDoctorHostsCheckExpectsARouteHostOnlyWhenDNSDoesNotResolveIt(t *testing.T) {
	const block = "127.0.0.1 localhost\n# nearhost:start\n127.0.0.1 app.test\n::1 app.test\n# nearhost:end\n"
	app := localProject("app", 8001, true)
	app.Routes[0].Hosts = []string{"app.local.example.io"}
	for _, tc := range []struct {
		name   string
		addrs  []netip.Addr
		err    error
		want   string
		failed bool
	}{
		{"resolves to this machine", []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil, "ok    hosts block      1 name\n", false},
		{"NXDOMAIN", nil, &net.DNSError{Err: "no such host", Name: "app.local.example.io", IsNotFound: true}, "FAIL  hosts block      missing app.local.example.io\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := configHome(t)
			saveConfig(t, path, &config.Config{Projects: []config.Project{app}})
			f := healthy()
			f.hosts = block
			f.lookup = func(_ context.Context, name string) ([]netip.Addr, error) {
				if name != "app.local.example.io" {
					t.Errorf("looked up %q", name)
				}
				return tc.addrs, tc.err
			}
			out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
			if (err != nil) != tc.failed {
				t.Errorf("err = %v", err)
			}
			wantContains(t, out, tc.want)
		})
	}
}

// A taken page port costs only the page, so doctor warns rather than fails.
func TestDoctorWarnsWhenTheWebPortIsTaken(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.portErr = map[string]error{"tcp 6327": syscall.EADDRINUSE}
	f.holders = map[int]string{6327: "nearhost (pid 7)"}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err != nil {
		t.Fatalf("doctor failed on a taken page port: %v\n%s", err, out)
	}
	// Another Nearhost holding it is the usual case, so the fix says so.
	wantContains(t, out,
		"warn  port 6327        in use by nearhost (pid 7)\n"+
			"      fix: Nearhost serves without its page while this port is taken (expected while Nearhost is running); pass --web-port to choose another\n")
}

// The page port is probed on the page's own addresses (probePage), not the
// proxy's: on macOS a wildcard probe misses a program on loopback alone.
func TestDoctorProbesTheWebPortWhereThePageListens(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.holders = map[int]string{6327: "other (pid 9)"}
	b := f.backend()
	var paged []int
	b.probePage = func(network string, port int) error {
		paged = append(paged, port)
		return syscall.EADDRINUSE
	}
	out, err := execute(t, newDoctorCmd(b), "doctor")
	if err != nil {
		t.Fatalf("doctor failed on a taken page port: %v\n%s", err, out)
	}
	if len(paged) != 1 || paged[0] != 6327 {
		t.Errorf("probePage was asked for %v, want only the page port", paged)
	}
	wantContains(t, out, "warn  port 6327        in use by other (pid 9)\n")
}

// A page port Nearhost may not bind also only warns, and keeps the
// permission fix rather than telling the user to stop a process.
func TestDoctorKeepsThePermissionFixForTheWebPort(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.goos = "linux"
	f.portErr = map[string]error{"tcp 6327": syscall.EACCES}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err != nil {
		t.Fatalf("doctor failed on a page port it may not bind: %v\n%s", err, out)
	}
	wantContains(t, out,
		"warn  port 6327        permission denied\n"+
			"      fix: `sudo setcap cap_net_bind_service=+ep \"$(command -v nearhost)\"`\n")
}

// Every fix reads as a sentence: it starts with a capital or, when it is a
// command, a backtick.
func TestDoctorFixesStartCapitalised(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.goos = "linux"
	f.lowLevel, f.lowDetail = levelFail, "not root and the binary lacks cap_net_bind_service"
	f.portErr = map[string]error{
		"tcp 443": syscall.EACCES, "udp 443": syscall.EACCES, "tcp 80": syscall.EACCES,
		"tcp 6327": syscall.EADDRINUSE,
	}
	f.serverErr = map[string]error{"mini": &transport.CheckError{Host: "mini.lan", Stderr: "Host key verification failed."}}
	b := f.backend()
	b.checkAgents = func(context.Context, config.Server) (bool, error) { return false, errors.New("refused") }
	out, _ := execute(t, newDoctorCmd(b), "doctor")
	n := 0
	for _, line := range strings.Split(out, "\n") {
		fix, ok := strings.CutPrefix(strings.TrimSpace(line), "fix: ")
		if !ok {
			continue
		}
		n++
		if c := fix[0]; c != '`' && (c < 'A' || c > 'Z') {
			t.Errorf("fix %q does not start with a capital or a backtick", fix)
		}
	}
	if n < 4 {
		t.Errorf("saw %d fixes, want the scenario to produce several:\n%s", n, out)
	}
}

// A failed check is said once, in the report's summary. Main adds nothing
// after it but the exit code.
func TestDoctorFailureSummaryOnce(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.portErr = map[string]error{"tcp 8080": syscall.EADDRINUSE}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	var stderr strings.Builder
	code := exitCode(err, &stderr)
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if n := strings.Count(out+stderr.String(), "1 check failed"); n != 1 {
		t.Errorf("the summary appears %d times, want once:\n%s\nstderr: %s", n, out, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("Main printed %q after the report", stderr.String())
	}
}

func TestPortHeldBySystemNamesHTTPSys(t *testing.T) {
	b := (&fakeMachine{}).backend()
	b.goos = "windows"
	b.probePort = func(string, int) error { return syscall.Errno(10048) } // WSAEADDRINUSE
	b.holderOf = func(context.Context, int) string { return "System (pid 4)" }
	c := checkPort(t.Context(), b, 80, "--http-port", false)
	if c.detail != "in use by HTTP.sys (System, pid 4)" {
		t.Fatalf("detail = %q", c.detail)
	}
	want := "run `netsh http show servicestate` in an elevated terminal to see which service registered port 80, and stop it (often IIS: `net stop w3svc`), or give `nearhost up` another --http-port"
	if c.fix != want {
		t.Fatalf("fix = %q", c.fix)
	}
}

func TestSSHAgentServiceStates(t *testing.T) {
	const fix = "only needed for keys with a passphrase: in an elevated PowerShell, `Get-Service ssh-agent | Set-Service -StartupType Automatic; Start-Service ssh-agent`, then `ssh-add`"
	cases := []struct {
		state  string
		level  level
		detail string
		fix    string
	}{
		{"running", levelOK, "running", ""},
		{"stopped", levelInfo, "stopped", fix},
		{"disabled", levelInfo, "disabled", fix},
		{"missing", levelInfo, "the OpenSSH Authentication Agent is not installed", ""},
	}
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			b := (&fakeMachine{}).backend()
			b.sshAgentService = func() (string, error) { return tc.state, nil }
			c := checkSSHAgentService(b)
			if c.name != "ssh agent" || c.level != tc.level || c.detail != tc.detail || c.fix != tc.fix {
				t.Fatalf("check = %+v", c)
			}
		})
	}
	t.Run("error", func(t *testing.T) {
		b := (&fakeMachine{}).backend()
		b.sshAgentService = func() (string, error) { return "", errors.New("boom") }
		if c := checkSSHAgentService(b); c.level != levelInfo || !strings.Contains(c.detail, "boom") {
			t.Fatalf("check = %+v", c)
		}
	})
}

func TestDoctorChecksSSHAgentOnlyOnWindows(t *testing.T) {
	doctorConfig(t)
	for _, goos := range []string{"darwin", "windows"} {
		f := healthy()
		f.goos = goos
		b := f.backend()
		asked := false
		b.sshAgentService = func() (string, error) { asked = true; return "running", nil }
		out, _ := execute(t, newDoctorCmd(b), "doctor")
		if asked != (goos == "windows") || strings.Contains(out, "ssh agent") != asked {
			t.Errorf("%s: asked=%v\n%s", goos, asked, out)
		}
	}
}

func sshWindows(version string) doctorBackend {
	f := healthy()
	f.goos = "windows"
	b := f.backend()
	b.sshVersion = func(context.Context) (string, error) { return version, nil }
	return b
}

func TestSSHCheckReportsTheVersion(t *testing.T) {
	const line = "OpenSSH_for_Windows_9.5p2, LibreSSL 3.8.2"
	c, _ := checkSSHVersion(context.Background(), sshWindows(line))
	if c.name != "ssh" || c.level != levelOK || c.detail != line || c.fix != "" {
		t.Fatalf("check = %+v", c)
	}
	c, _ = checkSSHVersion(context.Background(), sshWindows("OpenSSH_9.6p1 Ubuntu"))
	if c.level != levelOK {
		t.Fatalf("plain OpenSSH: %+v", c)
	}
	c, _ = checkSSHVersion(context.Background(), sshWindows("something else"))
	if c.level != levelInfo || c.detail != "something else" {
		t.Fatalf("unparsable: %+v", c)
	}
}

func TestSSHCheckWarnsBelowNinePointFive(t *testing.T) {
	c, _ := checkSSHVersion(context.Background(), sshWindows("OpenSSH_for_Windows_8.1p1, LibreSSL 3.0.2"))
	if c.level != levelWarn || !strings.Contains(c.detail, "Windows 11's ssh (9.5 or later) is needed") {
		t.Fatalf("check = %+v", c)
	}
}

// jumpConfig serves `ssh -G` output for app, reached through the given jump.
func jumpConfig(jump string) func(context.Context, string) (string, error) {
	return func(_ context.Context, host string) (string, error) {
		switch host {
		case "app":
			return "hostname app.example.com\nproxyjump " + jump + "\n", nil
		case "bastion":
			return "hostname 10.0.0.9\nuser laptop\nport 2222\n", nil
		}
		// ssh -G echoes an address as given, without its user.
		h := host[strings.LastIndex(host, "@")+1:]
		return "hostname " + h + "\nport 22\n", nil
	}
}

// A server reached through a ProxyJump alias that ssh 9.5 for Windows
// cannot resolve fails its check; the fix names the alias and its address.
func TestProxyJumpAliasAdvisesWhenTheServerFailsOnNinePointFive(t *testing.T) {
	path := configHome(t)
	f := healthy()
	f.goos = "windows"
	f.serverErr = map[string]error{"app": &transport.CheckError{Host: "app", Stderr: "ssh: Could not resolve hostname bastion: No such host is known."}}
	b := f.backend()
	b.sshVersion = func(context.Context) (string, error) { return "OpenSSH_for_Windows_9.5p2, LibreSSL 3.8.2", nil }
	b.sshConfig = jumpConfig("bastion")
	cfg := &config.Config{Servers: []config.Server{{Name: "app", SSHHost: "app"}}}
	saveConfig(t, path, cfg)
	out, _ := execute(t, newDoctorCmd(b), "doctor", "--no-hosts")
	for _, want := range []string{
		"ssh: Could not resolve hostname bastion: No such host is known.",
		"fix: ProxyJump names the alias bastion, which ssh 9.5 for Windows does not resolve: in ~/.ssh/config, give ProxyJump bastion's address (10.0.0.9:2222) or use a ProxyCommand, then run `nearhost doctor` again",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "proxyjump app") || strings.Contains(out, "ssh once in a terminal") || strings.Contains(out, "\n             ssh app\n") {
		t.Errorf("unexpected advice in\n%s", out)
	}
}

// When the server answers, the alias did not get in the way, so doctor
// says nothing about it.
func TestProxyJumpAliasIsQuietWhenTheServerWorks(t *testing.T) {
	path := configHome(t)
	b := sshWindows("OpenSSH_for_Windows_9.5p2, LibreSSL 3.8.2")
	b.sshConfig = jumpConfig("bastion")
	cfg := &config.Config{Servers: []config.Server{{Name: "app", SSHHost: "app"}}}
	saveConfig(t, path, cfg)
	out, _ := execute(t, newDoctorCmd(b), "doctor", "--no-hosts")
	if !strings.Contains(out, "server app") {
		t.Errorf("server check missing\n%s", out)
	}
	if strings.Contains(out, "ProxyJump") || strings.Contains(out, "proxyjump") {
		t.Errorf("alias advice for a working server\n%s", out)
	}
}

// Another ssh version resolves the alias, so a failure keeps the usual fix.
func TestProxyJumpAliasKeepsTheUsualFixOnOtherVersions(t *testing.T) {
	path := configHome(t)
	f := healthy()
	f.goos = "windows"
	f.serverErr = map[string]error{"app": &transport.CheckError{Host: "app", Stderr: "Permission denied (publickey)."}}
	b := f.backend()
	b.sshVersion = func(context.Context) (string, error) { return "OpenSSH_for_Windows_9.8p1, LibreSSL 3.8.2", nil }
	b.sshConfig = jumpConfig("bastion")
	saveConfig(t, path, &config.Config{Servers: []config.Server{{Name: "app", SSHHost: "app"}}})
	out, _ := execute(t, newDoctorCmd(b), "doctor", "--no-hosts")
	if strings.Contains(out, "ProxyJump") || !strings.Contains(out, "fix: Fix access by running ssh once in a terminal:\n             ssh app\n") {
		t.Errorf("fix in\n%s", out)
	}
}

func TestProxyJumpByAddressIsFine(t *testing.T) {
	b := sshWindows("OpenSSH_for_Windows_9.5p2, LibreSSL 3.8.2")
	b.sshConfig = jumpConfig("ecs@10.0.0.9")
	if a, ok := jumpAlias(context.Background(), b, config.Server{Name: "app", SSHHost: "app"}); ok {
		t.Fatalf("alias = %+v", a)
	}
	b.sshConfig = jumpConfig("bastion")
	if a, ok := jumpAlias(context.Background(), b, config.Server{Name: "app", SSHHost: "app"}); !ok || a.name != "bastion" {
		t.Fatalf("alias = %+v, ok = %v", a, ok)
	}
}

func TestProxyJumpByAddressWithAPortIsFine(t *testing.T) {
	b := sshWindows("OpenSSH_for_Windows_9.5p2, LibreSSL 3.8.2")
	for _, hop := range []string{"ecs@10.0.0.9:2222", "10.0.0.9:2222", "ssh://ecs@10.0.0.9:2222", "[::1]:2222"} {
		b.sshConfig = jumpConfig(hop)
		if a, ok := jumpAlias(context.Background(), b, config.Server{Name: "app", SSHHost: "app"}); ok {
			t.Errorf("%s: alias = %+v", hop, a)
		}
	}
}

func TestFirefoxRootsOffWarns(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.goos = "windows"
	b := f.backend()
	b.firefoxRootsOff = func() (string, bool) { return "policy", true }
	out, _ := execute(t, newDoctorCmd(b), "doctor")
	for _, want := range []string{"Firefox does not read Windows' trusted roots (policy)", "Set ImportEnterpriseRoots to 1, or remove that policy"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	b.firefoxRootsOff = func() (string, bool) { return "", false }
	if out, _ := execute(t, newDoctorCmd(b), "doctor"); strings.Contains(out, "Firefox") {
		t.Errorf("reported with roots on:\n%s", out)
	}
}

// A key Nearhost does not know stays in the file until the next save, which
// is refused. doctor warns about each such key with its line, and the checks
// that need the config still run.
func TestDoctorWarnsAboutUnknownConfigKeys(t *testing.T) {
	path := doctorConfig(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, "colour: blue\nfuture: 1\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	lines := strings.Count(string(data), "\n")
	f := healthy()
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	wantContains(t, out, fmt.Sprintf("warn  config           %s line %d: Nearhost does not know the key \"colour\".\n"+
		"                       %s line %d: Nearhost does not know the key \"future\".\n"+
		"      fix: Fix or remove them; saving now would delete them, so Nearhost refuses to save until then\n",
		path, lines+1, path, lines+2),
		"ok    hosts block      2 names\n")
}

// web_app is no longer a setting, but a config that still has it saves, so
// doctor does not call it unknown.
func TestDoctorDoesNotWarnAboutTheOldWebAppKey(t *testing.T) {
	path := doctorConfig(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(data, "web_app: true\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	f := healthy()
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor")
	if err != nil {
		t.Fatalf("doctor: %v\n%s", err, out)
	}
	if strings.Contains(out, "web_app") || strings.Contains(out, "does not know") {
		t.Errorf("doctor warned about web_app:\n%s", out)
	}
}

// portLine is the report line of the check named name, "" when there is none.
func portLine(out, name string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line[min(len(line), 6):], name) {
			return line
		}
	}
	return ""
}

// Run while Nearhost serves, doctor finds every port taken by Nearhost
// itself. That is fine, so the checks pass and the exit status is zero.
func TestDoctorAcceptsPortsTheRunningNearhostHolds(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.running = true
	f.portErr = map[string]error{
		"tcp 8443": syscall.EADDRINUSE, "udp 8443": syscall.EADDRINUSE,
		"tcp 8080": syscall.EADDRINUSE, "tcp 6327": syscall.EADDRINUSE,
	}
	// The holder's pid is not known to doctor, so the name decides; a
	// different pid than any recorded one makes no difference.
	f.holders = map[int]string{8443: "nearhost (pid 41)", 8080: "nearhost (pid 41)", 6327: "nearhost (pid 41)"}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err != nil {
		t.Fatalf("doctor failed while Nearhost holds its ports: %v\n%s", err, out)
	}
	wantContains(t, out,
		"ok    port 8443        in use by the running Nearhost\n",
		"ok    port 8080        in use by the running Nearhost\n",
		"ok    port 6327        in use by the running Nearhost\n")
	if strings.Contains(out, "FAIL") || strings.Contains(out, "warn  port") {
		t.Errorf("unexpected failure or warning:\n%s", out)
	}
}

// Any other holder stays a failure, even while a Nearhost runs.
func TestDoctorFailsOnAnotherHolderWhileNearhostRuns(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.running = true
	f.portErr = map[string]error{"tcp 8443": syscall.EADDRINUSE, "udp 8443": syscall.EADDRINUSE}
	f.holders = map[int]string{8443: "nginx (pid 12)"}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err == nil || err.Error() != "1 check failed" {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantContains(t, out, "FAIL  port 8443        in use by nginx (pid 12); UDP (for HTTP/3): address already in use\n")
}

// With no Nearhost answering, a process called nearhost is a stale or
// foreign one: the port is a conflict.
func TestDoctorFailsOnANearhostNamedHolderWhenNoneRuns(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.portErr = map[string]error{"tcp 8080": syscall.EADDRINUSE}
	f.holders = map[int]string{8080: "nearhost (pid 9)"}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err == nil || err.Error() != "1 check failed" {
		t.Fatalf("err = %v\n%s", err, out)
	}
	wantContains(t, out, "FAIL  port 8080        in use by nearhost (pid 9)\n")
}

// Names that only start with nearhost, or are another program's, are not
// Nearhost.
func TestDoctorNearhostHolderMatchesTheWholeName(t *testing.T) {
	for _, holder := range []string{"nearhost-helper (pid 3)", "nginx (pid 3)", "pid 3", "mynearhost (pid 3)"} {
		doctorConfig(t)
		f := healthy()
		f.running = true
		f.portErr = map[string]error{"tcp 8080": syscall.EADDRINUSE}
		f.holders = map[int]string{8080: holder}
		out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
		if err == nil {
			t.Errorf("holder %q: doctor passed\n%s", holder, out)
		}
	}
}

// A running Nearhost and a taken port with no holder to name: probably
// Nearhost, but not proven, so doctor warns and exits zero.
func TestDoctorWarnsWhenTheHolderIsUnknownWhileNearhostRuns(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.running = true
	f.portErr = map[string]error{"tcp 8080": syscall.EADDRINUSE}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err != nil {
		t.Fatalf("doctor failed on an unnamed holder: %v\n%s", err, out)
	}
	line := portLine(out, "port 8080")
	if !strings.HasPrefix(line, "warn  port 8080") || !strings.Contains(line, "probably Nearhost") {
		t.Errorf("line = %q\n%s", line, out)
	}
	wantContains(t, out, "fix: Check with `lsof -nP -iTCP:8080 -sTCP:LISTEN`")

	// Without a running Nearhost the same port stays a failure.
	f.running = false
	if _, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080"); err == nil {
		t.Error("an unnamed holder passed with no Nearhost running")
	}
}

// A Nearhost that holds TCP 443 holds UDP 443 for HTTP/3 as well. UDP taken
// with TCP free is not Nearhost's.
func TestDoctorAcceptsUDPOnlyBesideANearhostTCPHolder(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.running = true
	f.portErr = map[string]error{"udp 8443": syscall.EADDRINUSE}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err == nil {
		t.Errorf("UDP alone passed\n%s", out)
	}
}

// With the holder unnamed, a Nearhost's HTTP/3 listener makes UDP taken too.
// UDP follows the TCP result, so the check is one warning, not a failure.
func TestDoctorWarnsOnceWhenTCPAndUDPAreTakenAndTheHolderIsUnknown(t *testing.T) {
	doctorConfig(t)
	f := healthy()
	f.running = true
	f.portErr = map[string]error{"tcp 8443": syscall.EADDRINUSE, "udp 8443": syscall.EADDRINUSE}
	out, err := execute(t, newDoctorCmd(f.backend()), "doctor", "--https-port", "8443", "--http-port", "8080")
	if err != nil {
		t.Fatalf("doctor failed on an unnamed holder with UDP taken: %v\n%s", err, out)
	}
	if line := portLine(out, "port 8443"); !strings.HasPrefix(line, "warn  port 8443") || strings.Contains(out, "UDP") {
		t.Errorf("line = %q\n%s", line, out)
	}
}

// The command that names a port's holder suits the system.
func TestHolderCommand(t *testing.T) {
	for goos, want := range map[string]string{
		"linux":   "ss -ltnp 'sport = :443'",
		"darwin":  "lsof -nP -iTCP:443 -sTCP:LISTEN",
		"windows": "netstat -ano | findstr :443",
	} {
		if got := holderCommand(goos, 443); got != want {
			t.Errorf("holderCommand(%q) = %q, want %q", goos, got, want)
		}
	}
}

// Windows reports WSAEADDRINUSE (10048), which is not syscall.EADDRINUSE there.
func TestIsAddrInUse(t *testing.T) {
	wsa := syscall.Errno(10048)
	if !isAddrInUse(wsa, "windows") {
		t.Error("WSAEADDRINUSE on windows is not in use")
	}
	if isAddrInUse(syscall.EACCES, "windows") || isAddrInUse(errors.New("x"), "linux") {
		t.Error("another error counted as in use")
	}
	if !isAddrInUse(syscall.EADDRINUSE, "linux") {
		t.Error("EADDRINUSE is in use")
	}
}

// A --config file that does not exist is named as missing, as `ls` and `up`
// name it, and is a warning: doctor checks nothing of it.
func TestDoctorWarnsOfAMissingConfigFile(t *testing.T) {
	missing := filepath.Join(filepath.Dir(configHome(t)), "missing.yaml")
	out, _ := execute(t, newDoctorCmd(healthy().backend()), "doctor", "--config", missing)
	if strings.Contains(out, "ok    config") {
		t.Errorf("a missing config file is ok:\n%s", out)
	}
	wantContains(t, out, "warn  config           No projects in "+missing+" (the file does not exist yet).")
}
