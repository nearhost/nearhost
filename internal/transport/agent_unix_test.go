//go:build unix

// Two kinds of test here run on Unix only. Most drive a Session, the
// ControlMaster transport Windows does not have, which forwards the agent
// socket with ssh -O forward; perprocess_test.go has the per-process ones.
// The two PrepareAgentDir tests here need a private runtime directory,
// /run/user/<uid>: one named for this user's uid, owned by the account that
// owns home, with a mode only it can open. Windows has none of those: the
// uid is -1, the in-process SFTP server reports no owner, and a folder's
// mode there is 0777 whatever chmod asked for. The runtime directory would
// never be used, and the tests would pass or fail for that reason alone.

package transport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/testutil"
)

// withAgent gives s an agent forward whose preparation is counted and
// answers agentRemote, or err.
func withAgent(s *Session, err error) *atomic.Int32 {
	return withAgentAt(s, agentRemote, err)
}

// withAgentAt is withAgent with the socket at remote.
func withAgentAt(s *Session, remote string, err error) *atomic.Int32 {
	var n atomic.Int32
	s.prepareAgent = func(ctx context.Context, f AgentForward) (string, error) {
		n.Add(1)
		if f.Name != "k3f9q2.sock" {
			return "", errors.New("wrong name " + f.Name)
		}
		return remote, err
	}
	s.SetAgentForward(AgentForward{Name: "k3f9q2.sock", Local: "/run/nh/agent-mini.sock"})
	return &n
}

func TestTheAgentSocketIsForwardedOnceConnected(t *testing.T) {
	s, log := newFakeSession(t)
	withAgent(s, nil)
	s.Start()
	waitFor(t, 3*time.Second, func() bool { return s.Health().AgentPath == agentRemote }, "the agent forward")
	if !strings.Contains(readLog(t, log), "-O forward -R "+agentRemote+":/run/nh/agent-mini.sock -- mini") {
		t.Fatalf("no -R forward in:\n%s", readLog(t, log))
	}
	s.Stop()
	if !strings.Contains(readLog(t, log), "-O cancel -R "+agentRemote+":/run/nh/agent-mini.sock -- mini") {
		t.Fatalf("Stop did not cancel it:\n%s", readLog(t, log))
	}
	if h := s.Health(); h.AgentPath != "" {
		t.Fatalf("after Stop: %+v", h)
	}
}

func TestTheAgentSocketIsForwardedAgainAfterAReconnect(t *testing.T) {
	s, log := newFakeSession(t, "FAKE_SSH_FLAKY_ONCE=0.3")
	n := withAgent(s, nil)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return n.Load() >= 2 && s.Health().AgentPath == agentRemote }, "a second forward")
	if got := strings.Count(readLog(t, log), "-O forward -R "); got < 2 {
		t.Fatalf("%d -R forwards in:\n%s", got, readLog(t, log))
	}
}

func TestARefusedAgentForwardLeavesTheMasterUp(t *testing.T) {
	refusal := "remote port forwarding failed for listen path " + agentRemote
	s, _ := newFakeSession(t, "FAKE_SSH_RFORWARD_FAIL="+refusal)
	withAgent(s, nil)
	s.Start()
	waitFor(t, 3*time.Second, func() bool { return s.Health().AgentErr != "" }, "the refusal")
	h := s.Health()
	if !strings.Contains(h.AgentErr, refusal) || h.AgentPath != "" {
		t.Fatalf("health %+v", h)
	}
	time.Sleep(200 * time.Millisecond)
	if st := s.Status(); st != StatusConnected {
		t.Fatalf("the master went: %s", st)
	}
	if err := s.AddForward(context.Background(), 18080, 8080); err != nil {
		t.Fatalf("a project forward after the refusal: %v", err)
	}
}

