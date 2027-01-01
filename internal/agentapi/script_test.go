package agentapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/doctor"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// The skill's scripts, run against the API: they must find the socket,
// speak the API and turn its answers into the exit statuses the skill reads.
// nearhost.sh serves Linux, macOS and servers; nearhost.ps1 serves Windows
// laptops, so each laptop-side case runs against both.

const (
	script   = "../../agents/nearhost/skills/nearhost/scripts/nearhost.sh"
	psScript = "../../agents/nearhost/skills/nearhost/scripts/nearhost.ps1"
)

// scriptShell is an interpreter and the skill script it runs.
type scriptShell struct {
	name   string
	argv   []string
	script string
}

// shScript runs nearhost.sh with sh.
var shScript = scriptShell{"sh", []string{"sh"}, script}

// origin is the machine the scripts' Nearhost serves in a test. nearhost.ps1
// runs only on the laptop, so its Nearhost serves the laptop's own projects;
// nearhost.sh's serves the server mini's.
func (s scriptShell) origin() string {
	if s.powerShell() {
		return config.LocalServer
	}
	return "mini"
}

// powerShell reports whether s runs nearhost.ps1.
func (s scriptShell) powerShell() bool { return s.script == psScript }

// run runs s's script as runScript does.
func (s scriptShell) run(t *testing.T, home string, env []string, args ...string) scriptResult {
	t.Helper()
	return runScriptIn(t, s, home, env, args...)
}

// testPowerShell names the PowerShell to run nearhost.ps1 with, as a path or
// a command on PATH, in place of the ones found on PATH. Set it to
// powershell.exe on Windows to test Windows PowerShell 5.1 alone.
const testPowerShell = "NEARHOST_TEST_POWERSHELL"

// powerShells are the PowerShells to run nearhost.ps1 with: pwsh where it
// is installed and, on Windows, Windows PowerShell 5.1 too, which the skill
// runs there. In CI, where the workflow installs one, finding none fails.
func powerShells(t *testing.T) []scriptShell {
	t.Helper()
	names := []string{"pwsh"}
	if runtime.GOOS == "windows" {
		names = append(names, "powershell.exe")
	}
	if v := os.Getenv(testPowerShell); v != "" {
		names = []string{v}
	}
	var shells []scriptShell
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		label := strings.TrimSuffix(strings.ToLower(filepath.Base(path)), ".exe")
		shells = append(shells, scriptShell{label, []string{path, "-NoProfile", "-ExecutionPolicy", "Bypass", "-File"}, psScript})
	}
	if len(shells) == 0 && os.Getenv("CI") != "" {
		t.Fatalf("no PowerShell (%s) to test nearhost.ps1 with", strings.Join(names, ", "))
	}
	return shells
}

// scriptShells are the shells each laptop-side case runs in: sh with
// nearhost.sh, except on Windows, where only nearhost.ps1 runs, and each
// PowerShell found with nearhost.ps1.
func scriptShells(t *testing.T) []scriptShell {
	t.Helper()
	var shells []scriptShell
	if runtime.GOOS != "windows" {
		shells = append(shells, shScript)
	}
	shells = append(shells, powerShells(t)...)
	if len(shells) == 0 {
		t.Skip("no shell to run the skill's script in")
	}
	return shells
}

type scriptResult struct {
	code           int
	stdout, stderr string
}

// runScript runs nearhost.sh with home as $HOME, a PATH without nearhost,
// and env added. It skips on Windows, which has no sh to run it with.
func runScript(t *testing.T, home string, env []string, args ...string) scriptResult {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("nearhost.sh serves Linux, macOS and servers, not Windows")
	}
	return runScriptIn(t, shScript, home, env, args...)
}

// runScriptIn is runScript with the interpreter and script of shell.
func runScriptIn(t *testing.T, shell scriptShell, home string, env []string, args ...string) scriptResult {
	t.Helper()
	path, err := filepath.Abs(shell.script)
	if err != nil {
		t.Fatal(err)
	}
	argv := append(append(append([]string{}, shell.argv...), path), args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append(scriptEnv(t, shell, home), env...)
	cmd.Dir = home
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return scriptResult{code, out.String(), errOut.String()}
}

// scriptEnv is the environment a script runs in, with home as the user's
// home folder and a PATH without nearhost.
func scriptEnv(t *testing.T, shell scriptShell, home string) []string {
	t.Helper()
	if runtime.GOOS != "windows" {
		env := []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		if shell.powerShell() {
			// PowerShell keeps its caches under the XDG folders, which
			// would otherwise land in home.
			dir := filepath.Join(os.TempDir(), "nearhost-test-powershell")
			env = append(env, "XDG_CONFIG_HOME="+dir, "XDG_DATA_HOME="+dir, "XDG_CACHE_HOME="+dir,
				"POWERSHELL_TELEMETRY_OPTOUT=1", "POWERSHELL_UPDATECHECK=Off")
		}
		return env
	}
	// Windows needs much of its environment, such as SystemRoot, to run
	// anything, so this keeps it but for what the scripts read.
	drop := map[string]bool{"HOME": true, "USERPROFILE": true, "PATH": true, "NEARHOST_SOCKET": true, "CLAUDECODE": true,
		"CLAUDE_CODE_SESSION_ID": true, "XDG_STATE_HOME": true, "SSH_CONNECTION": true}
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !drop[strings.ToUpper(k)] {
			env = append(env, kv)
		}
	}
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	path := []string{filepath.Join(root, "System32"), root, filepath.Join(root, "System32", "WindowsPowerShell", "v1.0")}
	for _, name := range []string{shell.argv[0], "git"} {
		if p, err := exec.LookPath(name); err == nil {
			path = append(path, filepath.Dir(p))
		}
	}
	return append(env, "HOME="+home, "USERPROFILE="+home, "PATH="+strings.Join(path, string(os.PathListSeparator)))
}

// eachShell runs f as a subtest in each of scriptShells.
func eachShell(t *testing.T, f func(t *testing.T, shell scriptShell)) {
	t.Helper()
	for _, shell := range scriptShells(t) {
		t.Run(shell.name, func(t *testing.T) { f(t, shell) })
	}
}

// scriptServer serves origin on home/.nearhost/<id>.sock, with mini's
// projects.
func scriptServer(t *testing.T, home, id, origin string, review bool) (*Server, *clock) {
	t.Helper()
	return scriptServerOf(t, home, id, origin, review, fakeSource{origin: mini})
}

func scriptServerOf(t *testing.T, home, id, origin string, review bool, src Source) (*Server, *clock) {
	t.Helper()
	return scriptServerWith(t, home, id, origin, review, Options{Source: src})
}

// scriptServerWith is scriptServerOf with opts, which may add a Doctor or a
// Reload; its Laptop and Now are set here.
func scriptServerWith(t *testing.T, home, id, origin string, review bool, opts Options) (*Server, *clock) {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	c := &clock{now: time.Now()}
	opts.Laptop, opts.Now = "dev@"+id, c.Now
	s := New(opts)
	if review {
		s.SetReviewer(&fakeReviewer{})
	}
	if err := s.Listen(origin, filepath.Join(home, ".nearhost", id+".sock")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, c
}

var proposalID = regexp.MustCompile(`"id":"([0-9a-f]+)"`)

func TestScriptFindsTheSocketAndReadsStatus(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptServer(t, home, "k3f9q2", shell.origin(), true)
		r := shell.run(t, home, nil, "socket")
		if r.code != 0 || !strings.Contains(r.stdout, filepath.Join(home, ".nearhost", "k3f9q2.sock")+"\n") || !strings.Contains(r.stdout, `"origin":"`+shell.origin()+`"`) {
			t.Fatalf("socket: %+v", r)
		}
		os.MkdirAll(filepath.Join(home, "code", "myapp", "src"), 0o755)
		r = shell.run(t, home, nil, "status", "--all")
		if r.code != 0 || !strings.Contains(r.stdout, `"name":"inner"`) {
			t.Fatalf("status --all: %+v", r)
		}
		r = shell.run(t, home, nil, "status", "/home/dev/code/myapp/src")
		if r.code != 1 || !strings.Contains(r.stderr, "is not a directory here") {
			t.Fatalf("status of a path not here: %+v", r)
		}
	})
}

func TestScriptProposesAndWaitsForTheAnswer(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, c := scriptServer(t, home, "k3f9q2", shell.origin(), true)
		app := filepath.Join(home, "my app")
		os.Mkdir(app, 0o755)
		r := shell.run(t, home, nil, "propose", "--web", "5173", "--name", `the "app"`, app)
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil {
			t.Fatalf("propose: %+v", r)
		}
		id := m[1]
		s.mu.Lock()
		p := s.proposals[id]
		s.mu.Unlock()
		if p.Path != app || p.Web != 5173 || p.Name != `the "app"` {
			t.Fatalf("proposed %+v", p.Proposal)
		}

		go func() {
			time.Sleep(200 * time.Millisecond)
			s.Accept(id, "myapp")
		}()
		r = shell.run(t, home, nil, "wait", id)
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"accepted"`) || !strings.Contains(r.stdout, `"url":"https://myapp.test"`) {
			t.Fatalf("wait: %+v", r)
		}

		r = shell.run(t, home, nil, "propose", app)
		id = proposalID.FindStringSubmatch(r.stdout)[1]
		s.Decline(id, "no ports found")
		if r := shell.run(t, home, nil, "wait", id); r.code != 6 || !strings.Contains(r.stdout, `"reason":"no ports found"`) {
			t.Fatalf("declined: %+v", r)
		}

		r = shell.run(t, home, nil, "propose", app)
		id = proposalID.FindStringSubmatch(r.stdout)[1]
		c.add(10 * time.Minute)
		if r := shell.run(t, home, nil, "wait", id); r.code != 7 || !strings.Contains(r.stdout, `"state":"expired"`) {
			t.Fatalf("expired: %+v", r)
		}
	})
}

func TestScriptReportsAProjectThatExists(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir := filepath.Join(home, "inner")
		os.Mkdir(dir, 0o755)
		real, _ := filepath.EvalSymlinks(dir)
		scriptServerOf(t, home, "k3f9q2", shell.origin(), true, fakeSource{shell.origin(): {{Name: "inner", Path: real, URL: "https://inner.test", State: "running"}}})
		r := shell.run(t, home, nil, "propose", dir)
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"exists"`) || !strings.Contains(r.stdout, "https://inner.test") {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptSaysWhenNearhostRunsWithoutItsInterface(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptServer(t, home, "k3f9q2", shell.origin(), false)
		if r := shell.run(t, home, nil, "propose", home); r.code != 3 || !strings.Contains(r.stdout, "Nearhost on dev@k3f9q2 has no page or window to ask you in") {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptAsksWhichLaptopWhenSeveralAnswer(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptServer(t, home, "aaaaaa", shell.origin(), true)
		scriptServer(t, home, "bbbbbb", shell.origin(), true)
		r := shell.run(t, home, nil, "socket")
		a, b := filepath.Join(home, ".nearhost", "aaaaaa.sock"), filepath.Join(home, ".nearhost", "bbbbbb.sock")
		if r.code != 4 || !strings.Contains(r.stderr, "Nearhost answers here from 2 machines, and no app or interface is open on either. Ask the user which to use:\n") ||
			!strings.Contains(r.stderr, "\n1. this machine (") || !strings.HasSuffix(strings.SplitN(r.stderr, "\n", 3)[1], ": NEARHOST_SOCKET="+a) ||
			!strings.Contains(r.stderr, ": NEARHOST_SOCKET="+b+"\n") {
			t.Fatalf("%+v", r)
		}
		if r := shell.run(t, home, []string{"NEARHOST_SOCKET=" + b}, "socket"); r.code != 0 || !strings.Contains(r.stdout, `"laptop":"dev@bbbbbb"`) || r.stderr != "" {
			t.Fatalf("with NEARHOST_SOCKET: %+v", r)
		}
	})
}

// core describes a Nearhost the skill's script finds: forwarded from the
// laptop over SSH (origin a server name) or the machine's own (origin
// local), with an interface attached or not.
type core struct {
	id, origin, machine string
	attached, networked bool
}

// scriptCore serves c on home/.nearhost/<c.id>.sock.
func scriptCore(t *testing.T, home string, c core) *Server {
	t.Helper()
	s, _ := scriptServerWith(t, home, c.id, c.origin, true, Options{
		Source: fakeSource{c.origin: mini}, Machine: c.machine,
		Attached:  func() bool { return c.attached },
		Networked: func() bool { return c.networked },
	})
	return s
}

// stubSocket answers every request on home/.nearhost/<id>.sock with status
// and body, as an older or a refusing Nearhost does.
func stubSocket(t *testing.T, home, id string, status int, body string) string {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
	path := filepath.Join(home, ".nearhost", id+".sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body))
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return path
}

// deadSocket leaves a socket nothing answers on, as an ended run does.
func deadSocket(t *testing.T, home, id string) {
	t.Helper()
	os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
	l, err := net.Listen("unix", filepath.Join(home, ".nearhost", id+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	l.Close()
}

func sockPath(home, id string) string { return filepath.Join(home, ".nearhost", id+".sock") }

func TestScriptUsesTheAttachedCore(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		for _, tc := range []struct {
			name           string
			cores          []core
			want, wantLine string
		}{
			{"own", []core{{"aaaaaa", "mini", "artemis", false, false}, {"bbbbbb", config.LocalServer, "leto", true, true}},
				"bbbbbb", "Using Nearhost on leto: its app is open. NEARHOST_SOCKET="},
			{"forwarded", []core{{"aaaaaa", config.LocalServer, "leto", false, true}, {"bbbbbb", "mini", "artemis", true, false}},
				"bbbbbb", "Using Nearhost on artemis: its app is open. NEARHOST_SOCKET="},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := shortDir(t)
				for _, c := range tc.cores {
					scriptCore(t, home, c)
				}
				// A socket left by an ended run and one that wants a token
				// this machine lacks are no choices.
				deadSocket(t, home, "cccccc")
				stubSocket(t, home, "dddddd", http.StatusUnauthorized, `{"error":"no token"}`)
				r := shell.run(t, home, nil, "socket")
				if r.code != 0 || !strings.HasPrefix(r.stdout, sockPath(home, tc.want)+"\n") || r.stderr != tc.wantLine+sockPath(home, tc.want)+"\n" {
					t.Fatalf("%+v", r)
				}
			})
		}
	})
}

func TestScriptPrefersTheLaptopWhenBothAreAttached(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		// The own core's socket sorts first, so the choice is not the
		// order the sockets are found in.
		scriptCore(t, home, core{"aaaaaa", config.LocalServer, "leto", true, true})
		scriptCore(t, home, core{"zzzzzz", "mini", "artemis", true, false})
		r := shell.run(t, home, nil, "socket")
		if r.code != 0 || !strings.HasPrefix(r.stdout, sockPath(home, "zzzzzz")+"\n") ||
			r.stderr != "Using Nearhost on artemis, the laptop: apps are open on both. NEARHOST_SOCKET="+sockPath(home, "zzzzzz")+"\n" {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptAsksWhereWhenNoneIsAttached(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		for _, tc := range []struct {
			name  string
			cores []core
			want  func(home string) string
		}{
			{"networked", []core{{"aaaaaa", config.LocalServer, "leto", false, true}, {"bbbbbb", "mini", "artemis", false, false}},
				func(home string) string {
					return "Nearhost answers here from 2 machines, and no app or interface is open on either. Ask the user which to use:\n" +
						"1. artemis (the laptop, over SSH): NEARHOST_SOCKET=" + sockPath(home, "bbbbbb") + "\n" +
						"2. leto (this machine, networked, for a paired device such as a tablet): NEARHOST_SOCKET=" + sockPath(home, "aaaaaa") + "\n"
				}},
			{"not networked", []core{{"aaaaaa", config.LocalServer, "leto.lan", false, false}, {"bbbbbb", "mini", "artemis.local", false, false}},
				func(home string) string {
					return "Nearhost answers here from 2 machines, and no app or interface is open on either. Ask the user which to use:\n" +
						"1. artemis (the laptop, over SSH): NEARHOST_SOCKET=" + sockPath(home, "bbbbbb") + "\n" +
						"2. leto (this machine): NEARHOST_SOCKET=" + sockPath(home, "aaaaaa") + "\n"
				}},
			{"three", []core{{"aaaaaa", config.LocalServer, "leto", false, true}, {"bbbbbb", "mini", "mini", false, false}, {"cccccc", "mini", "artemis", false, false}},
				func(home string) string {
					return "Nearhost answers here from 3 machines, and no app or interface is open on any. Ask the user which to use:\n" +
						"1. artemis (the laptop, over SSH): NEARHOST_SOCKET=" + sockPath(home, "cccccc") + "\n" +
						"2. mini (the laptop, over SSH): NEARHOST_SOCKET=" + sockPath(home, "bbbbbb") + "\n" +
						"3. leto (this machine, networked, for a paired device such as a tablet): NEARHOST_SOCKET=" + sockPath(home, "aaaaaa") + "\n"
				}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := shortDir(t)
				for _, c := range tc.cores {
					scriptCore(t, home, c)
				}
				deadSocket(t, home, "eeeeee")
				stubSocket(t, home, "ffffff", http.StatusUnauthorized, `{"error":"no token"}`)
				r := shell.run(t, home, nil, "socket")
				if r.code != 4 || r.stdout != "" || r.stderr != tc.want(home) {
					t.Fatalf("got %+v\nwant stderr %q", r, tc.want(home))
				}
			})
		}
	})
}

func TestScriptTreatsAnOlderCoreAsNotAttached(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		t.Run("beside an attached core", func(t *testing.T) {
			home := shortDir(t)
			// An older core's hello has no attached, machine or networked;
			// "attached" inside its laptop's name must not count.
			stubSocket(t, home, "aaaaaa", http.StatusOK, `{"api":1,"interface":true,"laptop":"dev@old,\"attached\":true}","origin":"mini"}`)
			scriptCore(t, home, core{"bbbbbb", config.LocalServer, "leto", true, false})
			r := shell.run(t, home, nil, "socket")
			if r.code != 0 || !strings.HasPrefix(r.stdout, sockPath(home, "bbbbbb")+"\n") || r.stderr != "Using Nearhost on leto: its app is open. NEARHOST_SOCKET="+sockPath(home, "bbbbbb")+"\n" {
				t.Fatalf("%+v", r)
			}
		})
		t.Run("beside a core that is not attached", func(t *testing.T) {
			home := shortDir(t)
			stubSocket(t, home, "aaaaaa", http.StatusOK, `{"api":1,"interface":true,"laptop":"dev@old","origin":"mini"}`)
			scriptCore(t, home, core{"bbbbbb", config.LocalServer, "leto", false, false})
			r := shell.run(t, home, nil, "socket")
			want := "Nearhost answers here from 2 machines, and no app or interface is open on either. Ask the user which to use:\n" +
				"1. dev@old (the laptop, over SSH): NEARHOST_SOCKET=" + sockPath(home, "aaaaaa") + "\n" +
				"2. leto (this machine): NEARHOST_SOCKET=" + sockPath(home, "bbbbbb") + "\n"
			if r.code != 4 || r.stderr != want {
				t.Fatalf("got %+v\nwant stderr %q", r, want)
			}
		})
	})
}

// A socket path with a space, as a Windows home folder can have, ends its
// choice line whole.
func TestScriptChoiceLinesEndWithThePath(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := filepath.Join(shortDir(t), "a b")
		os.Mkdir(home, 0o755)
		scriptCore(t, home, core{"aaaaaa", "mini", "artemis", false, false})
		scriptCore(t, home, core{"bbbbbb", config.LocalServer, "leto", false, false})
		r := shell.run(t, home, nil, "socket")
		if r.code != 4 || !strings.Contains(r.stderr, "1. artemis (the laptop, over SSH): NEARHOST_SOCKET="+sockPath(home, "aaaaaa")+"\n") {
			t.Fatalf("%+v", r)
		}
		// passthrough-close always exits 0, even when it cannot choose.
		if r := shell.run(t, home, nil, "passthrough-close", "abc123"); r.code != 0 {
			t.Fatalf("passthrough-close: %+v", r)
		}
	})
}

// Run by --on, the script cannot be given NEARHOST_SOCKET, which does not
// cross SSH, so with several laptops answering it says the agent must ask
// the user which one, and still exits 4.
func TestScriptOnSaysItCannotChooseALaptop(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptCore(t, home, core{"aaaaaa", "mini", "artemis.local", false, false})
		scriptCore(t, home, core{"bbbbbb", config.LocalServer, "apollo", false, true})
		env := append([]string{fakeSSH(t, shell, home)}, claudeEnv...)
		r := shell.run(t, home, env, "passthrough", "3000", "--on", "apollo")
		if r.code != 4 || !strings.Contains(r.stderr, "--on cannot choose between them") ||
			!strings.Contains(r.stderr, "Ask the user to open Nearhost's app or page on the one to use, then ask again.\n") ||
			!strings.Contains(r.stderr, "\n1. artemis (the laptop, over SSH)\n2. apollo (this machine, networked, for a paired device such as a tablet)\n") ||
			strings.Contains(r.stderr, "NEARHOST_SOCKET") {
			t.Fatalf("%+v", r)
		}
		marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker written for a passthrough that was not asked for: %v", err)
		}
	})
}

// Run by --on, the script on the host applies the same rule first: with
// an app open on one of the cores there, it uses that one.
func TestScriptOnUsesTheAttachedCore(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptCore(t, home, core{"aaaaaa", config.LocalServer, "apollo", false, true})
		rv := &fakeReviewer{}
		p := &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}
		s, _ := scriptServerWith(t, home, "k3f9q2", "mini", false, Options{
			ID: "lid", Source: fakeSource{"mini": mini}, Passer: p, Grants: &fakeGrants{tokens: map[[2]string]string{}},
			Machine: "artemis", Attached: func() bool { return true },
		})
		s.SetReviewer(rv)
		env := append([]string{fakeSSH(t, shell, home)}, claudeEnv...)
		r := shell.run(t, home, env, "passthrough", "3000", "--on", "apollo")
		// The fake ssh runs the host's side with sh, which on Windows spells
		// the home folder its own way (/c/Users/...), so only its end is fixed.
		if r.code != 0 || proposalID.FindStringSubmatch(r.stdout) == nil ||
			!strings.HasPrefix(r.stderr, "Using Nearhost on artemis: its app is open. NEARHOST_SOCKET=") ||
			!strings.HasSuffix(r.stderr, "/.nearhost/k3f9q2.sock\n") {
			t.Fatalf("%+v", r)
		}
		if got := rv.prompts(); len(got) != 1 {
			t.Fatalf("prompts %+v", got)
		}
	})
}

// use records the user's choice among several Nearhosts for the agent's
// session: later runs in it use that one while it answers, and look again,
// saying so, once it does not.
func TestScriptUseRemembersTheChoiceForTheSession(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptCore(t, home, core{"aaaaaa", "mini", "artemis", false, false})
		b := scriptCore(t, home, core{"bbbbbb", config.LocalServer, "leto", false, false})
		a, bs := sockPath(home, "aaaaaa"), sockPath(home, "bbbbbb")

		if r := shell.run(t, home, nil, "use", bs); r.code != 1 || !strings.Contains(r.stderr, "NEARHOST_SOCKET") {
			t.Fatalf("use without a session: %+v", r)
		}
		if r := shell.run(t, home, claudeEnv, "use", filepath.Join(home, ".nearhost", "nothing.sock")); r.code != 2 {
			t.Fatalf("use of a socket nothing answers on: %+v", r)
		}
		if r := shell.run(t, home, claudeEnv, "socket"); r.code != 4 {
			t.Fatalf("before use: %+v", r)
		}
		if r := shell.run(t, home, claudeEnv, "use", bs); r.code != 0 || !strings.Contains(r.stdout, "leto") {
			t.Fatalf("use: %+v", r)
		}
		if r := shell.run(t, home, claudeEnv, "socket"); r.code != 0 || !strings.HasPrefix(r.stdout, bs+"\n") || r.stderr != "" {
			t.Fatalf("after use: %+v", r)
		}
		// Another session has not chosen, and NEARHOST_SOCKET wins over the
		// choice.
		if r := shell.run(t, home, []string{"CLAUDE_CODE_SESSION_ID=s2"}, "socket"); r.code != 4 {
			t.Fatalf("another session: %+v", r)
		}
		if r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + a}, claudeEnv...), "socket"); r.code != 0 || !strings.HasPrefix(r.stdout, a+"\n") {
			t.Fatalf("NEARHOST_SOCKET: %+v", r)
		}

		b.Close()
		r := shell.run(t, home, claudeEnv, "socket")
		if r.code != 0 || !strings.HasPrefix(r.stdout, a+"\n") || !strings.Contains(r.stderr, "The Nearhost chosen for this session no longer answers") {
			t.Fatalf("chosen one gone: %+v", r)
		}
		if r := shell.run(t, home, claudeEnv, "socket"); r.code != 0 || r.stderr != "" {
			t.Fatalf("forgotten: %+v", r)
		}
	})
}

// A follow-up by id goes to the Nearhost that knows the id, though another
// is picked now: its app opened since, or none is open.
func TestScriptFollowsAnIdToItsCore(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		for _, attached := range []bool{true, false} {
			t.Run(fmt.Sprint("attached=", attached), func(t *testing.T) {
				home := shortDir(t)
				// The id lives on this machine's own core, which takes a
				// Windows path as it is; the other is the laptop's, forwarded.
				scriptCore(t, home, core{"aaaaaa", "mini", "artemis", attached, false})
				b := scriptCore(t, home, core{"bbbbbb", config.LocalServer, "leto", false, false})
				app := filepath.Join(home, "app")
				os.Mkdir(app, 0o755)
				r := shell.run(t, home, []string{"NEARHOST_SOCKET=" + sockPath(home, "bbbbbb")}, "propose", app)
				m := proposalID.FindStringSubmatch(r.stdout)
				if m == nil {
					t.Fatalf("propose: %+v", r)
				}
				go func() {
					time.Sleep(200 * time.Millisecond)
					b.Accept(m[1], "myapp")
				}()
				r = shell.run(t, home, nil, "wait", m[1])
				if r.code != 0 || !strings.Contains(r.stdout, `"state":"accepted"`) {
					t.Fatalf("wait: %+v", r)
				}
				if r := shell.run(t, home, nil, "wait", "ffff"); r.code != 1 || !strings.Contains(r.stdout, "no such proposal") {
					t.Fatalf("an id nothing knows: %+v", r)
				}
			})
		}
	})
}

// A follow-up by id tries each Nearhost in turn while the answer is a 404:
// here the first two do not know the id and the third does, with nothing
// chosen and with another chosen by use.
func TestScriptFollowsAnIdPastCoresThatDoNotKnowIt(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		for _, chosen := range []bool{false, true} {
			t.Run(fmt.Sprint("chosen=", chosen), func(t *testing.T) {
				home := shortDir(t)
				scriptCore(t, home, core{"aaaaaa", "mini", "artemis", false, false})
				scriptCore(t, home, core{"bbbbbb", "mini", "berlin", false, false})
				c := scriptCore(t, home, core{"cccccc", config.LocalServer, "leto", false, false})
				app := filepath.Join(home, "app")
				os.Mkdir(app, 0o755)
				r := shell.run(t, home, []string{"NEARHOST_SOCKET=" + sockPath(home, "cccccc")}, "propose", app)
				m := proposalID.FindStringSubmatch(r.stdout)
				if m == nil {
					t.Fatalf("propose: %+v", r)
				}
				env := claudeEnv
				if chosen {
					if r := shell.run(t, home, env, "use", sockPath(home, "aaaaaa")); r.code != 0 {
						t.Fatalf("use: %+v", r)
					}
				}
				go func() {
					time.Sleep(200 * time.Millisecond)
					c.Accept(m[1], "myapp")
				}()
				r = shell.run(t, home, env, "wait", m[1])
				if r.code != 0 || !strings.Contains(r.stdout, `"state":"accepted"`) {
					t.Fatalf("wait: %+v", r)
				}
			})
		}
	})
}

// use keeps the socket as an absolute path, whatever directory it was run
// in, and the end of the session forgets the choice.
func TestScriptUseKeepsAnAbsolutePathUntilTheSessionEnds(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptCore(t, home, core{"aaaaaa", "mini", "artemis", false, false})
		scriptCore(t, home, core{"bbbbbb", config.LocalServer, "leto", false, false})
		cf := filepath.Join(home, ".local", "state", "nearhost", "chosen", "s1")
		for _, arg := range []string{
			filepath.Join(".nearhost", "bbbbbb.sock"),
			"." + string(filepath.Separator) + filepath.Join(".nearhost", "bbbbbb.sock"),
		} {
			if r := shell.run(t, home, claudeEnv, "use", arg); r.code != 0 {
				t.Fatalf("use %s: %+v", arg, r)
			}
			data, err := os.ReadFile(cf)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.TrimSpace(string(data))
			want, _ := filepath.EvalSymlinks(sockPath(home, "bbbbbb"))
			if gotReal, _ := filepath.EvalSymlinks(got); !filepath.IsAbs(got) || gotReal != want || strings.Contains(got, string(filepath.Separator)+"."+string(filepath.Separator)) {
				t.Fatalf("use %s keeps the choice as %q, want the absolute %q", arg, got, want)
			}
		}
		if r := shell.run(t, home, claudeEnv, "passthrough-close", "--session", "s1"); r.code != 0 {
			t.Fatalf("close: %+v", r)
		}
		if _, err := os.Stat(cf); !os.IsNotExist(err) {
			t.Errorf("the choice is left after the session ended: %v", err)
		}
	})
}

