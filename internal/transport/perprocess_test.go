package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/nearhost/nearhost/internal/testutil"
)

// perProcessFake is a per-process transport wired to the fake ssh, with the
// files the fake reports to.
type perProcessFake struct {
	*perProcess
	log, pidLog, dropDir string
}

// newTestPerProcess returns a per-process transport on the fake ssh, which
// logs its invocations, its plain processes' pids, and drops a link whose
// pid is written into dropDir.
func newTestPerProcess(t *testing.T, env ...string) *perProcessFake {
	t.Helper()
	dir := t.TempDir()
	f := &perProcessFake{
		log:     filepath.Join(dir, "ssh.log"),
		pidLog:  filepath.Join(dir, "pid.log"),
		dropDir: filepath.Join(dir, "drop"),
	}
	if err := os.Mkdir(f.dropDir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.perProcess = newPerProcess(Config{
		Name:    "mini",
		Host:    "mini",
		SSHPath: testutil.FakeSSH(t),
		Env: append([]string{
			"FAKE_SSH_LOG=" + f.log,
			"FAKE_SSH_PID_LOG=" + f.pidLog,
			"FAKE_SSH_DROP_DIR=" + f.dropDir,
		}, env...),
	})
	f.pollInterval = 20 * time.Millisecond
	f.baseBackoff = 50 * time.Millisecond
	f.maxBackoff = 200 * time.Millisecond
	t.Cleanup(f.Stop)
	return f
}

// linkPids returns the pids of the plain processes the fake started, in
// order.
func (f *perProcessFake) linkPids(t *testing.T) []int {
	t.Helper()
	var pids []int
	for _, line := range strings.Split(strings.TrimSpace(readLog(t, f.pidLog)), "\n") {
		first, _, _ := strings.Cut(line, " ")
		if pid, err := strconv.Atoi(first); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

func waitPerProcessConnected(t *testing.T, p *perProcessFake) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.WaitConnected(ctx); err != nil {
		t.Fatalf("WaitConnected: %v (last error %q)", err, p.LastError())
	}
}

func TestPerProcessConnects(t *testing.T) {
	p := newTestPerProcess(t)
	p.Start()
	waitPerProcessConnected(t, p)
	if p.Status() != StatusConnected {
		t.Fatalf("status = %s", p.Status())
	}
	lines := logLines(t, p.log)
	if len(lines) != 1 {
		t.Fatalf("want one ssh invocation, got %q", lines)
	}
	argv := " " + lines[0] + " "
	for _, want := range []string{" -N ", " -o ControlMaster=no ", " -o LogLevel=DEBUG1 ", " -o ExitOnForwardFailure=yes ", " -- mini "} {
		if !strings.Contains(argv, want) {
			t.Errorf("the link's argv %q lacks %q", lines[0], want)
		}
	}
	for _, unwanted := range []string{" -S ", " -M ", " -O "} {
		if strings.Contains(argv, unwanted) {
			t.Errorf("the link's argv %q has %q", lines[0], unwanted)
		}
	}
}

func TestPerProcessReconnectsAfterTheLinkDrops(t *testing.T) {
	p := newTestPerProcess(t)
	var mu sync.Mutex
	var statuses []Status
	p.Logf = func(format string, args ...any) {
		if len(args) >= 2 {
			if st, ok := args[1].(Status); ok {
				mu.Lock()
				statuses = append(statuses, st)
				mu.Unlock()
			}
		}
	}
	p.Start()
	waitPerProcessConnected(t, p)
	first := p.linkPids(t)
	if len(first) != 1 {
		t.Fatalf("want one link pid, got %v", first)
	}
	if err := os.WriteFile(filepath.Join(p.dropDir, strconv.Itoa(first[0])), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		return len(p.linkPids(t)) == 2 && p.Status() == StatusConnected
	}, "a second link")
	mu.Lock()
	defer mu.Unlock()
	reconnecting := false
	for _, st := range statuses {
		if st == StatusReconnecting {
			reconnecting = true
		}
	}
	if !reconnecting {
		t.Fatalf("the status never was %s: %v", StatusReconnecting, statuses)
	}
	if !strings.Contains(p.LastError(), "Broken pipe") {
		t.Fatalf("LastError = %q, want the drop's message", p.LastError())
	}
}

func TestPerProcessGivesUpOnAuthFailure(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_AUTH_FAIL=1")
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
	if !strings.Contains(p.LastError(), "Permission denied") {
		t.Fatalf("LastError = %q", p.LastError())
	}
	if h := p.Health(); h.Failures != 3 {
		t.Fatalf("Failures = %d, want 3", h.Failures)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := p.WaitConnected(ctx); err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("WaitConnected should surface the auth error, got %v", err)
	}
}

func TestPerProcessRefusesAHostWhoseConfigForwards(t *testing.T) {
	for _, tc := range []struct{ config, option string }{
		{"localforward 5432 127.0.0.1:5432", "localforward"},
		{"forkafterauthentication yes", "forkafterauthentication"},
		{"clearallforwardings yes", "clearallforwardings"},
		{"remoteforward 9000 127.0.0.1:9000", "remoteforward"},
		{"dynamicforward 1080", "dynamicforward"},
	} {
		t.Run(tc.option, func(t *testing.T) {
			p := newTestPerProcess(t, "FAKE_SSH_G_CONFIG=clearallforwardings no\nforkafterauthentication no\n"+tc.config)
			p.Start()
			waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
			if h := p.Health(); h.Failures != 1 {
				t.Fatalf("Failures = %d, want 1", h.Failures)
			}
			msg := p.LastError()
			if !strings.Contains(msg, "mini") || !strings.Contains(msg, tc.option) {
				t.Fatalf("LastError = %q, want it to name mini and %s", msg, tc.option)
			}
			if strings.Contains(readLog(t, p.log), "-N") {
				t.Fatalf("a link was launched: %q", readLog(t, p.log))
			}
		})
	}
}

func TestPerProcessConfigErrorListsEveryOption(t *testing.T) {
	cfg := "hostname mini\nlocalforward 1 127.0.0.1:1\nlocalforward 2 127.0.0.1:2\ndynamicforward 1080\nclearallforwardings no\n"
	err := configConflicts("mini", cfg)
	var ce *ConfigError
	if !errors.As(err, &ce) {
		t.Fatalf("got %v, want a *ConfigError", err)
	}
	want := "mini's ssh configuration sets localforward, dynamicforward, which Nearhost can't keep out of its own connections on this system. Move them to a Host entry Nearhost doesn't use."
	if ce.Error() != want {
		t.Fatalf("Error() = %q\nwant      %q", ce.Error(), want)
	}
	if err := configConflicts("mini", "hostname mini\nclearallforwardings no\nforkafterauthentication no\n"); err != nil {
		t.Fatalf("a plain configuration was refused: %v", err)
	}
}

func TestPerProcessOpenSFTPWorksOnItsOwnConnection(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_SFTP_SERVER="+testutil.SFTPServer(t))
	getwd := func() {
		t.Helper()
		f, err := p.OpenSFTP(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Client.Getwd(); err != nil {
			t.Fatal(err)
		}
	}
	getwd()
	p.Start()
	waitPerProcessConnected(t, p)
	getwd()
	var sftpLines int
	for _, line := range logLines(t, p.log) {
		if !strings.HasSuffix(line, " sftp") {
			continue
		}
		sftpLines++
		argv := " " + line + " "
		if !strings.Contains(argv, " -s ") {
			t.Errorf("the SFTP argv %q lacks -s", line)
		}
		if strings.Contains(argv, " -S ") || strings.Contains(argv, " -N ") {
			t.Errorf("the SFTP argv %q has -S or -N", line)
		}
	}
	if sftpLines != 2 {
		t.Fatalf("want two SFTP invocations, got %d in %q", sftpLines, readLog(t, p.log))
	}
}

func TestPerProcessOpenSFTPFailsCleanlyWhenSubsystemUnavailable(t *testing.T) {
	p := newTestPerProcess(t)
	f, err := p.OpenSFTP(t.Context())
	if err == nil {
		f.Close()
		t.Fatal("fake ssh does not provide sftp; expected an error")
	}
}

// Close kills ssh before it closes the client. When the client has noticed
// ssh going first, it has already closed its end of the pipe, and closing it
// again is refused. That is not a failure of the close.
func TestPerProcessSFTPCloseAfterTheClientSawSSHGoReportsNoError(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_SFTP_SERVER="+testutil.SFTPServer(t))
	f, err := p.OpenSFTP(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Client.Getwd(); err != nil {
		t.Fatal(err)
	}
	// What Close does first, and then the client's reader running to its
	// end before Close gets to the client. The reader ends when nothing
	// holds ssh's output open any more; if something still did, Wait would
	// never return.
	f.cmd.Process.Kill()
	waited := make(chan struct{})
	go func() {
		f.Client.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("the client never saw ssh go: its output is still held open")
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// A ProxyCommand or ProxyJump child of ssh can inherit its stderr and
// outlive it. Closing SFTP kills ssh and must not then wait for that child.
func TestPerProcessSFTPCloseDoesNotWaitOnAChildHoldingStderr(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Last in, so it runs first: the holder ends once the file is gone.
	defer os.Remove(hold)
	p := newTestPerProcess(t, "FAKE_SSH_SFTP_SERVER="+testutil.SFTPServer(t), "FAKE_SSH_STDERR_HOLDER="+hold)
	f, err := p.OpenSFTP(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Client.Getwd(); err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- f.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(3 * procWaitDelay):
		t.Fatal("Close waited on the child that holds ssh's stderr")
	}
}

// An ssh that cannot be launched is retried, and Health says when the next
// attempt is; once ssh launches, it connects and the count is cleared.
func TestPerProcessRetriesWhenSSHCannotBeLaunched(t *testing.T) {
	// Made before the transport, so its cleanup runs after Stop: Windows
	// cannot remove a program that is running.
	dir := t.TempDir()
	p := newTestPerProcess(t)
	fake := p.SSHPath
	// The fake's own extension: Windows runs only a file named .exe.
	p.SSHPath = filepath.Join(dir, "ssh"+filepath.Ext(fake))
	p.baseBackoff = time.Second
	p.maxBackoff = time.Second
	before := time.Now()
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusReconnecting || p.Status() == StatusAuthFailed }, "a failed launch")
	h := p.Health()
	if p.Status() == StatusAuthFailed {
		t.Fatalf("one launch failure ended supervision: %q", p.LastError())
	}
	if !strings.Contains(p.LastError(), "ssh -G") {
		t.Fatalf("LastError = %q", p.LastError())
	}
	if h.Failures != 1 || h.NextAttempt.Before(before.Add(time.Second)) || h.NextAttempt.After(time.Now().Add(time.Second)) {
		t.Errorf("health %+v", h)
	}
	// Put ssh in place whole, so no attempt finds half of it.
	data, err := os.ReadFile(fake)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.SSHPath+".tmp", data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(p.SSHPath+".tmp", p.SSHPath); err != nil {
		t.Fatal(err)
	}
	waitPerProcessConnected(t, p)
	if h := p.Health(); h.Failures != 0 || !h.NextAttempt.IsZero() {
		t.Errorf("health once connected %+v", h)
	}
}

// linkLaunches counts the links the fake ssh was started as: the plain
// processes that carry no forward.
func (f *perProcessFake) linkLaunches(t *testing.T) int {
	t.Helper()
	n := 0
	for _, line := range logLines(t, f.log) {
		argv := " " + line + " "
		if strings.Contains(argv, " -N ") && !strings.Contains(argv, " -L ") {
			n++
		}
	}
	return n
}

func TestPerProcessStopIsIdempotentBeforeStart(t *testing.T) {
	p := newTestPerProcess(t)
	p.Stop()
	p.Stop()
	if p.Status() != StatusDisconnected {
		t.Fatalf("status = %s", p.Status())
	}
}

func TestPerProcessStartThenImmediateStopLeavesItDisconnected(t *testing.T) {
	for i := 0; i < 20; i++ {
		p := newTestPerProcess(t)
		p.Start()
		p.Stop()
		if p.Status() != StatusDisconnected {
			t.Fatalf("iteration %d: status = %s", i, p.Status())
		}
		p.Stop()
	}
}

func TestPerProcessStartStopStartAgain(t *testing.T) {
	p := newTestPerProcess(t)
	p.Start()
	p.Stop()
	p.Start()
	waitPerProcessConnected(t, p)
}

// A Start while Stop is ending the supervisor starts a new one only once
// the old one has exited.
func TestPerProcessStartDuringStopWaitsForTheOldSupervisor(t *testing.T) {
	p := newTestPerProcess(t)
	var mu sync.Mutex
	var events []string
	p.Logf = func(format string, args ...any) {
		mu.Lock()
		events = append(events, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	p.Start()
	waitPerProcessConnected(t, p)
	stopped := make(chan struct{})
	go func() { p.Stop(); close(stopped) }()
	// Start as soon as Stop has detached the running supervisor.
	waitFor(t, 2*time.Second, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.cancel == nil
	}, "stop to begin")
	p.Start()
	<-stopped
	waitPerProcessConnected(t, p)
	p.Stop()

	mu.Lock()
	defer mu.Unlock()
	disc, conn := -1, -1
	for i, e := range events {
		if e == "mini: disconnected" && disc < 0 {
			disc = i
		}
		if e == "mini: connecting" && i > 0 && conn < 0 && disc < 0 {
			conn = i // a second "connecting" before the first disconnect
		}
	}
	if conn >= 0 {
		t.Fatalf("new supervisor started before old one exited: %v", events)
	}
}

func TestPerProcessStartAfterGivingUpRestarts(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_AUTH_FAIL=1")
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
	if n := p.linkLaunches(t); n != 3 {
		t.Fatalf("link launches = %d, want 3", n)
	}
	// Status and error stay visible until the next Start.
	time.Sleep(50 * time.Millisecond)
	if p.Status() != StatusAuthFailed || !strings.Contains(p.LastError(), "Permission denied") {
		t.Fatalf("status=%s err=%q", p.Status(), p.LastError())
	}
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.linkLaunches(t) > 3 }, "launches to grow after restart")
}

func TestPerProcessStopAfterGivingUpReportsDisconnected(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_AUTH_FAIL=1")
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
	p.Stop()
	if p.Status() != StatusDisconnected {
		t.Fatalf("status after stop = %s", p.Status())
	}
}

func TestPerProcessGivesUpWhenSSHNeverLaunches(t *testing.T) {
	p := newTestPerProcess(t)
	p.SSHPath = filepath.Join(t.TempDir(), "ssh"+filepath.Ext(p.SSHPath))
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "terminal status")
	if _, err := os.Stat(p.log); !os.IsNotExist(err) {
		t.Fatalf("an ssh ran: %q", readLog(t, p.log))
	}
	if h := p.Health(); h.Failures != 3 || !strings.Contains(p.LastError(), "ssh -G") {
		t.Fatalf("health %+v", h)
	}
}

// Giving up for now leaves the next attempt authRetryEvery away, and a
// fresh Start counts afresh.
func TestPerProcessHealthCountsFailuresAfreshAfterAStart(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_AUTH_FAIL=1")
	before := time.Now()
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
	h := p.Health()
	if h.Failures != 3 || h.NextAttempt.Before(before.Add(authRetryEvery)) || h.NextAttempt.After(time.Now().Add(authRetryEvery)) ||
		!strings.Contains(h.LastError, "Permission denied") {
		t.Errorf("health %+v", h)
	}
	p.Stop()
	p.Start() // one attempt, as logins were refused
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed && p.Health().Failures == 1 }, "auth failed again")
}