func TestAFailedPreparationForwardsNothing(t *testing.T) {
	s, log := newFakeSession(t)
	withAgent(s, errors.New("make /home/dev/.nearhost: permission denied"))
	s.Start()
	waitFor(t, 3*time.Second, func() bool { return s.Health().AgentErr != "" }, "the failure")
	if h := s.Health(); !strings.Contains(h.AgentErr, "permission denied") {
		t.Fatalf("health %+v", h)
	}
	if strings.Contains(readLog(t, log), " -R ") {
		t.Fatalf("forwarded anyway:\n%s", readLog(t, log))
	}
}

func TestASessionWithoutAnAgentForwardForwardsNone(t *testing.T) {
	s, log := newFakeSession(t)
	s.Start()
	waitFor(t, 3*time.Second, func() bool { return s.Status() == StatusConnected }, "connected")
	s.Stop()
	if strings.Contains(readLog(t, log), " -R ") {
		t.Fatalf("an -R without an agent forward:\n%s", readLog(t, log))
	}
}

func TestAServerThatIsThisMachineIsNotForwardedTo(t *testing.T) {
	s, log := newFakeSession(t)
	withAgent(s, ErrThisMachine)
	s.Start()
	waitFor(t, 3*time.Second, func() bool { return strings.Contains(readLog(t, log), "-O check") && s.Status() == StatusConnected }, "connected")
	time.Sleep(100 * time.Millisecond)
	if h := s.Health(); h.AgentErr != "" || h.AgentPath != "" {
		t.Fatalf("health %+v", h)
	}
	if strings.Contains(readLog(t, log), " -R ") {
		t.Fatalf("forwarded over this machine's own socket:\n%s", readLog(t, log))
	}
}

func TestAgentProblemsSayWhatKindTheyAre(t *testing.T) {
	long := "/home/" + strings.Repeat("x", 90) + "/.nearhost/k3f9q2.sock"
	for name, tc := range map[string]struct {
		remote, refusal string
		prepare         error
		want            AgentProblem
		says            string
	}{
		"refused":   {agentRemote, "remote port forwarding failed for listen path " + agentRemote, nil, AgentRefused, "refused to forward"},
		"too long":  {long, "remote port forwarding failed for listen path " + long, nil, AgentTooLong, "bytes, longer than a Unix socket path"},
		"not ready": {agentRemote, "", errors.New("make /home/dev/.nearhost: permission denied"), AgentNotReady, "permission denied"},
	} {
		t.Run(name, func(t *testing.T) {
			var env []string
			if tc.refusal != "" {
				env = append(env, "FAKE_SSH_RFORWARD_FAIL="+tc.refusal)
			}
			s, _ := newFakeSession(t, env...)
			withAgentAt(s, tc.remote, tc.prepare)
			s.Start()
			waitFor(t, 3*time.Second, func() bool { return s.Health().AgentErr != "" }, "the problem")
			h := s.Health()
			if h.AgentProblem != tc.want || !strings.Contains(h.AgentErr, tc.says) {
				t.Fatalf("health %+v", h)
			}
		})
	}
}

// Where the server has a private runtime directory, the socket goes there,
// as SELinux on Fedora keeps sshd from making sockets in home folders, and
// ~/.nearhost holds a link to it, where agents look.
func TestPrepareAgentDirUsesTheRuntimeDirectory(t *testing.T) {
	client, home := inProcessSFTP(t)
	root, run := runtimeRoot(t, 0o700)
	// Left by earlier runs: a socket in ~/.nearhost and one in the runtime
	// directory.
	os.MkdirAll(filepath.Join(home, AgentDir), 0o700)
	os.WriteFile(filepath.Join(home, AgentDir, "k3f9q2.sock"), nil, 0o600)
	os.MkdirAll(filepath.Join(run, "nearhost"), 0o755)
	os.WriteFile(filepath.Join(run, "nearhost", "k3f9q2.sock"), nil, 0o600)

	sock, err := PrepareAgentDir(client, home, root, "k3f9q2.sock", "", "", "")
	want := filepath.Join(run, "nearhost", "k3f9q2.sock")
	if err != nil || sock != want {
		t.Fatalf("%q %v, want %q", sock, err, want)
	}
	if _, err := os.Lstat(want); !os.IsNotExist(err) {
		t.Fatalf("the old socket in the runtime directory is still there: %v", err)
	}
	testutil.WantPerm(t, filepath.Join(run, "nearhost"), 0o700)
	if to, err := os.Readlink(filepath.Join(home, AgentDir, "k3f9q2.sock")); err != nil || to != want {
		t.Fatalf("~/.nearhost/k3f9q2.sock links to %q (%v), want %q", to, err, want)
	}
	// Again, with the link and nothing else there.
	if got, err := PrepareAgentDir(client, home, root, "k3f9q2.sock", "", "", ""); err != nil || got != want {
		t.Fatalf("again: %q %v", got, err)
	}
}