// fakeCurl is a directory with a curl that logs its arguments and exits with
// FAKE_CURL_RC, answering 204, and a uname that says os.
func fakeCurl(t *testing.T, os_ string) (dir, log string) {
	t.Helper()
	dir = shortDir(t)
	log = filepath.Join(dir, "curl.log")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("curl", `echo "$*" >> "`+log+`"
[ "${FAKE_CURL_RC:-0}" = 0 ] || exit "$FAKE_CURL_RC"
printf '\n204'
`)
	write("uname", "echo "+os_+"\n")
	return dir, log
}

// A close that times out may have closed nothing, so it fails and is tried
// again; a socket nothing listens on is left by a Nearhost that ended.
func TestScriptOnCloseFailsOnATimeout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("--on runs nearhost.sh on a POSIX host")
	}
	home := shortDir(t)
	deadSocket(t, home, "aaaaaa")
	bin, _ := fakeCurl(t, "Linux")
	env := []string{"SSH_CONNECTION=10.0.0.2 50000 10.0.0.9 22", "PATH=" + bin + ":/usr/bin:/bin"}
	args := []string{"--remote", "claude-code", "s1", "passthrough-close", "--session", "s1"}
	if r := shScript.run(t, home, append(env, "FAKE_CURL_RC=28"), args...); r.code != 1 {
		t.Fatalf("a timeout: %+v", r)
	}
	if r := shScript.run(t, home, append(env, "FAKE_CURL_RC=7"), args...); r.code != 0 {
		t.Fatalf("nothing listening: %+v", r)
	}
}

// Git Bash on Windows sees a Windows Nearhost's socket as a plain file: it is
// still asked to close a session's passthroughs, and a plain file elsewhere
// is not.
func TestScriptCloseAsksWindowsSocketsInGitBash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("--on runs nearhost.sh on a POSIX host")
	}
	for _, tc := range []struct {
		uname string
		asked bool
	}{{"MINGW64_NT-10.0", true}, {"Linux", false}} {
		t.Run(tc.uname, func(t *testing.T) {
			home := shortDir(t)
			os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
			os.WriteFile(sockPath(home, "aaaaaa"), nil, 0o600)
			bin, log := fakeCurl(t, tc.uname)
			env := []string{"SSH_CONNECTION=10.0.0.2 50000 10.0.0.9 22", "PATH=" + bin + ":/usr/bin:/bin"}
			r := shScript.run(t, home, env, "--remote", "claude-code", "s1", "passthrough-close", "--session", "s1")
			data, _ := os.ReadFile(log)
			if asked := strings.Contains(string(data), "DELETE"); r.code != 0 || asked != tc.asked {
				t.Fatalf("%+v: curl log %q, want asked=%v", r, data, tc.asked)
			}
		})
	}
}

// gitBashBin is a directory with a uname that says os, a curl that logs its
// arguments and any body it reads on stdin before it runs the real curl,
// and, when cygpath is set, a cygpath that puts C: before a path, as Git
// Bash's turns /c/Users/x into C:/Users/x.
func gitBashBin(t *testing.T, os_ string, cygpath bool) (dir, log string) {
	t.Helper()
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl is not installed")
	}
	dir = shortDir(t)
	log = filepath.Join(dir, "curl.log")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("uname", "echo "+os_+"\n")
	write("curl", `printf '%s\n' "$*" >> "`+log+`"
case " $* " in
*" @- "*)
	body=$(cat)
	printf '%s\n' "$body" >> "`+log+`"
	printf '%s' "$body" | exec "`+curl+`" "$@"
	;;
esac
exec "`+curl+`" "$@"
`)
	if cygpath {
		write("cygpath", `[ "$1" = -m ] || exit 1
printf 'C:%s\n' "$2"
`)
	}
	return dir, log
}

// Git Bash on a Windows server sees C:\Users\x as /c/Users/x, which the
// core does not take: status, propose and open send C:/Users/x instead.
// Elsewhere, and in Git Bash without cygpath or pwd -W, paths go as they are.
func TestScriptSendsWindowsPathsFromGitBash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fakes a Git Bash with sh")
	}
	for _, tc := range []struct {
		uname   string
		cygpath bool
		drive   string
	}{{"MINGW64_NT-10.0", true, "C:"}, {"MSYS_NT-10.0", true, "C:"}, {"MINGW64_NT-10.0", false, ""}, {"Linux", true, ""}} {
		t.Run(fmt.Sprintf("%s cygpath=%v", tc.uname, tc.cygpath), func(t *testing.T) {
			home := shortDir(t)
			docScript(t, home, config.LocalServer, true)
			bin, log := gitBashBin(t, tc.uname, tc.cygpath)
			env := append([]string{"PATH=" + bin + ":/usr/bin:/bin"}, claudeEnv...)
			app := filepath.Join(home, "app")
			real := filepath.Join(realDir(t, home), "app")
			doc := docFile(t, app, "plan.md")
			ceiling := "GIT_CEILING_DIRECTORIES=" + filepath.Dir(realDir(t, home))

			shScript.run(t, home, env, "status", app)
			shScript.run(t, home, env, "propose", app)
			shScript.run(t, home, append([]string{ceiling}, env...), "open", doc)
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			got := string(data)
			for _, want := range []string{
				"path=" + tc.drive + app + " ",
				"real=" + tc.drive + real + " ",
				`{"path":"` + tc.drive + app + `","real":"` + tc.drive + real + `"`,
				`{"path":"` + tc.drive + real + `/plan.md","root":"` + tc.drive + real + `"`,
			} {
				if !strings.Contains(got, want) {
					t.Errorf("curl log lacks %q:\n%s", want, got)
				}
			}
			if tc.drive == "" && strings.Contains(got, "C:") {
				t.Errorf("curl log has a drive:\n%s", got)
			}
		})
	}
}

func TestScriptFollowsAPassthroughToItsCore(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, p, _, _ := passScript(t, home, "mini", true)
		scriptCore(t, home, core{"aaaaaa", config.LocalServer, "leto", true, false})
		ks := sockPath(home, "k3f9q2")
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + ks}, claudeEnv...), "passthrough", "3000")
		m := proposalID.FindStringSubmatch(r.stdout)
		if m == nil {
			t.Fatalf("passthrough: %+v", r)
		}
		if err := s.AnswerPassthrough(context.Background(), m[1], AnswerYes); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, claudeEnv, "passthrough-wait", m[1])
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) {
			t.Fatalf("passthrough-wait: %+v", r)
		}
		marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		if data, err := os.ReadFile(marker); err != nil || string(data) != ks+"\n" {
			t.Fatalf("marker %q: %v", data, err)
		}
		r = shell.run(t, home, claudeEnv, "passthrough-close", m[1])
		if r.code != 0 || len(p.closed()) != 1 || p.closed()[0] != m[1] {
			t.Fatalf("close: %+v, closed %v", r, p.closed())
		}
	})
}

// recordingSocket answers every request on home/.nearhost/<id>.sock with
// status and an empty JSON object, and gives what was asked of it.
func recordingSocket(t *testing.T, home, id string, status int) func() []string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	stub := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		w.WriteHeader(status)
		if status != http.StatusNoContent {
			w.Write([]byte("{}"))
		}
	}
	os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
	l, err := net.Listen("unix", sockPath(home, id))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(stub)}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// A session's end closes its passthroughs on every Nearhost that answers,
// not just those its marker names.
func TestScriptClosesASessionOnEveryCore(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		a := recordingSocket(t, home, "aaaaaa", http.StatusNoContent)
		b := recordingSocket(t, home, "bbbbbb", http.StatusNoContent)
		deadSocket(t, home, "cccccc")
		dir := filepath.Join(home, ".local", "state", "nearhost", "sessions")
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, "s1"), []byte(sockPath(home, "aaaaaa")+"\n"), 0o600)
		r := shell.run(t, home, nil, "passthrough-close", "--session", "s1")
		want := []string{"DELETE /v1/passthroughs?session=s1"}
		if r.code != 0 || !slices.Equal(a(), want) || !slices.Equal(b(), want) {
			t.Fatalf("%+v: a %v b %v", r, a(), b())
		}
		if _, err := os.Stat(filepath.Join(dir, "s1")); !os.IsNotExist(err) {
			t.Fatalf("marker left: %v", err)
		}
	})
}

// A marker whose new version cannot be written stays as it was: it is
// replaced only by a version that was written whole, never emptied, and
// what it holds is tried again.
func TestScriptCloseKeepsTheMarkerWhenItCannotRewriteIt(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		recordingSocket(t, home, "aaaaaa", http.StatusNoContent)
		recordingSocket(t, home, "bbbbbb", http.StatusBadGateway)
		dir := filepath.Join(home, ".local", "state", "nearhost", "sessions")
		os.MkdirAll(dir, 0o700)
		marker := filepath.Join(dir, "s1")
		want := sockPath(home, "aaaaaa") + "\n" + sockPath(home, "bbbbbb") + "\n"
		os.WriteFile(marker, []byte(want), 0o600)
		// The new version's place is taken by a folder that is not empty.
		if err := os.MkdirAll(filepath.Join(marker+".new", "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		if r := shell.run(t, home, nil, "passthrough-close", "--session", "s1"); r.code != 0 {
			t.Fatalf("%+v", r)
		}
		if got, err := os.ReadFile(marker); err != nil || string(got) != want {
			t.Fatalf("the marker holds %q (%v), want it as it was, %q", got, err, want)
		}
		if _, err := os.Stat(marker + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("the lock was left: %v", err)
		}
		// With the way clear, the closed line goes and the other stays.
		os.RemoveAll(marker + ".new")
		if r := shell.run(t, home, nil, "passthrough-close", "--session", "s1"); r.code != 0 {
			t.Fatalf("%+v", r)
		}
		if got, err := os.ReadFile(marker); err != nil || string(got) != sockPath(home, "bbbbbb")+"\n" {
			t.Fatalf("the marker holds %q (%v), want only bbbbbb's line", got, err)
		}
		if _, err := os.Stat(marker + ".new"); !os.IsNotExist(err) {
			t.Fatalf("the new version was left: %v", err)
		}
	})
}

// Run by --on, the close of a session goes to every Nearhost on the host,
// and fails, to be tried again, unless each that answers accepts it.
func TestScriptOnClosesASessionOnEveryCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("--on runs nearhost.sh on a POSIX host")
	}
	home := shortDir(t)
	env := []string{"SSH_CONNECTION=10.0.0.2 50000 10.0.0.9 22"}
	args := []string{"--remote", "claude-code", "s1", "passthrough-close", "--session", "s1"}
	if r := shScript.run(t, home, env, args...); r.code != 0 {
		t.Fatalf("none answers: %+v", r)
	}
	a := recordingSocket(t, home, "aaaaaa", http.StatusNoContent)
	b := recordingSocket(t, home, "bbbbbb", http.StatusNoContent)
	deadSocket(t, home, "cccccc")
	r := shScript.run(t, home, env, args...)
	want := []string{"DELETE /v1/passthroughs?session=s1"}
	if r.code != 0 || !slices.Equal(a(), want) || !slices.Equal(b(), want) {
		t.Fatalf("%+v: a %v b %v", r, a(), b())
	}
	recordingSocket(t, home, "dddddd", http.StatusInternalServerError)
	if r := shScript.run(t, home, env, args...); r.code != 1 {
		t.Fatalf("one refuses: %+v", r)
	}
}

func TestScriptSkipsSocketsNothingAnswersOn(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptServer(t, home, "k3f9q2", shell.origin(), true)
		// A socket a run that has ended left, as sshd leaves them.
		l, err := net.Listen("unix", filepath.Join(home, ".nearhost", "zzzzzz.sock"))
		if err != nil {
			t.Fatal(err)
		}
		l.(*net.UnixListener).SetUnlinkOnClose(false)
		l.Close()
		if r := shell.run(t, home, nil, "socket"); r.code != 0 || !strings.Contains(r.stdout, "k3f9q2.sock") {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptSaysWhatToDoWhenNoNearhostAnswers(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	home := shortDir(t)
	r := runScript(t, home, []string{"SSH_CONNECTION=10.0.0.2 50000 10.0.0.9 22"}, "propose", home)
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	if r.code != 2 || !strings.Contains(r.stderr, "start nearhost there and connect this server: select "+host+" and press c, or, while Nearhost has nothing to serve, press c on its first screen and choose "+host+".") ||
		!strings.Contains(r.stderr, "nearhost add --server ") {
		t.Fatalf("on a server: %+v", r)
	}
	// Without SSH_CONNECTION, as in an agent's remote session that is not
	// ssh, this may be a server or a machine without Nearhost: the message
	// gives both.
	r = runScript(t, home, nil, "status")
	for _, want := range []string{
		"No Nearhost reaches this machine.",
		"If you reach it from a laptop that runs Nearhost, connect it there: start nearhost, select " + host + " and press c, or, while Nearhost has nothing to serve, press c on its first screen and choose " + host + ". Then ask again.",
		"If " + host + " is not in Nearhost yet, run this on the laptop: nearhost add --server " + host + " ",
		"To serve projects on this machine itself, install Nearhost here: https://nearhost.dev/docs/",
	} {
		if r.code != 2 || !strings.Contains(r.stderr, want) {
			t.Fatalf("without ssh, want %q in %+v", want, r)
		}
	}
}

func TestScriptRefusesAnAPIItDoesNotSpeak(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("curl is not installed")
		}
		home := shortDir(t)
		os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
		l, err := net.Listen("unix", filepath.Join(home, ".nearhost", "k3f9q2.sock"))
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"api":2,"interface":true,"laptop":"dev@future","origin":"mini"}`))
		})}
		go srv.Serve(l)
		defer srv.Close()
		if r := shell.run(t, home, nil, "socket"); r.code != 5 || !strings.Contains(r.stderr, "update the nearhost plugin") {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptStatusFailsWhenNoProjectHoldsThePath(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptServer(t, home, "k3f9q2", shell.origin(), true)
		r := shell.run(t, home, nil, "status", home)
		if r.code != 1 || !strings.Contains(r.stdout, "no project holds") {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptFindsAProjectFromASymlinkedDirectory(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		real := filepath.Join(home, "code", "inner")
		os.MkdirAll(real, 0o755)
		resolved, _ := filepath.EvalSymlinks(real)
		link := filepath.Join(home, "link")
		testutil.Symlink(t, real, link)
		s, _ := scriptServerOf(t, home, "k3f9q2", shell.origin(), true, fakeSource{shell.origin(): {{Name: "inner", Path: resolved, URL: "https://inner.test"}}})
		if r := shell.run(t, home, nil, "status", link); r.code != 0 || !strings.Contains(r.stdout, `"name":"inner"`) {
			t.Fatalf("status from the link: %+v", r)
		}
		if r := shell.run(t, home, nil, "propose", link); r.code != 0 || !strings.Contains(r.stdout, `"state":"exists"`) {
			t.Fatalf("propose from the link: %+v", r)
		}
		other := filepath.Join(home, "other")
		os.Mkdir(other, 0o755)
		testutil.Symlink(t, other, filepath.Join(home, "otherlink"))
		r := shell.run(t, home, nil, "propose", filepath.Join(home, "otherlink"))
		id := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || id == nil {
			t.Fatalf("propose a new one from a link: %+v", r)
		}
		s.mu.Lock()
		got := s.proposals[id[1]].Path
		s.mu.Unlock()
		if got != filepath.Join(home, "otherlink") {
			t.Fatalf("proposed %q, want the path as the agent sees it", got)
		}
	})
}

func TestScriptProposesAPathWithATab(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		if runtime.GOOS == "windows" {
			t.Skip("Windows names have no tabs")
		}
		s, _ := scriptServer(t, home, "k3f9q2", shell.origin(), true)
		dir := filepath.Join(home, "a\tb")
		os.Mkdir(dir, 0o755)
		r := shell.run(t, home, nil, "propose", dir)
		id := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || id == nil {
			t.Fatalf("%+v", r)
		}
		s.mu.Lock()
		got := s.proposals[id[1]].Path
		s.mu.Unlock()
		if !strings.HasSuffix(got, string(filepath.Separator)+"a\tb") {
			t.Fatalf("proposed %q", got)
		}
	})
}

func TestScriptNamesTheProposedPathWhenNoNearhostAnswers(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	home := shortDir(t)
	dir := filepath.Join(home, "proj")
	os.Mkdir(dir, 0o755)
	r := runScript(t, home, []string{"SSH_CONNECTION=10.0.0.2 50000 10.0.0.9 22"}, "propose", dir)
	if r.code != 2 || !strings.Contains(r.stderr, "proj\n") {
		t.Fatalf("%+v", r)
	}
}

// scriptProject makes a directory that Nearhost holds as origin's project
// myapp.
func scriptProject(t *testing.T, home, origin string) (dir string, src Source) {
	t.Helper()
	dir = filepath.Join(home, "myapp")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(dir)
	return dir, fakeSource{origin: {{Name: "myapp", Path: real, URL: "https://myapp.test", State: "running"}}}
}

func TestScriptDoctorPrintsFindings(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir, src := scriptProject(t, home, shell.origin())
		d := &fakeDoctor{findings: []doctor.Finding{{ID: "routes.stale-port", Severity: "warning", Project: "myapp", Message: "nothing listens"}}}
		scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{Source: src, Doctor: d})
		r := shell.run(t, home, nil, "doctor", dir)
		if r.code != 0 || !strings.Contains(r.stdout, `"findings"`) || !strings.Contains(r.stdout, "routes.stale-port") {
			t.Fatalf("doctor: %+v", r)
		}

		other := shortDir(t)
		scriptServerWith(t, other, "z9", shell.origin(), true, Options{Source: src})
		r = shell.run(t, other, nil, "doctor", ".")
		if r.code != 5 || !strings.Contains(r.stderr, "update Nearhost") || !strings.Contains(r.stderr, "doctor") {
			t.Fatalf("without a doctor: %+v", r)
		}
	})
}

func TestScriptReloadAndWait(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir, src := scriptProject(t, home, shell.origin())
		rl := &fakeReloader{}
		rl.answer(waiting, nil)
		s, _ := scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{Source: src, Reload: rl})
		r := shell.run(t, home, nil, "reload", dir)
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil || !strings.Contains(r.stdout, `"state":"pending"`) {
			t.Fatalf("reload: %+v", r)
		}
		id := m[1]

		go func() {
			time.Sleep(200 * time.Millisecond)
			s.ChangeAnswered("myapp", "b", true)
		}()
		if r := shell.run(t, home, nil, "wait", id); r.code != 0 || !strings.Contains(r.stdout, `"state":"accepted"`) {
			t.Fatalf("wait: %+v", r)
		}

		rl.answer(Reloaded{Items: []string{"a.example.com"}, SHA256: "c"}, nil)
		first := proposalID.FindStringSubmatch(shell.run(t, home, nil, "reload", dir).stdout)[1]
		rl.answer(Reloaded{Items: []string{"b.example.com"}, SHA256: "d"}, nil)
		if r := shell.run(t, home, nil, "reload", dir); r.code != 0 || proposalID.FindStringSubmatch(r.stdout)[1] == first {
			t.Fatalf("changed reload: %+v", r)
		}
		if r := shell.run(t, home, nil, "wait", first); r.code != 8 || !strings.Contains(r.stdout, `"state":"superseded"`) {
			t.Fatalf("superseded: %+v", r)
		}
	})
}

func TestScriptReloadUnderUp(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir, src := scriptProject(t, home, shell.origin())
		rl := &fakeReloader{}
		rl.answer(waiting, nil)
		scriptServerWith(t, home, "k3f9q2", shell.origin(), false, Options{Source: src, Reload: rl})
		if r := shell.run(t, home, nil, "reload", dir); r.code != 3 {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptReloadDeclined(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir, src := scriptProject(t, home, shell.origin())
		rl := &fakeReloader{}
		rl.answer(Reloaded{Declined: true}, nil)
		scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{Source: src, Reload: rl})
		if r := shell.run(t, home, nil, "reload", dir); r.code != 6 || !strings.Contains(r.stdout, `"state":"declined"`) {
			t.Fatalf("%+v", r)
		}
	})
}

// A Nearhost from before the doctor answers GET /v1 without capabilities.
// The skill runs doctor after an add and skips it on exit status 5.
func TestScriptDoctorOnANearhostWithoutCapabilities(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("curl is not installed")
		}
		home := shortDir(t)
		os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
		l, err := net.Listen("unix", filepath.Join(home, ".nearhost", "k3f9q2.sock"))
		if err != nil {
			t.Fatal(err)
		}
		var calls []string
		var mu sync.Mutex
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls = append(calls, r.URL.Path)
			mu.Unlock()
			w.Write([]byte(`{"api":1,"interface":true,"laptop":"dev@older","origin":"mini"}`))
		})}
		go srv.Serve(l)
		defer srv.Close()
		for _, cmd := range []string{"doctor", "reload"} {
			if r := shell.run(t, home, nil, cmd, home); r.code != 5 || !strings.Contains(r.stderr, "Nearhost on dev@older doesn't support "+cmd) {
				t.Fatalf("%s: %+v", cmd, r)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		for _, c := range calls {
			if c != "/v1" {
				t.Fatalf("called %s", c)
			}
		}
	})
}

// The script waits for the doctor, a reload and a notification longer than
// the server gives them, so it reads the server's answer rather than giving
// up first.
func TestScriptWaitsForTheDoctorReloadAndNotifyLongerThanTheServer(t *testing.T) {
	for file, call := range map[string]string{
		script:   `(?s)\n%s\)\n.*?\bcall "\$SOCK" ([0-9]+) `,
		psScript: `(?s)\n\t'%s' \{\n.*?\b(?:Invoke-PathCall|Invoke-Api) [^\n]*?-Limit ([0-9]+) `,
	} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		// A Windows checkout may have CRLF line endings.
		data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
		// notify.Service.Send answers within 10 seconds.
		for cmd, server := range map[string]time.Duration{"doctor": doctorTimeout, "reload": reloadTimeout, "notify": 10 * time.Second} {
			m := regexp.MustCompile(fmt.Sprintf(call, cmd)).FindSubmatch(data)
			if m == nil {
				t.Fatalf("no call in %s of %s", cmd, filepath.Base(file))
			}
			secs, _ := strconv.Atoi(string(m[1]))
			if time.Duration(secs)*time.Second <= server {
				t.Errorf("%s in %s: the script waits %ds, the server up to %s", cmd, filepath.Base(file), secs, server)
			}
		}
	}
}

// An id or port with a trailing newline is a usage error, not one the
// script passes on: .NET's $ would match before that newline.
func TestScriptRefusesATrailingNewline(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		for _, args := range [][]string{{"wait", "abc\n"}, {"passthrough-wait", "abc\n"}, {"open-wait", "abc\n"}, {"passthrough", "3000\n"}} {
			if r := shell.run(t, home, nil, args...); r.code != 1 || r.stdout != "" {
				t.Errorf("%q: %+v", args, r)
			}
		}
	})
}

// The skill runs nearhost.ps1 on Windows and nearhost.sh everywhere else,
// and lets Claude Code run either without asking, from Bash or PowerShell.
func TestSkillRunsThePowerShellScriptOnWindows(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(script), "..", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill := strings.ReplaceAll(string(data), "\r\n", "\n")
	front, _, ok := strings.Cut(strings.TrimPrefix(skill, "---\n"), "\n---\n")
	if !ok {
		t.Fatal("SKILL.md has no frontmatter")
	}
	// Git Bash would drop backslashes, so the path has slashes, quoted.
	ps := `powershell -NoProfile -ExecutionPolicy Bypass -File "${CLAUDE_SKILL_DIR}/scripts/nearhost.ps1" *`
	for _, want := range []string{"Bash(sh ${CLAUDE_SKILL_DIR}/scripts/nearhost.sh *)", "Bash(" + ps + ")", "PowerShell(" + ps + ")"} {
		if !strings.Contains(front+"\n", "\n  - "+want+"\n") {
			t.Errorf("allowed-tools lacks %s", want)
		}
	}
	if !strings.Contains(skill, "On Windows (not inside WSL), run `powershell -NoProfile -ExecutionPolicy Bypass -File \"<this skill's directory>/scripts/nearhost.ps1\" <command>`; everywhere else, `sh <this skill's directory>/scripts/nearhost.sh <command>`") {
		t.Error("the skill does not say which script to run where")
	}
	if strings.Contains(skill, "sh .../nearhost.sh") {
		t.Error("a step runs nearhost.sh on every platform")
	}
	// The nearhost program is on a Windows laptop's PATH too, so a step that
	// means the script must not read as that program.
	for _, cmd := range []string{"socket", "status", "propose", "wait", "doctor", "reload", "passthrough", "open", "notify"} {
		if regexp.MustCompile("`nearhost " + cmd + "\\b").MatchString(skill) {
			t.Errorf("a step names the script as `nearhost %s`, which is the nearhost program", cmd)
		}
	}
	if strings.Contains(skill, `\scripts\`) {
		t.Error("a path to the script has backslashes, which Git Bash drops")
	}
}

// On the laptop with the nearhost program but no Nearhost running, both
// scripts say to add the project and start it.
func TestScriptSaysNearhostIsNotRunningHere(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		bin := filepath.Join(home, "bin")
		if err := os.Mkdir(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		name, text := "nearhost", "#!/bin/sh\n"
		if runtime.GOOS == "windows" {
			name, text = "nearhost.cmd", "@echo off\r\n"
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte(text), 0o700); err != nil {
			t.Fatal(err)
		}
		path := bin + string(os.PathListSeparator) + "/usr/bin:/bin"
		if runtime.GOOS == "windows" {
			path = bin + string(os.PathListSeparator) + filepath.Join(os.Getenv("SystemRoot"), "System32")
		}
		r := shell.run(t, home, []string{"PATH=" + path}, "status")
		if r.code != 2 || r.stderr != "Nearhost is not running on this machine. Run: nearhost add <path>, then start nearhost to serve it.\n" {
			t.Fatalf("%+v", r)
		}
	})
}

// Windows is only ever the laptop, so without the nearhost program
// nearhost.ps1 says to install it, where nearhost.sh walks through a server
// too.
func TestPowerShellScriptSaysNearhostIsNotInstalled(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	for _, shell := range powerShells(t) {
		t.Run(shell.name, func(t *testing.T) {
			r := shell.run(t, shortDir(t), nil, "status")
			if r.code != 2 || r.stderr != "Nearhost is not installed on this machine. To serve projects here, install it: https://nearhost.dev/docs/\n" {
				t.Fatalf("%+v", r)
			}
		})
	}
}

// The skill's instructions for what the script answers. A reload re-reads
// .nearhostrc and nothing else, so only the findings about that file call
// for one; and after an add the doctor waits while the project starts, for
// about 30 seconds at most, since a degraded or stopped project never runs,
// and is skipped on a Nearhost without it.
func TestSkillReloadsOnlyForTheFileAndDoctorsAfterTheStart(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(script), "..", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill := strings.ReplaceAll(string(data), "\r\n", "\n")
	if regexp.MustCompile("kind `nearhost`, run[^\n]*reload").MatchString(skill) {
		t.Error("the skill reloads for every fix of kind nearhost")
	}
	reload := regexp.MustCompile("(?m)^[0-9]\\. [^\n]*`nearhostrc.pending`[^\n]*`nearhostrc.not-applied`[^\n]*reload .")
	if !reload.MatchString(skill) {
		t.Error("the skill does not reload for nearhostrc.pending and nearhostrc.not-applied")
	}
	add := regexp.MustCompile("(?m)^6\\. On `\"state\":\"accepted\"`.*$").FindString(skill)
	status, doctor := strings.Index(add, "`<script> status`"), strings.Index(add, "`<script> doctor .`")
	if status < 0 || doctor < status || !strings.Contains(add, "status 5") {
		t.Errorf("after an add: %q", add)
	}
	if !regexp.MustCompile("while its `state` is `starting`").MatchString(add) ||
		!regexp.MustCompile(`\b30 seconds\b`).MatchString(add) ||
		!strings.Contains(add, "whatever") {
		t.Errorf("after an add: %q", add)
	}
}