// Refusals count since the last connect, whatever fails between them.
func TestPerProcessRefusalsCountAcrossOtherFailures(t *testing.T) {
	newSlowRetryPerProcess(t, alternating).refusalsCountAcrossOtherFailures(t)
}

func TestPerProcessGivesUpOnHostKeyFailure(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_HOSTKEY_FAIL=1")
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
	if n := p.linkLaunches(t); n != 3 || !strings.Contains(p.LastError(), "Host key verification failed") {
		t.Fatalf("launches=%d lastErr=%q", n, p.LastError())
	}
}

func TestPerProcessAddForwardTwiceStartsOneProcess(t *testing.T) {
	p := newTestPerProcess(t)
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	for i := 0; i < 2; i++ {
		if err := p.AddForward(t.Context(), local, 80); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(readLog(t, p.log), " -L "+forwardSpec(local, 80)+" "); n != 1 {
		t.Fatalf("the forward was started %d times, want 1", n)
	}
	pid := p.forwardPid(local, 80)
	if err := p.CancelForward(t.Context(), local, 80); err != nil {
		t.Fatal(err)
	}
	if !processGone(pid) || len(p.Forwards()) != 0 {
		t.Fatalf("the forward was not cancelled: pid %d, Forwards %v", pid, p.Forwards())
	}
}

func TestPerProcessCancelForwardWhileDisconnectedForgetsWithoutSSH(t *testing.T) {
	p := newTestPerProcess(t)
	if err := p.AddForward(t.Context(), 8080, 80); err != nil {
		t.Fatal(err)
	}
	if err := p.CancelForward(t.Context(), 8080, 80); err != nil {
		t.Fatal(err)
	}
	if len(p.Forwards()) != 0 || readLog(t, p.log) != "" {
		t.Fatalf("forwards=%v log=%q", p.Forwards(), readLog(t, p.log))
	}
}

// A forward added while disconnected is tracked, not applied, until the
// link is up; the transport is connected only once it has been tried.
func TestPerProcessForwardStatesNotAppliedWhileDisconnected(t *testing.T) {
	p := newTestPerProcess(t)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatal(err)
	}
	if st, fs := p.ForwardStates(); len(fs) != 1 || fs[0].Applied {
		t.Fatalf("ForwardStates = %s, want it tracked and not applied", forwardStatesString(st, fs))
	}
	p.Start()
	waitPerProcessConnected(t, p)
	if st, fs := p.ForwardStates(); st != StatusConnected || len(fs) != 1 || !fs[0].Applied {
		t.Fatalf("ForwardStates = %s, want it applied once connected", forwardStatesString(st, fs))
	}
}