// A runtime directory that is missing, or that others can open, is not
// used: the socket stays in ~/.nearhost, as before.
func TestPrepareAgentDirKeepsTheHomeSocketWithoutAPrivateRuntimeDirectory(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"missing": 0, "open to others": 0o755} {
		t.Run(name, func(t *testing.T) {
			client, home := inProcessSFTP(t)
			root := t.TempDir()
			if mode != 0 {
				root, _ = runtimeRoot(t, mode)
			}
			sock, err := PrepareAgentDir(client, home, root, "k3f9q2.sock", "", "", "")
			if err != nil || sock != filepath.Join(home, AgentDir, "k3f9q2.sock") {
				t.Fatalf("%q %v", sock, err)
			}
		})
	}
}

const windowsAnswer = "uname : The term 'uname' is not recognized as a name of a cmdlet"

// sftpHome is the environment of a fake server whose home, served over
// SFTP and writable, is home, and that announces no software of its own.
func sftpHome(t *testing.T) (home string, env []string) {
	t.Helper()
	home = t.TempDir()
	return home, []string{"FAKE_SSH_SFTP_SERVER=" + testutil.SFTPServer(t), "FAKE_SSH_SFTP_HOME=" + home, "FAKE_SSH_SFTP_WRITE=1"}
}

// A server whose software says nothing of its system, and whose shell has
// no uname, runs Windows: it gets the loopback forward, and its socket is
// never readied.
func TestAgentFindsAWindowsServerByUname(t *testing.T) {
	_, env := sftpHome(t)
	s, log := newFakeSession(t, append(env, "FAKE_SSH_UNAME_REFUSE="+windowsAnswer)...)
	n := withAgent(s, nil)
	withLoopback(s)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr == "127.0.0.1:50885" }, "the loopback forward")
	if n.Load() != 0 {
		t.Fatalf("readied the socket %d times on a Windows server", n.Load())
	}
	if strings.Contains(readLog(t, log), "-R "+agentRemote) {
		t.Fatalf("forwarded the socket to Windows:\n%s", readLog(t, log))
	}
	// The probe never prompts, nor takes the master's place: with the
	// master gone it fails instead of connecting on its own.
	for _, line := range strings.Split(readLog(t, log), "\n") {
		if strings.HasSuffix(line, " uname -s") && (!strings.Contains(line, "-o BatchMode=yes") || !strings.Contains(line, "-o ControlMaster=no")) {
			t.Errorf("the probe ran as %q", line)
		}
	}
}

// Without a Loopback there is nothing to forward a Windows server's port
// to: the server is not asked what it runs, and the socket is forwarded.
func TestAgentWithoutALoopbackAsksNothing(t *testing.T) {
	s, log := newFakeSession(t, "FAKE_SSH_UNAME_REFUSE="+windowsAnswer)
	withAgent(s, nil)
	s.Start()
	waitFor(t, 3*time.Second, func() bool { return s.Health().AgentPath == agentRemote }, "the agent forward")
	if strings.Contains(readLog(t, log), "uname -s") {
		t.Fatalf("asked what the server runs:\n%s", readLog(t, log))
	}
}