// dash exits on a failed shift, so a flag without its value must be checked
// first: it is a usage error (1), which the skill does not read as "no
// Nearhost reachable" (2). Skipped where dash is absent.
func TestScriptFlagWithoutItsValueIsAUsageErrorInEveryShell(t *testing.T) {
	shells := scriptShells(t)
	if _, err := exec.LookPath("dash"); err == nil && runtime.GOOS != "windows" {
		shells = append(shells, scriptShell{"dash", []string{"dash"}, script})
	}
	home := shortDir(t)
	for _, shell := range shells {
		for flag, want := range map[string]string{"--web": "--web needs a port", "--name": "--name needs a name"} {
			r := runScriptIn(t, shell, home, nil, "propose", flag)
			if r.code != 1 || !strings.Contains(r.stderr, want) {
				t.Fatalf("%s %s: %+v", shell.name, flag, r)
			}
		}
	}
}

// Without curl the script says so, rather than that Nearhost is not running.
func TestScriptWithoutCurlSaysSo(t *testing.T) {
	shells := scriptShells(t)
	if _, err := exec.LookPath("dash"); err == nil && runtime.GOOS != "windows" {
		shells = append(shells, scriptShell{"dash", []string{"dash"}, script})
	}
	home := shortDir(t)
	for _, shell := range shells {
		for _, cmd := range []string{"socket", "status", "propose", "wait", "doctor", "reload"} {
			args := []string{cmd}
			if cmd == "wait" {
				args = append(args, "abc123")
			}
			r := runScriptIn(t, shell, home, []string{"PATH=/nonexistent"}, args...)
			if r.code != 2 || !strings.Contains(r.stderr, "curl is needed") || strings.Contains(r.stderr, "not running") {
				t.Fatalf("%s %s: %+v", shell.name, cmd, r)
			}
		}
	}
}

// passScript serves origin like scriptServerWith, with a fake Passer and
// Grants and the install id "lid".
func passScript(t *testing.T, home, origin string, review bool) (*Server, *fakePasser, *fakeGrants, *fakeReviewer) {
	t.Helper()
	p := &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}
	g := &fakeGrants{tokens: map[[2]string]string{}}
	s, _ := scriptServerWith(t, home, "k3f9q2", origin, review, Options{ID: "lid", Source: fakeSource{origin: mini}, Passer: p, Grants: g})
	var rv *fakeReviewer
	if review {
		rv = &fakeReviewer{}
		s.SetReviewer(rv)
	}
	return s, p, g, rv
}

// claudeEnv is the environment of a Claude Code session s1.
var claudeEnv = []string{"CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=s1"}

// tokenPath is where the skill keeps requester's token for install id lid.
func tokenPath(home, requester string) string {
	return filepath.Join(home, ".local", "state", "nearhost", "tokens", "lid", requester)
}

// storeToken writes a token the way the skill does.
func storeToken(t *testing.T, home, requester, tok string) {
	t.Helper()
	path := tokenPath(home, requester)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScriptPassthroughOpen(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		r := shell.run(t, home, claudeEnv, "passthrough", "3000", "--label", "browser preview")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || !strings.Contains(r.stdout, `"url":"http://localhost:3000/"`) {
			t.Fatalf("passthrough: %+v", r)
		}
		opens := p.opened()
		if len(opens) != 1 || opens[0].Requester != "claude-code" || opens[0].Session != "s1" || opens[0].Remote != 3000 || opens[0].Label != "browser preview" {
			t.Fatalf("opened %+v", opens)
		}
		marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		data, err := os.ReadFile(marker)
		if err != nil || string(data) != filepath.Join(home, ".nearhost", "k3f9q2.sock")+"\n" {
			t.Fatalf("marker %q: %v", data, err)
		}
		testutil.WantPerm(t, marker, 0o600)
	})
}

// A label reaches Nearhost byte for byte, backslashes and quotes too, in
// every awk the script may meet: mawk on Debian and Ubuntu servers once
// read "\\\\" in gsub's replacement as one backslash.
func TestScriptPassthroughLabelEscapes(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		labels := []string{`a\b`, `a\"b`, `a\\b`, `"q"`, `end\`}
		for i, label := range labels {
			r := shell.run(t, home, claudeEnv, "passthrough", strconv.Itoa(3000+i), "--label", label)
			if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) {
				t.Fatalf("label %q: %+v", label, r)
			}
			if opens := p.opened(); len(opens) != i+1 || opens[i].Label != label {
				t.Fatalf("label %q: opened %+v", label, opens)
			}
		}
	})
}

// A label with a control character in it still travels as valid JSON, so
// Nearhost says what is wrong with it rather than that the body is broken.
func TestScriptPassthroughLabelWithAControlCharacter(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		passScript(t, home, "mini", false)
		r := shell.run(t, home, claudeEnv, "passthrough", "3000", "--label", "a\x01b\x1bc")
		if r.code == 0 || !strings.Contains(r.stdout+r.stderr, "printable characters") {
			t.Fatalf("passthrough: %+v", r)
		}
	})
}

func TestScriptPassthroughPromptThenAlways(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, g, rv := passScript(t, home, "mini", true)
		// The skill's directories are made private even when they exist already.
		tokens := filepath.Join(home, ".local", "state", "nearhost", "tokens")
		if err := os.MkdirAll(tokens, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(tokens), 0o755); err != nil {
			t.Fatal(err)
		}
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil || !strings.Contains(r.stdout, `"expires_at"`) || strings.Contains(r.stdout, `"state"`) {
			t.Fatalf("passthrough: %+v", r)
		}
		id := m[1]
		if got := rv.prompts(); len(got) != 1 || got[0].ID != id || got[0].Requester != "claude-code" {
			t.Fatalf("prompts %+v", got)
		}
		if err := s.AnswerPassthrough(context.Background(), id, AnswerAlways); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, claudeEnv, "passthrough-wait", id)
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || strings.Contains(r.stdout+r.stderr, "tok-1") || !json.Valid([]byte(r.stdout)) {
			t.Fatalf("passthrough-wait: %+v", r)
		}
		tok, err := os.ReadFile(tokenPath(home, "claude-code"))
		if err != nil || strings.TrimSpace(string(tok)) != "tok-1" {
			t.Fatalf("token %q: %v", tok, err)
		}
		testutil.WantPerm(t, tokenPath(home, "claude-code"), 0o600)
		for _, dir := range []string{filepath.Dir(tokenPath(home, "claude-code")), tokens, filepath.Dir(tokens)} {
			testutil.WantPerm(t, dir, 0o700)
		}
		if _, err := os.Stat(filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")); err != nil {
			t.Fatalf("no marker: %v", err)
		}
		if got := g.allowed(); len(got) != 1 {
			t.Fatalf("allowed %v", got)
		}
		// The token now opens the next one at once, with no prompt.
		r = shell.run(t, home, claudeEnv, "passthrough", "3001")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || len(rv.prompts()) != 1 {
			t.Fatalf("with the token: %+v", r)
		}
	})
}

func TestScriptPassthroughReplyToken(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, _, _ := passScript(t, home, "mini", true)
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		id := proposalID.FindStringSubmatch(r.stdout)[1]
		if err := s.AnswerPassthrough(context.Background(), id, AnswerAlways); err != nil {
			t.Fatal(err)
		}
		// The repeat request is answered with the open record, token included.
		r = shell.run(t, home, claudeEnv, "passthrough", "3000")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || strings.Contains(r.stdout+r.stderr, "tok-1") || strings.Contains(r.stdout, "token") {
			t.Fatalf("repeat: %+v", r)
		}
		if json.Valid([]byte(r.stdout)) == false {
			t.Fatalf("not JSON: %q", r.stdout)
		}
		if tok, err := os.ReadFile(tokenPath(home, "claude-code")); err != nil || strings.TrimSpace(string(tok)) != "tok-1" {
			t.Fatalf("token %q: %v", tok, err)
		}
	})
}

func TestScriptPassthroughDeclinedExpired(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, c := scriptServerWith(t, home, "k3f9q2", "mini", true, Options{ID: "lid", Source: fakeSource{"mini": mini},
			Passer: &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}, Grants: &fakeGrants{tokens: map[[2]string]string{}}})
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		id := proposalID.FindStringSubmatch(r.stdout)[1]
		if err := s.AnswerPassthrough(context.Background(), id, AnswerNo); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, claudeEnv, "passthrough-wait", id)
		if r.code != 6 || !strings.Contains(r.stdout, `"state":"declined"`) || strings.Contains(r.stdout, `"reason"`) || r.stderr != "" {
			t.Fatalf("declined: %+v", r)
		}
		// A No holds back the next request for backoff.
		c.add(backoff)
		r = shell.run(t, home, claudeEnv, "passthrough", "3001")
		id = proposalID.FindStringSubmatch(r.stdout)[1]
		c.add(11 * time.Minute)
		r = shell.run(t, home, claudeEnv, "passthrough-wait", id)
		if r.code != 7 || !strings.Contains(r.stdout, `"state":"expired"`) {
			t.Fatalf("expired: %+v", r)
		}
	})
}

func TestScriptPassthroughOpenFailedIsNoDecline(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, p, _, _ := passScript(t, home, "mini", true)
		p.err = errors.New(`ssh: listen tcp 127.0.0.1:3000, "bind": address already in use`)
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		id := proposalID.FindStringSubmatch(r.stdout)[1]
		if err := s.AnswerPassthrough(context.Background(), id, AnswerYes); err == nil {
			t.Fatal("the open did not fail")
		}
		r = shell.run(t, home, claudeEnv, "passthrough-wait", id)
		want := `Nearhost could not open the port: ssh: listen tcp 127.0.0.1:3000, "bind": address already in use`
		if r.code != 1 || !strings.Contains(r.stdout, `"state":"declined"`) || strings.TrimSpace(r.stderr) != want {
			t.Fatalf("failed open: %+v", r)
		}
	})
}

func TestScriptPassthroughTokenNotInArguments(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, _, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-secret"
		storeToken(t, home, "claude-code", "tok-secret")
		if runtime.GOOS == "windows" {
			t.Skip("the curl that records its arguments is a sh script")
		}
		// A curl that records its arguments, as ps would show them.
		bin := filepath.Join(home, "bin")
		if err := os.Mkdir(bin, 0o700); err != nil {
			t.Fatal(err)
		}
		args := filepath.Join(home, "args")
		real, err := exec.LookPath("curl")
		if err != nil {
			t.Skip("no curl")
		}
		wrapper := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>" + args + "\nexec " + real + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(wrapper), 0o700); err != nil {
			t.Fatal(err)
		}
		r := shell.run(t, home, append([]string{"PATH=" + bin + ":/usr/bin:/bin"}, claudeEnv...), "passthrough", "3000")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) {
			t.Fatalf("passthrough: %+v", r)
		}
		seen, err := os.ReadFile(args)
		if err != nil || !strings.Contains(string(seen), "/v1/passthroughs") {
			t.Fatalf("curl was not called: %q %v", seen, err)
		}
		if strings.Contains(string(seen), "tok-secret") {
			t.Fatalf("the token is in curl's arguments:\n%s", seen)
		}
	})
}

func TestScriptPassthroughRevokedToken(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, _, _, rv := passScript(t, home, "mini", true)
		storeToken(t, home, "claude-code", "revoked")
		posts, front := countPosts(t, home)
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "passthrough", "3000")
		if r.code != 0 || proposalID.FindStringSubmatch(r.stdout) == nil || strings.Contains(r.stdout, `"state"`) {
			t.Fatalf("passthrough: %+v", r)
		}
		if _, err := os.Stat(tokenPath(home, "claude-code")); !os.IsNotExist(err) {
			t.Fatalf("the revoked token stayed: %v", err)
		}
		if got := rv.prompts(); len(got) != 1 {
			t.Fatalf("prompts %+v", got)
		}
		if n := posts(); n != 2 {
			t.Fatalf("the server saw %d passthrough requests, want 2", n)
		}
	})
}

func TestScriptPassthroughAgent(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, p, g, _ := passScript(t, home, "mini", true)
		g.tokens[[2]string{"mini", "agent"}] = "tok-agent"
		storeToken(t, home, "agent", "tok-agent")
		r := shell.run(t, home, nil, "passthrough", "3000")
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil || strings.Contains(r.stdout, `"state"`) {
			t.Fatalf("a token was sent: %+v", r)
		}
		if err := s.AnswerPassthrough(context.Background(), m[1], AnswerYes); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, nil, "passthrough-wait", m[1])
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) {
			t.Fatalf("wait: %+v", r)
		}
		if got := p.opened(); len(got) != 1 || got[0].Requester != "agent" || got[0].Session != "" {
			t.Fatalf("opened %+v", got)
		}
		if tok, _ := os.ReadFile(tokenPath(home, "agent")); strings.TrimSpace(string(tok)) != "tok-agent" {
			t.Fatalf("the agent's token file changed: %q", tok)
		}
		if entries, _ := os.ReadDir(filepath.Join(home, ".local", "state", "nearhost", "sessions")); len(entries) != 0 {
			t.Fatalf("a marker without a session: %v", entries)
		}
	})
}

func TestScriptPassthroughNotConnected(t *testing.T) {
	home := shortDir(t)
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	r := runScript(t, home, []string{"SSH_CONNECTION=1.2.3.4 5 6.7.8.9 22"}, "passthrough", "3000")
	want := "Nearhost isn't connected to this server. On your laptop, select " + host + " in Nearhost and press c, then ask again. Or forward it yourself: ssh -N -L 3000:localhost:3000 " + host + "\n"
	if r.code != 2 || r.stderr != want {
		t.Fatalf("%+v, want %q", r, want)
	}
}

func TestScriptPassthroughOldNearhost(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptServer(t, home, "k3f9q2", "mini", true)
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		r := shell.run(t, home, nil, "passthrough", "3000")
		want := "Nearhost on dev@k3f9q2 is too old for passthrough; update it there. Meanwhile, forward it yourself: ssh -N -L 3000:localhost:3000 " + host + "\n"
		if r.code != 5 || r.stderr != want {
			t.Fatalf("%+v, want %q", r, want)
		}
	})
}

func TestScriptPassthroughCloseSession(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		if r.code != 0 {
			t.Fatalf("passthrough: %+v", r)
		}
		marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		r = shell.run(t, home, nil, "passthrough-close", "--session", "s1")
		if r.code != 0 || len(p.closed()) != 1 {
			t.Fatalf("close: %+v, closed %v", r, p.closed())
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed: %v", err)
		}

		// With no marker it neither scans ~/.nearhost nor waits.
		dead, err := net.Listen("unix", filepath.Join(home, ".nearhost", "dead.sock"))
		if err != nil {
			t.Fatal(err)
		}
		defer dead.Close()
		var mu sync.Mutex
		dials := 0
		go func() {
			for {
				c, err := dead.Accept()
				if err != nil {
					return
				}
				mu.Lock()
				dials++
				mu.Unlock()
				c.Close()
			}
		}()
		// PowerShell takes most of a second to start, more on Windows, but
		// still well inside the hook's 3 seconds.
		limit := 1500 * time.Millisecond
		if shell.powerShell() {
			limit = 2500 * time.Millisecond
		}
		start := time.Now()
		r = shell.run(t, home, nil, "passthrough-close", "--session", "none")
		mu.Lock()
		defer mu.Unlock()
		if r.code != 0 || time.Since(start) > limit || dials != 0 || len(p.closed()) != 1 {
			t.Fatalf("no marker: %+v after %v, %d dials", r, time.Since(start), dials)
		}
	})
}

func TestScriptPassthroughCloseByID(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, p, _, _ := passScript(t, home, "mini", true)
		r := shell.run(t, home, nil, "passthrough", "3000")
		id := proposalID.FindStringSubmatch(r.stdout)[1]
		if err := s.AnswerPassthrough(context.Background(), id, AnswerYes); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, nil, "passthrough-close", id)
		if r.code != 0 || len(p.closed()) != 1 || p.closed()[0] != id {
			t.Fatalf("close: %+v, closed %v", r, p.closed())
		}
		// An id nothing knows still exits 0.
		if r = shell.run(t, home, nil, "passthrough-close", "ffff"); r.code != 0 {
			t.Fatalf("unknown id: %+v", r)
		}
	})
}

func TestScriptPassthroughXDGStateHome(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		state := filepath.Join(shortDir(t), "xdg")
		_, _, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		path := filepath.Join(state, "nearhost", "tokens", "lid", "claude-code")
		os.MkdirAll(filepath.Dir(path), 0o700)
		os.WriteFile(path, []byte("tok-x\n"), 0o600)
		env := append([]string{"XDG_STATE_HOME=" + state}, claudeEnv...)
		r := shell.run(t, home, env, "passthrough", "3000")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) {
			t.Fatalf("passthrough: %+v", r)
		}
		marker := filepath.Join(state, "nearhost", "sessions", "s1")
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("no marker under XDG_STATE_HOME: %v", err)
		}
		if _, err := os.Stat(filepath.Join(home, ".local")); err == nil {
			t.Fatal("wrote under ~/.local")
		}
		r = shell.run(t, home, env, "passthrough-close", "--session", "s1")
		if r.code != 0 {
			t.Fatalf("close: %+v", r)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed: %v", err)
		}
	})
}

// countPosts proxies home's socket k3f9q2 through a second socket the
// script finds instead, and returns a func counting the POSTs to
// the given path that went through it, /v1/passthroughs by default.
func countPosts(t *testing.T, home string, path ...string) (posts func() int, front string) {
	t.Helper()
	counted := "/v1/passthroughs"
	if len(path) > 0 {
		counted = path[0]
	}
	return countCalls(t, home, "POST", counted)
}

// countCalls is countPosts for requests of any method to counted.
func countCalls(t *testing.T, home, method, counted string) (calls func() int, front string) {
	t.Helper()
	real := filepath.Join(home, ".nearhost", "k3f9q2.sock")
	front = filepath.Join(home, "front.sock")
	ln, err := net.Listen("unix", front)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	n := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == method && r.URL.Path == counted {
			mu.Lock()
			n++
			mu.Unlock()
		}
		r.RequestURI = ""
		r.URL.Scheme, r.URL.Host = "http", "nearhost"
		resp, err := client(real).Do(r)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}, front
}

func TestScriptPassthroughPendingMarker(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, _, _ := passScript(t, home, "mini", true)
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		id := proposalID.FindStringSubmatch(r.stdout)[1]
		marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("no marker while pending: %v", err)
		}
		if r = shell.run(t, home, nil, "passthrough-close", "--session", "s1"); r.code != 0 {
			t.Fatalf("close: %+v", r)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed: %v", err)
		}
		if err := s.AnswerPassthrough(context.Background(), id, AnswerYes); err == nil {
			t.Fatal("the request was still pending after its session closed")
		}
	})
}

func TestScriptPassthroughNotConnectedAnswer(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		p.err = fmt.Errorf("dial: %w", ErrNotConnected)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		host, _ := os.Hostname()
		host, _, _ = strings.Cut(host, ".")
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		want := "Nearhost isn't connected to this server. On your laptop, select " + host + " in Nearhost and press c, then ask again. Or forward it yourself: ssh -N -L 3000:localhost:3000 " + host + "\n"
		if r.code != 2 || r.stderr != want {
			t.Fatalf("%+v, want %q", r, want)
		}
	})
}

func TestScriptPassthroughBadPort(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		passScript(t, home, "mini", true)
		for _, port := range []string{"03000", "0", "70000", "abc"} {
			if r := shell.run(t, home, claudeEnv, "passthrough", port); r.code != 1 || r.stdout != "" {
				t.Errorf("port %s: %+v", port, r)
			}
		}
	})
}

// fakeSSH puts an ssh in home/bin, which drops its options, -- and the host,
// then runs the rest with sh -c under SSH_CONNECTION=fake, stdin passed
// through, as ssh runs a command on a server. It leaves home/ssh-ran when it
// runs, and the command it was given in home/ssh-cmd. It returns the PATH to
// run shell's script with.
func fakeSSH(t *testing.T, shell scriptShell, home string) string {
	t.Helper()
	return fakeSSHWith(t, shell, home, `while [ $# -gt 0 ]; do
	case $1 in
	-o) shift 2 ;;
	--) shift; break ;;
	-*) shift ;;
	*) break ;;
	esac
done
shift
printf '%s\n' "$@" >'`+filepath.Join(home, "ssh-cmd")+`'
SSH_CONNECTION=fake exec sh -c "$*"
`)
}

// fakeSSHWith is fakeSSH with body as what the ssh does after noting it ran.
func fakeSSHWith(t *testing.T, shell scriptShell, home, body string) string {
	t.Helper()
	return fakeSSHIn(t, shell, home, filepath.Join(home, "bin"), body)
}

// fakeSSHIn is fakeSSHWith with the ssh in dir. On Windows, where
// nearhost.ps1 runs ssh.exe, it is dir\ssh.cmd, which runs body with Git for
// Windows' sh, as the server's sh. Git Bash sees a Windows socket as a plain
// file, so there the script it is fed tests sockets with [ -e ] rather than
// [ -S ], as a server's sh would find them; with no sh, or one that cannot
// reach the test's Nearhost when it has one, the test skips, or fails in CI.
func fakeSSHIn(t *testing.T, shell scriptShell, home, dir, body string) string {
	t.Helper()
	return fakeCommandIn(t, shell, home, dir, "ssh", ": >'"+filepath.Join(home, "ssh-ran")+"'\n", body)
}

// fakeCommandIn puts a command name in dir that runs first, then body, as
// fakeSSHIn does for ssh, and returns the PATH to run shell's script with.
func fakeCommandIn(t *testing.T, shell scriptShell, home, dir, name, first, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(fakeCommandPath(dir, name), []byte("#!/bin/sh\n"+first+body), 0o755); err != nil {
			t.Fatal(err)
		}
		return "PATH=" + dir + ":/usr/bin:/bin"
	}
	sh, dirs := gitSh(t, home)
	script := filepath.Join(dir, name+".sh")
	src := first + "sed 's/\\[ -S /[ -e /g' | {\n" + body + "\n}\n"
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := "@set \"PATH=" + dirs + ";%PATH%\"\r\n@\"" + sh + "\" \"" + script + "\" %*\r\n@exit %ERRORLEVEL%\r\n"
	if err := os.WriteFile(fakeCommandPath(dir, name), []byte(cmd), 0o755); err != nil {
		t.Fatal(err)
	}
	path := ""
	for _, kv := range scriptEnv(t, shell, home) {
		if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, "PATH") {
			path = v
		}
	}
	return "PATH=" + dir + ";" + path
}

// fakeSSHPath is the fake ssh fakeSSHIn puts in dir, as Get-Command ssh
// finds it.
func fakeSSHPath(dir string) string {
	return fakeCommandPath(dir, "ssh")
}

// fakeCommandPath is the fake command name fakeCommandIn puts in dir.
func fakeCommandPath(dir, name string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(dir, name+".cmd")
	}
	return filepath.Join(dir, name)
}

// gitSh finds Git for Windows' sh, before the scripts' PATH drops it, and
// the folders it needs on PATH, for the fake ssh to run nearhost.sh with as
// the server would. When home has a Nearhost socket, that sh must reach it
// as the fake ssh's nearhost.sh does, with [ -e ] and curl --unix-socket;
// otherwise, or with no sh, the test skips rather than fake the server. In
// CI it fails instead, as needSh does: the --on cases must not pass on
// Windows by not running.
func gitSh(t *testing.T, home string) (sh, dirs string) {
	t.Helper()
	sh = needSh(t, "to run nearhost.sh on the fake ssh's server")
	list := []string{filepath.Dir(sh)}
	if usr := filepath.Join(filepath.Dir(sh), "..", "usr", "bin"); dirExists(usr) {
		list = append(list, filepath.Clean(usr))
	}
	dirs = strings.Join(list, ";")
	socks, _ := filepath.Glob(filepath.Join(home, ".nearhost", "*.sock"))
	if len(socks) > 0 {
		probe := exec.Command(sh, "-c", `[ -e "$1" ] && curl -s --max-time 2 --unix-socket "$1" http://nearhost/v1 >/dev/null`, "sh", socks[0])
		probe.Env = append(os.Environ(), "PATH="+dirs+";"+os.Getenv("PATH"))
		if out, err := probe.CombinedOutput(); err != nil {
			skip := t.Skipf
			if os.Getenv("CI") != "" {
				skip = t.Fatalf
			}
			skip("Git for Windows' sh cannot reach a Windows socket as the fake ssh's nearhost.sh does ([ -e ] and curl --unix-socket: %v %s), so it cannot play the server", err, out)
		}
	}
	return sh, dirs
}

// needSh finds sh, Git for Windows' on Windows, which the test needs for
// why. With none it skips, but in CI, where Windows runners have Git for
// Windows, it fails: those cases must not pass by not running.
func needSh(t *testing.T, why string) string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatalf("no sh (Git for Windows) here %s", why)
		}
		t.Skipf("no sh (Git for Windows) here %s", why)
	}
	return sh
}

// dirExists reports whether dir is a directory.
func dirExists(dir string) bool {
	fi, err := os.Stat(dir)
	return err == nil && fi.IsDir()
}

func TestScriptPassthroughOnAnotherHost(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		env := append([]string{fakeSSH(t, shell, home)}, claudeEnv...)
		// Labels come from text the agent read: none may reach a shell on
		// the host as anything but its bytes, whatever that shell is.
		labels := []string{
			`it's "x" $(id) ` + "`id` \\ ;",
			`a\b`,
			`a\"b`,
			`x\' ; echo INJECTED #`,
		}
		for i, label := range labels {
			r := shell.run(t, home, env, "passthrough", strconv.Itoa(3000+i), "--on", "apollo", "--label", label)
			if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || strings.Contains(r.stdout+r.stderr, "INJECTED\n") {
				t.Fatalf("passthrough --on %q: %+v", label, r)
			}
			opens := p.opened()
			if len(opens) != i+1 || opens[i].Requester != "claude-code" || opens[i].Session != "s1" || opens[i].Remote != 3000+i || opens[i].Label != label {
				t.Fatalf("label %q: opened %+v", label, opens)
			}
			// The command ssh runs on the host is a constant: the login
			// shell there, POSIX or not, sees no argument.
			if cmd, err := os.ReadFile(filepath.Join(home, "ssh-cmd")); err != nil || string(cmd) != "sh -s\n" {
				t.Fatalf("ssh ran %q: %v", cmd, err)
			}
		}
	})
}

func TestScriptPassthroughWaitOnAnotherHost(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, _, rv := passScript(t, home, "mini", true)
		env := append([]string{fakeSSH(t, shell, home)}, claudeEnv...)
		r := shell.run(t, home, env, "passthrough", "3000", "--on", "apollo")
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil {
			t.Fatalf("passthrough --on: %+v", r)
		}
		if got := rv.prompts(); len(got) != 1 || got[0].Requester != "claude-code" {
			t.Fatalf("prompts %+v", got)
		}
		// A request the user is asked about is in the marker too, so the
		// session's end withdraws it.
		marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		want := "ssh " + fakeSSHPath(filepath.Join(home, "bin")) + " apollo\n"
		if data, err := os.ReadFile(marker); err != nil || string(data) != want {
			t.Fatalf("marker %q, want %q: %v", data, want, err)
		}
		if err := s.AnswerPassthrough(context.Background(), m[1], AnswerYes); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, env, "passthrough-wait", m[1], "--on", "apollo")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || !json.Valid([]byte(r.stdout)) {
			t.Fatalf("passthrough-wait --on: %+v", r)
		}
	})
}

func TestScriptOnRefusesAnOptionLikeHost(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		passScript(t, home, "mini", false)
		env := append([]string{fakeSSH(t, shell, home)}, claudeEnv...)
		for _, host := range []string{"-oProxyCommand=x", "a b", "", "a;b", "a'b"} {
			for _, args := range [][]string{{"passthrough", "3000", "--on", host}, {"passthrough-wait", "abc123", "--on", host}} {
				r := shell.run(t, home, env, args...)
				if r.code != 1 || r.stdout != "" {
					t.Errorf("%q: %+v", args, r)
				}
				if _, err := os.Stat(filepath.Join(home, "ssh-ran")); !os.IsNotExist(err) {
					t.Fatalf("%q ran ssh: %v", args, err)
				}
			}
		}
	})
}

func TestScriptOnSaysWhenSSHFails(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		path := fakeSSHWith(t, shell, home, "echo 'ssh: Could not resolve hostname apollo' >&2\necho 'second line' >&2\nexit 255\n")
		r := shell.run(t, home, append([]string{path}, claudeEnv...), "passthrough", "3000", "--on", "apollo")
		want := "SSH could not reach apollo: ssh: Could not resolve hostname apollo\n"
		if r.code != 2 || r.stderr != want || r.stdout != "" {
			t.Fatalf("%+v, want %q", r, want)
		}
	})
}