// The re-apply pass reports the transport connected only when the link it
// ran for is still there: not when it was stopped before the pass ended,
// nor when the link went during it.
func TestPerProcessLinkGoneDuringReapplyIsNotReportedConnected(t *testing.T) {
	for name, during := range map[string]bool{"before the pass": false, "during the pass": true} {
		t.Run(name, func(t *testing.T) {
			hold := filepath.Join(t.TempDir(), "hold")
			p := newTestPerProcess(t, "FAKE_SSH_LINK_HOLD="+hold)
			log := logged(p)
			if err := p.AddForward(t.Context(), freePort(t), 80); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if during {
				// The forward's ssh holds before it listens, so the pass
				// waits on it until the link goes.
				if err := os.WriteFile(hold, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(hold)
				go func() {
					// Not waitFor: it may not fail the test from here. If
					// the forward's ssh never starts, the cancel still comes.
					for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
						if b, _ := os.ReadFile(p.log); strings.Contains(string(b), " -L ") {
							break
						}
					}
					cancel()
				}()
			} else {
				cancel()
			}
			if p.markConnected(ctx) {
				t.Fatal("markConnected reported success for a link that went")
			}
			if p.Status() == StatusConnected || strings.Contains(log(), "mini: connected") {
				t.Fatalf("reported connected: status %s, log:\n%s", p.Status(), log())
			}
		})
	}
}

func TestPerProcessCheck(t *testing.T) {
	p := newTestPerProcess(t)
	if err := p.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	refused := newTestPerProcess(t, "FAKE_SSH_CHECK_REFUSE=This account is currently not available.")
	err := refused.Check(context.Background())
	var ce *CheckError
	if !errors.As(err, &ce) || !strings.Contains(ce.Stderr, "not available") {
		t.Fatalf("got %v, want a *CheckError with the server's message", err)
	}
}

func TestPerProcessStopEndsTheLink(t *testing.T) {
	p := newTestPerProcess(t)
	p.Start()
	waitPerProcessConnected(t, p)
	pids := p.linkPids(t)
	if len(pids) != 1 {
		t.Fatalf("want one link pid, got %v", pids)
	}
	p.Stop()
	if p.Status() != StatusDisconnected {
		t.Fatalf("status after Stop = %s", p.Status())
	}
	waitFor(t, 5*time.Second, func() bool { return processGone(pids[0]) }, "the link to exit")
}

func TestPerProcessPreflightNeedsNoSocket(t *testing.T) {
	p := newTestPerProcess(t)
	if err := p.Preflight(); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
}

func TestPerProcessArgs(t *testing.T) {
	p := newTestPerProcess(t)
	got := strings.Join(p.args("-N"), " ")
	want := "-o BatchMode=yes -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=3 " +
		"-o ControlMaster=no -o ControlPath=none -o RemoteCommand=none -o LogLevel=DEBUG1 -o PermitLocalCommand=no -o Tunnel=no -N -- mini"
	if got != want {
		t.Fatalf("args = %q\nwant   %q", got, want)
	}
}

func TestPerProcessStderrKeepsTheLastLines(t *testing.T) {
	w := newSSHStderr("", "mini")
	for i := range 30 {
		w.Write([]byte("debug1: line " + strconv.Itoa(i) + "\n\n"))
	}
	w.Write([]byte("Authenticated to mini ([127.0.0.1]:22) using \"publickey\".\n"))
	select {
	case <-w.authenticated:
	default:
		t.Fatal("authenticated was not closed")
	}
	// A line written in pieces, and one far longer than is kept.
	w.Write([]byte("client_loop: send "))
	w.Write([]byte("disconnect: Broken pipe\n"))
	w.Write([]byte(strings.Repeat("x", 10*maxStderrLine) + "\n"))
	lines := w.Lines()
	if len(lines) != stderrLines {
		t.Fatalf("kept %d lines, want %d", len(lines), stderrLines)
	}
	if lines[len(lines)-2] != "client_loop: send disconnect: Broken pipe" {
		t.Fatalf("lines end %q", lines[len(lines)-2:])
	}
	if len(lines[len(lines)-1]) != maxStderrLine {
		t.Fatalf("a long line was kept at %d bytes, want %d", len(lines[len(lines)-1]), maxStderrLine)
	}
}

func TestPerProcessConnectTimeoutKillsTheLinkAndRetries(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p := newTestPerProcess(t, "FAKE_SSH_LINK_HOLD="+hold)
	p.connectTimeout = 200 * time.Millisecond
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.LastError() == "connect timed out" }, "a connect timeout")
	if st := p.Status(); st == StatusConnected || st == StatusAuthFailed {
		t.Fatalf("status = %s while the link is held", st)
	}
	os.Remove(hold)
	waitPerProcessConnected(t, p)
}

// At DEBUG1 ssh goes on writing after the line that says why it left: the
// byte counts, then debug1 lines. The error is the line before them.
func TestPerProcessExitMessageSkipsTheDebugTrailer(t *testing.T) {
	w := newSSHStderr("", "mini")
	w.Write([]byte("debug1: client_input_channel_req: channel 0 rtype exit-status reply 0\n" +
		"Connection to mini closed by remote host.\n" +
		"Transferred: sent 2352, received 3016 bytes, in 4.1 seconds\n" +
		"Bytes per second: sent 573.4, received 735.3\n" +
		"debug1: Exit status -1\n"))
	if got := exitMessage(w.Lines()); got != "Connection to mini closed by remote host." {
		t.Fatalf("exit message = %q", got)
	}
	if got := exitMessage([]string{"debug1: one", "debug1: two"}); got != "debug1: two" {
		t.Fatalf("with only debug lines, exit message = %q, want the last", got)
	}
	if got := exitMessage(nil); got != "ssh exited" {
		t.Fatalf("with no lines, exit message = %q", got)
	}
}

// withPerProcessAgent forwards the agent socket on p, with prepareAgent
// answering remote, or err.
func withPerProcessAgent(p *perProcessFake, remote string, err error) {
	p.SetAgentForward(AgentForward{Name: "k3f9q2.sock", Local: "/tmp/a.sock"})
	p.prepareAgent = func(ctx context.Context, f AgentForward) (string, error) {
		return remote, err
	}
}

// logged collects what p logs.
func logged(p *perProcessFake) func() string {
	var mu sync.Mutex
	var b strings.Builder
	p.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		b.WriteString(fmt.Sprintf(format, args...) + "\n")
	}
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return b.String()
	}
}

func TestPerProcessForwardsTheAgentSocket(t *testing.T) {
	p := newTestPerProcess(t)
	withPerProcessAgent(p, agentRemote, nil)
	logs := logged(p)
	p.Start()
	waitPerProcessConnected(t, p)
	lines := logLines(t, p.log)
	if len(lines) != 1 || !strings.Contains(lines[0], " -R "+agentRemote+":/tmp/a.sock ") {
		t.Fatalf("want one link with -R %s:/tmp/a.sock, got %q", agentRemote, lines)
	}
	if h := p.Health(); h.AgentPath != agentRemote || h.AgentErr != "" || h.AgentProblem != AgentOK {
		t.Fatalf("Health = %+v, want the agent at %s", h, agentRemote)
	}
	if !strings.Contains(logs(), "agents reach nearhost at "+agentRemote) {
		t.Fatalf("log %q lacks the agent line", logs())
	}
}