func TestAgentIgnoresAnotherProbeFailure(t *testing.T) {
	for _, msg := range []string{"fish: Unknown command", ""} {
		env := []string{}
		if msg != "" {
			env = append(env, "FAKE_SSH_UNAME_REFUSE="+msg)
		}
		s, log := newFakeSession(t, env...)
		withAgent(s, nil)
		loopbacks := withLoopback(s)
		s.Start()
		waitFor(t, 3*time.Second, func() bool { return s.Health().AgentPath == agentRemote }, "the agent forward")
		if h := s.Health(); h.AgentProblem != AgentOK || h.AgentErr != "" || h.AgentAddr != "" || loopbacks.Load() != 0 {
			t.Fatalf("%q: health %+v, Loopback called %d times", msg, h, loopbacks.Load())
		}
		if !strings.Contains(readLog(t, log), "-O forward -R ") {
			t.Fatalf("%q: not forwarded:\n%s", msg, readLog(t, log))
		}
		s.Stop()
	}
}

func TestAgentProbeOnEveryConnect(t *testing.T) {
	_, env := sftpHome(t)
	s, log := newFakeSession(t, append(env, "FAKE_SSH_FLAKY_ONCE=0.3", "FAKE_SSH_UNAME_REFUSE="+windowsAnswer)...)
	withAgent(s, nil)
	withLoopback(s)
	s.Start()
	waitFor(t, 5*time.Second, func() bool {
		l := readLog(t, log)
		return strings.Count(l, "uname -s") >= 2 && strings.Count(l, "-O forward -R 127.0.0.1:0:") >= 2
	}, "a second probe and forward")
	waitFor(t, 3*time.Second, func() bool { return s.Health().AgentAddr != "" && s.Status() == StatusConnected }, "the forward again")
}

// A server that announces Windows' OpenSSH is Windows at once, however long
// its shell takes to start: the probe asks no shell.
func TestAgentKnowsWindowsFromItsSoftware(t *testing.T) {
	_, env := windowsServer(t)
	s, log := newFakeSession(t, append(env, "FAKE_SSH_SLOW_SHELL=30s")...)
	withAgent(s, nil)
	withLoopback(s)
	start := time.Now()
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr != "" }, "the loopback forward")
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	if strings.Contains(readLog(t, log), "uname -s") {
		t.Fatalf("asked the shell too:\n%s", readLog(t, log))
	}
	// Its own connection reads the software and never prompts.
	for _, line := range strings.Split(readLog(t, log), "\n") {
		if strings.HasPrefix(line, "-v ") && (!strings.Contains(line, "-o BatchMode=yes") || !strings.Contains(line, "-o ControlPath=none")) {
			t.Errorf("the software check ran as %q", line)
		}
	}
}

// Any other OpenSSH is not Windows, whatever its shell says, and its shell
// is not asked; software that says nothing of its system leaves it to uname.
func TestAgentSoftwareDecidesOrDefersToUname(t *testing.T) {
	for _, tc := range []struct {
		software string
		windows  bool
		uname    bool
	}{
		{"OpenSSH_9.6", false, false},
		{"FlowSsh", true, true},
	} {
		_, env := sftpHome(t)
		s, log := newFakeSession(t, append(env, "FAKE_SSH_SOFTWARE="+tc.software, "FAKE_SSH_UNAME_REFUSE="+windowsAnswer)...)
		withAgent(s, nil)
		withLoopback(s)
		s.Start()
		if tc.windows {
			waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr != "" }, tc.software+": the loopback forward")
		} else {
			waitFor(t, 5*time.Second, func() bool { return s.Health().AgentPath == agentRemote }, tc.software+": the agent forward")
		}
		if got := strings.Contains(readLog(t, log), "uname -s"); got != tc.uname {
			t.Errorf("%s: asked uname = %v, want %v", tc.software, got, tc.uname)
		}
		s.Stop()
	}
}