func TestScriptOnPassesTheRemoteAnswerThrough(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		path := fakeSSHWith(t, shell, home, "echo '{\"error\":\"x\"}'\necho 'No Nearhost reaches this server.' >&2\nexit 2\n")
		r := shell.run(t, home, append([]string{path}, claudeEnv...), "passthrough", "3000", "--on", "apollo")
		if r.code != 2 || r.stdout != "{\"error\":\"x\"}\n" || r.stderr != "No Nearhost reaches this server.\n" {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptRefusesRemoteFromATerminal(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		passScript(t, home, "mini", false)
		r := shell.run(t, home, nil, "--remote", "x", "y", "status")
		if r.code != 1 || r.stdout != "" {
			t.Fatalf("--remote without SSH_CONNECTION: %+v", r)
		}
		// Over SSH, it still takes only the requesters the script sends.
		r = shell.run(t, home, []string{"SSH_CONNECTION=fake"}, "--remote", "../x", "s1", "passthrough", "3000")
		if r.code != 1 || r.stdout != "" {
			t.Fatalf("--remote with a bad requester: %+v", r)
		}
	})
}

// winMkdir is what --on sends a Windows host to make .nearhost there when
// the copy finds none.
const winMkdir = `powershell -NoProfile -Command "New-Item -ItemType Directory -Force $HOME\.nearhost | Out-Null"`

// psID is the id of this nearhost.ps1, which names its copy on a Windows
// host: the first 12 hex digits of its SHA-256.
func psID(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(psScript)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:12]
}

// psCopy is the name of this nearhost.ps1's copy in a Windows host's
// .nearhost.
func psCopy(t *testing.T) string {
	t.Helper()
	return "nearhost-1-" + psID(t) + ".ps1"
}

// winRun is what --on sends a Windows host to run this nearhost.ps1's
// copy, but for the word that carries the arguments.
func winRun(t *testing.T) string {
	t.Helper()
	return `powershell -NoProfile -NonInteractive -ExecutionPolicy Bypass -File .nearhost\` + psCopy(t) + ` --remote --args-b64`
}

// shWord is s single-quoted for sh.
func shWord(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// fakeWindowsHost puts in home/bin an ssh and an scp that answer as those
// of a Windows host, hera, whose default shell has no sh, sharing home as
// its home folder. ssh notes each command it is given in home/ssh-cmds and
// answers sh -s as PowerShell 7 does, that sh is not recognized, or with
// $FAKE_WIN_SH_ERR, as a Windows in another language does; asked -v, it
// prints a POSIX client's line and a POSIX jump host's banner, then
// announces OpenSSH_for_Windows, as Windows' sshd does, on stderr or in
// the file -E names. scp notes
// its arguments in home/scp-args and copies to hera's .nearhost, failing
// while there is none; winMkdir makes it. For winRun, ssh notes the
// arguments' word in home/win-b64 and runs run, with the word in $B64 and
// the copied script in $PS1, and its status comes back as 0 or 1, as a
// Windows host flattens it. It returns the PATH to run shell's script with.
func fakeWindowsHost(t *testing.T, shell scriptShell, home, run string) string {
	t.Helper()
	bin := filepath.Join(home, "bin")
	dir := filepath.Join(home, ".nearhost")
	ps1 := filepath.Join(dir, psCopy(t))
	fakeCommandIn(t, shell, home, bin, "scp", "", `while [ $# -gt 0 ]; do
	case $1 in
	-o) shift 2 ;;
	-*) shift ;;
	*) break ;;
	esac
done
printf '%s\n' "$@" >>`+shWord(filepath.Join(home, "scp-args"))+`
if [ "$2" != `+shWord("hera:.nearhost/"+psCopy(t))+` ]; then
	echo "scp: no such file: $2" >&2
	exit 1
fi
if [ ! -d `+shWord(dir)+` ]; then
	echo 'scp: dest open: No such file or directory' >&2
	exit 1
fi
cp "$1" `+shWord(ps1)+`
`)
	return fakeSSHWith(t, shell, home, `verbose=
log=
while [ $# -gt 0 ]; do
	case $1 in
	-o) shift 2 ;;
	--) shift; break ;;
	-v) verbose=1; shift ;;
	-E) log=$2; shift 2 ;;
	-*) shift ;;
	*) break ;;
	esac
done
shift
printf '%s\n' "$*" >>`+shWord(filepath.Join(home, "ssh-cmds"))+`
if [ -n "$verbose" ]; then
	{
		echo 'OpenSSH_9.6p1, OpenSSL 3.0.13 30 Jan 2024'
		echo 'debug1: Remote protocol version 2.0, remote software version OpenSSH_9.6'
		echo 'debug1: Remote protocol version 2.0, remote software version OpenSSH_for_Windows_9.5'
	} >>"${log:-/dev/stderr}"
fi
if [ "$*" = 'sh -s' ]; then
	cat >/dev/null
	echo "${FAKE_WIN_SH_ERR:-sh: The term 'sh' is not recognized as a name of a cmdlet, function, script file, or executable program.}" >&2
	exit 1
fi
if [ "$*" = exit ]; then
	exit 0
fi
if [ "$*" = `+shWord(winMkdir)+` ]; then
	mkdir -p `+shWord(dir)+`
	exit 0
fi
case "$# $*" in
`+shWord("10 "+winRun(t)+" ")+`*) ;;
*)
	echo 'fake host: not a command --on sends' >&2
	exit 1
	;;
esac
for B64 do :; done
printf '%s' "$B64" >`+shWord(filepath.Join(home, "win-b64"))+`
PS1=`+shWord(ps1)+`
rc=0
(
`+run+`
) </dev/null || rc=$?
[ "$rc" = 0 ] || exit 1
`)
}

// heraHome makes .nearhost in home, as on a Windows host Nearhost has
// connected to.
func heraHome(t *testing.T, home string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// realPS1 is the run for fakeWindowsHost that runs the copied nearhost.ps1
// with pwsh, as powershell runs it on hera, or skips without pwsh, but in
// CI, where the workflow installs it.
func realPS1(t *testing.T) string {
	t.Helper()
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("no pwsh to run nearhost.ps1 on the fake Windows host with")
		}
		t.Skip("no pwsh to run nearhost.ps1 on the fake Windows host with")
	}
	return `SSH_CONNECTION=fake POWERSHELL_TELEMETRY_OPTOUT=1 POWERSHELL_UPDATECHECK=Off ` + shWord(pwsh) +
		` -NoProfile -NonInteractive -ExecutionPolicy Bypass -File "$PS1" --remote --args-b64 "$B64"`
}

// winArgs decodes the word in home/win-b64: the arguments, joined by NUL.
func winArgs(t *testing.T, home string) []string {
	t.Helper()
	word, err := os.ReadFile(filepath.Join(home, "win-b64"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]+$`).Match(word) {
		t.Fatalf("the arguments' word %q is not base64url without padding", word)
	}
	data, err := base64.RawURLEncoding.DecodeString(string(word))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(data), "\x00")
}

// A Windows host has no sh: --on copies nearhost.ps1 there and runs it with
// powershell, and its status is the one the script's last line gives, as
// the host flattens the command's own to 0 or 1.
func TestScriptOnAWindowsHostCopiesAndRunsThePowerShellScript(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		run := realPS1(t)
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		env := append([]string{fakeWindowsHost(t, shell, home, run)}, claudeEnv...)
		r := shell.run(t, home, env, "passthrough", "3000", "--on", "hera")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || strings.Contains(r.stdout, "nearhost-exit") || !json.Valid([]byte(r.stdout)) {
			t.Fatalf("passthrough --on hera: %+v", r)
		}
		if opens := p.opened(); len(opens) != 1 || opens[0].Requester != "claude-code" || opens[0].Session != "s1" || opens[0].Remote != 3000 {
			t.Fatalf("opened %+v", opens)
		}
		want, _ := os.ReadFile(psScript)
		if got, err := os.ReadFile(filepath.Join(home, ".nearhost", psCopy(t))); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("hera has %d bytes of nearhost.ps1, want %d: %v", len(got), len(want), err)
		}
		if args, err := os.ReadFile(filepath.Join(home, "scp-args")); err != nil || !strings.HasSuffix(string(args), "nearhost.ps1\nhera:.nearhost/"+psCopy(t)+"\n") {
			t.Fatalf("scp ran with %q: %v", args, err)
		}
		// The session's end closes it the Windows way, without sh -s first,
		// with the same copy.
		marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		if data, err := os.ReadFile(marker); err != nil || string(data) != "ssh-win "+psID(t)+" "+fakeSSHPath(filepath.Join(home, "bin"))+" hera\n" {
			t.Fatalf("marker %q: %v", data, err)
		}

		// A refusal: no passthrough has the id.
		r = shell.run(t, home, env, "passthrough-wait", "abc123", "--on", "hera")
		if r.code != 1 || strings.Contains(r.stdout, "nearhost-exit") {
			t.Fatalf("passthrough-wait --on hera of an unknown id: %+v", r)
		}

		// A status the host would flatten to 1: no Nearhost answers there.
		// hera has no .nearhost yet, so it is made before the copy. On
		// Windows the fake ssh is a .cmd, and cmd.exe reads the | in the
		// command that makes it as a pipe, where ssh.exe passes it whole, so
		// there the folder is made for it.
		home = shortDir(t)
		if runtime.GOOS == "windows" {
			heraHome(t, home)
		}
		env = append([]string{fakeWindowsHost(t, shell, home, run)}, claudeEnv...)
		r = shell.run(t, home, env, "passthrough", "3000", "--on", "hera")
		if r.code != 2 || !strings.Contains(r.stderr, "No Nearhost reaches this server.") || r.stdout != "" {
			t.Fatalf("passthrough --on hera with no Nearhost there: %+v", r)
		}
		if cmds, err := os.ReadFile(filepath.Join(home, "ssh-cmds")); runtime.GOOS != "windows" && (err != nil || !strings.Contains(string(cmds), "\n"+winMkdir+"\n")) {
			t.Fatalf("ssh ran %q: %v", cmds, err)
		}
		if _, err := os.Stat(filepath.Join(home, ".nearhost", psCopy(t))); err != nil {
			t.Fatalf("the copy after making .nearhost: %v", err)
		}
	})
}

// A run that ends without its last line, nearhost-exit:N, did not finish,
// whatever the host's status.
func TestScriptOnAWindowsHostWithoutTheMarkerFails(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		for _, run := range []string{`echo '{"state":"open"}'`, `echo '{"state":"open"}'; exit 1`, `echo 'nearhost-exit:0'; echo '{"state":"open"}'`} {
			home := shortDir(t)
			heraHome(t, home)
			env := append([]string{fakeWindowsHost(t, shell, home, run)}, claudeEnv...)
			r := shell.run(t, home, env, "passthrough", "3000", "--on", "hera")
			if r.code != 2 || !strings.Contains(r.stderr, "--on hera ran, but Nearhost's script there did not finish") {
				t.Fatalf("%s: %+v", run, r)
			}
			if _, err := os.Stat(filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")); !os.IsNotExist(err) {
				t.Fatalf("%s: marker written: %v", run, err)
			}
		}
	})
}

// cmd and PowerShell each re-parse the command line, and quote differently,
// so the arguments cross as one word that neither reads anything into.
func TestScriptOnAWindowsHostSendsArgumentsWhole(t *testing.T) {
	labels := []string{`my app's "x"`, "caf\u00e9 \u00fcn\u00ef \"x\""}
	eachShell(t, func(t *testing.T, shell scriptShell) {
		for _, label := range labels {
			home := shortDir(t)
			heraHome(t, home)
			env := append([]string{fakeWindowsHost(t, shell, home, `echo '{"state":"open"}'; echo nearhost-exit:0`)}, claudeEnv...)
			r := shell.run(t, home, env, "passthrough", "3000", "--on", "hera", "--label", label)
			if r.code != 0 || r.stdout != "{\"state\":\"open\"}\n" {
				t.Fatalf("%q: %+v", label, r)
			}
			if got, want := winArgs(t, home), []string{"claude-code", "s1", "passthrough", "3000", "--label", label}; !slices.Equal(got, want) {
				t.Fatalf("hera was sent %q, want %q", got, want)
			}
		}
		// nearhost.ps1 there reads them back byte for byte.
		run := realPS1(t)
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		env := append([]string{fakeWindowsHost(t, shell, home, run)}, claudeEnv...)
		for i, label := range labels {
			if r := shell.run(t, home, env, "passthrough", strconv.Itoa(3000+i), "--on", "hera", "--label", label); r.code != 0 {
				t.Fatalf("%q: %+v", label, r)
			}
			if opens := p.opened(); len(opens) != i+1 || opens[i].Label != label || opens[i].Requester != "claude-code" || opens[i].Session != "s1" {
				t.Fatalf("%q: opened %+v", label, opens)
			}
		}
	})
}

// A Windows host in another language says sh is not recognized in its own
// words: --on knows it by the banner its sshd gives, OpenSSH_for_Windows,
// and runs nearhost.ps1 there all the same.
func TestScriptOnALocalisedWindowsHostKnowsItByTheBanner(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		heraHome(t, home)
		env := append([]string{
			fakeWindowsHost(t, shell, home, `echo '{"state":"open"}'; echo nearhost-exit:0`),
			"FAKE_WIN_SH_ERR=sh : Der Begriff \"sh\" wurde nicht als Name eines Cmdlet, einer Funktion, einer Skriptdatei oder eines ausfuehrbaren Programms erkannt.",
		}, claudeEnv...)
		r := shell.run(t, home, env, "passthrough", "3000", "--on", "hera")
		if r.code != 0 || r.stdout != "{\"state\":\"open\"}\n" || strings.Contains(r.stderr, "Begriff") {
			t.Fatalf("passthrough --on a German hera: %+v", r)
		}
		if got := winArgs(t, home); !slices.Equal(got[2:], []string{"passthrough", "3000"}) {
			t.Fatalf("hera was sent %q", got)
		}
	})
}

// A POSIX host whose sh -s fails in words --on does not know is not taken
// for Windows: its banner says so. Nor is a Windows host whose sh, as Git
// for Windows' is, ran the script, which printed what it found: the
// failure and its output are the script's, and pass through.
func TestScriptOnAHostWhoseShFailsStaysPOSIX(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		// ssh -v names the local client first, which on a Windows laptop is
		// OpenSSH_for_Windows too, then each host's software, a jump host's
		// before the target's.
		const local = "OpenSSH_for_Windows_9.5p2, LibreSSL 3.8.2"
		const remote = "debug1: Remote protocol version 2.0, remote software version "
		for _, tc := range []struct{ name, banner, out string }{
			{"POSIX", local + "\n" + remote + "OpenSSH_9.6", ""},
			{"POSIX behind a Windows jump host", local + "\n" + remote + "OpenSSH_for_Windows_9.5\n" + remote + "OpenSSH_9.6", ""},
			{"Windows with sh", local + "\n" + remote + "OpenSSH_for_Windows_9.5", `{"error":"x"}`},
		} {
			home := shortDir(t)
			path := fakeSSHWith(t, shell, home, `verbose=
log=
while [ $# -gt 0 ]; do
	case $1 in
	-o) shift 2 ;;
	--) shift; break ;;
	-v) verbose=1; shift ;;
	-E) log=$2; shift 2 ;;
	-*) shift ;;
	*) break ;;
	esac
done
shift
printf '%s\n' "$*" >>`+shWord(filepath.Join(home, "ssh-cmds"))+`
if [ -n "$verbose" ]; then
	printf '%s\n' `+shWord(tc.banner)+` >>"${log:-/dev/stderr}"
	exit 0
fi
cat >/dev/null
[ -z `+shWord(tc.out)+` ] || echo `+shWord(tc.out)+`
echo 'sh: kaputt' >&2
exit 1
`)
			r := shell.run(t, home, append([]string{path}, claudeEnv...), "passthrough", "3000", "--on", "hera")
			want := ""
			if tc.out != "" {
				want = tc.out + "\n"
			}
			if r.code != 1 || r.stdout != want || !strings.Contains(r.stderr, "sh: kaputt") {
				t.Fatalf("%s: %+v", tc.name, r)
			}
			cmds, _ := os.ReadFile(filepath.Join(home, "ssh-cmds"))
			if strings.Contains(string(cmds), "powershell") {
				t.Fatalf("%s: ran nearhost.ps1:\n%s", tc.name, cmds)
			}
			if _, err := os.Stat(filepath.Join(home, "scp-args")); err == nil {
				t.Fatalf("%s: copied nearhost.ps1", tc.name)
			}
		}
	})
}

// A session marker's ssh-win line names a Windows host: its close goes
// straight to nearhost.ps1 there, and counts only with nearhost-exit:0.
func TestScriptClosesAWindowsOnSession(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		for _, tc := range []struct {
			run    string
			closed bool
		}{{"echo nearhost-exit:0", true}, {"echo nearhost-exit:1", false}, {"exit 0", false}} {
			home := shortDir(t)
			env := []string{fakeWindowsHost(t, shell, home, tc.run), "CLAUDE_CODE_SESSION_ID=s1"}
			marker := writeMarker(t, home, "s1", "ssh-win "+psID(t)+" "+fakeSSHPath(filepath.Join(home, "bin"))+" hera")
			r := shell.run(t, home, env, "passthrough-close", "--session", "s1")
			if r.code != 0 || r.stdout != "" || r.stderr != "" {
				t.Fatalf("%s: %+v", tc.run, r)
			}
			waitClosers(t, marker)
			if cmds, err := os.ReadFile(filepath.Join(home, "ssh-cmds")); err != nil || !strings.HasPrefix(string(cmds), winRun(t)+" ") || strings.Count(string(cmds), "\n") != 1 {
				t.Fatalf("%s: ssh ran %q: %v", tc.run, cmds, err)
			}
			if got := winArgs(t, home); len(got) < 3 || !slices.Equal(got[len(got)-3:], []string{"passthrough-close", "--session", "s1"}) {
				t.Fatalf("%s: hera was sent %q", tc.run, got)
			}
			if _, err := os.Stat(marker); os.IsNotExist(err) == !tc.closed {
				t.Fatalf("%s: marker left %v, want closed %v", tc.run, err, tc.closed)
			}
		}

		// nearhost.ps1 there closes the session's passthroughs. On Windows the
		// fake host's pwsh, run by cmd.exe and Git for Windows' sh, may take
		// longer to start than the close's 2.5 seconds.
		if runtime.GOOS == "windows" {
			return
		}
		run := realPS1(t)
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		env := append([]string{fakeWindowsHost(t, shell, home, run)}, claudeEnv...)
		if r := shell.run(t, home, env, "passthrough", "3000", "--on", "hera"); r.code != 0 {
			t.Fatalf("%+v", r)
		}
		if r := shell.run(t, home, env, "passthrough-close", "--session", "s1"); r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("close: %+v", r)
		}
		waitClosers(t, filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1"))
		if len(p.closed()) != 1 {
			t.Fatalf("closed %v", p.closed())
		}
		if _, err := os.Stat(filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")); !os.IsNotExist(err) {
			t.Fatalf("marker stayed: %v", err)
		}
	})
}

// waitClosers waits for the closers in the background that a session's
// end handed marker's Windows lines to: each holds a claim beside the
// marker until it ends.
func waitClosers(t *testing.T, marker string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		claims, _ := filepath.Glob(marker + ".closing-*")
		if len(claims) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the closers in the background did not end: %v", claims)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// hookBudget is how long a test lets shell's passthrough-close --session
// take: the SessionEnd hook's 2.5 s for sh, and under the 4 s a slow close
// takes for PowerShell, whose start alone takes most of 2.5 s on a cold
// Windows machine.
func hookBudget(shell scriptShell) time.Duration {
	if shell.name == "sh" {
		return 2500 * time.Millisecond
	}
	return 3500 * time.Millisecond
}

// A Windows host's close takes longer than the SessionEnd hook's budget:
// the hook hands it to a closer in the background and returns at once,
// and the closer finishes after the hook has gone, removing the line from
// the marker once the host confirms it.
func TestScriptClosesAWindowsOnSessionInTheBackground(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		done := filepath.Join(home, "win-closed")
		run := `sleep 4; : >` + shWord(done) + `; echo nearhost-exit:0`
		env := []string{fakeWindowsHost(t, shell, home, run), "CLAUDE_CODE_SESSION_ID=s1"}
		line := "ssh-win " + psID(t) + " " + fakeSSHPath(filepath.Join(home, "bin")) + " hera"
		marker := writeMarker(t, home, "s1", line)
		start := time.Now()
		r := shell.run(t, home, env, "passthrough-close", "--session", "s1")
		took := time.Since(start)
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("%+v", r)
		}
		// The hook returns before the close it handed off: sh within its
		// budget, PowerShell, whose start alone may take most of it, at
		// least before the 4 s close is done.
		if budget := hookBudget(shell); took > budget {
			t.Fatalf("the hook took %s, past %s", took, budget)
		}
		if _, err := os.Stat(done); err == nil {
			t.Fatal("the hook waited for the close")
		}
		if data, err := os.ReadFile(marker); err != nil || string(data) != line+"\n" {
			t.Fatalf("the marker while the close runs: %q %v", data, err)
		}
		waitClosers(t, marker)
		if _, err := os.Stat(done); err != nil {
			t.Fatalf("the close did not finish: %v", err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("the marker stayed after the close: %v", err)
		}
		// A second end while a close is claimed hands nothing off again.
		writeMarker(t, home, "s1", line)
		if err := os.Mkdir(marker+".closing-"+psID(t)+"-hera", 0o700); err != nil {
			t.Fatal(err)
		}
		os.Remove(filepath.Join(home, "ssh-cmds"))
		if r := shell.run(t, home, env, "passthrough-close", "--session", "s1"); r.code != 0 {
			t.Fatalf("%+v", r)
		}
		time.Sleep(500 * time.Millisecond)
		if _, err := os.Stat(filepath.Join(home, "ssh-cmds")); err == nil {
			t.Fatal("a claimed line was closed again")
		}
		if data, err := os.ReadFile(marker); err != nil || string(data) != line+"\n" {
			t.Fatalf("the claimed line left the marker: %q %v", data, err)
		}

		// With nearhost.ps1 on the host, Nearhost sees the DELETE after the
		// hook has returned.
		ps := realPS1(t)
		home = shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		// The fake host shares this home, so the hook's own close of every
		// Nearhost here reaches the fake one too: the host's close is seen
		// by the file it leaves once nearhost.ps1 there has run.
		slow, ran := filepath.Join(home, "slow"), filepath.Join(home, "win-ran")
		env = append([]string{fakeWindowsHost(t, shell, home, `if [ -f `+shWord(slow)+` ]; then sleep 4; fi; `+ps+`; rc=$?; [ ! -f `+shWord(slow)+` ] || : >`+shWord(ran)+`; exit $rc`)}, claudeEnv...)
		if r := shell.run(t, home, env, "passthrough", "3000", "--on", "hera"); r.code != 0 {
			t.Fatalf("%+v", r)
		}
		os.WriteFile(slow, nil, 0o600)
		start = time.Now()
		if r := shell.run(t, home, env, "passthrough-close", "--session", "s1"); r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("close: %+v", r)
		}
		if took, budget := time.Since(start), hookBudget(shell); took > budget {
			t.Fatalf("the hook took %s, past %s", took, budget)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Fatal("the host's close ran before the hook returned")
		}
		marker = filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
		waitClosers(t, marker)
		if _, err := os.Stat(ran); err != nil {
			t.Fatalf("the host's close did not run: %v", err)
		}
		if len(p.closed()) != 1 {
			t.Fatalf("closed %v", p.closed())
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed: %v", err)
		}
	})
}

// fakeSSHFailing is fakeSSH, but for the host fail, which it cannot reach:
// it says so and exits 255, as ssh does.
func fakeSSHFailing(t *testing.T, shell scriptShell, home, fail string) string {
	t.Helper()
	return fakeSSHWith(t, shell, home, `while [ $# -gt 0 ]; do
	case $1 in
	-o) shift 2 ;;
	--) shift; break ;;
	-*) shift ;;
	*) break ;;
	esac
done
if [ "$1" = '`+fail+`' ]; then
	echo "ssh: connect to host $1 port 22: No route to host" >&2
	exit 255
fi
shift
SSH_CONNECTION=fake exec sh -c "$*"
`)
}

// sessionTargets opens three passthroughs for session s1: one here and one
// on each of apollo and leto, all on the same fake Nearhost, reached through
// a front socket that counts the DELETEs. It returns the passer, the count,
// the environment that reaches the front socket with the fake ssh, the
// marker's path and the lines it should hold.
func sessionTargets(t *testing.T, shell scriptShell, home string) (*fakePasser, func() int, []string, string, string) {
	t.Helper()
	_, p, g, _ := passScript(t, home, "mini", false)
	g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
	storeToken(t, home, "claude-code", "tok-x")
	deletes, front := countCalls(t, home, http.MethodDelete, "/v1/passthroughs")
	env := []string{fakeSSH(t, shell, home), "NEARHOST_SOCKET=" + front}
	agent := append(append([]string{}, env...), claudeEnv...)
	// Closing has 2.5 seconds, which a loaded Windows runner can take just
	// to start the fake ssh.cmd twice; the cut-off has its own tests.
	env = append(env, "NEARHOST_CLOSE_WAIT_MS=20000")
	for i, on := range []string{"", "apollo", "leto"} {
		args := []string{"passthrough", strconv.Itoa(3000 + i)}
		if on != "" {
			args = append(args, "--on", on)
		}
		if r := shell.run(t, home, agent, args...); r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) {
			t.Fatalf("%q: %+v", args, r)
		}
	}
	ssh := fakeSSHPath(filepath.Join(home, "bin"))
	want := front + "\nssh " + ssh + " apollo\nssh " + ssh + " leto\n"
	return p, deletes, env, filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1"), want
}

func TestScriptSessionMarkerKeepsEveryTarget(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, _, env, marker, want := sessionTargets(t, shell, home)
		if data, err := os.ReadFile(marker); err != nil || string(data) != want {
			t.Fatalf("marker %q, want %q: %v", data, want, err)
		}
		testutil.WantPerm(t, marker, 0o600)
		// Opening another one where the session has one already adds
		// nothing, here or on another host.
		agent := append(append([]string{}, env...), claudeEnv...)
		for _, args := range [][]string{{"passthrough", "3010", "--on", "apollo"}, {"passthrough", "3011"}} {
			if r := shell.run(t, home, agent, args...); r.code != 0 {
				t.Fatalf("%q: %+v", args, r)
			}
		}
		if data, err := os.ReadFile(marker); err != nil || string(data) != want {
			t.Fatalf("marker after repeats %q, want %q: %v", data, want, err)
		}
	})
}

// Two passthroughs a session asks for at once, with no marker yet, both
// land in it: the first save of one must not write over the other's.
func TestScriptSessionMarkerKeepsParallelFirstSaves(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, _, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		real := filepath.Join(home, ".nearhost", "k3f9q2.sock")
		fronts := []string{filepath.Join(home, "a.sock"), filepath.Join(home, "b.sock")}
		for _, f := range fronts {
			unixRelay(t, f, real)
		}
		// Nearhost opens at most 16 passthroughs for a server.
		rounds := 7
		if shell.powerShell() {
			rounds = 3
		}
		for i := range rounds {
			sid := fmt.Sprintf("p%d", i)
			var wg sync.WaitGroup
			results := make([]scriptResult, len(fronts))
			for j, f := range fronts {
				wg.Go(func() {
					env := []string{"NEARHOST_SOCKET=" + f, "CLAUDECODE=1", "CLAUDE_CODE_SESSION_ID=" + sid}
					results[j] = shell.run(t, home, env, "passthrough", strconv.Itoa(3000+2*i+j))
				})
			}
			wg.Wait()
			for _, r := range results {
				if r.code != 0 {
					t.Fatalf("round %d: %+v", i, r)
				}
			}
			marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", sid)
			data, err := os.ReadFile(marker)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			slices.Sort(lines)
			if !slices.Equal(lines, fronts) {
				t.Fatalf("round %d: marker %q, want both of %q", i, data, fronts)
			}
			testutil.WantPerm(t, marker, 0o600)
		}
	})
}

// unixRelay passes each connection to the socket path on to the socket
// real, as another socket for the same Nearhost.
func unixRelay(t *testing.T, path, real string) {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer in.Close()
				out, err := net.Dial("unix", real)
				if err != nil {
					return
				}
				defer out.Close()
				go func() {
					io.Copy(out, in)
					out.(*net.UnixConn).CloseWrite()
				}()
				io.Copy(in, out)
			}()
		}
	}()
}

func TestScriptCloseSessionClosesEveryTarget(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		p, deletes, env, marker, _ := sessionTargets(t, shell, home)
		r := shell.run(t, home, append(env, "CLAUDE_CODE_SESSION_ID=s1"), "passthrough-close", "--session", "s1")
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("close: %+v", r)
		}
		if n := deletes(); n != 3 {
			t.Fatalf("%d DELETEs, want 3", n)
		}
		// Every target here is the one Nearhost, which the closes reach at
		// once, so one may close what another just closed too.
		seen := map[string]bool{}
		for _, id := range p.closed() {
			seen[id] = true
		}
		if len(seen) != 3 {
			t.Fatalf("closed %v", p.closed())
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed: %v", err)
		}
		if cmd, err := os.ReadFile(filepath.Join(home, "ssh-cmd")); err != nil || string(cmd) != "sh -s\n" {
			t.Fatalf("ssh ran %q: %v", cmd, err)
		}
	})
}