func TestPerProcessARefusedAgentForwardLeavesTheLinkUp(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_RFORWARD_FAIL=1")
	withPerProcessAgent(p, agentRemote, nil)
	var mu sync.Mutex
	var statuses []Status
	p.Logf = func(format string, args ...any) {
		if len(args) >= 2 {
			if st, ok := args[1].(Status); ok {
				mu.Lock()
				statuses = append(statuses, st)
				mu.Unlock()
			}
		}
	}
	p.Start()
	waitPerProcessConnected(t, p)
	lines := logLines(t, p.log)
	if len(lines) != 2 || !strings.Contains(lines[0], " -R ") || strings.Contains(lines[1], " -R ") {
		t.Fatalf("want a link with -R, then one without, got %q", lines)
	}
	h := p.Health()
	if h.AgentProblem != AgentRefused || !strings.Contains(h.AgentErr, "remote port forwarding failed for listen path "+agentRemote) {
		t.Fatalf("Health = %+v, want the refusal", h)
	}
	if h.AgentPath != "" {
		t.Fatalf("AgentPath = %q after a refusal", h.AgentPath)
	}
	if h.Failures != 0 {
		t.Fatalf("Failures = %d, want 0", h.Failures)
	}
	pids := p.linkPids(t)
	time.Sleep(time.Second)
	if again := p.linkPids(t); len(pids) != 1 || len(again) != 1 || again[0] != pids[0] {
		t.Fatalf("link pids went from %v to %v, want one that stays", pids, again)
	}
	if p.Status() != StatusConnected {
		t.Fatalf("status = %s", p.Status())
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(statuses, StatusReconnecting) {
		t.Fatalf("the status went %v", statuses)
	}
}

func TestPerProcessARefusedAgentForwardTooLong(t *testing.T) {
	long := "/home/" + strings.Repeat("d", 100) + "/.nearhost/k3f9q2.sock"
	p := newTestPerProcess(t, "FAKE_SSH_RFORWARD_FAIL=1")
	withPerProcessAgent(p, long, nil)
	p.Start()
	waitPerProcessConnected(t, p)
	if h := p.Health(); h.AgentProblem != AgentTooLong || !strings.Contains(h.AgentErr, "longer than a Unix socket path") {
		t.Fatalf("Health = %+v, want the path too long", h)
	}
}

func TestPerProcessRetriesTheAgentForwardOnTheNextReconnect(t *testing.T) {
	p := newTestPerProcess(t)
	var calls atomic.Int32
	p.SetAgentForward(AgentForward{Name: "k3f9q2.sock", Local: "/tmp/a.sock"})
	p.prepareAgent = func(ctx context.Context, f AgentForward) (string, error) {
		calls.Add(1)
		return agentRemote, nil
	}
	p.Start()
	waitPerProcessConnected(t, p)
	first := p.linkPids(t)
	if err := os.WriteFile(filepath.Join(p.dropDir, strconv.Itoa(first[0])), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		return len(p.linkPids(t)) == 2 && p.Status() == StatusConnected
	}, "a second link")
	if calls.Load() != 2 {
		t.Fatalf("prepareAgent ran %d times, want 2", calls.Load())
	}
	lines := logLines(t, p.log)
	if !strings.Contains(lines[len(lines)-1], " -R "+agentRemote+":/tmp/a.sock ") {
		t.Fatalf("the second link %q lacks the agent forward", lines[len(lines)-1])
	}
	if p.Health().AgentPath != agentRemote {
		t.Fatalf("AgentPath = %q", p.Health().AgentPath)
	}
}

func TestPerProcessAgentOnAServerThatIsThisMachine(t *testing.T) {
	p := newTestPerProcess(t)
	withPerProcessAgent(p, "", ErrThisMachine)
	logs := logged(p)
	p.Start()
	waitPerProcessConnected(t, p)
	if log := readLog(t, p.log); strings.Contains(log, " -R ") {
		t.Fatalf("the link forwards the agent socket: %q", log)
	}
	if h := p.Health(); h.AgentPath != "" || h.AgentErr != "" || h.AgentProblem != AgentOK {
		t.Fatalf("Health = %+v, want no agent state", h)
	}
	if !strings.Contains(logs(), "agents here reach nearhost on this machine's own socket") {
		t.Fatalf("log %q lacks the this-machine line", logs())
	}
}

func TestPerProcessAgentNotReady(t *testing.T) {
	p := newTestPerProcess(t)
	withPerProcessAgent(p, "", errors.New("make /home/dev/.nearhost: permission denied"))
	logs := logged(p)
	p.Start()
	waitPerProcessConnected(t, p)
	if log := readLog(t, p.log); strings.Contains(log, " -R ") {
		t.Fatalf("the link forwards the agent socket: %q", log)
	}
	if h := p.Health(); h.AgentProblem != AgentNotReady || !strings.Contains(h.AgentErr, "permission denied") || h.AgentPath != "" {
		t.Fatalf("Health = %+v, want not ready", h)
	}
	if !strings.Contains(logs(), "agents unavailable: make /home/dev/.nearhost: permission denied") {
		t.Fatalf("log %q lacks the unavailable line", logs())
	}
}

// OpenSSH writes the stream forward's outcome with a port of -2 after the
// path, and newer releases put the function's name before it.
func TestPerProcessStderrSeesTheAgentForwardAsSSHWritesIt(t *testing.T) {
	w := newSSHStderr(agentRemote, "mini")
	w.Write([]byte("Authenticated to mini ([127.0.0.1]:22) using \"publickey\".\n"))
	select {
	case <-w.ready:
		t.Fatal("ready before the forward")
	default:
	}
	w.Write([]byte("debug1: client_input_global_request: remote forward success for: listen " + agentRemote + ":-2, connect /tmp/a.sock:-2\n"))
	select {
	case <-w.ready:
	default:
		t.Fatal("ready was not closed")
	}

	refused := newSSHStderr(agentRemote, "mini")
	refused.Write([]byte("Error: remote port forwarding failed for listen path " + agentRemote + "\ndebug1: Exit status 255\n"))
	if got := refused.Refusal(); got != "Error: remote port forwarding failed for listen path "+agentRemote {
		t.Fatalf("Refusal = %q", got)
	}
}

// forwardPid is the pid of the process that carries the forward, or 0 for
// none.
func (f *perProcessFake) forwardPid(local, remote int) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fw, ok := f.forwards[forwardKey(local, remote)]; ok && fw.proc != nil {
		return fw.proc.cmd.Process.Pid
	}
	return 0
}

// linkPid is the pid of the running link, or 0 for none.
func (f *perProcessFake) linkPid() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.link == nil {
		return 0
	}
	return f.link.Process.Pid
}