func TestWindowsSoftware(t *testing.T) {
	for sw, want := range map[string][2]bool{
		"OpenSSH_for_Windows_9.5": {true, true},
		"OpenSSH_9.6p1":           {false, true},
		"FlowSsh:":                {false, false},
		"":                        {false, false},
	} {
		w, k := WindowsSoftware(sw)
		if [2]bool{w, k} != want {
			t.Errorf("%q: %v %v, want %v", sw, w, k, want)
		}
	}
}

// Through a ProxyJump or ProxyCommand the first software ssh -v reports is a
// jump host's: the software says nothing, and uname decides as before.
func TestAgentSoftwareOfAProxiedServerDefersToUname(t *testing.T) {
	for _, proxy := range []string{"proxyjump bastion", "proxycommand nc %h %p"} {
		_, env := sftpHome(t)
		s, log := newFakeSession(t, append(env, "FAKE_SSH_SOFTWARE=OpenSSH_9.6", "FAKE_SSH_G_CONFIG="+proxy, "FAKE_SSH_UNAME_REFUSE="+windowsAnswer)...)
		withAgent(s, nil)
		withLoopback(s)
		s.Start()
		waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr != "" }, proxy+": the loopback forward")
		if strings.Contains(readLog(t, log), "-v -o BatchMode=yes") {
			t.Errorf("%s: read a jump host's software:\n%s", proxy, readLog(t, log))
		}
		s.Stop()
	}
}

// loopbackLocal is where the Loopback of withLoopback listens.
const loopbackLocal = "127.0.0.1:18765"

// withLoopback gives s an agent forward that, on a Windows server, reaches
// loopbackLocal with the token "tok3n". It counts the calls to Loopback.
func withLoopback(s interface{ SetAgentForward(AgentForward) }) *atomic.Int32 {
	var n atomic.Int32
	s.SetAgentForward(AgentForward{Name: "k3f9q2.sock", Local: "/run/nh/agent-mini.sock", Loopback: func() (string, string, error) {
		n.Add(1)
		return loopbackLocal, "tok3n", nil
	}})
	return &n
}

// windowsServer is the environment of a fake server that announces
// Windows' OpenSSH, with its home, served over SFTP, at home.
func windowsServer(t *testing.T) (home string, env []string) {
	t.Helper()
	home, env = sftpHome(t)
	return home, append(env, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
}

// wantFile checks that the file at p holds want.
func wantFile(t *testing.T, p, want string) {
	t.Helper()
	if b, err := os.ReadFile(p); err != nil || string(b) != want {
		t.Fatalf("%s holds %q (%v), want %q", p, b, err, want)
	}
}

// Windows' sshd forwards no Unix socket: a Windows server gets a forward
// from a loopback port it picks, whose address is left in ~/.nearhost.
func TestWindowsServerGetsALoopbackForward(t *testing.T) {
	home, env := windowsServer(t)
	s, log := newFakeSession(t, env...)
	withLoopback(s)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr != "" }, "the loopback forward")
	h := s.Health()
	if h.AgentAddr != "127.0.0.1:50885" || h.AgentErr != "" || h.AgentProblem != AgentOK || !strings.HasSuffix(h.AgentPath, "/.nearhost/k3f9q2.addr") {
		t.Fatalf("health %+v", h)
	}
	if !strings.Contains(readLog(t, log), "-O forward -R 127.0.0.1:0:"+loopbackLocal+" -- mini") {
		t.Fatalf("no loopback forward in:\n%s", readLog(t, log))
	}
	wantFile(t, filepath.Join(home, AgentDir, "k3f9q2.addr"), "127.0.0.1:50885\n")
	wantFile(t, filepath.Join(home, AgentDir, "k3f9q2.token"), "X-Nearhost-Token: tok3n\n")
}