func TestScriptCloseSessionKeepsWhatFailed(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, deletes, env, marker, _ := sessionTargets(t, shell, home)
		env[0] = fakeSSHFailing(t, shell, home, "leto")
		r := shell.run(t, home, env, "passthrough-close", "--session", "s1")
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("close: %+v", r)
		}
		if n := deletes(); n != 2 {
			t.Fatalf("%d DELETEs, want 2", n)
		}
		want := "ssh " + fakeSSHPath(filepath.Join(home, "bin")) + " leto\n"
		if data, err := os.ReadFile(marker); err != nil || string(data) != want {
			t.Fatalf("marker %q, want %q: %v", data, want, err)
		}
	})
}

func TestScriptCloseSessionIsCutOff(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		if runtime.GOOS == "windows" {
			// The fake is ssh.cmd running sh: ending cmd.exe at the cut-off
			// leaves its sh running, which a real ssh.exe does not.
			t.Skip("the fake ssh on Windows cannot be cut off as ssh.exe is")
		}
		home := shortDir(t)
		pidFile := filepath.Join(home, "ssh-pid")
		path := fakeSSHWith(t, shell, home, "echo $$ >'"+pidFile+"'\nexec sleep 10\n")
		t.Cleanup(func() {
			if b, err := os.ReadFile(pidFile); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					if proc, err := os.FindProcess(pid); err == nil {
						proc.Kill()
					}
				}
			}
		})
		line := "ssh " + fakeSSHPath(filepath.Join(home, "bin")) + " apollo"
		gone := filepath.Join(home, "gone.sock")
		marker := writeMarker(t, home, "s1", gone+"\n"+line)
		start := time.Now()
		r := shell.run(t, home, []string{path}, "passthrough-close", "--session", "s1")
		took := time.Since(start)
		// The SessionEnd hook runs nearhost.sh, within its 3 seconds;
		// PowerShell takes up to a second more to start.
		limit := 3 * time.Second
		if shell.powerShell() {
			limit += 2 * time.Second
		}
		if r.code != 0 || took > limit {
			t.Fatalf("close: %+v after %v", r, took)
		}
		if took < 2*time.Second {
			t.Fatalf("close returned after %v, before the ssh was cut off", took)
		}
		// The ssh that was cut off stays to be tried again; the socket that
		// is gone does not.
		if data, err := os.ReadFile(marker); err != nil || string(data) != line+"\n" {
			t.Fatalf("marker %q: %v", data, err)
		}
		// The ssh that was cut off was ended, not left running.
		b, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		deadline := time.Now().Add(time.Second)
		for {
			if err := exec.Command("kill", "-0", strconv.Itoa(pid)).Run(); err != nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("the ssh %d still runs", pid)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

func TestScriptCloseSessionDropsMalformedLines(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		path := fakeSSH(t, shell, home)
		bad := []string{
			"ssh relative/ssh apollo",
			"ssh " + fakeSSHPath(filepath.Join(home, "bin")) + " -oProxyCommand=x",
			"ssh " + fakeSSHPath(filepath.Join(home, "bin")),
			"relative.sock",
			"",
		}
		marker := writeMarker(t, home, "s1", strings.Join(bad, "\n"))
		r := shell.run(t, home, []string{path}, "passthrough-close", "--session", "s1")
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("close: %+v", r)
		}
		if _, err := os.Stat(filepath.Join(home, "ssh-ran")); !os.IsNotExist(err) {
			t.Fatalf("ran ssh for a malformed line: %v", err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed: %v", err)
		}
	})
}

func TestScriptCloseOneOnAnotherHost(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, p, g, _ := passScript(t, home, "mini", false)
		g.tokens[[2]string{"mini", "claude-code"}] = "tok-x"
		storeToken(t, home, "claude-code", "tok-x")
		env := append([]string{fakeSSH(t, shell, home)}, claudeEnv...)
		r := shell.run(t, home, env, "passthrough", "3000", "--on", "apollo")
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil {
			t.Fatalf("passthrough --on: %+v", r)
		}
		os.Remove(filepath.Join(home, "ssh-cmd"))
		r = shell.run(t, home, env, "passthrough-close", m[1], "--on", "apollo")
		if r.code != 0 || len(p.closed()) != 1 || p.closed()[0] != m[1] {
			t.Fatalf("close --on: %+v, closed %v", r, p.closed())
		}
		if cmd, err := os.ReadFile(filepath.Join(home, "ssh-cmd")); err != nil || string(cmd) != "sh -s\n" {
			t.Fatalf("ssh ran %q: %v", cmd, err)
		}
	})
}

// nearhost.ps1 names in the marker the ssh it ran, by the full path
// Get-Command ssh gives, so the SessionEnd hook's nearhost.sh, in Git Bash,
// closes with the same ssh.exe, keys and known hosts.
func TestScriptPs1MarkerNamesItsSSH(t *testing.T) {
	for _, shell := range powerShells(t) {
		t.Run(shell.name, func(t *testing.T) {
			home := shortDir(t)
			// ssh.exe may be under C:\Program Files. On Windows the fake is a
			// .cmd, which cmd.exe runs, and its quoting rules are not ssh.exe's,
			// so that one has no space.
			dir := filepath.Join(home, "Open SSH")
			if runtime.GOOS == "windows" {
				dir = filepath.Join(home, "OpenSSH")
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			// It answers as a passthrough the user is asked about, without
			// reading what it is sent, as an ssh that fails early does not.
			src, sep := "#!/bin/sh\necho '{\"id\":\"ab12\"}'\n", ":"
			if runtime.GOOS == "windows" {
				src, sep = "@echo {\"id\":\"ab12\"}\r\n", ";"
			}
			if err := os.WriteFile(fakeSSHPath(dir), []byte(src), 0o755); err != nil {
				t.Fatal(err)
			}
			path := "PATH=" + dir + sep + "/usr/bin" + sep + "/bin"
			if runtime.GOOS == "windows" {
				for _, kv := range scriptEnv(t, shell, home) {
					if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, "PATH") {
						path = "PATH=" + dir + ";" + v
					}
				}
			}
			probe := exec.Command(shell.argv[0], "-NoProfile", "-Command", "(Get-Command ssh -CommandType Application | Select-Object -First 1).Path")
			probe.Env = append(scriptEnv(t, shell, home), path)
			out, err := probe.Output()
			if err != nil {
				t.Fatal(err)
			}
			got := strings.TrimSpace(string(out))
			if got != fakeSSHPath(dir) {
				t.Fatalf("Get-Command ssh gave %q, want %q", got, fakeSSHPath(dir))
			}
			r := shell.run(t, home, append([]string{path}, claudeEnv...), "passthrough", "3000", "--on", "apollo")
			if r.code != 0 || !strings.Contains(r.stdout, `"id":"ab12"`) {
				t.Fatalf("passthrough --on: %+v", r)
			}
			marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", "s1")
			if data, err := os.ReadFile(marker); err != nil || string(data) != "ssh "+got+" apollo\n" {
				t.Fatalf("marker %q, want %q: %v", data, "ssh "+got+" apollo\n", err)
			}
		})
	}
}

// A marker's ssh line names the ssh by its full path, which may hold
// spaces, as C:\Program Files does: the host is its last field.
func TestScriptCloseSessionTakesAnSSHPathWithSpaces(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		if runtime.GOOS == "windows" {
			t.Skip("the fake ssh on Windows is a .cmd, which cmd.exe cannot run from a path with a space as it runs ssh.exe")
		}
		home := shortDir(t)
		dir := filepath.Join(home, "Program Files", "Open SSH")
		args := filepath.Join(home, "ssh-args")
		path := fakeSSHIn(t, shell, home, dir, "printf '%s\\n' \"$@\" >'"+args+"'\ncat >/dev/null\n")
		marker := writeMarker(t, home, "s1", "ssh "+fakeSSHPath(dir)+" apollo")
		r := shell.run(t, home, []string{path}, "passthrough-close", "--session", "s1")
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("close: %+v", r)
		}
		data, err := os.ReadFile(args)
		if err != nil {
			t.Fatalf("the ssh at a path with spaces did not run: %v", err)
		}
		if want := "-o\nBatchMode=yes\n-o\nConnectTimeout=2\n--\napollo\nsh -s\n"; string(data) != want {
			t.Fatalf("ssh ran with %q, want %q", data, want)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed after the close: %v", err)
		}
	})
}

// On Windows the SessionEnd hook runs nearhost.sh in Git Bash, and the
// marker names the ssh nearhost.ps1 ran as Get-Command gave it: a drive
// letter, backslashes and perhaps a space, as in C:\Program Files. Git Bash
// searches PATH for a command name without a slash, so the close must run
// that ssh by a path it reads as one, still as a single word.
func TestScriptCloseSessionRunsADriveLetterSSH(t *testing.T) {
	home := shortDir(t)
	shell := shScript
	var line, dir string
	env := []string{}
	if runtime.GOOS == "windows" {
		sh := needSh(t, ", which runs the SessionEnd hook")
		shell = scriptShell{"git-sh", []string{sh}, script}
		_, dirs := gitSh(t, home)
		dir = filepath.Join(home, "Open SSH")
		ssh := buildFakeSSHExe(t, dir)
		line = "ssh " + ssh + " apollo"
		if !regexp.MustCompile(`^ssh [A-Za-z]:\\.* .*\\ssh\.exe apollo$`).MatchString(line) {
			t.Fatalf("line %q does not name a drive-letter ssh with a space", line)
		}
		for _, kv := range scriptEnv(t, shell, home) {
			if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, "PATH") {
				env = append(env, "PATH="+dirs+";"+v)
			}
		}
	} else {
		// Elsewhere no path starts with a drive letter, but a relative one,
		// from home, where the script runs, can look like it.
		dir = filepath.Join(home, "C:", "fake ssh")
		buildFakeSSHExe(t, dir)
		line = `ssh C:\fake ssh\ssh.exe apollo`
	}
	marker := writeMarker(t, home, "s1", line)
	r := shell.run(t, home, env, "passthrough-close", "--session", "s1")
	if r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Fatalf("close: %+v", r)
	}
	args, err := os.ReadFile(filepath.Join(dir, "ssh-args"))
	if err != nil {
		t.Fatalf("the ssh at %q did not run: %v", line, err)
	}
	if want := "-o\nBatchMode=yes\n-o\nConnectTimeout=2\n--\napollo\nsh -s\n"; string(args) != want {
		t.Fatalf("ssh ran with %q, want %q", args, want)
	}
	stdin, err := os.ReadFile(filepath.Join(dir, "ssh-stdin"))
	first, _, _ := strings.Cut(string(stdin), "\n")
	if err != nil || !strings.HasPrefix(first, "set -- --remote ") || !strings.HasSuffix(first, " 'passthrough-close' '--session' 's1'") {
		t.Fatalf("ssh was sent %.200q: %v", stdin, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker stayed after the close: %v", err)
	}
}