// drop makes the fake's plain process pid exit as a dropped connection does.
func (f *perProcessFake) drop(t *testing.T, pid int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dropDir, strconv.Itoa(pid)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// freePort is testutil.FreePort: two calls in one test never return the same
// port, as two of FreePort's own may.
func freePort(t *testing.T) int {
	t.Helper()
	return testutil.FreePort(t)
}

// portFree reports whether nothing listens on 127.0.0.1:port.
func portFree(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func forwardStatesString(st Status, fs []ForwardState) string {
	return fmt.Sprintf("%s %+v", st, fs)
}

func TestPerProcessAddsAForwardInItsOwnProcess(t *testing.T) {
	p := newTestPerProcess(t)
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatalf("AddForward: %v", err)
	}
	st, fs := p.ForwardStates()
	if st != StatusConnected || len(fs) != 1 || fs[0] != (ForwardState{Local: local, Remote: 80, Applied: true}) {
		t.Fatalf("ForwardStates = %s, want it applied", forwardStatesString(st, fs))
	}
	if got := p.Forwards(); len(got) != 1 || got[0] != [2]int{local, 80} {
		t.Fatalf("Forwards = %v", got)
	}
	// Besides, the server is asked once what software it runs, on a
	// connection of its own that ends before any login.
	var lines []string
	for _, l := range logLines(t, p.log) {
		if !strings.HasPrefix(l, "-v ") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 2 {
		t.Fatalf("want the link and the forward, got %q", lines)
	}
	if strings.Contains(lines[0], " -L ") {
		t.Fatalf("the link %q carries a forward", lines[0])
	}
	argv := " " + lines[1] + " "
	if !strings.Contains(argv, " -N ") || !strings.Contains(argv, " -L "+forwardSpec(local, 80)+" ") {
		t.Fatalf("the forward's argv %q lacks -N or -L %s", lines[1], forwardSpec(local, 80))
	}
	if p.forwardPid(local, 80) == 0 || p.forwardPid(local, 80) == p.linkPid() {
		t.Fatalf("forward pid %d, link pid %d", p.forwardPid(local, 80), p.linkPid())
	}
	if p.running() != 2 {
		t.Fatalf("running = %d, want 2", p.running())
	}
}

func TestPerProcessCancelEndsOnlyThatForward(t *testing.T) {
	p := newTestPerProcess(t)
	p.Start()
	waitPerProcessConnected(t, p)
	first, second := freePort(t), freePort(t)
	for _, local := range []int{first, second} {
		if err := p.AddForward(t.Context(), local, 80); err != nil {
			t.Fatalf("AddForward %d: %v", local, err)
		}
	}
	firstPid, secondPid := p.forwardPid(first, 80), p.forwardPid(second, 80)
	if err := p.CancelForward(t.Context(), first, 80); err != nil {
		t.Fatalf("CancelForward: %v", err)
	}
	if !processGone(firstPid) {
		t.Fatalf("the cancelled forward's process %d is still running", firstPid)
	}
	if !portFree(first) {
		t.Fatalf("port %d still listens", first)
	}
	if got := p.forwardPid(second, 80); got != secondPid {
		t.Fatalf("the other forward's pid went from %d to %d", secondPid, got)
	}
	st, fs := p.ForwardStates()
	if st != StatusConnected || len(fs) != 1 || fs[0] != (ForwardState{Local: second, Remote: 80, Applied: true}) {
		t.Fatalf("ForwardStates = %s, want only the second, applied", forwardStatesString(st, fs))
	}
	if p.running() != 2 {
		t.Fatalf("running = %d, want 2", p.running())
	}
}

func TestPerProcessForwardOnATakenPortIsNotApplied(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	p := newTestPerProcess(t, "FAKE_SSH_LINK_HOLD="+hold)
	p.Start()
	waitPerProcessConnected(t, p)
	taken, free := freePort(t), freePort(t)
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", taken))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	err = p.AddForward(t.Context(), taken, 80)
	if err == nil || !strings.Contains(err.Error(), "Address already in use") {
		t.Fatalf("AddForward on a taken port = %v", err)
	}
	if got := p.Forwards(); len(got) != 0 {
		t.Fatalf("a failed forward is tracked: %v", got)
	}
	if err := p.AddForward(t.Context(), free, 80); err != nil {
		t.Fatalf("AddForward: %v", err)
	}

	// Hold the next link while the forward on the taken port is added.
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p.drop(t, p.linkPid())
	waitFor(t, 5*time.Second, func() bool { return p.Status() != StatusConnected }, "the link to drop")
	if err := p.AddForward(t.Context(), taken, 80); err != nil {
		t.Fatalf("AddForward while disconnected: %v", err)
	}
	os.Remove(hold)
	waitPerProcessConnected(t, p)
	st, fs := p.ForwardStates()
	want := []ForwardState{
		{Local: taken, Remote: 80, Retrying: true, Err: fmt.Sprintf("bind [127.0.0.1]:%d: Address already in use", taken), PortRefused: true},
		{Local: free, Remote: 80, Applied: true},
	}
	if taken > free {
		want[0], want[1] = want[1], want[0]
	}
	if st != StatusConnected || !slices.Equal(fs, want) {
		t.Fatalf("ForwardStates = %s, want %+v", forwardStatesString(st, fs), want)
	}
}

func TestPerProcessRelaunchesOnlyTheForwardThatDied(t *testing.T) {
	p := newTestPerProcess(t)
	var mu sync.Mutex
	var sawLost bool
	p.Logf = func(format string, args ...any) {
		st, fs := p.ForwardStates()
		for _, f := range fs {
			if st == StatusConnected && !f.Applied {
				mu.Lock()
				sawLost = true
				mu.Unlock()
			}
		}
	}
	p.Start()
	waitPerProcessConnected(t, p)
	dies, stays := freePort(t), freePort(t)
	for _, local := range []int{dies, stays} {
		if err := p.AddForward(t.Context(), local, 80); err != nil {
			t.Fatalf("AddForward %d: %v", local, err)
		}
	}
	diesPid, staysPid, linkPid := p.forwardPid(dies, 80), p.forwardPid(stays, 80), p.linkPid()
	p.drop(t, diesPid)
	waitFor(t, 5*time.Second, func() bool {
		pid := p.forwardPid(dies, 80)
		return pid != 0 && pid != diesPid
	}, "the forward to be relaunched")
	st, fs := p.ForwardStates()
	if st != StatusConnected || len(fs) != 2 || !fs[0].Applied || !fs[1].Applied {
		t.Fatalf("ForwardStates = %s, want both applied", forwardStatesString(st, fs))
	}
	mu.Lock()
	lost := sawLost
	mu.Unlock()
	if !lost {
		t.Fatal("the dead forward was never seen unapplied")
	}
	if p.forwardPid(stays, 80) != staysPid || p.linkPid() != linkPid {
		t.Fatalf("the other forward went %d to %d, the link %d to %d",
			staysPid, p.forwardPid(stays, 80), linkPid, p.linkPid())
	}
	if !processGone(diesPid) {
		t.Fatalf("the dead forward's process %d is still running", diesPid)
	}
}

func TestPerProcessReappliesForwardsAfterReconnect(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	p := newTestPerProcess(t, "FAKE_SSH_LINK_HOLD="+hold)
	var mu sync.Mutex
	var unsettled []string
	connects := 0
	p.Logf = func(format string, args ...any) {
		st, fs := p.ForwardStates()
		if st != StatusConnected {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if len(args) >= 2 && args[1] == StatusConnected {
			connects++
		}
		for _, f := range fs {
			if !f.Applied {
				unsettled = append(unsettled, forwardStatesString(st, fs))
			}
		}
	}
	first, second := freePort(t), freePort(t)
	if err := p.AddForward(t.Context(), first, 80); err != nil {
		t.Fatalf("AddForward before Start: %v", err)
	}
	if st, fs := p.ForwardStates(); len(fs) != 1 || fs[0].Applied {
		t.Fatalf("before Start, ForwardStates = %s", forwardStatesString(st, fs))
	}
	p.Start()
	waitPerProcessConnected(t, p)
	firstPid := p.forwardPid(first, 80)
	if firstPid == 0 {
		t.Fatal("the forward added before Start has no process")
	}

	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p.drop(t, p.linkPid())
	waitFor(t, 5*time.Second, func() bool { return p.Status() != StatusConnected }, "the link to drop")
	if err := p.AddForward(t.Context(), second, 80); err != nil {
		t.Fatalf("AddForward while disconnected: %v", err)
	}
	waitFor(t, 5*time.Second, func() bool { return processGone(firstPid) }, "the forward to end with the link")
	if st, fs := p.ForwardStates(); len(fs) != 2 || fs[0].Applied || fs[1].Applied {
		t.Fatalf("while reconnecting, ForwardStates = %s", forwardStatesString(st, fs))
	}
	os.Remove(hold)
	waitPerProcessConnected(t, p)
	st, fs := p.ForwardStates()
	if st != StatusConnected || len(fs) != 2 || !fs[0].Applied || !fs[1].Applied {
		t.Fatalf("ForwardStates = %s, want both applied", forwardStatesString(st, fs))
	}
	mu.Lock()
	defer mu.Unlock()
	if connects != 2 {
		t.Fatalf("saw %d connects, want 2", connects)
	}
	if len(unsettled) > 0 {
		t.Fatalf("connected with forwards unsettled: %q", unsettled)
	}
}

func TestPerProcessStopLeavesNoProcess(t *testing.T) {
	t.Run("connecting", func(t *testing.T) {
		hold := filepath.Join(t.TempDir(), "hold")
		if err := os.WriteFile(hold, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		p := newTestPerProcess(t, "FAKE_SSH_LINK_HOLD="+hold)
		p.Start()
		waitFor(t, 5*time.Second, func() bool { return p.linkPid() != 0 }, "the link to start")
		pid := p.linkPid()
		p.Stop()
		if p.running() != 0 {
			t.Fatalf("running = %d after Stop", p.running())
		}
		if !processGone(pid) {
			t.Fatalf("the link %d outlived Stop", pid)
		}
	})
	t.Run("with forwards", func(t *testing.T) {
		p := newTestPerProcess(t)
		p.Start()
		waitPerProcessConnected(t, p)
		for range 2 {
			if err := p.AddForward(t.Context(), freePort(t), 80); err != nil {
				t.Fatal(err)
			}
		}
		pids := p.linkPids(t)
		if len(pids) != 3 {
			t.Fatalf("want three processes, got %v", pids)
		}
		p.Stop()
		if p.running() != 0 {
			t.Fatalf("running = %d after Stop", p.running())
		}
		for _, pid := range pids {
			if !processGone(pid) {
				t.Fatalf("process %d outlived Stop", pid)
			}
		}
		if st, fs := p.ForwardStates(); st != StatusDisconnected || len(fs) != 2 || fs[0].Applied || fs[1].Applied {
			t.Fatalf("after Stop, ForwardStates = %s", forwardStatesString(st, fs))
		}
	})
}

func TestPerProcessAnAgentForwardNeverAnsweredCountsAsRefused(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_RFORWARD_SILENT=1")
	p.connectTimeout = 1500 * time.Millisecond
	withPerProcessAgent(p, agentRemote, nil)
	p.Start()
	waitPerProcessConnected(t, p)
	lines := logLines(t, p.log)
	if len(lines) != 2 || !strings.Contains(lines[0], " -R ") || strings.Contains(lines[1], " -R ") {
		t.Fatalf("want a link with -R, then one without, got %q", lines)
	}
	h := p.Health()
	if h.AgentProblem != AgentRefused || h.AgentErr != "the server never answered the forward of "+agentRemote {
		t.Fatalf("Health = %+v, want the silence as a refusal", h)
	}
	if h.Failures != 0 {
		t.Fatalf("Failures = %d, want 0", h.Failures)
	}
	if p.running() != 1 {
		t.Fatalf("running = %d, want only the second link", p.running())
	}
}

func TestPerProcessRetriesAForwardThatFailedOnReconnect(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	p := newTestPerProcess(t, "FAKE_SSH_LINK_HOLD="+hold)
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatalf("AddForward: %v", err)
	}

	// Take the forward's port while the link reconnects.
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p.drop(t, p.linkPid())
	waitFor(t, 5*time.Second, func() bool { return p.Status() != StatusConnected }, "the link to drop")
	waitFor(t, 5*time.Second, func() bool { return portFree(local) }, "the forward to end with the link")
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", local))
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(hold)
	waitPerProcessConnected(t, p)
	if st, fs := p.ForwardStates(); st != StatusConnected || len(fs) != 1 || fs[0].Applied {
		l.Close()
		t.Fatalf("with the port taken, ForwardStates = %s, want it unapplied", forwardStatesString(st, fs))
	}
	linkPid := p.linkPid()
	l.Close()
	waitFor(t, 5*time.Second, func() bool {
		st, fs := p.ForwardStates()
		return st == StatusConnected && len(fs) == 1 && fs[0].Applied
	}, "the forward to be applied once its port is free")
	if p.linkPid() != linkPid {
		t.Fatalf("the link went from %d to %d", linkPid, p.linkPid())
	}
}

func TestPerProcessLaunchesAtMostFourForwardsAtOnce(t *testing.T) {
	p := newTestPerProcess(t)
	p.Start()
	waitPerProcessConnected(t, p)
	// Four launches under way take every slot.
	for range 4 {
		p.launchSlots <- struct{}{}
	}
	local := freePort(t)
	added := make(chan error, 1)
	go func() { added <- p.AddForward(context.Background(), local, 80) }()
	select {
	case err := <-added:
		t.Fatalf("AddForward returned %v with every launch slot taken", err)
	case <-time.After(300 * time.Millisecond):
	}
	if strings.Contains(readLog(t, p.log), " -L ") {
		t.Fatalf("a forward launched with every slot taken: %q", readLog(t, p.log))
	}
	<-p.launchSlots
	if err := <-added; err != nil {
		t.Fatalf("AddForward: %v", err)
	}
	for range 3 {
		<-p.launchSlots
	}
}

// OpenSSH splits a -R at its colons, so a Windows path as its local half is
// a spec it cannot parse: it says so and exits before it connects. The link
// goes on at once without the agent socket, and Health says why.
func TestPerProcessAnUnparsableAgentForwardLeavesTheLinkUp(t *testing.T) {
	p := newTestPerProcess(t)
	local := `C:\Users\dev\AppData\Local\Temp\nh-1\agent-0123.sock`
	p.SetAgentForward(AgentForward{Name: "k3f9q2.sock", Local: local})
	p.prepareAgent = func(ctx context.Context, f AgentForward) (string, error) {
		return agentRemote, nil
	}
	p.Start()
	waitPerProcessConnected(t, p)
	lines := logLines(t, p.log)
	if len(lines) != 2 || !strings.Contains(lines[0], " -R "+agentRemote+":"+local+" ") || strings.Contains(lines[1], " -R ") {
		t.Fatalf("want a link with -R, then one without, got %q", lines)
	}
	h := p.Health()
	want := "Bad remote forwarding specification '" + agentRemote + ":" + local + "'"
	if h.AgentProblem != AgentNotReady || !strings.Contains(h.AgentErr, want) {
		t.Fatalf("Health = %+v, want AgentNotReady with %q", h, want)
	}
	if h.AgentPath != "" || h.Failures != 0 {
		t.Fatalf("Health = %+v, want no agent path and no failures", h)
	}
}

// A failing `ssh -G` counts towards giving up only when what it said is an
// error that retrying cannot fix.
func TestPerProcessAFailingConfigReadIsClassified(t *testing.T) {
	t.Run("transient", func(t *testing.T) {
		p := newTestPerProcess(t, "FAKE_SSH_G_FAIL=ssh: Could not resolve hostname mini: nodename nor servname provided")
		p.Start()
		waitFor(t, 5*time.Second, func() bool { return p.Health().Failures >= 4 }, "four failed attempts")
		if st := p.Status(); st == StatusAuthFailed {
			t.Fatalf("status = %s after a transient failure", st)
		}
		if !strings.Contains(p.LastError(), "ssh -G: ssh: Could not resolve hostname mini") {
			t.Fatalf("LastError = %q", p.LastError())
		}
	})
	t.Run("fatal", func(t *testing.T) {
		p := newTestPerProcess(t, "FAKE_SSH_G_FAIL=Host key verification failed.")
		p.Start()
		waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
		if h := p.Health(); h.Failures != 3 {
			t.Fatalf("Failures = %d, want 3", h.Failures)
		}
	})
	t.Run("no ssh", func(t *testing.T) {
		p := newTestPerProcess(t)
		p.SSHPath = filepath.Join(t.TempDir(), "no-such-ssh")
		p.Start()
		waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
		if !strings.Contains(p.LastError(), "ssh -G: ") {
			t.Fatalf("LastError = %q", p.LastError())
		}
	})
}

// ssh at DEBUG1 says it has authenticated, then writes debug lines on its
// way out. Neither is why it exited.
func TestPerProcessErrorSkipsTheAuthenticatedLine(t *testing.T) {
	lines := []string{
		"Authenticated to mini ([127.0.0.1]:22) using \"publickey\".",
		"debug1: Exit status 255",
	}
	if got := exitMessage(lines); got != "ssh exited" {
		t.Fatalf("exit message = %q, want %q", got, "ssh exited")
	}
	lines = []string{
		"Authenticated to mini ([127.0.0.1]:22) using \"publickey\".",
		"client_loop: send disconnect: Broken pipe",
		"debug1: Exit status 255",
	}
	if got := exitMessage(lines); got != "client_loop: send disconnect: Broken pipe" {
		t.Fatalf("exit message = %q, want the error line", got)
	}
	// What ssh wrote before it logged in is not why it exited after.
	lines = []string{
		"Warning: Permanently added 'mini' (ED25519) to the list of known hosts.",
		"Authenticated to mini ([127.0.0.1]:22) using \"publickey\".",
		"debug1: Exit status 255",
	}
	if got := exitMessage(lines); got != "ssh exited" {
		t.Fatalf("exit message = %q, want %q", got, "ssh exited")
	}
	if got := exitMessage([]string{"debug1: Authentication succeeded (publickey).", "debug1: one"}); got != "ssh exited" {
		t.Fatalf("exit message = %q, want %q", got, "ssh exited")
	}
}

// ssh may name the host in another case than `ssh -G` does.
func TestPerProcessStderrMatchesTheHostnameInAnyCase(t *testing.T) {
	w := newSSHStderr("", "Target.Example")
	w.Write([]byte("Authenticated to jump.example ([127.0.0.1]:22) using \"publickey\".\n"))
	select {
	case <-w.authenticated:
		t.Fatal("authenticated at the jump host's line")
	default:
	}
	w.Write([]byte("Authenticated to TARGET.example ([127.0.0.1]:22) using \"publickey\".\n"))
	select {
	case <-w.authenticated:
	default:
		t.Fatal("authenticated was not closed at the target's line")
	}
}

// Through a ProxyJump, ssh says it has authenticated to the jump host
// before the target. The link is ready only at the target's line.
func TestPerProcessWaitsForTheTargetsAuthentication(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	p := newTestPerProcess(t,
		"FAKE_SSH_G_CONFIG=hostname target.example\nproxyjump jump.example",
		"FAKE_SSH_AUTH_JUMP=jump.example",
		"FAKE_SSH_LINK_HOLD="+hold)
	p.Start()
	waitFor(t, 5*time.Second, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		w := p.linkStderr
		return w != nil && slices.ContainsFunc(w.Lines(), func(l string) bool {
			return strings.HasPrefix(l, "Authenticated to jump.example ")
		})
	}, "the jump host's authentication")
	time.Sleep(200 * time.Millisecond)
	if st := p.Status(); st == StatusConnected {
		t.Fatalf("status = %s after only the jump host's authentication", st)
	}
	os.Remove(hold)
	waitPerProcessConnected(t, p)
}

// Without a ProxyJump or ProxyCommand, ssh logs in to no other host, so
// any line saying it authenticated counts, whatever host it names.
func TestPerProcessWithoutAJumpAnyAuthenticationCounts(t *testing.T) {
	for _, cfg := range []string{"hostname target.example", "hostname target.example\nproxyjump none\nproxycommand none"} {
		hold := filepath.Join(t.TempDir(), "hold")
		if err := os.WriteFile(hold, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		p := newTestPerProcess(t,
			"FAKE_SSH_G_CONFIG="+cfg,
			"FAKE_SSH_AUTH_JUMP=other",
			"FAKE_SSH_LINK_HOLD="+hold)
		p.Start()
		waitFor(t, 5*time.Second, func() bool {
			p.mu.Lock()
			defer p.mu.Unlock()
			w := p.linkStderr
			if w == nil {
				return false
			}
			select {
			case <-w.authenticated:
				return true
			default:
				return false
			}
		}, "the link to count \"Authenticated to other\" with "+strings.ReplaceAll(cfg, "\n", ", "))
		p.Stop()
	}
}

func TestPerProcessConfigAuthHost(t *testing.T) {
	cases := []struct{ name, config, want string }{
		{"no jump", "user ecs\nhostname target.example\nport 22", ""},
		{"proxyjump", "hostname target.example\nproxyjump jump.example", "target.example"},
		{"proxycommand", "hostname target.example\nproxycommand ssh -W %h:%p jump", "target.example"},
		{"both none", "hostname target.example\nproxyjump none\nproxycommand none", ""},
		{"none in another case", "hostname target.example\nProxyJump NONE", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := configAuthHost(c.config); got != c.want {
				t.Fatalf("configAuthHost(%q) = %q, want %q", c.config, got, c.want)
			}
		})
	}
}

func TestPerProcessForwardStatesSayARetryAndWhy(t *testing.T) {
	p := newTestPerProcess(t)
	var mu sync.Mutex
	var whileLost []ForwardState
	p.Logf = func(format string, args ...any) {
		if !strings.Contains(fmt.Sprintf(format, args...), " lost: ") {
			return
		}
		_, fs := p.ForwardStates()
		mu.Lock()
		whileLost = fs
		mu.Unlock()
	}
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatalf("AddForward: %v", err)
	}
	pid := p.forwardPid(local, 80)
	p.drop(t, pid)
	waitFor(t, 5*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return whileLost != nil
	}, "the forward to be lost")
	mu.Lock()
	fs := whileLost
	mu.Unlock()
	if len(fs) != 1 || fs[0].Applied || !fs[0].Retrying || fs[0].PortRefused || !strings.Contains(fs[0].Err, "Broken pipe") {
		t.Fatalf("while lost, ForwardStates = %+v, want it retrying with the drop's message, its port not refused", fs)
	}
	waitFor(t, 5*time.Second, func() bool {
		pid2 := p.forwardPid(local, 80)
		return pid2 != 0 && pid2 != pid
	}, "the forward to be relaunched")
	st, fs := p.ForwardStates()
	if st != StatusConnected || len(fs) != 1 || fs[0] != (ForwardState{Local: local, Remote: 80, Applied: true}) {
		t.Fatalf("once back, ForwardStates = %s, want it applied and not retrying", forwardStatesString(st, fs))
	}
}