// A server that is not Windows keeps the socket, and no loopback port is
// listened on for it.
func TestPOSIXServerKeepsTheSocket(t *testing.T) {
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_9.6")
	withAgent(s, nil)
	n := withLoopback(s)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentPath == agentRemote }, "the agent forward")
	if !strings.Contains(readLog(t, log), "-O forward -R "+agentRemote+":/run/nh/agent-mini.sock -- mini") {
		t.Fatalf("no socket forward in:\n%s", readLog(t, log))
	}
	if h := s.Health(); h.AgentAddr != "" || n.Load() != 0 {
		t.Fatalf("health %+v, Loopback called %d times", h, n.Load())
	}
}

// A crash leaves the .addr of a port that is now another program's or
// nothing's: the next connect removes it before it forwards, so no agent
// tries that port meanwhile, then writes the new one.
func TestStaleAddrIsReplacedOnConnect(t *testing.T) {
	home, env := windowsServer(t)
	stale := filepath.Join(home, AgentDir, "k3f9q2.addr")
	os.MkdirAll(filepath.Dir(stale), 0o700)
	os.WriteFile(stale, []byte("127.0.0.1:1\n"), 0o600)
	hold := filepath.Join(t.TempDir(), "hold")
	os.WriteFile(hold, nil, 0o600)
	t.Cleanup(func() { os.Remove(hold) })
	s, log := newFakeSession(t, append(env, "FAKE_SSH_RFORWARD_PORT=50999", "FAKE_SSH_RFORWARD_HOLD="+hold)...)
	withLoopback(s)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return strings.Contains(readLog(t, log), "-O forward -R 127.0.0.1:0:") }, "the forward")
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("the stale .addr is still there while the port is forwarded: %v", err)
	}
	os.Remove(hold)
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr == "127.0.0.1:50999" }, "the new port")
	wantFile(t, stale, "127.0.0.1:50999\n")
}

// Stopping the session removes the .addr while the master is still up to
// do it, and cancels the forward as the mux knows it: by port 0, which it
// was asked for, not the port the server gave.
func TestCancelRemovesTheAddr(t *testing.T) {
	home, env := windowsServer(t)
	s, log := newFakeSession(t, env...)
	var mu sync.Mutex
	var logs strings.Builder
	s.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&logs, format+"\n", args...)
	}
	withLoopback(s)
	s.Start()
	addr := filepath.Join(home, AgentDir, "k3f9q2.addr")
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr != "" }, "the loopback forward")
	wantFile(t, addr, "127.0.0.1:50885\n")
	s.Stop()
	if _, err := os.Stat(addr); !os.IsNotExist(err) {
		t.Fatalf("the .addr is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, AgentDir, "k3f9q2.token")); !os.IsNotExist(err) {
		t.Fatalf("the .token is still there: %v", err)
	}
	if !strings.Contains(readLog(t, log), "-O cancel -R 127.0.0.1:0:"+loopbackLocal+" -- mini") {
		t.Fatalf("Stop did not cancel the forward by port 0:\n%s", readLog(t, log))
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Contains(logs.String(), "cancel the forward") {
		t.Fatalf("the cancel failed:\n%s", logs.String())
	}
	if h := s.Health(); h.AgentAddr != "" || h.AgentPath != "" {
		t.Fatalf("after Stop: %+v", h)
	}
}

// A Windows server that refuses the loopback forward is told to allow TCP
// forwarding, not stream-local forwarding.
func TestARefusedLoopbackForwardAdvisesAllowTcpForwarding(t *testing.T) {
	_, env := windowsServer(t)
	s, _ := newFakeSession(t, append(env, "FAKE_SSH_RFORWARD_FAIL=remote port forwarding failed for listen port 0")...)
	withLoopback(s)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentErr != "" }, "the refusal")
	wantTCPAdvice(t, s.Health())
}