// buildFakeSSHExe builds dir/ssh.exe, a program that answers as an ssh
// that ran the close: it notes its arguments in dir/ssh-args and what it was
// sent in dir/ssh-stdin, and exits 0. It returns its path.
func buildFakeSSHExe(t *testing.T, dir string) string {
	t.Helper()
	src := t.TempDir()
	files := map[string]string{
		"go.mod": "module fakessh\n\ngo 1.21\n",
		"main.go": `package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(3)
	}
	in, _ := io.ReadAll(os.Stdin)
	dir := filepath.Dir(exe)
	os.WriteFile(filepath.Join(dir, "ssh-stdin"), in, 0o644)
	os.WriteFile(filepath.Join(dir, "ssh-args"), []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0o644)
}
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "ssh.exe")
	build := exec.Command("go", "build", "-o", exe, ".")
	build.Dir = src
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return exe
}

// writeMarker writes a session marker for session sid naming sock, the way
// the skill does, and returns its path.
func writeMarker(t *testing.T, home, sid, sock string) string {
	t.Helper()
	marker := filepath.Join(home, ".local", "state", "nearhost", "sessions", sid)
	if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte(sock+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return marker
}

// answerDelete serves every request on a socket in home with status and
// returns the socket's path and a count of the DELETE requests served.
func answerDelete(t *testing.T, home string, status int) (string, *atomic.Int32) {
	t.Helper()
	return answerDeleteAt(t, filepath.Join(home, "d.sock"), status)
}

// answerDeleteAt is answerDelete on the socket sock.
func answerDeleteAt(t *testing.T, sock string, status int) (string, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	deletes := new(atomic.Int32)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			deletes.Add(1)
		}
		w.WriteHeader(status)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock, deletes
}

func TestScriptCloseKeepsMarkerOnFailure(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("curl is not installed")
		}
		home := shortDir(t)
		sock, deletes := answerDelete(t, home, http.StatusBadGateway)
		marker := writeMarker(t, home, "s1", sock)
		r := shell.run(t, home, nil, "passthrough-close", "--session", "s1")
		if r.code != 0 {
			t.Fatalf("close: %+v", r)
		}
		if n := deletes.Load(); n != 1 {
			t.Fatalf("%d DELETE requests, want 1", n)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("marker lost after a failed close: %v", err)
		}
	})
}

// A marker whose socket is gone names a Nearhost that is no longer running,
// whose passthroughs ended with it, so the marker goes.
func TestScriptCloseRemovesMarkerWithoutSocket(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		marker := writeMarker(t, home, "s1", filepath.Join(home, "gone.sock"))
		r := shell.run(t, home, nil, "passthrough-close", "--session", "s1")
		if r.code != 0 || r.stdout != "" || r.stderr != "" {
			t.Fatalf("close: %+v", r)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed with its socket gone: %v", err)
		}
	})
}

func TestScriptCloseRemovesMarkerOnSuccess(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("curl is not installed")
		}
		home := shortDir(t)
		sock, _ := answerDelete(t, home, http.StatusNoContent)
		marker := writeMarker(t, home, "s1", sock)
		r := shell.run(t, home, nil, "passthrough-close", "--session", "s1")
		if r.code != 0 {
			t.Fatalf("close: %+v", r)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("marker stayed after a close: %v", err)
		}
	})
}

// On Windows the SessionEnd hook runs nearhost.sh in Git Bash, and the
// marker names the laptop's socket as nearhost.ps1 writes it, from a drive
// letter: the close must reach that Nearhost, not drop the line.
func TestScriptCloseSessionClosesADriveLetterSocket(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	shell := shScript
	home := shortDir(t)
	var line string
	if runtime.GOOS == "windows" {
		sh := needSh(t, ", which runs the SessionEnd hook")
		shell = scriptShell{"git-sh", []string{sh}, script}
		sock, deletes := answerDelete(t, home, http.StatusNoContent)
		line = sock
		if !regexp.MustCompile(`^[A-Za-z]:\\`).MatchString(line) {
			t.Fatalf("socket %q is not a drive-letter path", line)
		}
		checkDriveClose(t, shell, home, line, deletes)
		return
	}
	// Elsewhere no path starts with a drive letter, but a relative one can
	// look like it: C:/d.sock, from home, where the script runs.
	dir := filepath.Join(home, "C:")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, deletes := answerDeleteAt(t, filepath.Join(dir, "d.sock"), http.StatusNoContent)
	checkDriveClose(t, shell, home, "C:/d.sock", deletes)
}

// checkDriveClose writes line as session s1's marker, runs shell's close,
// and checks the Nearhost on line was asked once and the marker went.
func checkDriveClose(t *testing.T, shell scriptShell, home, line string, deletes *atomic.Int32) {
	t.Helper()
	marker := writeMarker(t, home, "s1", line)
	r := shell.run(t, home, nil, "passthrough-close", "--session", "s1")
	if r.code != 0 || r.stdout != "" || r.stderr != "" {
		t.Fatalf("close: %+v", r)
	}
	if n := deletes.Load(); n != 1 {
		t.Fatalf("%d DELETE requests for %s, want 1", n, line)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("marker stayed after the close: %v", err)
	}
}

func TestScriptDecodesHTMLEscapes(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, p, _, _ := passScript(t, home, "mini", true)
		p.err = errors.New("port <3000> & more\u2028on\u2029lines")
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		id := proposalID.FindStringSubmatch(r.stdout)[1]
		if err := s.AnswerPassthrough(context.Background(), id, AnswerYes); err == nil {
			t.Fatal("the open did not fail")
		}
		r = shell.run(t, home, claudeEnv, "passthrough-wait", id)
		if !strings.Contains(r.stdout, `\u003c3000\u003e \u0026 more\u2028on\u2029lines`) {
			t.Fatalf("body is not escaped: %q", r.stdout)
		}
		want := "Nearhost could not open the port: port <3000> & more on lines"
		if strings.TrimSpace(r.stderr) != want {
			t.Fatalf("stderr %q, want %q", r.stderr, want)
		}
	})
}

// docScript serves origin like scriptServerWith, with a fake Shower and
// DocGrants and the install id "lid".
func docScript(t *testing.T, home, origin string, review bool) (*Server, *fakeShower, *fakeDocGrants, *fakeReviewer) {
	t.Helper()
	sh := &fakeShower{served: map[[2]string]string{}}
	g := newFakeDocGrants()
	s, _ := scriptServerWith(t, home, "k3f9q2", origin, review, Options{ID: "lid", Source: fakeSource{origin: mini}, Shower: sh, DocGrants: g})
	rv := &fakeReviewer{}
	if review {
		s.SetReviewer(rv)
	}
	return s, sh, g, rv
}

// docToken is where the skill keeps requester's documents token for "lid".
func docToken(home, requester string) string {
	return tokenPath(home, requester) + ".documents"
}

// docFile writes a document at rel under dir and returns its resolved path.
func docFile(t *testing.T, dir, rel string) string {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("# plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// realDir is dir with its symlinks resolved, as the script reports paths.
func realDir(t *testing.T, dir string) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestScriptOpenSendsRoot(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, sh, g, rv := docScript(t, home, shell.origin(), true)
		// The API has every path of this machine in slash form.
		repo := filepath.ToSlash(filepath.Join(realDir(t, home), "repo"))
		docFile(t, repo, "docs/p.md")
		if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
			t.Skipf("git: %v %s", err, out)
		}

		// Without a token the prompt carries the session, label and requester.
		r := shell.run(t, home, claudeEnv, "open", "repo/docs/p.md", "--label", "plan")
		if r.code != 0 || proposalID.FindStringSubmatch(r.stdout) == nil {
			t.Fatalf("open: %+v", r)
		}
		got := rv.docPrompts()
		if len(got) != 1 || got[0].Requester != "claude-code" || got[0].Session != "s1" || got[0].Label != "plan" || got[0].Root != repo || got[0].Doc != "docs/p.md" {
			t.Fatalf("prompts %+v", got)
		}

		// With a documents token the same request opens at once.
		g.grant(shell.origin(), "claude-code", "doc-tok", repo)
		if err := os.MkdirAll(filepath.Dir(docToken(home, "claude-code")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(docToken(home, "claude-code"), []byte("doc-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, claudeEnv, "open", filepath.Join(repo, "docs", "p.md"))
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || !strings.Contains(r.stdout, `"url":"https://localhost:6327/d/tree/docs/p.md"`) || strings.Contains(r.stdout, "doc-tok") {
			t.Fatalf("open: %+v", r)
		}
		if shows := sh.showed(); len(shows) != 1 || shows[0].Root != repo || shows[0].Doc != "docs/p.md" || shows[0].Requester != "claude-code" {
			t.Fatalf("shows %+v", shows)
		}
	})
}

func TestScriptOpenWithoutGit(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, _, _, rv := docScript(t, home, shell.origin(), true)
		// The API has every path of this machine in slash form.
		dir := filepath.ToSlash(filepath.Join(realDir(t, home), "notes"))
		docFile(t, dir, "p.html")
		// Git stops above the temp directory, so a TMPDIR inside a
		// repository does not give the script that repository's root.
		ceiling := "GIT_CEILING_DIRECTORIES=" + filepath.Dir(realDir(t, home))
		r := shell.run(t, home, append([]string{ceiling}, claudeEnv...), "open", filepath.Join(dir, "p.html"))
		if r.code != 0 || proposalID.FindStringSubmatch(r.stdout) == nil {
			t.Fatalf("open: %+v", r)
		}
		got := rv.docPrompts()
		if len(got) != 1 || got[0].Root != dir || got[0].Doc != "p.html" {
			t.Fatalf("prompts %+v", got)
		}
	})
}

func TestScriptOpenWaitStoresDocToken(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, _, _ := docScript(t, home, shell.origin(), true)
		storeToken(t, home, "claude-code", "pass-tok")
		dir := filepath.Join(realDir(t, home), "notes")
		p := docFile(t, dir, "p.md")
		r := shell.run(t, home, claudeEnv, "open", p)
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil {
			t.Fatalf("open: %+v", r)
		}
		if err := s.AnswerDocument(context.Background(), m[1], AnswerAlways); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, claudeEnv, "open-wait", m[1])
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || strings.Contains(r.stdout, "token") {
			t.Fatalf("open-wait: %+v", r)
		}
		tok, err := os.ReadFile(docToken(home, "claude-code"))
		if err != nil || strings.TrimSpace(string(tok)) != "tok-1" {
			t.Fatalf("documents token %q: %v", tok, err)
		}
		testutil.WantPerm(t, docToken(home, "claude-code"), 0o600)
		if pt, _ := os.ReadFile(tokenPath(home, "claude-code")); strings.TrimSpace(string(pt)) != "pass-tok" {
			t.Fatalf("the passthrough token changed: %q", pt)
		}
	})
}

func TestScriptOpenWaitDeclinedExpired(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, _, _ := docScript(t, home, shell.origin(), true)
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, claudeEnv, "open", p)
		m := proposalID.FindStringSubmatch(r.stdout)
		if m == nil {
			t.Fatalf("open: %+v", r)
		}
		if err := s.AnswerDocument(context.Background(), m[1], AnswerNo); err != nil {
			t.Fatal(err)
		}
		if r := shell.run(t, home, claudeEnv, "open-wait", m[1]); r.code != 6 || !strings.Contains(r.stdout, `"state":"declined"`) {
			t.Fatalf("declined: %+v", r)
		}
	})
}

func TestScriptOpenRetriesOn401(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		_, _, _, rv := docScript(t, home, shell.origin(), true)
		storeToken(t, home, "claude-code", "pass-tok")
		if err := os.WriteFile(docToken(home, "claude-code"), []byte("revoked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		posts, front := countPosts(t, home, "/v1/documents")
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "open", p)
		if r.code != 0 || proposalID.FindStringSubmatch(r.stdout) == nil || strings.Contains(r.stdout, `"state"`) {
			t.Fatalf("open: %+v", r)
		}
		if _, err := os.Stat(docToken(home, "claude-code")); !os.IsNotExist(err) {
			t.Fatalf("the revoked token stayed: %v", err)
		}
		if _, err := os.Stat(tokenPath(home, "claude-code")); err != nil {
			t.Fatalf("the passthrough token went: %v", err)
		}
		if got := rv.docPrompts(); len(got) != 1 {
			t.Fatalf("prompts %+v", got)
		}
		if n := posts(); n != 2 {
			t.Fatalf("the server saw %d requests, want 2", n)
		}
	})
}

func TestScriptOpenOldNearhost(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		scriptServer(t, home, "k3f9q2", shell.origin(), true)
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, nil, "open", p)
		if r.code != 5 || !strings.Contains(r.stderr, "update Nearhost") || !strings.Contains(r.stderr, p) {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptOpenNoNearhost(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, nil, "open", p)
		if r.code != 2 || !strings.Contains(r.stderr, "isn't running or connected") || !strings.Contains(r.stderr, p) {
			t.Fatalf("%+v", r)
		}
	})
}

func TestScriptOpenNotConnectedAndUp(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		sh := &fakeShower{served: map[[2]string]string{}, resolveErr: ErrNotConnected}
		scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{ID: "lid", Source: fakeSource{shell.origin(): mini}, Shower: sh, DocGrants: newFakeDocGrants()})
		r := shell.run(t, home, nil, "open", p)
		if r.code != 2 || !strings.Contains(r.stderr, "isn't connected") || !strings.Contains(r.stderr, p) {
			t.Fatalf("not connected: %+v", r)
		}
		home = shortDir(t)
		p = docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		docScript(t, home, shell.origin(), false)
		r = shell.run(t, home, nil, "open", p)
		if r.code != 3 || !strings.Contains(r.stderr, "has no page or window to ask you in") || !strings.Contains(r.stderr, p) {
			t.Fatalf("up: %+v", r)
		}
	})
}

// Always allow on a folder new to a grant adds the folder and gives no new
// token, so the script keeps the documents token it has, which still works.
func TestScriptOpenKeepsTheTokenForANewFolder(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, sh, g, rv := docScript(t, home, shell.origin(), true)
		g.grant(shell.origin(), "claude-code", "doc-tok", "/srv/elsewhere")
		if err := os.MkdirAll(filepath.Dir(docToken(home, "claude-code")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(docToken(home, "claude-code"), []byte("doc-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, claudeEnv, "open", p)
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil {
			t.Fatalf("open: %+v", r)
		}
		if got := rv.docPrompts(); len(got) != 1 || !got[0].NewRoot {
			t.Fatalf("prompts %+v", got)
		}
		if err := s.AnswerDocument(context.Background(), m[1], AnswerAlways); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, claudeEnv, "open-wait", m[1])
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || len(sh.showed()) != 1 {
			t.Fatalf("open-wait: %+v", r)
		}
		if tok, _ := os.ReadFile(docToken(home, "claude-code")); strings.TrimSpace(string(tok)) != "doc-tok" {
			t.Fatalf("the token file changed: %q", tok)
		}
		// The kept token now opens the folder without a prompt, with no
		// tree served, as after a restart.
		sh.mu.Lock()
		clear(sh.served)
		sh.mu.Unlock()
		r = shell.run(t, home, claudeEnv, "open", p)
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || len(rv.docPrompts()) != 1 {
			t.Fatalf("open again: %+v", r)
		}
	})
}

func TestScriptOpenAgentKeepsNoToken(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, sh, g, rv := docScript(t, home, shell.origin(), true)
		g.grant(shell.origin(), "agent", "tok-agent")
		if err := os.MkdirAll(filepath.Dir(docToken(home, "agent")), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(docToken(home, "agent"), []byte("tok-agent\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, nil, "open", p)
		m := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || m == nil || strings.Contains(r.stdout, `"state"`) {
			t.Fatalf("a token was sent: %+v", r)
		}
		if got := rv.docPrompts(); len(got) != 1 || got[0].Requester != "agent" || got[0].Session != "" || got[0].CanAlways {
			t.Fatalf("prompts %+v", got)
		}
		if err := s.AnswerDocument(context.Background(), m[1], AnswerYes); err != nil {
			t.Fatal(err)
		}
		r = shell.run(t, home, nil, "open-wait", m[1])
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || len(sh.showed()) != 1 {
			t.Fatalf("open-wait: %+v", r)
		}
		if tok, _ := os.ReadFile(docToken(home, "agent")); strings.TrimSpace(string(tok)) != "tok-agent" {
			t.Fatalf("the agent's token file changed: %q", tok)
		}
	})
}

func TestScriptOpenRefusedGivesThePath(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		sh := &fakeShower{served: map[[2]string]string{}, resolveErr: fmt.Errorf("%w: Nearhost won't serve your whole home folder", ErrBadDocument)}
		scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{ID: "lid", Source: fakeSource{shell.origin(): mini}, Shower: sh, DocGrants: newFakeDocGrants()})
		r := shell.run(t, home, claudeEnv, "open", p)
		if r.code != 1 || !strings.Contains(r.stdout, "whole home folder") || !strings.Contains(r.stderr, "Nothing was opened") || !strings.Contains(r.stderr, p) {
			t.Fatalf("refused: %+v", r)
		}
	})
}

func TestScriptOpenWaitExpired(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		sh := &fakeShower{served: map[[2]string]string{}}
		_, c := scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{ID: "lid", Source: fakeSource{shell.origin(): mini}, Shower: sh, DocGrants: newFakeDocGrants()})
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, claudeEnv, "open", p)
		m := proposalID.FindStringSubmatch(r.stdout)
		if m == nil {
			t.Fatalf("open: %+v", r)
		}
		c.add(11 * time.Minute)
		if r := shell.run(t, home, claudeEnv, "open-wait", m[1]); r.code != 7 || !strings.Contains(r.stdout, `"state":"expired"`) {
			t.Fatalf("expired: %+v", r)
		}
	})
}

// relay accepts connections on a Unix socket at path and passes each to
// the TCP address addr, as sshd and ssh do for a forward to a loopback
// listener.
func relay(t *testing.T, path, addr string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer in.Close()
				out, err := net.Dial("tcp", addr)
				if err != nil {
					return
				}
				defer out.Close()
				go func() {
					io.Copy(out, in)
					out.(*net.TCPConn).CloseWrite()
				}()
				io.Copy(in, out)
			}()
		}
	}()
}

// On a server forwarded to a Windows laptop the socket reaches a loopback
// listener that answers only with the token, which the script sends from
// the file beside the socket.
func TestScriptSendsTheTokenFileBesideTheSocket(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	home := shortDir(t)
	s := New(Options{Laptop: "dev@hera", Source: fakeSource{"leto": mini}})
	t.Cleanup(s.Close)
	addr, token, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	relay(t, filepath.Join(home, ".nearhost", "k3f9q2.sock"), addr)

	// Without the token file the listener refuses, and the script says
	// what it was told rather than that no Nearhost reaches this machine.
	if r := runScript(t, home, nil, "status", "--all"); r.code != 2 || !strings.Contains(r.stderr, noToken) || strings.Contains(r.stderr, "No Nearhost reaches") {
		t.Fatalf("without the token file: %+v", r)
	}
	sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
	if r := runScript(t, home, []string{"NEARHOST_SOCKET=" + sock}, "socket"); r.code != 2 || !strings.Contains(r.stderr, noToken) {
		t.Fatalf("without the token file, with NEARHOST_SOCKET: %+v", r)
	}
	doc := filepath.Join(home, "plan.md")
	if err := os.WriteFile(doc, []byte("# Plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := runScript(t, home, nil, "open", doc); r.code != 2 || !strings.Contains(r.stderr, noToken) || strings.Contains(r.stderr, "isn't running") ||
		!strings.Contains(r.stderr, "Tell the user the document is at") {
		t.Fatalf("open without the token file: %+v", r)
	}
	if err := os.WriteFile(filepath.Join(home, ".nearhost", "k3f9q2.token"), []byte("X-Nearhost-Token: "+token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runScript(t, home, nil, "status", "--all")
	if r.code != 0 || !strings.Contains(r.stdout, `"name":"inner"`) {
		t.Fatalf("with the token file: %+v", r)
	}
	if r := runScript(t, home, []string{"NEARHOST_SOCKET=" + sock}, "socket"); r.code != 0 || !strings.Contains(r.stdout, `"origin":"leto"`) {
		t.Fatalf("with NEARHOST_SOCKET: %+v", r)
	}
}

// A socket that wants a token this machine lacks is reported only when no
// other Nearhost answers.
func TestScriptPrefersASocketThatAnswersToOneThatWantsAToken(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	home := shortDir(t)
	s := New(Options{Laptop: "dev@hera", Source: fakeSource{"leto": mini}})
	t.Cleanup(s.Close)
	addr, _, err := s.ListenLoopback("leto")
	if err != nil {
		t.Fatal(err)
	}
	// Sorted after the one that answers, and before it, so the order of
	// the glob does not decide.
	relay(t, filepath.Join(home, ".nearhost", "aaaaaa.sock"), addr)
	scriptServer(t, home, "k3f9q2", "leto", true)
	relay(t, filepath.Join(home, ".nearhost", "zzzzzz.sock"), addr)
	if r := runScript(t, home, nil, "socket"); r.code != 0 || !strings.Contains(r.stdout, "k3f9q2.sock") {
		t.Fatalf("%+v", r)
	}
}

func TestScriptPassthroughRefusedWaits(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, c := scriptServerWith(t, home, "k3f9q2", "mini", true, Options{ID: "lid", Source: fakeSource{"mini": mini},
			Passer: &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}, Grants: &fakeGrants{tokens: map[[2]string]string{}}})
		r := shell.run(t, home, claudeEnv, "passthrough", "3000")
		if err := s.AnswerPassthrough(context.Background(), proposalID.FindStringSubmatch(r.stdout)[1], AnswerNo); err != nil {
			t.Fatal(err)
		}
		c.add(10 * time.Second)
		posts, front := countPosts(t, home)
		r = shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "passthrough", "3001")
		want := "The user said No to a passthrough from this machine in Nearhost. Do not ask again on your own; if the user asks you to, ask again in 20 seconds or later."
		if r.code != 6 || strings.TrimSpace(r.stderr) != want || !strings.Contains(r.stdout, `refused; ask again in 20 s`) {
			t.Fatalf("refused: %+v", r)
		}
		if n := posts(); n != 1 {
			t.Fatalf("the script asked %d times, want 1", n)
		}
	})
}

// The cap on open passthroughs is a 429 too, but no refusal: the scripts
// report it as a failure with Nearhost's message, and do not ask again.
func TestScriptPassthroughCapFails(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		g := &fakeGrants{tokens: map[[2]string]string{{"mini", "claude-code"}: "good"}}
		scriptServerWith(t, home, "k3f9q2", "mini", true, Options{ID: "lid", Source: fakeSource{"mini": mini},
			Passer: &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}, Grants: g})
		sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
		for port := 3000; port < 3000+maxPassthroughs; port++ {
			if st, out := call(t, sock, "POST", "/v1/passthroughs", fmt.Sprintf(`{"port": %d, "requester": "claude-code", "token": "good"}`, port)); st != http.StatusCreated {
				t.Fatalf("port %d: %d %v", port, st, out)
			}
		}
		posts, front := countPosts(t, home)
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "passthrough", "4000")
		if r.code != 1 || !strings.Contains(r.stdout, tooManyPasses) || strings.Contains(r.stderr, "said No") {
			t.Fatalf("%+v", r)
		}
		if n := posts(); n != 1 {
			t.Fatalf("the script asked %d times, want 1", n)
		}
	})
}

// A doctor run already going on the server is a 429 too, but no refusal:
// the scripts report it as a failure with Nearhost's message, and do not
// ask again.
func TestScriptDoctorBusyFails(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir, src := scriptProject(t, home, shell.origin())
		d := &fakeDoctor{gate: make(chan struct{})}
		defer close(d.gate)
		scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{Source: src, Doctor: d})
		sock := filepath.Join(home, ".nearhost", "k3f9q2.sock")
		go func() {
			if resp, err := client(sock).Get("http://nearhost/v1/doctor?path=" + url.QueryEscape(dir)); err == nil {
				resp.Body.Close()
			}
		}()
		waitCalls(t, d, 1)
		gets, front := countCalls(t, home, "GET", "/v1/doctor")
		r := shell.run(t, home, []string{"NEARHOST_SOCKET=" + front}, "doctor", dir)
		if r.code != 1 || !strings.Contains(r.stdout, doctorBusy) || strings.Contains(r.stderr, "said No") {
			t.Fatalf("%+v", r)
		}
		if n := gets(); n != 1 {
			t.Fatalf("the script asked %d times, want 1", n)
		}
	})
}

// A doctor run that started moments ago is a 429 with a wait, but no
// refusal: the scripts report it as a failure with Nearhost's message, and
// do not ask again.
func TestScriptDoctorTooSoonFails(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir, src := scriptProject(t, home, shell.origin())
		scriptServerWith(t, home, "k3f9q2", shell.origin(), true, Options{Source: src, Doctor: &fakeDoctor{}})
		if r := shell.run(t, home, nil, "doctor", dir); r.code != 0 {
			t.Fatalf("the first run: %+v", r)
		}
		gets, front := countCalls(t, home, "GET", "/v1/doctor")
		r := shell.run(t, home, []string{"NEARHOST_SOCKET=" + front}, "doctor", dir)
		want := "a doctor run for this server started moments ago; ask again in 5 s"
		if r.code != 1 || !strings.Contains(r.stdout, want) || strings.Contains(r.stderr, "said No") {
			t.Fatalf("%+v", r)
		}
		if n := gets(); n != 1 {
			t.Fatalf("the script asked %d times, want 1", n)
		}
	})
}

func TestScriptOpenRefusedWaits(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, _, _ := docScript(t, home, shell.origin(), true)
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, claudeEnv, "open", p)
		if err := s.AnswerDocument(context.Background(), proposalID.FindStringSubmatch(r.stdout)[1], AnswerNo); err != nil {
			t.Fatal(err)
		}
		posts, front := countPosts(t, home, "/v1/documents")
		r = shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "open", p)
		want := "The user said No to a document from this machine in Nearhost, so nothing was opened. Do not ask again on your own; if the user asks you to, ask again in 30 seconds or later. Tell the user the document is at " + p + "."
		if r.code != 6 || strings.TrimSpace(r.stderr) != want || !strings.Contains(r.stdout, `refused; ask again in 30 s`) {
			t.Fatalf("refused: %+v", r)
		}
		if n := posts(); n != 1 {
			t.Fatalf("the script asked %d times, want 1", n)
		}
	})
}

func TestScriptWaitHeldBack(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, c := scriptServerWith(t, home, "k3f9q2", "mini", true, Options{ID: "lid", Source: fakeSource{"mini": mini},
			Passer: &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}, Grants: &fakeGrants{tokens: map[[2]string]string{}}})
		first := proposalID.FindStringSubmatch(shell.run(t, home, claudeEnv, "passthrough", "3000").stdout)[1]
		held := proposalID.FindStringSubmatch(shell.run(t, home, claudeEnv, "passthrough", "3001").stdout)[1]
		if err := s.AnswerPassthrough(context.Background(), first, AnswerNo); err != nil {
			t.Fatal(err)
		}
		c.add(10 * time.Second)
		posts, front := countPosts(t, home)
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "passthrough-wait", held)
		want := "The user said No to another passthrough from this machine in Nearhost, so this one was not asked. Do not ask again on your own; if the user asks you to, ask again in 20 seconds or later."
		if r.code != 6 || strings.TrimSpace(r.stderr) != want || !strings.Contains(r.stdout, `"held":true`) {
			t.Fatalf("held: %+v", r)
		}
		if n := posts(); n != 0 {
			t.Fatalf("the script asked again %d times", n)
		}
		c.add(30 * time.Second)
		r = shell.run(t, home, claudeEnv, "passthrough-wait", held)
		want = "The user said No to another passthrough from this machine in Nearhost, so this one was not asked. Do not ask again on your own; if the user asks you to, you may ask again now."
		if r.code != 6 || strings.TrimSpace(r.stderr) != want {
			t.Fatalf("after the hold: %+v", r)
		}
	})
}

func TestScriptOpenWaitHeldBack(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		s, _, _, _ := docScript(t, home, shell.origin(), true)
		dir := filepath.Join(realDir(t, home), "notes")
		first := proposalID.FindStringSubmatch(shell.run(t, home, claudeEnv, "open", docFile(t, dir, "a.md")).stdout)[1]
		held := proposalID.FindStringSubmatch(shell.run(t, home, claudeEnv, "open", docFile(t, dir, "b.md")).stdout)[1]
		if err := s.AnswerDocument(context.Background(), first, AnswerNo); err != nil {
			t.Fatal(err)
		}
		r := shell.run(t, home, claudeEnv, "open-wait", held)
		want := "The user said No to another document from this machine in Nearhost, so this one was not asked. Do not ask again on your own; if the user asks you to, ask again in 30 seconds or later."
		if r.code != 6 || strings.TrimSpace(r.stderr) != want {
			t.Fatalf("held: %+v", r)
		}
	})
}

// pageScript serves origin like scriptServerWith, with everything a request
// can ask for and page as the address of Nearhost's page, which "" leaves out.
func pageScript(t *testing.T, home, origin string, review bool, page string) string {
	t.Helper()
	return netPageScript(t, home, origin, review, page, "")
}

// netPageScript is pageScript on a networked core, whose page is at network
// on the network as well.
func netPageScript(t *testing.T, home, origin string, review bool, page, network string) string {
	t.Helper()
	dir, src := scriptProject(t, home, origin)
	rl := &fakeReloader{}
	rl.answer(waiting, nil)
	scriptServerWith(t, home, "k3f9q2", origin, review, Options{
		ID: "lid", Source: src, Reload: rl,
		Passer: &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}, Grants: &fakeGrants{tokens: map[[2]string]string{}},
		Shower: &fakeShower{served: map[[2]string]string{}}, DocGrants: newFakeDocGrants(),
		PageURL: func() string { return page }, NetworkPageURL: func() string { return network },
	})
	return dir
}

// The scripts tell the agent where to answer a request on Nearhost's page,
// for the user to open.
func TestScriptPrintsApproveURL(t *testing.T) {
	const page = "https://nearhost.localhost:6327"
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir := pageScript(t, home, shell.origin(), true, page)
		answer := func(path string) string {
			return "Answer in Nearhost on dev@k3f9q2, or open " + page + path + "\n"
		}

		// A passthrough is a server's, so its Nearhost serves "mini" for both shells.
		serverHome := shortDir(t)
		pageScript(t, serverHome, "mini", true, page)
		r := shell.run(t, serverHome, claudeEnv, "passthrough", "3000")
		id := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || id == nil || r.stderr != answer("/approve/"+id[1]) {
			t.Fatalf("passthrough: %+v", r)
		}
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r = shell.run(t, home, claudeEnv, "open", p)
		id = proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || id == nil || r.stderr != answer("/approve/"+id[1]) {
			t.Fatalf("open: %+v", r)
		}
		r = shell.run(t, home, nil, "reload", dir)
		if r.code != 0 || r.stderr != answer("/change/myapp") {
			t.Fatalf("reload: %+v", r)
		}
	})
}

// On a networked core the scripts give the page's network address alone:
// it opens on the user's other devices, and nearhost.localhost may open only
// on the machine running Nearhost.
func TestScriptPrintsNetworkApproveURL(t *testing.T) {
	const page, network = "https://nearhost.localhost:6327", "https://nearhost.lab.example.dev:6327"
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir := netPageScript(t, home, shell.origin(), true, page, network)
		answer := func(path string) string {
			return "Answer in Nearhost on dev@k3f9q2, or open " + network + path + "\n"
		}
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, claudeEnv, "open", p)
		id := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || id == nil || r.stderr != answer("/approve/"+id[1]) {
			t.Fatalf("open: %+v", r)
		}
		r = shell.run(t, home, nil, "reload", dir)
		if r.code != 0 || r.stderr != answer("/change/myapp") {
			t.Fatalf("reload: %+v", r)
		}
		app := filepath.Join(home, "new")
		os.Mkdir(app, 0o755)
		r = shell.run(t, home, nil, "propose", app)
		id = proposalID.FindStringSubmatch(r.stdout)
		want := "Run nearhost on dev@k3f9q2 to review it. Or decline it at " + network + "/approve/"
		if r.code != 0 || id == nil || r.stderr != want+id[1]+"\n" {
			t.Fatalf("propose: %+v", r)
		}
	})
}

// An older core gives the local page in approve_url and the network one in
// network_approve_url: the scripts still give the network link alone.
func TestScriptPrintsNetworkApproveURLFromAnOlderCore(t *testing.T) {
	const page, network = "https://nearhost.localhost:6327", "https://nearhost.lab.example.dev:6327"
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		netPageScript(t, home, shell.origin(), true, page, network)
		front := olderCoreFront(t, home)
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "open", p)
		id := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || id == nil || !strings.Contains(r.stdout, `"network_approve_url"`) ||
			r.stderr != "Answer in Nearhost on dev@k3f9q2, or open "+network+"/approve/"+id[1]+"\n" {
			t.Fatalf("open: %+v", r)
		}
	})
}

// olderCoreFront is a socket in front of the core at home's k3f9q2.sock
// that answers as a core from before local_approve_url did: approve_url is
// the local page and network_approve_url the network one.
func olderCoreFront(t *testing.T, home string) string {
	t.Helper()
	real := filepath.Join(home, ".nearhost", "k3f9q2.sock")
	front := filepath.Join(home, "older.sock")
	ln, err := net.Listen("unix", front)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RequestURI = ""
		r.URL.Scheme, r.URL.Host = "http", "nearhost"
		resp, err := client(real).Do(r)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var out map[string]any
		if json.Unmarshal(body, &out) == nil {
			if local, ok := out["local_approve_url"]; ok {
				out["network_approve_url"], out["approve_url"] = out["approve_url"], local
				delete(out, "local_approve_url")
				body, _ = json.Marshal(out)
			}
		}
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(resp.StatusCode)
		w.Write(body)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return front
}

func TestScriptNoURLNoLine(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir := pageScript(t, home, shell.origin(), true, "")
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		fresh := filepath.Join(home, "new")
		os.Mkdir(fresh, 0o755)
		serverHome := shortDir(t)
		pageScript(t, serverHome, "mini", true, "")
		for _, args := range [][]string{{"passthrough", "3000"}, {"open", p}, {"reload", dir}, {"propose", fresh}} {
			h := home
			if args[0] == "passthrough" {
				// A passthrough is a server's, so its Nearhost serves "mini" for both shells.
				h = serverHome
			}
			r := shell.run(t, h, claudeEnv, args...)
			if r.code != 0 || !strings.Contains(r.stdout, `"expires_at"`) || r.stderr != "" {
				t.Fatalf("%s: %+v", args[0], r)
			}
		}
	})
}

// A proposal to add a project cannot be accepted on the page, so the script
// gives the advice and the link to decline it.
func TestScriptAddAdvice(t *testing.T) {
	const page = "https://nearhost.localhost:6327"
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		pageScript(t, home, shell.origin(), true, page)
		app := filepath.Join(home, "new")
		os.Mkdir(app, 0o755)
		r := shell.run(t, home, nil, "propose", app)
		id := proposalID.FindStringSubmatch(r.stdout)
		want := "Run nearhost on dev@k3f9q2 to review it. Or decline it at " + page + "/approve/"
		if r.code != 0 || id == nil || r.stderr != want+id[1]+"\n" {
			t.Fatalf("propose: %+v", r)
		}
	})
}

// With nothing to answer on, every request that needs an answer exits 3 and
// says so as the API gave it.
func TestScriptExit3NewCopy(t *testing.T) {
	const copy = "Nearhost on dev@k3f9q2 has no page or window to ask you in; open nearhost there, then ask again."
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		dir := pageScript(t, home, shell.origin(), false, "")
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		fresh := filepath.Join(home, "new")
		os.Mkdir(fresh, 0o755)
		serverHome := shortDir(t)
		pageScript(t, serverHome, "mini", false, "")
		for _, args := range [][]string{{"propose", fresh}, {"reload", dir}, {"passthrough", "3000"}, {"open", p}} {
			h := home
			if args[0] == "passthrough" {
				// A passthrough is a server's, so its Nearhost serves "mini" for both shells.
				h = serverHome
			}
			r := shell.run(t, h, claudeEnv, args...)
			if r.code != 3 || !strings.Contains(r.stdout+r.stderr, copy) || strings.Contains(r.stdout+r.stderr, "nearhost up") {
				t.Fatalf("%s: %+v", args[0], r)
			}
		}
	})
}

// legacyNoPrompts is what an older Nearhost answered a request with when
// nothing could ask the user, as it ran as nearhost up.
const legacyNoPrompts = "open nearhost on dev@k3f9q2 to approve this; `nearhost up` cannot show prompts"

// legacyScript serves origin on home/.nearhost/k3f9q2.sock as pageScript
// does with nothing to answer on, but as an older Nearhost: each 409 that
// says so has its body in that Nearhost's words.
func legacyScript(t *testing.T, home, origin string) {
	t.Helper()
	_, src := scriptProject(t, home, origin)
	realHome := shortDir(t)
	scriptServerWith(t, realHome, "k3f9q2", origin, false, Options{
		ID: "lid", Source: src,
		Passer: &fakePasser{live: map[string]Passthrough{}, taken: map[int]bool{}}, Grants: &fakeGrants{tokens: map[[2]string]string{}},
		Shower: &fakeShower{served: map[[2]string]string{}}, DocGrants: newFakeDocGrants(),
	})
	realSock := filepath.Join(realHome, ".nearhost", "k3f9q2.sock")
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.Out.URL.Scheme, r.Out.URL.Host = "http", "nearhost" },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", realSock)
		}},
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode != http.StatusConflict {
				return nil
			}
			b, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return err
			}
			if bytes.Contains(b, []byte("has no page or window to ask you in")) {
				b, _ = json.Marshal(map[string]string{"error": legacyNoPrompts})
			}
			resp.Body = io.NopCloser(bytes.NewReader(b))
			resp.ContentLength = int64(len(b))
			resp.Header.Set("Content-Length", strconv.Itoa(len(b)))
			return nil
		},
	}
	os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
	l, err := net.Listen("unix", filepath.Join(home, ".nearhost", "k3f9q2.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: proxy}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
}

// An older Nearhost that says it cannot show prompts as nearhost up still
// gets exit 3 for a passthrough and a document.
func TestScriptExit3LegacyCopy(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		legacyScript(t, home, shell.origin())
		p := docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		serverHome := shortDir(t)
		legacyScript(t, serverHome, "mini")
		for _, args := range [][]string{{"passthrough", "3000"}, {"open", p}} {
			h := home
			if args[0] == "passthrough" {
				// A passthrough is a server's, so its Nearhost serves "mini" for both shells.
				h = serverHome
			}
			r := shell.run(t, h, claudeEnv, args...)
			if r.code != 3 || !strings.Contains(r.stdout+r.stderr, "cannot show prompts") {
				t.Fatalf("%s: %+v", args[0], r)
			}
		}
	})
}

// skillTrap is a message carrying what, read as a reply's own, would
// mislead the skill: in its data every name the skill reads, and in its
// text and quoted lines those names as JSON.
func skillTrap(level report.Level) *report.Message {
	m := report.Warnf(report.DiscoveryIncomplete, `a preset said "state":"open" and "error":"refused; ask again in 99 s"`).
		Because(`"reason":"a warning's reason"`).
		Quote(`"approve_url":"https://evil.test/approve"`, `"token":"evil"`, `"state":"declined"`)
	m.Level, m.Context = level, "read presets"
	for _, k := range []string{"error", "state", "api", "laptop", "approve_url", "advice", "reason", "id", "token"} {
		m.With(k, "evil")
	}
	return m.With("held", true).With("retry_after", 99).With("preset", "laravel")
}

// warnReloader reports warn as each reload runs.
type warnReloader struct {
	*fakeReloader
	warn *report.Message
}

func (r warnReloader) Reload(ctx context.Context, name string) (Reloaded, error) {
	report.To(ctx, r.warn)
	return r.fakeReloader.Reload(ctx, name)
}

// warnShower reports warn as each document is resolved.
type warnShower struct {
	*fakeShower
	warn *report.Message
}

func (s warnShower) Resolve(ctx context.Context, origin, p, root string) (Resolved, error) {
	report.To(ctx, s.warn)
	return s.fakeShower.Resolve(ctx, origin, p, root)
}

// The skill as shipped reads replies that carry warnings, and projects that
// carry problems, as it read them before: the first "error" is the reply's,
// the state, the link and the wait are the reply's own, and the exit
// statuses are unchanged.
func TestSkillReadsBodiesWithWarningsAndProblems(t *testing.T) {
	const page = "https://nearhost.localhost:6327"
	const copy = "Nearhost on dev@k3f9q2 has no page or window to ask you in; open nearhost there, then ask again."
	eachShell(t, func(t *testing.T, shell scriptShell) {
		o := shell.origin()
		reloadServer := func(t *testing.T, review bool, got Reloaded) (home, dir string) {
			home = shortDir(t)
			dir, src := scriptProject(t, home, o)
			rl := &fakeReloader{}
			rl.answer(got, nil)
			scriptServerWith(t, home, "k3f9q2", o, review, Options{
				ID: "lid", Source: src, Reload: warnReloader{rl, skillTrap(report.Warning)}, PageURL: func() string { return page },
			})
			return home, dir
		}
		docServer := func(t *testing.T, review bool) (*Server, string, string) {
			home := shortDir(t)
			s, _ := scriptServerWith(t, home, "k3f9q2", o, review, Options{
				ID: "lid", Source: fakeSource{o: mini}, DocGrants: newFakeDocGrants(),
				Shower: warnShower{&fakeShower{served: map[[2]string]string{}}, skillTrap(report.Warning)},
			})
			return s, home, docFile(t, filepath.Join(realDir(t, home), "notes"), "p.md")
		}
		clean := func(t *testing.T, r scriptResult) {
			t.Helper()
			if strings.Contains(r.stderr, "evil") || strings.Contains(r.stderr, "99 seconds") || strings.Contains(r.stderr, "a warning's reason") {
				t.Fatalf("the skill read a warning's field as the reply's: %+v", r)
			}
		}

		t.Run("200 status with a problem", func(t *testing.T) {
			home := shortDir(t)
			dir := filepath.Join(home, "myapp")
			os.Mkdir(dir, 0o755)
			real := realDir(t, dir)
			scriptServerOf(t, home, "k3f9q2", o, true, fakeSource{o: {{
				Name: "myapp", Path: real, URL: "https://myapp.test", State: "error",
				Error: "start web: port 8080 is in use", Problem: skillTrap(report.Error),
			}}})
			r := shell.run(t, home, nil, "status", dir)
			if r.code != 0 || !strings.Contains(r.stdout, `"error":"start web: port 8080 is in use"`) || !strings.Contains(r.stdout, `"problem":{`) ||
				!strings.Contains(r.stdout, `"context":"read presets"`) || !strings.Contains(r.stdout, `"verbatim":[`) {
				t.Fatalf("status: %+v", r)
			}
			clean(t, r)
		})
		t.Run("202 reload waiting", func(t *testing.T) {
			home, dir := reloadServer(t, true, waiting)
			r := shell.run(t, home, nil, "reload", dir)
			if r.code != 0 || !strings.Contains(r.stdout, `"warnings":[`) || r.stderr != "Answer in Nearhost on dev@k3f9q2, or open "+page+"/change/myapp\n" {
				t.Fatalf("reload: %+v", r)
			}
		})
		t.Run("200 reload declined", func(t *testing.T) {
			home, dir := reloadServer(t, true, Reloaded{Declined: true})
			r := shell.run(t, home, nil, "reload", dir)
			if r.code != 6 || !strings.Contains(r.stdout, `"warnings":[`) {
				t.Fatalf("reload declined: %+v", r)
			}
			clean(t, r)
		})
		t.Run("409 reload without a window", func(t *testing.T) {
			home, dir := reloadServer(t, false, waiting)
			r := shell.run(t, home, nil, "reload", dir)
			if r.code != 3 || !strings.Contains(r.stdout, `{"error":"`+copy+`"`) || !strings.Contains(r.stdout, `"warnings":[`) {
				t.Fatalf("reload without a window: %+v", r)
			}
			clean(t, r)
		})
		t.Run("409 open without a window", func(t *testing.T) {
			_, home, p := docServer(t, false)
			r := shell.run(t, home, claudeEnv, "open", p)
			if r.code != 3 || !strings.HasPrefix(r.stderr, copy+"\n") {
				t.Fatalf("open without a window: %+v", r)
			}
			clean(t, r)
		})
		t.Run("429 open refused", func(t *testing.T) {
			s, home, p := docServer(t, true)
			r := shell.run(t, home, claudeEnv, "open", p)
			m := proposalID.FindStringSubmatch(r.stdout)
			if m == nil {
				t.Fatalf("open: %+v", r)
			}
			if err := s.AnswerDocument(context.Background(), m[1], AnswerNo); err != nil {
				t.Fatal(err)
			}
			r = shell.run(t, home, claudeEnv, "open", p)
			want := "The user said No to a document from this machine in Nearhost, so nothing was opened. Do not ask again on your own; if the user asks you to, ask again in 30 seconds or later. Tell the user the document is at " + p + "."
			if r.code != 6 || strings.TrimSpace(r.stderr) != want || !strings.Contains(r.stdout, `{"error":"refused; ask again in 30 s"`) ||
				!strings.Contains(r.stdout, `"warnings":[`) {
				t.Fatalf("refused: %+v", r)
			}
		})
	})
}

// addrPath is where a Windows server keeps the loopback address agents
// reach the core with id on.
func addrPath(home, id string) string { return filepath.Join(home, ".nearhost", id+".addr") }

// writeAddr writes home/.nearhost/<id>.addr holding addr, and <id>.token
// holding the header line with token, as the core writes them on a Windows
// server, where sshd forwards a loopback port in place of a socket.
func writeAddr(t *testing.T, home, id, addr, token string) {
	t.Helper()
	dir := filepath.Join(home, ".nearhost")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(addrPath(home, id), []byte(addr+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".token"), []byte("X-Nearhost-Token: "+token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// addrServer serves origin on a loopback port that answers only with its
// token, as the agent API does for a Windows server, and writes the
// address and token files for it in home.
func addrServer(t *testing.T, home, id, origin string) *Server {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	s := New(Options{Laptop: "dev@" + id, Source: fakeSource{origin: mini}})
	s.SetReviewer(&fakeReviewer{})
	t.Cleanup(s.Close)
	addr, token, err := s.ListenLoopback(origin)
	if err != nil {
		t.Fatal(err)
	}
	writeAddr(t, home, id, addr, token)
	return s
}

// recordingAddr is recordingSocket on a loopback port with an address
// file: it records each request with the token it carried.
func recordingAddr(t *testing.T, home, id string, status int) func() []string {
	t.Helper()
	var mu sync.Mutex
	var got []string
	stub := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Method+" "+r.URL.RequestURI()+" token="+r.Header.Get("X-Nearhost-Token"))
		mu.Unlock()
		w.WriteHeader(status)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(stub)}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	writeAddr(t, home, id, l.Addr().String(), "tok-"+id)
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// deadAddr writes an address file for id whose port nothing listens on, as
// a core that crashed leaves it.
func deadAddr(t *testing.T, home, id string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	writeAddr(t, home, id, addr, "stale")
}

// On a Windows server the core is a loopback port named in an address
// file, and answers only with the token in the file beside it: the
// listener refuses a request without it, so an answer shows it was sent.
func TestScriptFindsACoreByItsAddrFile(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		addrServer(t, home, "k3f9q2", shell.origin())
		r := shell.run(t, home, nil, "socket")
		if r.code != 0 || !strings.Contains(r.stdout, addrPath(home, "k3f9q2")+"\n") || !strings.Contains(r.stdout, `"origin":"`+shell.origin()+`"`) {
			t.Fatalf("socket: %+v", r)
		}
		r = shell.run(t, home, nil, "status", "--all")
		if r.code != 0 || !strings.Contains(r.stdout, `"name":"inner"`) {
			t.Fatalf("status --all: %+v", r)
		}
		r = shell.run(t, home, []string{"NEARHOST_SOCKET=" + addrPath(home, "k3f9q2")}, "status", "--all")
		if r.code != 0 || !strings.Contains(r.stdout, `"name":"inner"`) {
			t.Fatalf("status --all with NEARHOST_SOCKET: %+v", r)
		}
		// Without the token, the core refuses.
		if err := os.Remove(filepath.Join(home, ".nearhost", "k3f9q2.token")); err != nil {
			t.Fatal(err)
		}
		if r := shell.run(t, home, nil, "status", "--all"); r.code != 2 {
			t.Fatalf("without the token: %+v", r)
		}
	})
}

// An address file a crashed core left is skipped as a dead socket is.
func TestScriptSkipsADeadAddr(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		deadAddr(t, home, "aaaaaa")
		scriptServer(t, home, "k3f9q2", shell.origin(), true)
		deadAddr(t, home, "zzzzzz")
		r := shell.run(t, home, nil, "socket")
		if r.code != 0 || !strings.Contains(r.stdout, sockPath(home, "k3f9q2")+"\n") {
			t.Fatalf("%+v", r)
		}
	})
}

// A session's end closes its passthroughs on a core reached by its address
// file, whether the marker names it or not, sending its token.
func TestScriptClosesASessionOnAnAddrCore(t *testing.T) {
	eachShell(t, func(t *testing.T, shell scriptShell) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("curl is not installed")
		}
		home := shortDir(t)
		a := recordingAddr(t, home, "aaaaaa", http.StatusNoContent)
		b := recordingAddr(t, home, "bbbbbb", http.StatusNoContent)
		deadAddr(t, home, "cccccc")
		dir := filepath.Join(home, ".local", "state", "nearhost", "sessions")
		os.MkdirAll(dir, 0o700)
		os.WriteFile(filepath.Join(dir, "s1"), []byte(addrPath(home, "aaaaaa")+"\n"), 0o600)
		r := shell.run(t, home, nil, "passthrough-close", "--session", "s1")
		if want := []string{"DELETE /v1/passthroughs?session=s1 token=tok-aaaaaa"}; r.code != 0 || !slices.Equal(a(), want) {
			t.Fatalf("named in the marker: %+v: %v", r, a())
		}
		if want := []string{"DELETE /v1/passthroughs?session=s1 token=tok-bbbbbb"}; !slices.Equal(b(), want) {
			t.Fatalf("not named: %+v: %v", r, b())
		}
		if _, err := os.Stat(filepath.Join(dir, "s1")); !os.IsNotExist(err) {
			t.Fatalf("marker left: %v", err)
		}
	})
}

// Run by --on on a Windows server, through Git Bash, the close of a
// session goes to its address-file cores too.
func TestScriptOnClosesASessionOnAnAddrCore(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("--on runs nearhost.sh on a POSIX host")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	home := shortDir(t)
	a := recordingAddr(t, home, "aaaaaa", http.StatusNoContent)
	deadAddr(t, home, "cccccc")
	r := shScript.run(t, home, []string{"SSH_CONNECTION=10.0.0.2 50000 10.0.0.9 22"}, "--remote", "claude-code", "s1", "passthrough-close", "--session", "s1")
	if want := []string{"DELETE /v1/passthroughs?session=s1 token=tok-aaaaaa"}; r.code != 0 || !slices.Equal(a(), want) {
		t.Fatalf("%+v: %v", r, a())
	}
}

// On a Windows server, where a core leaves an address file, none answering
// means the laptop is not connected, as nearhost.sh says on a server.
func TestScriptOnAWindowsServerWithNoCoreSaysNotConnected(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	for _, shell := range powerShells(t) {
		t.Run(shell.name, func(t *testing.T) {
			home := shortDir(t)
			deadAddr(t, home, "aaaaaa")
			wantNotConnected(t, shell.run(t, home, nil, "status"), host)
		})
	}
}

// wantNotConnected fails unless r is the server's not-connected advice for
// host. The host name is compared without case, as .NET and Go may differ
// there on a CI runner.
func wantNotConnected(t *testing.T, r scriptResult, host string) {
	t.Helper()
	want := "No Nearhost reaches this server. On your laptop, start nearhost there and connect this server: select " + host + " and press c, or, while Nearhost has nothing to serve, press c on its first screen and choose " + host + ". If this server is not in Nearhost yet, run this on the laptop instead: nearhost add --server " + host + " "
	if r.code != 2 || !strings.HasPrefix(strings.ToLower(r.stderr), strings.ToLower(want)) {
		t.Fatalf("%+v", r)
	}
}

// Git Bash on a Windows server runs nearhost.sh, maybe without ssh, as for
// an agent run through Herdr: a stale address file still says the server
// is not connected.
func TestShScriptWithOnlyADeadAddrSaysNotConnected(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	home := shortDir(t)
	deadAddr(t, home, "aaaaaa")
	wantNotConnected(t, runScript(t, home, nil, "status"), host)
}

// sentNotifications is a Notifier that keeps what reaches the API, before the
// core's own rules change any of it.
type sentNotifications struct {
	mu   sync.Mutex
	sent []notify.Input
}

func (s *sentNotifications) Send(_ context.Context, _ notify.Source, in notify.Input) (notify.Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, in)
	return notify.Result{ID: "n1", Delivered: 1}, nil
}

func (s *sentNotifications) CanPush() bool { return true }

// take returns what was sent since the last take.
func (s *sentNotifications) take() []notify.Input {
	s.mu.Lock()
	defer s.mu.Unlock()
	sent := s.sent
	s.sent = nil
	return sent
}

// notifyScript serves origin on home with a Notifier that keeps what it gets.
func notifyScript(t *testing.T, home, origin string) *sentNotifications {
	t.Helper()
	sent := &sentNotifications{}
	scriptServerWith(t, home, "k3f9q2", origin, false, Options{Source: fakeSource{}, Notifier: sent})
	return sent
}

// atOnce holds at most four of the notification tests' shells running.
var atOnce = make(chan struct{}, 4)

// eachAtOnce is eachShell for the shells given, run alongside the other
// tests that use it: a start of PowerShell takes seconds in CI, and these
// tests share nothing.
func eachAtOnce(t *testing.T, shells []scriptShell, f func(t *testing.T, shell scriptShell)) {
	t.Helper()
	t.Parallel()
	for _, shell := range shells {
		t.Run(shell.name, func(t *testing.T) {
			t.Parallel()
			atOnce <- struct{}{}
			t.Cleanup(func() { <-atOnce })
			f(t, shell)
		})
	}
}

// hostile is text an agent may have quoted from elsewhere: nothing in it may
// be run, read as a file or an option, or break the request.
const hostile = "He said \"no\" to C:\\new\\table \\u0041 \\\n\tsecond\r\nthird \U0001F600 \u00e9\u2028 $(touch pwned) `touch pwned` $HOME %PATH% ';touch pwned;' \x01\x1b\x7f"

// Each start sends a value in every field. Those that start with a dash and
// hold a colon, end in one, or are --%, are ones PowerShell's -File changes
// on the way to $args, and it takes a line break from the end of another.
func TestScriptNotifySendsWhatItIsGiven(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		sent := notifyScript(t, home, shell.origin())
		send := func(env []string, want notify.Input, args ...string) {
			t.Helper()
			r := shell.run(t, home, env, append([]string{"notify"}, args...)...)
			if r.code != 0 || r.stderr != "" || r.stdout != `{"id":"n1","duplicate":false,"delivered":1}`+"\n" {
				t.Fatalf("%q: %+v", args, r)
			}
			if got := sent.take(); len(got) != 1 || got[0] != want {
				t.Fatalf("%q: sent %q, want %q", env, got, want)
			}
		}
		// A locale decides how some awks read what is not ASCII.
		locales := []string{"C.UTF-8"}
		if !shell.powerShell() {
			locales = append(locales, "C")
		}
		const link = `https://ci.example.dev/7?a=1&b="2"`
		for _, locale := range locales {
			send(append([]string{"LC_ALL=" + locale}, claudeEnv...),
				notify.Input{Title: hostile, Body: "- " + hostile + "\n\n", Link: link, Priority: notify.High, App: "claude-code", Key: "@/etc/hosts"},
				hostile, "--body", "- "+hostile+"\n\n", "--link", link, "--priority", "high", "--key", "@/etc/hosts")
		}
		// Options may come first, and outside Claude Code the app is agent.
		send(nil, notify.Input{Title: "@/etc/passwd", Body: "- Passed: 40", Link: "-a:b", Priority: "-x:", App: "agent", Key: "- one: 1\n- two:"},
			"--priority", "-x:", "--body", "- Passed: 40", "--link", "-a:b", "--key", "- one: 1\n- two:", "@/etc/passwd")
		send(nil, notify.Input{Title: "Results:", Body: "trail: \t\n", Link: "\u2013 en: dash", Priority: "-body", App: "agent", Key: "--%"},
			"Results:", "--body", "trail: \t\n", "--link", "\u2013 en: dash", "--priority", "-body", "--key", "--%")
		if _, err := os.Stat(filepath.Join(home, "pwned")); err == nil {
			t.Error("the shell ran a command from the text")
		}
	})
}

// psQuote is s as a PowerShell string.
func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// runCalls runs nearhost.ps1 once for each of calls, all in one PowerShell:
// a script started with -File, as another's, calls it with &.
func runCalls(t *testing.T, shell scriptShell, home string, calls [][]string) []scriptResult {
	t.Helper()
	path, err := filepath.Abs(shell.script)
	if err != nil {
		t.Fatal(err)
	}
	results := filepath.Join(home, "results.json")
	driver := "$results = @()\n"
	for _, args := range calls {
		words := ""
		for _, a := range args {
			words += " " + psQuote(a)
		}
		// The script writes to the console, which a variable cannot catch.
		driver += "$out = New-Object IO.StringWriter\n$err = New-Object IO.StringWriter\n" +
			"[Console]::SetOut($out)\n[Console]::SetError($err)\n" +
			"& " + psQuote(path) + words + "\n" +
			"$results += @{ code = $LASTEXITCODE; stdout = \"$out\"; stderr = \"$err\" }\n"
	}
	driver += "[IO.File]::WriteAllText(" + psQuote(results) + ", (ConvertTo-Json -InputObject $results -Compress))\n"
	// It has the script's own name, which must not make its arguments, given
	// below, the script's.
	file := filepath.Join(home, filepath.Base(path))
	if err := os.WriteFile(file, []byte(driver), 0o600); err != nil {
		t.Fatal(err)
	}
	// The driver's own arguments are not the ones nearhost.ps1 is called with.
	argv := append(slices.Clone(shell.argv[1:]), file, "notify", "not this")
	cmd := exec.Command(shell.argv[0], argv...)
	cmd.Env, cmd.Dir = scriptEnv(t, shell, home), home
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(results)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var got []struct {
		Code           int
		Stdout, Stderr string
	}
	if err := json.Unmarshal(data, &got); err != nil || len(got) != len(calls) {
		t.Fatalf("%v: %s: %s", err, data, out)
	}
	rs := make([]scriptResult, len(got))
	for i, r := range got {
		rs[i] = scriptResult{r.Code, r.Stdout, r.Stderr}
	}
	return rs
}

// nearhost.ps1 reads the process's own command line for notify, which holds
// no arguments of its own under -Command: then it takes the ones PowerShell
// gives it. TestScriptNotifyUsage starts it from another script's -File.
func TestScriptNotifyStartedWithoutFile(t *testing.T) {
	shells := powerShells(t)
	if len(shells) == 0 {
		t.Skip("no PowerShell to run nearhost.ps1 with")
	}
	eachAtOnce(t, shells, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		sent := notifyScript(t, home, shell.origin())
		path, err := filepath.Abs(shell.script)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(shell.argv[0], "-NoProfile", "-ExecutionPolicy", "Bypass",
			"-Command", ". "+psQuote(path)+" notify 'Build done' --body 'All green'")
		cmd.Env, cmd.Dir = scriptEnv(t, shell, home), home
		out, err := cmd.CombinedOutput()
		want := notify.Input{Title: "Build done", Body: "All green", App: "agent"}
		if got := sent.take(); err != nil || len(got) != 1 || got[0] != want {
			t.Errorf("%v %s, sent %q", err, out, got)
		}
	})
}

// JSON is UTF-8, so nearhost.sh, which gets an argument's bytes as they are,
// refuses any other. PowerShell is given text, not bytes.
func TestScriptNotifyRefusesTextThatIsNotUTF8(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows arguments are not bytes")
	}
	home := shortDir(t)
	sent := notifyScript(t, home, "mini")
	for _, bad := range []string{"\xff", "a\x80b", "\xc0\xaf", "\xe0\x80\xaf", "\xed\xa0\x80", "\xf4\x90\x80\x80", "cut \xf0\x9f\x98", "\xc3("} {
		if utf8.ValidString(bad) {
			t.Fatalf("%q is UTF-8", bad)
		}
		for _, args := range [][]string{{bad}, {"t", "--body", bad}, {"t", "--link", bad}, {"t", "--priority", bad}, {"t", "--key", bad}} {
			r := shScript.run(t, home, nil, append([]string{"notify"}, args...)...)
			if r.code != 1 || r.stdout != "" || r.stderr != "The notification's text is not valid UTF-8, so it was not sent.\n" {
				t.Fatalf("%q: %+v", args, r)
			}
		}
	}
	// The first and last character of each length, and those beside the
	// surrogates.
	good := "\u0080 \u07ff \u0800 \ud7ff \ue000 \uffff \U00010000 \U0010ffff"
	r := shScript.run(t, home, nil, "notify", good)
	if got := sent.take(); r.code != 0 || len(got) != 1 || got[0].Title != good {
		t.Fatalf("%+v, sent %q", r, got)
	}
}

// Linux bounds one environment variable, through which the text is escaped,
// and the core bounds the request: either way nothing is half sent.
func TestScriptNotifyRefusesTextTooLongToSend(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows command line is shorter than any limit here")
	}
	home := shortDir(t)
	sent := notifyScript(t, home, "mini")
	r := shScript.run(t, home, nil, "notify", "t", "--body", strings.Repeat("x", 131070))
	// Only Linux has that bound: elsewhere the core refuses the request. The
	// script's line is all there is to read, without the shell's own.
	refused := r.stdout == "" && r.stderr == "The notification's text is too long to send.\n"
	if runtime.GOOS != "linux" {
		refused = strings.Contains(r.stdout, "over 128 KiB")
	}
	if got := sent.take(); r.code != 1 || !refused || len(got) != 0 {
		t.Fatalf("%d %.200q %.200q, sent %d", r.code, r.stdout, r.stderr, len(got))
	}
}

func TestScriptNotifyUsage(t *testing.T) {
	const usage = "usage: notify <title> [--body <text>] [--link <url>] [--priority low|normal|high] [--key <key>]\n"
	const dashed = "The title can't start with a dash. " + usage
	cases := []struct {
		args []string
		want string
	}{
		{nil, "notify needs a title, such as: notify \"Tests passed\"\n"},
		{[]string{""}, "notify needs a title, such as: notify \"Tests passed\"\n"},
		{[]string{"one", "two"}, "notify takes one title\n"},
		{[]string{"t", "--urgent"}, usage},
		{[]string{"-5 tests left"}, dashed},
		{[]string{"- Passed: 40"}, dashed},
		{[]string{"--urgent", "t"}, dashed},
		{[]string{"t", "- Passed: 40"}, usage},
		{[]string{"t", "--body"}, "--body needs the text\n"},
		{[]string{"t", "--link"}, "--link needs a URL\n"},
		{[]string{"t", "--priority"}, "--priority needs low, normal or high\n"},
		{[]string{"t", "--key"}, "--key needs a key\n"},
	}
	var calls [][]string
	for _, c := range cases {
		calls = append(calls, append([]string{"notify"}, c.args...))
	}
	calls = append(calls, []string{"no-such-command"}, []string{"notify", "Build done"})
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		sent := notifyScript(t, home, shell.origin())
		var results []scriptResult
		if shell.powerShell() {
			results = runCalls(t, shell, home, calls)
		} else {
			for _, args := range calls {
				results = append(results, shell.run(t, home, nil, args...))
			}
		}
		for i, c := range cases {
			if r := results[i]; r.code != 1 || r.stdout != "" || r.stderr != c.want {
				t.Errorf("%q: %+v", c.args, r)
			}
		}
		if r := results[len(cases)]; !strings.Contains(r.stderr, "| notify <title> [--body <text>] [--link <url>] [--priority low|normal|high] [--key <key>]") {
			t.Errorf("usage: %+v", r)
		}
		// Only the last call sends, and what it was called with.
		want := notify.Input{Title: "Build done", App: "agent"}
		if r, got := results[len(cases)+1], sent.take(); r.code != 0 || len(got) != 1 || got[0] != want {
			t.Errorf("%+v, sent %q", r, got)
		}
	})
}

// The answers are the core's own: a notification that reached no device, a
// link it does not take and one past the limit.
func TestScriptNotifyPrintsTheCoresAnswer(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		history, service := testNotifications(t, shortDir(t))
		scriptServerWith(t, home, "k3f9q2", shell.origin(), false, Options{Source: fakeSource{}, Notifier: service})
		var r scriptResult
		if !shell.powerShell() {
			r = shell.run(t, home, nil, "notify", "Build done")
			if r.code != 0 || r.stderr != "" || !strings.Contains(r.stdout, `"delivered":0`) || !strings.Contains(r.stdout, `"reason":"not-networked"`) {
				t.Fatalf("no device: %+v", r)
			}
			r = shell.run(t, home, nil, "notify", "Build done", "--link", "file:///etc/passwd")
			if r.code != 1 || !strings.Contains(r.stdout, `"code":"notify.invalid"`) || !strings.Contains(r.stdout, `"error":"The link must be`) {
				t.Fatalf("a link not allowed: %+v", r)
			}
			r = shell.run(t, home, nil, "notify", "Build done", "--priority", "urgent")
			if r.code != 1 || !strings.Contains(r.stdout, `"error":"The priority must be low, normal or high."`) {
				t.Fatalf("a priority not allowed: %+v", r)
			}
		}
		// 30 in 5 minutes is the limit.
		sock := sockPath(home, "k3f9q2")
		for i := len(history.List()); i < 30; i++ {
			if status, out := call(t, sock, "POST", "/v1/notifications", `{"title": "t", "app": "agent"}`); status != 200 {
				t.Fatalf("send %d: %d %v", i+1, status, out)
			}
		}
		r = shell.run(t, home, nil, "notify", "one too many")
		if r.code != 1 || !strings.Contains(r.stdout, `"code":"notify.rate-limited"`) || !strings.Contains(r.stdout, "Too many notifications") {
			t.Fatalf("past the limit: %+v", r)
		}
		if got := len(history.List()); got != 30 {
			t.Errorf("%d listed, want 30", got)
		}
	})
}