// heldPerProcessForward starts p with a forward whose port is held, so it
// is tracked and retrying, and returns the port and the listener holding
// it.
func heldPerProcessForward(t *testing.T, p *perProcessFake) (int, net.Listener) {
	t.Helper()
	local := freePort(t)
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", local))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatalf("AddForward before Start: %v", err)
	}
	p.Start()
	waitPerProcessConnected(t, p)
	if st, fs := p.ForwardStates(); len(fs) != 1 || fs[0].Applied || !fs[0].Retrying || !fs[0].PortRefused {
		t.Fatalf("with the port held, ForwardStates = %s, want it retrying with its port refused", forwardStatesString(st, fs))
	}
	return local, l
}

func TestPerProcessAddForwardRetriesAForwardBeingRetried(t *testing.T) {
	p := newTestPerProcess(t)
	p.baseBackoff = time.Minute // a retry only when asked for
	local, l := heldPerProcessForward(t, p)
	start := time.Now()
	err := p.AddForward(t.Context(), local, 80)
	if err == nil || !strings.Contains(err.Error(), "Address already in use") {
		t.Fatalf("AddForward on a held port = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("AddForward took %s", d)
	}
	if st, fs := p.ForwardStates(); len(fs) != 1 || fs[0].Applied || !fs[0].Retrying {
		t.Fatalf("after a failed AddForward, ForwardStates = %s, want it tracked and retrying", forwardStatesString(st, fs))
	}
	l.Close()
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatalf("AddForward with the port free: %v", err)
	}
	st, fs := p.ForwardStates()
	if st != StatusConnected || len(fs) != 1 || fs[0] != (ForwardState{Local: local, Remote: 80, Applied: true}) {
		t.Fatalf("ForwardStates = %s, want it applied", forwardStatesString(st, fs))
	}
}

