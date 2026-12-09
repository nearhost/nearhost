//go:build unix

// The Windows-server tests here serve the server's home with sftp-server -d
// at a temp folder, and read what it wrote there by its local path; they
// share withLoopback and windowsServer with agent_unix_test.go.

package transport

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// processGone reports whether no process has the given pid.
func processGone(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	return proc.Signal(syscall.Signal(0)) != nil
}

// The per-process link to a Windows server forwards a loopback port the
// server picks, and once ssh says which, its address is left in
// ~/.nearhost.
func TestPerProcessWindowsServerGetsALoopbackForward(t *testing.T) {
	home, env := windowsServer(t)
	p := newTestPerProcess(t, env...)
	withLoopback(p)
	p.Start()
	waitPerProcessConnected(t, p)
	waitFor(t, 5*time.Second, func() bool { return p.Health().AgentAddr != "" }, "the loopback forward")
	h := p.Health()
	if h.AgentAddr != "127.0.0.1:50885" || h.AgentErr != "" || h.AgentProblem != AgentOK || !strings.HasSuffix(h.AgentPath, "/.nearhost/k3f9q2.addr") {
		t.Fatalf("health %+v", h)
	}
	links := 0
	for _, line := range logLines(t, p.log) {
		if strings.HasPrefix(line, "-o BatchMode=yes -o ExitOnForwardFailure=yes") {
			links++
			if !strings.Contains(line, " -R 127.0.0.1:0:"+loopbackLocal+" ") {
				t.Fatalf("the link %q lacks the loopback forward", line)
			}
		}
	}
	if links != 1 {
		t.Fatalf("%d links in:\n%s", links, readLog(t, p.log))
	}
	wantFile(t, filepath.Join(home, AgentDir, "k3f9q2.addr"), "127.0.0.1:50885\n")
	wantFile(t, filepath.Join(home, AgentDir, "k3f9q2.token"), "X-Nearhost-Token: tok3n\n")
}

// A per-process link to a server that is not Windows keeps the socket.
func TestPerProcessPOSIXServerKeepsTheSocket(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_9.6")
	withPerProcessAgent(p, agentRemote, nil)
	n := withLoopback(p)
	p.Start()
	waitPerProcessConnected(t, p)
	waitFor(t, 5*time.Second, func() bool { return p.Health().AgentPath == agentRemote }, "the agent forward")
	if !strings.Contains(readLog(t, p.log), " -R "+agentRemote+":/run/nh/agent-mini.sock ") {
		t.Fatalf("no socket forward in:\n%s", readLog(t, p.log))
	}
	if h := p.Health(); h.AgentAddr != "" || n.Load() != 0 {
		t.Fatalf("health %+v, Loopback called %d times", h, n.Load())
	}
}

// A per-process link whose loopback forward a Windows server refuses says
// to allow TCP forwarding, and goes on without it.
func TestPerProcessARefusedLoopbackForwardAdvisesAllowTcpForwarding(t *testing.T) {
	_, env := windowsServer(t)
	p := newTestPerProcess(t, append(env, "FAKE_SSH_RFORWARD_FAIL=1")...)
	withLoopback(p)
	p.Start()
	waitPerProcessConnected(t, p)
	waitFor(t, 5*time.Second, func() bool { return p.Health().AgentErr != "" }, "the refusal")
	wantTCPAdvice(t, p.Health())
}

// Stopping a per-process link to a Windows server removes the .addr and
// the .token it left in ~/.nearhost, over a connection of its own, so no
// agent sends the token to a port that is soon nobody's, or another
// account's.
func TestPerProcessStopRemovesTheAddr(t *testing.T) {
	home, env := windowsServer(t)
	p := newTestPerProcess(t, env...)
	withLoopback(p)
	p.Start()
	waitPerProcessConnected(t, p)
	waitFor(t, 5*time.Second, func() bool { return p.Health().AgentAddr != "" }, "the loopback forward")
	addr := filepath.Join(home, AgentDir, "k3f9q2.addr")
	token := filepath.Join(home, AgentDir, "k3f9q2.token")
	wantFile(t, addr, "127.0.0.1:50885\n")
	p.Stop()
	for _, f := range []string{addr, token} {
		if _, err := os.Stat(f); !os.IsNotExist(err) {
			t.Fatalf("%s is still there after Stop: %v", f, err)
		}
	}
}

// A per-process link to a Windows server that drops has its .addr removed
// before the next connect is readied: no agent tries the port meanwhile.
func TestPerProcessDroppedLinkRemovesTheAddr(t *testing.T) {
	home, env := windowsServer(t)
	p := newTestPerProcess(t, env...)
	second := make(chan struct{})
	release := make(chan struct{})
	var n atomic.Int32
	p.SetAgentForward(AgentForward{Name: "k3f9q2.sock", Local: "/run/nh/agent-mini.sock", Loopback: func() (string, string, error) {
		if n.Add(1) == 2 {
			close(second)
			<-release
		}
		return loopbackLocal, "tok3n", nil
	}})
	defer close(release)
	p.Start()
	waitPerProcessConnected(t, p)
	waitFor(t, 5*time.Second, func() bool { return p.Health().AgentAddr != "" }, "the loopback forward")
	addr := filepath.Join(home, AgentDir, "k3f9q2.addr")
	wantFile(t, addr, "127.0.0.1:50885\n")
	p.drop(t, p.linkPid())
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("no reconnect after the drop")
	}
	if _, err := os.Stat(addr); !os.IsNotExist(err) {
		t.Fatalf("the .addr is still there after the link dropped: %v", err)
	}
}

// A per-process link to a Windows server that is this machine carries no
// agent forward, and leaves no .addr beside this machine's own socket.
func TestPerProcessWindowsServerThatIsThisMachineIsNotForwardedTo(t *testing.T) {
	home, env := windowsServer(t)
	p := newTestPerProcess(t, env...)
	logs := logged(p)
	withOwnLoopback(p, home)
	p.Start()
	waitPerProcessConnected(t, p)
	if !strings.Contains(logs(), "agents here reach nearhost on this machine's own socket") {
		t.Fatalf("no this-machine notice in:\n%s", logs())
	}
	if strings.Contains(readLog(t, p.log), " -R 127.0.0.1:0:") {
		t.Fatalf("forwarded a loopback port to this machine:\n%s", readLog(t, p.log))
	}
	if h := p.Health(); h.AgentAddr != "" || h.AgentErr != "" || h.AgentPath != "" {
		t.Fatalf("health %+v", h)
	}
	wantNoLoopbackFiles(t, home)
}