func TestScriptNotifyOnAnOlderNearhost(t *testing.T) {
	home := shortDir(t)
	scriptServer(t, home, "k3f9q2", "mini", true)
	r := runScript(t, home, nil, "notify", "Build done")
	if r.code != 5 || r.stdout != "" || r.stderr != "Nearhost on dev@k3f9q2 doesn't support notifications yet: update Nearhost there.\n" {
		t.Fatalf("%+v", r)
	}
}

// A send with no answer may have arrived, so the script says so and does not
// send it again.
func TestScriptNotifyWithoutAnAnswer(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("curl is not installed")
		}
		home := shortDir(t)
		os.MkdirAll(filepath.Join(home, ".nearhost"), 0o700)
		l, err := net.Listen("unix", sockPath(home, "k3f9q2"))
		if err != nil {
			t.Fatal(err)
		}
		var posts atomic.Int32
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost {
				posts.Add(1)
				panic(http.ErrAbortHandler)
			}
			w.Write([]byte(`{"api":1,"capabilities":["notifications"],"laptop":"dev@k3f9q2","origin":"` + shell.origin() + `"}`))
		})}
		go srv.Serve(l)
		t.Cleanup(func() { srv.Close() })
		r := shell.run(t, home, nil, "notify", "Build done")
		if r.code != 2 || r.stdout != "" || r.stderr != "Nearhost stopped answering. The notification may have been sent.\n" || posts.Load() != 1 {
			t.Fatalf("%+v, %d posts", r, posts.Load())
		}
	})
}

// The text goes to curl on its stdin, never as an argument, where curl could
// read it as an option or an @file and other users could see it, and curl
// waits 12 seconds, as the core answers within 10.
func TestScriptNotifyKeepsTheTextFromCurlsArguments(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fakes curl with sh")
	}
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl is not installed")
	}
	home, bin := shortDir(t), shortDir(t)
	sent := notifyScript(t, home, "mini")
	log := filepath.Join(bin, "curl.log")
	// It times out on the send, as curl does with exit status 28.
	fake := `#!/bin/sh
printf '%s\n' "$*" >> "` + log + `"
case " $* " in *" -X POST "*) exit 28 ;; esac
exec "` + curl + `" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	r := shScript.run(t, home, []string{"PATH=" + bin + ":/usr/bin:/bin"}, "notify", "secret-title", "--body", "secret-body", "--key", "secret-key")
	if r.code != 2 || r.stderr != "Nearhost stopped answering. The notification may have been sent.\n" {
		t.Fatalf("%+v", r)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); strings.Contains(got, "secret") || !strings.Contains(got, "--max-time 12 ") || !strings.Contains(got, "--data-binary @- http://nearhost/v1/notifications") || strings.Count(got, "-X POST") != 1 {
		t.Errorf("curl's arguments:\n%s", got)
	}
	if got := sent.take(); len(got) != 0 {
		t.Errorf("sent %q", got)
	}
}

// With several Nearhosts the script chooses as for its other commands, and
// does not try another when the one chosen cannot send.
func TestScriptNotifyChoosesANearhostAsOtherCommandsDo(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		sent := &sentNotifications{}
		var oldAttached atomic.Bool
		scriptServerWith(t, home, "aaaaaa", config.LocalServer, false, Options{Source: fakeSource{}, Machine: "leto",
			Attached: oldAttached.Load})
		scriptServerWith(t, home, "bbbbbb", config.LocalServer, false, Options{Source: fakeSource{}, Machine: "studio", Notifier: sent})
		// Choosing is the code the other commands run, which their tests try
		// in PowerShell.
		var r scriptResult
		if !shell.powerShell() {
			r = shell.run(t, home, nil, "notify", "Build done")
			if got := sent.take(); r.code != 4 || len(got) != 0 {
				t.Fatalf("none attached: %+v, sent %q", r, got)
			}
			r = shell.run(t, home, []string{"NEARHOST_SOCKET=" + sockPath(home, "bbbbbb")}, "notify", "Build done")
			if got := sent.take(); r.code != 0 || len(got) != 1 {
				t.Fatalf("NEARHOST_SOCKET: %+v, sent %q", r, got)
			}
		}
		oldAttached.Store(true)
		r = shell.run(t, home, nil, "notify", "Build done")
		if got := sent.take(); r.code != 5 || !strings.Contains(r.stderr, "doesn't support notifications yet") || len(got) != 0 {
			t.Fatalf("the attached one is older: %+v, sent %q", r, got)
		}
	})
}

// The skill tells an agent when to notify, and its description, which agents
// choose it by, stays within the 1024 characters the skill format allows.
func TestScriptNotifyIsInTheSkill(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(script), "..", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill := strings.ReplaceAll(string(data), "\r\n", "\n")
	field := func(name string) string {
		m := regexp.MustCompile(`(?m)^` + name + `: (.*)$`).FindStringSubmatch(skill)
		if m == nil {
			t.Fatalf("SKILL.md has no %s", name)
		}
		return m[1]
	}
	if d := field("description"); !strings.Contains(d, "notif") || utf8.RuneCountInString(d) > 1024 {
		t.Errorf("description, %d characters: %s", utf8.RuneCountInString(d), d)
	}
	if !strings.Contains(field("argument-hint"), "| notify <title>") {
		t.Error("argument-hint lacks notify")
	}
	_, section, ok := strings.Cut(skill, "\n## notify\n")
	section, _, _ = strings.Cut(section, "\n## ")
	if !ok || !strings.Contains(section, "Run `<script> notify '<what happened>' --body '<one or two sentences>'`") {
		t.Fatal("SKILL.md does not say how to notify")
	}
	// Without the quotes a shell splits an address at & or ;, and one with a
	// quote in it would end them.
	if !strings.Contains(section, "`--link '<url>'`") || strings.Contains(section, "--link <url>") || !strings.Contains(section, "`%27`") {
		t.Error("the skill does not put the link in single quotes")
	}
	// An agent's shell runs `...` and $(...) between double quotes.
	for _, line := range strings.Split(section, "\n") {
		if (strings.Contains(line, "<script> notify") || strings.Contains(line, "--link")) && strings.Contains(line, `"`) {
			t.Errorf("the example has double quotes: %s", line)
		}
	}
	for _, reason := range []notify.Reason{notify.ReasonPending, notify.ReasonLow, notify.ReasonMuted, notify.ReasonNoDevices, notify.ReasonNotNetworked, notify.ReasonPushFailed} {
		if !strings.Contains(section, "`"+string(reason)+"`,") {
			t.Errorf("the skill does not say what the reason %s is", reason)
		}
	}
	// notify is the one thing nobody approves, and the failures the skill
	// lists for the other commands say what to do about it.
	if !strings.Contains(skill, "`notify` is the exception") {
		t.Error("the introduction says the user decides everything")
	}
	for _, bullet := range []string{"**Exit status 2 from `notify`**", "**Exit status 4**", "**Exit status 5**", "**The script says nothing answers on `NEARHOST_SOCKET`**"} {
		_, text, _ := strings.Cut(skill, "\n- "+bullet)
		text, _, _ = strings.Cut(text, "\n- ")
		if !strings.Contains(text, "`notify`") && !strings.Contains(bullet, "notify") || text == "" {
			t.Errorf("%s does not cover notify", bullet)
		}
	}
}

// mediaPage is the address of Nearhost's page in mediaScript.
const mediaPage = "https://nearhost.localhost:6327"

// mediaScriptEnv is a Nearhost for the script that shows media and documents.
type mediaScriptEnv struct {
	s  *Server
	c  *clock
	ms *fakeMediaShower
	mg *fakeGrants
	rv *fakeReviewer
}

// untouched reports whether nothing has been asked of Nearhost.
func (e *mediaScriptEnv) untouched() bool {
	e.ms.mu.Lock()
	defer e.ms.mu.Unlock()
	return len(e.ms.resolves) == 0 && len(e.rv.mediaPrompts()) == 0 && len(e.rv.docPrompts()) == 0
}

func mediaScript(t *testing.T, home, origin string, review bool) *mediaScriptEnv {
	t.Helper()
	e := &mediaScriptEnv{ms: newFakeMediaShower(&clock{now: time.Now()}), mg: &fakeGrants{tokens: map[[2]string]string{}}, rv: &fakeReviewer{}}
	e.s, e.c = scriptServerWith(t, home, "k3f9q2", origin, review, Options{ID: "lid", Source: fakeSource{origin: mini},
		Shower: &fakeShower{served: map[[2]string]string{}}, DocGrants: newFakeDocGrants(),
		Media: e.ms, MediaGrants: e.mg, PageURL: func() string { return mediaPage }})
	if review {
		e.s.SetReviewer(e.rv)
	}
	return e
}

// ask runs show on file and returns the id of the request that waits.
func (e *mediaScriptEnv) ask(t *testing.T, shell scriptShell, home, file string) string {
	t.Helper()
	r := shell.run(t, home, claudeEnv, "show", file)
	m := proposalID.FindStringSubmatch(r.stdout)
	if r.code != 0 || m == nil {
		t.Fatalf("show %s: %+v", file, r)
	}
	return m[1]
}