func TestPerProcessReportsAListenErrorAsItIs(t *testing.T) {
	p := newTestPerProcess(t)
	p.listen = func(network, address string) (net.Listener, error) {
		return nil, errors.New("listen tcp " + address + ": socket: too many open files")
	}
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	err := p.AddForward(t.Context(), local, 80)
	if err == nil || !strings.Contains(err.Error(), "too many open files") || strings.Contains(err.Error(), "Address already in use") {
		t.Fatalf("AddForward = %v, want the listen error as it is", err)
	}
	if want := fmt.Sprintf("bind [127.0.0.1]:%d: ", local); !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("AddForward = %v, want it to start %q", err, want)
	}
}

func TestPerProcessLogsARetryFailureOnlyWhenItChanges(t *testing.T) {
	p := newTestPerProcess(t)
	var calls atomic.Int32
	var other atomic.Bool
	p.listen = func(network, address string) (net.Listener, error) {
		calls.Add(1)
		if other.Load() {
			return nil, errors.New("socket: too many open files")
		}
		return net.Listen(network, address)
	}
	logs := logged(p)
	local, _ := heldPerProcessForward(t, p)
	spec := forwardSpec(local, 80)
	failed := func() int { return strings.Count(logs(), "forward "+spec+" failed: ") }
	if !strings.Contains(logs(), "reapply failed: bind [127.0.0.1]:") {
		t.Fatalf("the re-apply pass's failure was not logged:\n%s", logs())
	}
	n := calls.Load()
	waitFor(t, 10*time.Second, func() bool { return calls.Load() >= n+5 }, "five retries")
	if got := failed(); got != 0 {
		t.Fatalf("logged %d retry failures over five retries failing as the re-apply did, want 0:\n%s", got, logs())
	}
	other.Store(true)
	n = calls.Load()
	waitFor(t, 10*time.Second, func() bool { return calls.Load() >= n+5 }, "five more retries")
	if got := failed(); got != 1 {
		t.Fatalf("logged %d retry failures, want 1 after the message changed:\n%s", got, logs())
	}
	if !strings.Contains(logs(), "too many open files") {
		t.Fatalf("the new message was not logged:\n%s", logs())
	}
}