// wantTCPAdvice checks that h reports a refused loopback forward, with the
// AllowTcpForwarding step.
func wantTCPAdvice(t *testing.T, h Health) {
	t.Helper()
	want := `Set AllowTcpForwarding yes in the server's sshd_config (C:\ProgramData\ssh\sshd_config on Windows), then reconnect the server.`
	if h.AgentProblem != AgentRefused || h.AgentReport == nil || len(h.AgentReport.Fix) != 1 || h.AgentReport.Fix[0].Text != want {
		t.Fatalf("health %+v, report %+v", h, h.AgentReport)
	}
}

// stoppingCtx is a context that says it has ended but never closes Done:
// the contexts derived from it carry on, so a pass given it finishes its
// work and only then finds, as a stop that came meanwhile would have it,
// that it is stopping.
type stoppingCtx struct{ context.Context }

func (stoppingCtx) Err() error { return context.Canceled }

// A stop that comes while the loopback forward's .addr is being written
// leaves it recorded, so the stop that follows removes it.
func TestAStopDuringApplyLoopbackStillRemovesTheAddr(t *testing.T) {
	home, env := windowsServer(t)
	s, _ := newFakeSession(t, env...)
	withLoopback(s)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Health().AgentAddr != "" }, "the loopback forward")
	addr := filepath.Join(home, AgentDir, "k3f9q2.addr")
	// As if the pass had just begun: nothing recorded, the file not yet
	// written.
	s.mu.Lock()
	f := *s.agent
	s.agentPath, s.agentAddr, s.agentLocal = "", "", ""
	s.mu.Unlock()
	os.Remove(addr)
	s.applyLoopback(stoppingCtx{context.Background()}, f)
	wantFile(t, addr, "127.0.0.1:50885\n")
	s.Stop()
	if _, err := os.Stat(addr); !os.IsNotExist(err) {
		t.Fatalf("the .addr is still there after a stop during the pass: %v", err)
	}
}

// withOwnLoopback is withLoopback for a forward whose own socket is in
// home's ~/.nearhost: a server serving home is this machine.
func withOwnLoopback(s interface{ SetAgentForward(AgentForward) }, home string) *atomic.Int32 {
	var n atomic.Int32
	// The server names its home by its real path, as sftp-server -d
	// resolves it: a temp folder under a link is not.
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	own := filepath.Join(home, AgentDir, "k3f9q2.sock")
	os.MkdirAll(filepath.Dir(own), 0o700)
	s.SetAgentForward(AgentForward{Name: "k3f9q2.sock", Local: "/run/nh/agent-mini.sock", Own: own, Loopback: func() (string, string, error) {
		n.Add(1)
		return loopbackLocal, "tok3n", nil
	}})
	return &n
}

// wantNoLoopbackFiles checks that nothing was left in home's ~/.nearhost
// for a server that is this machine.
func wantNoLoopbackFiles(t *testing.T, home string) {
	t.Helper()
	for _, name := range []string{"k3f9q2.addr", "k3f9q2.token"} {
		if _, err := os.Stat(filepath.Join(home, AgentDir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was written on this machine: %v", name, err)
		}
	}
}

// A Windows laptop that adds itself as a server is that server: its agents
// reach Nearhost on this machine's own socket, and no .addr is left beside
// it for the skill to find the same core at twice.
func TestAWindowsServerThatIsThisMachineIsNotForwardedTo(t *testing.T) {
	home, env := windowsServer(t)
	s, log := newFakeSession(t, env...)
	var mu sync.Mutex
	var logs strings.Builder
	s.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&logs, format+"\n", args...)
	}
	withOwnLoopback(s, home)
	s.Start()
	waitFor(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(logs.String(), "agents here reach nearhost on this machine's own socket")
	}, "the this-machine notice")
	if strings.Contains(readLog(t, log), "-O forward -R 127.0.0.1:0:") {
		t.Fatalf("forwarded a loopback port to this machine:\n%s", readLog(t, log))
	}
	if h := s.Health(); h.AgentAddr != "" || h.AgentErr != "" || h.AgentPath != "" {
		t.Fatalf("health %+v", h)
	}
	wantNoLoopbackFiles(t, home)
}