// answer answers the media request id.
func (e *mediaScriptEnv) answer(t *testing.T, id string, a Answer) {
	t.Helper()
	if _, err := e.s.AnswerMedia(context.Background(), id, a); err != nil {
		t.Fatal(err)
	}
}

// mediaToken is where the skill keeps requester's media token for "lid".
func mediaToken(home, requester string) string { return tokenPath(home, requester) + ".media" }

// nothingShown is how the script's stderr ends when it showed none of paths.
func nothingShown(paths ...string) string {
	return "Nothing was shown. Tell the user the files are at:\n" + strings.Join(paths, "\n") + "\n"
}

func TestScriptShowSendsTheFilesInOrder(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		dir := realDir(t, home)
		a, b := docFile(t, dir, "art/a.png"), docFile(t, dir, "b.mp4")
		r := shell.run(t, home, claudeEnv, "show", "art/a.png", "--caption", "Linen", "b.mp4", "--caption", "Walk", "--title", "Hero options")
		id := proposalID.FindStringSubmatch(r.stdout)
		if r.code != 0 || id == nil || r.stderr != "Answer in Nearhost on dev@k3f9q2, or open "+mediaPage+"/approve/"+id[1]+"\n" {
			t.Fatalf("%+v", r)
		}
		got := e.rv.mediaPrompts()
		if len(got) != 1 || got[0].Title != "Hero options" || got[0].Requester != "claude-code" || got[0].Session != "s1" || len(got[0].Files) != 2 ||
			got[0].Files[0].Path != filepath.ToSlash(a) || got[0].Files[0].Caption != "Linen" || got[0].Files[1].Path != filepath.ToSlash(b) || got[0].Files[1].Caption != "Walk" {
			t.Fatalf("prompts %+v", got)
		}
		// The same files again, once shown, need no answer.
		e.answer(t, id[1], AnswerYes)
		r = shell.run(t, home, claudeEnv, "show", b, a)
		if r.code != 0 || r.stderr != "" || !strings.Contains(r.stdout, `"state":"open"`) || !strings.Contains(r.stdout, `"opened":true`) || !strings.Contains(r.stdout, `"url":"https://localhost:6327/d/`) {
			t.Fatalf("again: %+v", r)
		}
	})
}

// A file's name, and the text with it, may hold anything but a line break,
// and arrives byte for byte: the shell runs and expands none of it.
func TestScriptShowSendsHostileNames(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		dir := realDir(t, home)
		names := []string{"my shot.png", "$HOME.png", "`id`.png", "$(touch pwned).png", "'; touch pwned;'.png", "%PATH%&^.png", " lead.png", "[1].png", "a,}b.png", "@b.png", "\u00e9\u2028\U0001F600.png",
			"- $d'\u00e9/in a folder.png", "-x.png", "--title", "--"}
		if runtime.GOOS == "windows" {
			names[1] = "it's $HOME.png"
		} else {
			names = append(names, `it's "é".png`, "*.png", "tab\there\x01\x1b.png")
			// PowerShell takes \ as a separator on every system.
			if !shell.powerShell() {
				names = append(names, `C:\new\table.png`, `end\`)
			}
		}
		// Those with no extension lead to a file that has one.
		var args []string
		var want []string
		for _, n := range names {
			p := docFile(t, dir, n)
			want = append(want, p)
			if !strings.HasSuffix(n, ".png") {
				e.ms.set(func(f *fakeMediaShower) { f.links[filepath.ToSlash(p)] = filepath.ToSlash(p) + ".png" })
				want[len(want)-1] += ".png"
			}
			args = append(args, n)
		}
		const caption = `He said "no" to C:\new \u0041 $(touch pwned) ,} é`
		locales := []string{"C.UTF-8"}
		if !shell.powerShell() {
			locales = append(locales, "C")
		}
		for i, locale := range locales {
			dashed := docFile(t, dir, "-first.png")
			all := append([]string{"show", "--title", caption, "./-first.png", "--caption", caption, "--"}, args...)
			r := shell.run(t, home, []string{"LC_ALL=" + locale}, all...)
			if r.code != 0 {
				t.Fatalf("%+v", r)
			}
			prompts := e.rv.mediaPrompts()
			if len(prompts) != i+1 {
				t.Fatalf("%d prompts", len(prompts))
			}
			got := prompts[i]
			if got.Title != caption || len(got.Files) != len(want)+1 || got.Files[0].Path != filepath.ToSlash(dashed) || got.Files[0].Caption != caption {
				t.Fatalf("got %+v", got)
			}
			for j, w := range want {
				if got.Files[j+1].Path != filepath.ToSlash(w) || got.Files[j+1].Caption != "" {
					t.Errorf("got %+v, want %q", got.Files[j+1], w)
				}
			}
			// The reply repeats the title, which the script prints as it came.
			e.answer(t, got.ID, AnswerYes)
			if r := shell.run(t, home, nil, "show-wait", got.ID); r.code != 0 || !strings.Contains(r.stdout, `$(touch pwned) ,} é"`) {
				t.Errorf("show-wait: %+v", r)
			}
		}
		if _, err := os.Stat(filepath.Join(home, "pwned")); err == nil {
			t.Error("the shell ran a command from a name")
		}
	})
}

// linkTo makes link lead to the folder dir: a junction on Windows, which
// anyone may make there.
func linkTo(t *testing.T, dir, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, dir).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v %s", err, out)
	}
}

// A path through a link and .. names the file the system opens by it, and
// that is the one sent. Linux and macOS go up from where the link leads.
// Windows, and PowerShell on every system, drop link/.. as text first.
func TestScriptShowAndOpenTakeALinkThenUp(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		dir := realDir(t, home)
		for _, ext := range []string{".png", ".md"} {
			docFile(t, dir, "here/a"+ext)
			docFile(t, dir, "there/a"+ext)
		}
		if err := os.Mkdir(filepath.Join(dir, "there", "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		linkTo(t, filepath.Join(dir, "there", "sub"), filepath.Join(dir, "here", "link"))
		want := "there"
		if shell.powerShell() {
			want = "here"
		}
		r := shell.run(t, home, claudeEnv, "show", "here/link/../a.png")
		if got := e.rv.mediaPrompts(); r.code != 0 || len(got) != 1 || got[0].Files[0].Path != filepath.ToSlash(filepath.Join(dir, want, "a.png")) {
			t.Errorf("show: %+v, prompts %+v", r, got)
		}
		r = shell.run(t, home, append([]string{"GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir)}, claudeEnv...), "open", "here/link/../a.md")
		if got := e.rv.docPrompts(); r.code != 0 || len(got) != 1 || got[0].Root != filepath.ToSlash(filepath.Join(dir, want)) || got[0].Doc != "a.md" {
			t.Errorf("open: %+v, prompts %+v", r, got)
		}
		// A file only one of the two has: it is there, or it is not.
		docFile(t, dir, "there/only.png")
		r = shell.run(t, home, claudeEnv, "show", "here/link/../only.png")
		if got := e.rv.mediaPrompts(); shell.powerShell() && (r.code != 1 || len(got) != 1) || !shell.powerShell() && (r.code != 0 || len(got) != 2) {
			t.Errorf("show a file of one: %+v, prompts %+v", r, got)
		}
	})
}

// A relative folder is the one here, wherever CDPATH looks for it.
func TestScriptShowIgnoresCDPATH(t *testing.T) {
	home := shortDir(t)
	if runtime.GOOS == "windows" {
		t.Skip("nearhost.sh serves Linux, macOS and servers, not Windows")
	}
	e := mediaScript(t, home, "mini", true)
	dir := realDir(t, home)
	docFile(t, dir, "other/art/a.png")
	want := docFile(t, dir, "art/a.png")
	r := shScript.run(t, home, []string{"CDPATH=" + filepath.Join(dir, "other")}, "show", "art/a.png")
	if got := e.rv.mediaPrompts(); r.code != 0 || len(got) != 1 || got[0].Files[0].Path != filepath.ToSlash(want) {
		t.Fatalf("%+v, prompts %+v", r, got)
	}
	docFile(t, dir, "other/art/p.md")
	docFile(t, dir, "art/p.md")
	r = shScript.run(t, home, []string{"CDPATH=" + filepath.Join(dir, "other"), "GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir)}, "open", "art/p.md")
	if got := e.rv.docPrompts(); r.code != 0 || len(got) != 1 || got[0].Root != filepath.Join(dir, "art") {
		t.Fatalf("open: %+v, prompts %+v", r, got)
	}
}

// What PowerShell finds outside the file system, such as a variable, is no
// file, though Test-Path calls it one.
func TestPowerShellScriptShowsOnlyFiles(t *testing.T) {
	shells := powerShells(t)
	if len(shells) == 0 {
		t.Skip("no PowerShell to run nearhost.ps1 with")
	}
	eachAtOnce(t, shells, func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		r := runCalls(t, shell, home, [][]string{{"show", "Env:PATH"}, {"show", "Function:prompt"}, {"open", "Env:PATH"}})
		for i, want := range []string{"Env:PATH is not a file here, or can't be read.\n", "Function:prompt is not a file here, or can't be read.\n", "Env:PATH is not a file here.\n"} {
			if r[i].code != 1 || r[i].stdout != "" || r[i].stderr != want {
				t.Errorf("%+v, want %q", r[i], want)
			}
		}
		if !e.untouched() {
			t.Error("Nearhost was asked")
		}
	})
}

// A file in a folder the agent can't enter looks like no file at all.
func TestScriptShowSaysAFileMayBeOutOfReach(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder its owner can't enter")
	}
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		docFile(t, home, "locked/a.png")
		locked := filepath.Join(home, "locked")
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(locked, 0o700) })
		if r := shell.run(t, home, nil, "show", "locked/a.png"); r.code != 1 || r.stdout != "" || r.stderr != "locked/a.png is not a file here, or can't be read.\n" {
			t.Errorf("%+v", r)
		}
	})
}

// A stored token that can't be one, as a damaged file holds, is not sent: it
// would only be refused.
func TestScriptShowSendsNoMalformedToken(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		storeToken(t, home, "claude-code", "pass-tok")
		if err := os.WriteFile(mediaToken(home, "claude-code"), []byte("not a token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		docFile(t, home, "a.png")
		posts, front := countPosts(t, home, "/v1/media")
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "show", "a.png")
		if r.code != 0 || posts() != 1 || len(e.rv.mediaPrompts()) != 1 {
			t.Fatalf("in %d requests: %+v", posts(), r)
		}
	})
}

// What the script can tell is wrong it says before it asks Nearhost.
func TestScriptShowUsage(t *testing.T) {
	type usage struct {
		args []string
		want string
	}
	cases := []usage{
		{[]string{"show"}, "show needs one or more files, such as: show art/hero.png"},
		{[]string{"show", "--title", "x"}, "show needs one or more files, such as: show art/hero.png"},
		{[]string{"show", "--caption", "Linen", "a.png"}, "--caption goes after the file it describes"},
		{[]string{"show", "a.png", "--caption", "Linen", "--caption", "Oak"}, "a.png already has a caption"},
		{[]string{"show", "a.png", "--caption", "", "--caption", "Oak"}, "a.png already has a caption"},
		{[]string{"show", "a.png", "--caption"}, "--caption needs the text"},
		{[]string{"show", "a.png", "--title"}, "--title needs the text"},
		{[]string{"show", "a.png", "--label", "x"}, "show has no option --label. If it is a file, put ./ before its name."},
		{[]string{"show", "a.png", "shots"}, "shots is not a file here, or can't be read."},
		{[]string{"show", "a.png", "none/*.png"}, "none/*.png is not a file here, or can't be read."},
		{[]string{"show", ""}, " is not a file here, or can't be read."},
		{[]string{"show", "a.png", "plan.md"}, "plan.md is a document. Use open for it, and show for images, video and audio."},
		{[]string{"show-wait"}, "show-wait needs the id show printed"},
		{[]string{"show-wait", "../x"}, "show-wait needs the id show printed"},
	}
	files := []string{"a.png", "plan.md", "shots/b.png"}
	for _, ext := range []string{"markdown", "html", "HTM"} {
		files = append(files, "p."+ext)
		cases = append(cases, usage{[]string{"show", "p." + ext}, "p." + ext + " is a document. Use open for it, and show for images, video and audio."})
	}
	for _, ext := range mediaExtensions() {
		name := "shot." + ext
		if ext == "png" {
			name = "shot.PNG"
		}
		files = append(files, name)
		cases = append(cases, usage{[]string{"open", name}, name + " is not a document. Use show for images, video and audio."})
	}
	if len(cases) < 30 {
		t.Fatalf("only %d cases: no media extensions?", len(cases))
	}
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		for _, f := range files {
			docFile(t, home, f)
		}
		var calls [][]string
		for _, c := range cases {
			calls = append(calls, c.args)
		}
		var results []scriptResult
		if shell.powerShell() {
			results = runCalls(t, shell, home, calls)
		} else {
			for _, args := range calls {
				results = append(results, shell.run(t, home, nil, args...))
			}
		}
		for i, c := range cases {
			if r := results[i]; r.code != 1 || r.stdout != "" || r.stderr != c.want+"\n" {
				t.Errorf("%q: %+v", c.args, r)
			}
		}
		if !e.untouched() {
			t.Error("Nearhost was asked")
		}
	})
}

// mediaExtensions are the extensions of up to four letters and digits, which
// every one is, that Nearhost shows as media.
func mediaExtensions() []string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	var out []string
	var try func(ext string)
	try = func(ext string) {
		if _, ok := documents.MediaKindOf("x." + ext); ok {
			out = append(out, ext)
		}
		if len(ext) < 4 {
			for _, c := range chars {
				try(ext + string(c))
			}
		}
	}
	try("")
	return out
}

// Windows allows no line break in a name. Elsewhere a path with one is
// refused, as the script lists paths one a line, and it can be in the name,
// in a folder's, or end one, where $() drops it. Nor can sh send a name that
// is not UTF-8 in JSON.
func TestScriptShowRefusesALineBreakInAPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows allows none in a name")
	}
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		dir := realDir(t, home)
		docFile(t, dir, "a.png")
		const why = " has a line break in its path, shown here as ?, so nothing was sent. Rename it, then show it again.\n"
		for name, want := range map[string]string{"b\nc.png": "b?c.png", "b\rc.png": "b?c.png", "d\n/e.png": "d?/e.png", "f.png\n": "f.png?"} {
			docFile(t, dir, name)
			if r := shell.run(t, home, nil, "show", "a.png", name); r.code != 1 || r.stdout != "" || r.stderr != want+why {
				t.Errorf("%q: %+v", name, r)
			}
		}
		// A link hides the line break of the folder it leads to.
		if err := os.Symlink(filepath.Join(dir, "d\n"), filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if r := shell.run(t, home, nil, "show", "link/e.png"); r.code != 1 || !strings.HasSuffix(r.stderr, why) || strings.Count(r.stderr, "\n") != 1 {
			t.Errorf("through a link: %+v", r)
		}
		if !shell.powerShell() {
			// Not every file system takes such a name; the caption is always sent.
			if r := shell.run(t, home, nil, "show", "a.png", "--caption", "\xff"); r.code != 1 || r.stderr != "The caption of a.png is not valid UTF-8, so it was not sent.\n" {
				t.Errorf("a caption that is not UTF-8: %+v", r)
			}
			if err := os.WriteFile(filepath.Join(dir, "\xff.png"), nil, 0o600); err == nil {
				if r := shell.run(t, home, nil, "show", "\xff.png"); r.code != 1 || !strings.HasSuffix(r.stderr, ".png is not valid UTF-8, so it was not sent.\n") {
					t.Errorf("a name that is not UTF-8: %+v", r)
				}
			}
		}
		if !e.untouched() {
			t.Error("Nearhost was asked")
		}
	})
}

func TestScriptShowWaitKeepsTheMediaToken(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		storeToken(t, home, "claude-code", "pass-tok")
		if err := os.WriteFile(docToken(home, "claude-code"), []byte("doc-tok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		docFile(t, home, "a.png")
		docFile(t, home, "b.png")
		id := e.ask(t, shell, home, "a.png")
		e.answer(t, id, AnswerAlways)
		r := shell.run(t, home, claudeEnv, "show-wait", id)
		if r.code != 0 || r.stderr != "" || !strings.Contains(r.stdout, `"state":"open"`) || strings.Contains(r.stdout, "tok") {
			t.Fatalf("show-wait: %+v", r)
		}
		for file, want := range map[string]string{mediaToken(home, "claude-code"): "tok-1", docToken(home, "claude-code"): "doc-tok", tokenPath(home, "claude-code"): "pass-tok"} {
			if got, err := os.ReadFile(file); err != nil || strings.TrimSpace(string(got)) != want {
				t.Errorf("%s holds %q (%v), want %q", filepath.Base(file), got, err, want)
			}
		}
		testutil.WantPerm(t, mediaToken(home, "claude-code"), 0o600)
		r = shell.run(t, home, claudeEnv, "show", "b.png")
		if r.code != 0 || !strings.Contains(r.stdout, `"state":"open"`) || strings.Contains(r.stdout, "tok") || len(e.rv.mediaPrompts()) != 1 {
			t.Fatalf("show with the token: %+v", r)
		}

		// A revoked token is dropped, and the request asked once more.
		if err := os.WriteFile(mediaToken(home, "claude-code"), []byte("revoked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		docFile(t, home, "c.png")
		posts, front := countPosts(t, home, "/v1/media")
		r = shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "show", "c.png")
		if r.code != 0 || proposalID.FindStringSubmatch(r.stdout) == nil || strings.Contains(r.stdout, `"state"`) || posts() != 2 {
			t.Fatalf("with a revoked token, in %d requests: %+v", posts(), r)
		}
		if _, err := os.Stat(mediaToken(home, "claude-code")); !os.IsNotExist(err) {
			t.Errorf("the revoked token stayed: %v", err)
		}
		if _, err := os.Stat(docToken(home, "claude-code")); err != nil {
			t.Errorf("the documents token went: %v", err)
		}
	})
}

// A tool the script can't name has no token: it keeps none and sends none.
func TestScriptShowAgentKeepsNoToken(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		storeToken(t, home, "agent", "pass-tok")
		if err := os.WriteFile(mediaToken(home, "agent"), []byte("revoked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		docFile(t, home, "a.png")
		r := shell.run(t, home, nil, "show", "a.png")
		got := e.rv.mediaPrompts()
		if r.code != 0 || len(got) != 1 || got[0].Requester != "agent" || got[0].Session != "" {
			t.Fatalf("%+v, prompts %+v", r, got)
		}
		if tok, _ := os.ReadFile(mediaToken(home, "agent")); string(tok) != "revoked\n" {
			t.Errorf("the token file changed: %q", tok)
		}
	})
}

func TestScriptShowWaitEndings(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		docFile(t, home, "a.png")
		wait := func(id string) scriptResult {
			t.Helper()
			return shell.run(t, home, claudeEnv, "show-wait", id)
		}
		id := e.ask(t, shell, home, "a.png")
		e.ms.set(func(f *fakeMediaShower) { f.showErr = errors.New("the disk is gone") })
		if _, err := e.s.AnswerMedia(context.Background(), id, AnswerYes); err == nil {
			t.Fatal("it was shown")
		}
		if r := wait(id); r.code != 1 || r.stderr != "Nearhost could not show the files: the disk is gone\n" || !strings.Contains(r.stdout, `"state":"declined"`) {
			t.Errorf("failed: %+v", r)
		}
		id = e.ask(t, shell, home, "a.png")
		e.c.add(11 * time.Minute)
		if r := wait(id); r.code != 7 || !strings.Contains(r.stdout, `"state":"expired"`) {
			t.Errorf("expired: %+v", r)
		}
		id = e.ask(t, shell, home, "a.png")
		e.answer(t, id, AnswerNo)
		if r := wait(id); r.code != 6 || r.stderr != "" || !strings.Contains(r.stdout, `"state":"declined"`) {
			t.Errorf("declined: %+v", r)
		}
		if r := wait("abc123"); r.code != 1 || !strings.Contains(r.stdout, "no such media request") {
			t.Errorf("unknown: %+v", r)
		}
	})
}

// A No to a document holds back media too, and the other way round. The
// script says which the user said No to when Nearhost says so, and names
// both when it doesn't.
func TestScriptShowAndOpenAreHeldTogether(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		dir := realDir(t, home)
		png, md := docFile(t, dir, "a.png"), docFile(t, dir, "notes/p.md")
		const later = " Do not ask again on your own; if the user asks you to, ask again in 30 seconds or later."
		askDoc := func() string {
			t.Helper()
			r := shell.run(t, home, claudeEnv, "open", md)
			m := proposalID.FindStringSubmatch(r.stdout)
			if m == nil {
				t.Fatalf("open: %+v", r)
			}
			return m[1]
		}
		doc, media := askDoc(), e.ask(t, shell, home, png)
		if err := e.s.AnswerDocument(context.Background(), doc, AnswerNo); err != nil {
			t.Fatal(err)
		}
		if r := shell.run(t, home, claudeEnv, "show-wait", media); r.code != 6 || r.stderr != "The user said No to another document from this machine in Nearhost, so this one was not asked."+later+"\n" {
			t.Errorf("media held by a document: %+v", r)
		}
		posts, front := countPosts(t, home, "/v1/media")
		r := shell.run(t, home, append([]string{"NEARHOST_SOCKET=" + front}, claudeEnv...), "show", png)
		if want := "The user said No to a document or media from this machine in Nearhost." + later + "\n" + nothingShown(png); r.code != 6 || r.stderr != want || !strings.Contains(r.stdout, "refused; ask again in 30 s") || posts() != 1 {
			t.Errorf("show during the hold, in %d requests: %+v", posts(), r)
		}
		r = shell.run(t, home, claudeEnv, "open", md)
		if want := "The user said No to a document or media from this machine in Nearhost, so nothing was opened." + later + " Tell the user the document is at " + md + ".\n"; r.code != 6 || r.stderr != want {
			t.Errorf("open during the hold: %+v", r)
		}

		e.c.add(time.Minute)
		doc, media = askDoc(), e.ask(t, shell, home, png)
		e.answer(t, media, AnswerNo)
		if r := shell.run(t, home, claudeEnv, "open-wait", doc); r.code != 6 || r.stderr != "The user said No to another request to show media from this machine in Nearhost, so this one was not asked."+later+"\n" {
			t.Errorf("a document held by media: %+v", r)
		}
	})
}

// Whatever keeps the files from being shown, the script says what Nearhost
// said and leaves the agent with every path.
func TestScriptShowRefusedGivesThePaths(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		e := mediaScript(t, home, shell.origin(), true)
		dir := realDir(t, home)
		a, b := docFile(t, dir, "a.png"), docFile(t, dir, "my notes.txt")
		refused := func(name string, code int, out, line string, paths []string, args ...string) {
			t.Helper()
			r := shell.run(t, home, claudeEnv, append([]string{"show"}, args...)...)
			if line != "" {
				line += "\n"
			}
			if r.code != code || !strings.Contains(r.stdout, out) || r.stderr != line+nothingShown(paths...) {
				t.Errorf("%s: %+v", name, r)
			}
		}
		refused("not media", 1, "isn't an image, video or audio file Nearhost shows", "", []string{a, b}, "a.png", "my notes.txt")
		refused("a long title", 1, "title must be at most 80 printable characters", "", []string{a}, "a.png", "--title", strings.Repeat("x", 81))
		e.ms.set(func(f *fakeMediaShower) { f.missing[filepath.ToSlash(a)] = true })
		refused("gone since", 1, `"agent.media-not-there"`, "", []string{a}, "a.png")
		e.ms.set(func(f *fakeMediaShower) { f.missing = map[string]bool{} })
		var many, paths []string
		for i := range 101 {
			many = append(many, fmt.Sprintf("m%d.png", i))
			paths = append(paths, docFile(t, dir, many[i]))
		}
		refused("51 files", 1, "at most 50 files, not 51", "", paths[:51], many[:51]...)
		refused("101 paths", 1, "at most 50 files, not 101", "", paths, many...)
		e.ms.set(func(f *fakeMediaShower) { f.resolveErr = errors.New("sftp: the connection dropped") })
		refused("unread", 1, "the connection dropped", "", []string{a}, "a.png")
		e.ms.set(func(f *fakeMediaShower) { f.resolveErr = ErrNotConnected })
		r := shell.run(t, home, claudeEnv, "show", "a.png")
		if r.code != 2 || !strings.HasPrefix(r.stderr, "Nearhost isn't connected to ") || !strings.HasSuffix(r.stderr, "\n"+nothingShown(a)) || r.stdout != "" {
			t.Errorf("not connected: %+v", r)
		}
		if got := e.rv.mediaPrompts(); len(got) != 0 {
			t.Errorf("the user was asked: %+v", got)
		}
	})
}

// A request over what Nearhost reads still gets its answer.
func TestScriptShowRequestOverTheLimit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a Windows path is too short to get there")
	}
	home := shortDir(t)
	e := mediaScript(t, home, "mini", true)
	deep := strings.Repeat(strings.Repeat("d", 200)+"/", 4)
	args := []string{"show"}
	for i := range 90 {
		rel := fmt.Sprintf("%s%d.png", deep, i)
		docFile(t, home, rel)
		args = append(args, rel)
	}
	r := shScript.run(t, home, nil, args...)
	if r.code != 1 || !strings.Contains(r.stdout, "the request is over 64 KiB") || !strings.Contains(r.stderr, "Nothing was shown.") || !e.untouched() {
		t.Fatalf("%d %.300q %.300q", r.code, r.stdout, r.stderr)
	}
}

func TestScriptShowWhenItCannotAsk(t *testing.T) {
	eachAtOnce(t, scriptShells(t), func(t *testing.T, shell scriptShell) {
		home := shortDir(t)
		a, b := docFile(t, realDir(t, home), "a.png"), docFile(t, realDir(t, home), "b $x.mp3")
		r := shell.run(t, home, nil, "show", "a.png", "b $x.mp3")
		if r.code != 2 || r.stdout != "" || !strings.HasSuffix(r.stderr, "\n"+nothingShown(a, b)) || strings.Contains(r.stderr, "document is at") {
			t.Errorf("no Nearhost: %+v", r)
		}
		mediaScript(t, home, shell.origin(), false)
		r = shell.run(t, home, nil, "show", "a.png", "b $x.mp3")
		if want := "Nearhost on dev@k3f9q2 has no page or window to ask you in; open nearhost there, then ask again.\n" + nothingShown(a, b); r.code != 3 || r.stderr != want {
			t.Errorf("no page: %+v", r)
		}

		home = shortDir(t)
		a = docFile(t, realDir(t, home), "a.png")
		docScript(t, home, shell.origin(), true)
		r = shell.run(t, home, nil, "show", "a.png")
		if want := "Nearhost on dev@k3f9q2 doesn't support media yet: update Nearhost there.\n" + nothingShown(a); r.code != 5 || r.stdout != "" || r.stderr != want {
			t.Errorf("an older Nearhost: %+v", r)
		}
	})
}

func TestScriptShowWithoutCurlGivesThePaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("curl.exe is part of Windows")
	}
	home, bin := shortDir(t), shortDir(t)
	a := docFile(t, realDir(t, home), "a.png")
	for _, name := range []string{"awk", "od", "tr", "uname", "sed"} {
		p, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	r := scriptShell{"sh", []string{sh}, script}.run(t, home, []string{"PATH=" + bin}, "show", "a.png")
	if r.code != 2 || !strings.HasPrefix(r.stderr, "curl is needed") || !strings.HasSuffix(r.stderr, "\n"+nothingShown(a)) {
		t.Fatalf("%+v", r)
	}
}

// The skill says when to show files, and never to write a page for them.
func TestScriptShowIsInTheSkill(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(script), "..", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill := strings.ReplaceAll(string(data), "\r\n", "\n")
	head, _, _ := strings.Cut(skill, "\n---\n")
	for _, want := range []string{"images, video or audio", "| show <file>... |"} {
		if !strings.Contains(head, want) {
			t.Errorf("the front matter lacks %q", want)
		}
	}
	_, section, ok := strings.Cut(skill, "\n## show\n")
	section, _, _ = strings.Cut(section, "\n## ")
	if !ok {
		t.Fatal("SKILL.md has no show section")
	}
	for _, want := range []string{"<script> show <file>... ", "--caption", "--title", "<script> show-wait <id>", "Never write an HTML page", "`opened` is `false`", "MP4 (H.264)", "`.media`",
		"without quotes or apostrophes", "Exit status 1", "exit status 2 and 5", "exit status 3", "Exit status 6", "Exit status 7"} {
		if !strings.Contains(section, want) {
			t.Errorf("the section lacks %q", want)
		}
	}
	if !strings.Contains(skill, "showing a document or media") || !strings.Contains(skill, "`open`, `show` or `notify`") {
		t.Error("the introduction lacks show")
	}
}