// A retry that the AddForward asking for it is handed is logged too when
// it fails in a new way, since only a log line has the engine look at the
// forward again; failing that way again is not.
func TestPerProcessLogsANewFailureOfARetryAskedFor(t *testing.T) {
	p := newTestPerProcess(t)
	p.baseBackoff = time.Minute // a retry only when asked for
	var other atomic.Bool
	p.listen = func(network, address string) (net.Listener, error) {
		if other.Load() {
			return nil, errors.New("socket: too many open files")
		}
		return net.Listen(network, address)
	}
	logs := logged(p)
	local, _ := heldPerProcessForward(t, p)
	spec := forwardSpec(local, 80)
	failed := func() int { return strings.Count(logs(), "forward "+spec+" failed: ") }
	if err := p.AddForward(t.Context(), local, 80); err == nil || !strings.Contains(err.Error(), "Address already in use") {
		t.Fatalf("AddForward on a held port = %v", err)
	}
	if got := failed(); got != 0 {
		t.Fatalf("logged %d failures for a retry failing as the re-apply did, want 0:\n%s", got, logs())
	}
	other.Store(true)
	for range 2 {
		if err := p.AddForward(t.Context(), local, 80); err == nil || !strings.Contains(err.Error(), "too many open files") {
			t.Fatalf("AddForward = %v, want the new failure", err)
		}
	}
	if got := failed(); got != 1 {
		t.Fatalf("logged %d failures, want 1 for the new message:\n%s", got, logs())
	}
	if !strings.Contains(logs(), "too many open files") {
		t.Fatalf("the new message was not logged:\n%s", logs())
	}
}

// startRetriedForward adds a forward from a free port to 80 before p
// starts, starts p and returns the port and the forward's state once
// connected.
func startRetriedForward(t *testing.T, p *perProcessFake, local int) ForwardState {
	t.Helper()
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatalf("AddForward before Start: %v", err)
	}
	p.Start()
	waitPerProcessConnected(t, p)
	st, fs := p.ForwardStates()
	if len(fs) != 1 {
		t.Fatalf("ForwardStates = %s, want one forward", forwardStatesString(st, fs))
	}
	return fs[0]
}

// A local port the system refuses for a reason other than its being in
// use, as Windows does with WSAEACCES for a reserved port, is refused too.
func TestPerProcessAnyListenFailureRefusesThePort(t *testing.T) {
	p := newTestPerProcess(t)
	p.baseBackoff = time.Minute
	p.listen = func(network, address string) (net.Listener, error) {
		return nil, errors.New("listen tcp " + address + ": bind: An attempt was made to access a socket in a way forbidden by its access permissions.")
	}
	fs := startRetriedForward(t, p, freePort(t))
	if fs.Applied || !fs.Retrying || !fs.PortRefused || !strings.Contains(fs.Err, "forbidden by its access permissions") {
		t.Fatalf("ForwardState = %+v, want it retrying with its port refused", fs)
	}
}

// The port may be taken between the check and ssh's own bind; ssh then
// says it could not request the forward, and the port is refused.
func TestPerProcessSSHCouldNotRequestTheForwardRefusesThePort(t *testing.T) {
	p := newTestPerProcess(t)
	p.baseBackoff = time.Minute
	local := freePort(t)
	held, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", local))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { held.Close() })
	p.listen = func(network, _ string) (net.Listener, error) {
		return net.Listen(network, "127.0.0.1:0") // the check passes
	}
	fs := startRetriedForward(t, p, local)
	if fs.Applied || !fs.Retrying || !fs.PortRefused || !strings.Contains(fs.Err, "Could not request local forwarding") {
		t.Fatalf("ForwardState = %+v, want ssh's refusal with its port refused", fs)
	}
}

func TestStderrLineCutKeepsRunesWhole(t *testing.T) {
	// The cut at maxStderrLine falls inside a 2-byte and a 3-byte rune.
	for _, line := range []string{
		"x" + strings.Repeat("é", maxStderrLine),
		strings.Repeat("x", 2) + strings.Repeat("€", maxStderrLine),
	} {
		w := newSSHStderr("", "")
		w.Write([]byte(line + "\n"))
		lines := w.Lines()
		if len(lines) != 1 || !utf8.ValidString(lines[0]) || len(lines[0]) > maxStderrLine {
			t.Fatalf("lines = %d, valid %v", len(lines), len(lines) == 1 && utf8.ValidString(lines[0]))
		}
	}
}

func TestPerProcessFatalLineSurvivesLaterChatter(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_AUTH_FAIL=1", "FAKE_SSH_TRAILING=30")
	p.Start()
	waitFor(t, 5*time.Second, func() bool { return p.Status() == StatusAuthFailed }, "auth failed status")
	if got := beforeRetryTime(t, p.LastError()); got != "user@host: Permission denied (publickey)." {
		t.Fatalf("LastError = %q", got)
	}
}

// newSlowRetryPerProcess is a per-process transport that refuses logins
// as slowRetry says.
func newSlowRetryPerProcess(t *testing.T, mode int) slowRetry {
	t.Helper()
	refuse, hold, env := slowRetryEnv(t, mode)
	p := newTestPerProcess(t, env...)
	return slowRetry{tr: p, v: &p.supervision, clock: newSlowClock(&p.supervision), refuse: refuse, hold: hold,
		launches: func() int { return p.linkLaunches(t) }}
}

// After three refused logins in a row the link keeps trying, once every 15
// minutes, until a login succeeds.
func TestPerProcessRetriesARefusedLoginEvery15Minutes(t *testing.T) {
	newSlowRetryPerProcess(t, refusing).retriesEvery15Minutes(t)
}

// Each revive of a link that gave up for now makes one attempt.
func TestPerProcessReviveDuringTheLongWaitTriesOnce(t *testing.T) {
	newSlowRetryPerProcess(t, refusing).revivesTryOnceEach(t)
}

// Revives during the attempt a revive made share it.
func TestPerProcessRevivesShareTheirAttempt(t *testing.T) {
	newSlowRetryPerProcess(t, held).revivesShareAnAttempt(t)
}

// Stop ends the wait of a link that gave up for now.
func TestPerProcessStopEndsTheLongWait(t *testing.T) {
	newSlowRetryPerProcess(t, refusing).stopEndsTheWait(t)
}

// A wait the computer slept through ends once the wall clock has passed it.
func TestPerProcessTheLongWaitEndsWhenTheWallClockPassesIt(t *testing.T) {
	newSlowRetryPerProcess(t, refusing).triesWhenTheWallClockPasses(t)
}

// The check binds 127.0.0.1, exclusively on Windows. A holder on 127.0.0.1
// is seen everywhere. A plain holder on 0.0.0.0 is seen on Linux only: on
// macOS (BSD sockets) and on Windows a bind to 127.0.0.1 succeeds beside it,
// as ssh's own bind does, so the check cannot report it there.
func TestCheckLocalPortReportsAHeldPortRefusedAndAFreeOneFree(t *testing.T) {
	for _, h := range []struct {
		name, network, addr string
		linuxOnly           bool
	}{
		{"127.0.0.1", "tcp", "127.0.0.1:0", false},
		{"0.0.0.0", "tcp4", "0.0.0.0:0", true},
	} {
		t.Run(h.name, func(t *testing.T) {
			if h.linuxOnly && runtime.GOOS != "linux" {
				t.Skipf("a bind to 127.0.0.1 succeeds beside a holder on %s on %s", h.addr, runtime.GOOS)
			}
			p := newPerProcess(Config{})
			holder, err := net.Listen(h.network, h.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Close()
			port := holder.Addr().(*net.TCPAddr).Port
			var refused *portRefusedError
			if err := p.checkLocalPort(port); !errors.As(err, &refused) {
				t.Fatalf("checkLocalPort beside a holder on %s = %v, want a *portRefusedError", h.addr, err)
			}
			holder.Close()
			if err := p.checkLocalPort(port); err != nil {
				t.Fatalf("checkLocalPort on a free port = %v, want nil", err)
			}
		})
	}
}

// The engine holds a loopback forward's port on [::1] itself, as a relay to
// 127.0.0.1, before it asks for the forward, and keeps it while ssh is
// relaunched. The check must not take that relay for another holder.
func TestCheckLocalPortIgnoresAHolderOnTheIPv6Loopback(t *testing.T) {
	// A port free on [::1] may be held on 127.0.0.1 by another test that
	// runs alongside: take one that is free on both but for the holder.
	var relay net.Listener
	port := 0
	for range 20 {
		l, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("no IPv6 loopback: %v", err)
		}
		p := l.Addr().(*net.TCPAddr).Port
		if v4, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p))); err == nil {
			v4.Close()
			relay, port = l, p
			break
		}
		l.Close()
	}
	if relay == nil {
		t.Fatal("no port free on both loopbacks")
	}
	defer relay.Close()
	if err := newPerProcess(Config{}).checkLocalPort(port); err != nil {
		t.Fatalf("checkLocalPort beside a holder on [::1] = %v, want nil", err)
	}
}
