//go:build unix

// Session is the ControlMaster transport, which Windows does not have:
// transport.New always gives the per-process one there, so these tests of
// Session, its control socket and its -O commands run on Unix only.
// perprocess_test.go tests the per-process transport on every OS.

package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// newFakeSession returns a Session wired to the fake ssh.
func newFakeSession(t *testing.T, env ...string) (*Session, string) {
	t.Helper()
	ssh := testutil.FakeSSH(t)
	logPath := filepath.Join(t.TempDir(), "ssh.log")
	s := NewSession("mini", "mini", shortDir(t))
	s.SSHPath = ssh
	s.Env = append([]string{"FAKE_SSH_LOG=" + logPath}, env...)
	s.pollInterval = 20 * time.Millisecond
	s.connectTimeout = 2 * time.Second
	s.baseBackoff = 10 * time.Millisecond
	s.maxBackoff = 50 * time.Millisecond
	t.Cleanup(s.Stop)
	return s, logPath
}

// shortDir is a run directory whose path leaves room for a control socket.
// t.TempDir carries the test's name and is too long for one on macOS.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "nh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestCheckSucceedsAndUsesBatchMode(t *testing.T) {
	s, logPath := newFakeSession(t)
	if err := s.Check(context.Background()); err != nil {
		t.Fatalf("Check: %v", err)
	}
	log := readLog(t, logPath)
	if !strings.Contains(log, "-o BatchMode=yes") || !strings.HasSuffix(strings.TrimSpace(log), "mini exit") {
		t.Fatalf("unexpected ssh invocation: %q", log)
	}
}

func TestCheckReturnsStderrOnFailure(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1")
	err := s.Check(context.Background())
	var ce *CheckError
	if !errors.As(err, &ce) || !strings.Contains(ce.Stderr, "Permission denied") {
		t.Fatalf("expected CheckError with stderr, got %v", err)
	}
}

func TestStartConnectsAndStopExitsMaster(t *testing.T) {
	s, logPath := newFakeSession(t)
	s.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.WaitConnected(ctx); err != nil {
		t.Fatalf("WaitConnected: %v (last error %q)", err, s.LastError())
	}
	if s.Status() != StatusConnected {
		t.Fatalf("status = %s", s.Status())
	}
	if !strings.Contains(readLog(t, logPath), "-N -M -S "+s.SocketPath()) {
		t.Fatalf("master not launched with control socket: %q", readLog(t, logPath))
	}
	s.Stop()
	if s.Status() != StatusDisconnected {
		t.Fatalf("status after stop = %s", s.Status())
	}
	if !strings.Contains(readLog(t, logPath), "-O exit") {
		t.Fatal("expected -O exit on stop")
	}
}

func TestSupervisorReconnectsAfterMasterExit(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_FLAKY_ONCE=0.3")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Launches() >= 2 && s.Status() == StatusConnected }, "reconnect")
}

func TestSupervisorStopsAfterRepeatedAuthFailures(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	if s.Launches() != 3 {
		t.Fatalf("expected 3 launches, got %d", s.Launches())
	}
	if !strings.Contains(s.LastError(), "Permission denied") {
		t.Fatalf("LastError = %q", s.LastError())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.WaitConnected(ctx); err == nil || !strings.Contains(err.Error(), "Permission denied") {
		t.Fatalf("WaitConnected should surface the auth error, got %v", err)
	}
}

func TestMasterErrorIsItsLastLinesNotItsWholeLog(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1", "FAKE_SSH_FLOOD=10000")
	s.Start()
	waitFor(t, 20*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	msg := beforeRetryTime(t, s.LastError())
	if !strings.Contains(msg, "Permission denied") {
		t.Fatalf("LastError = %q, want the last line", msg)
	}
	if n := strings.Count(msg, "\n") + 1; n > stderrLines {
		t.Fatalf("LastError has %d lines, want at most %d", n, stderrLines)
	}
	if strings.Contains(msg, "channel 1:") || !strings.HasSuffix(msg, "Permission denied (publickey).") {
		t.Fatalf("LastError = %q, want the Permission denied line", msg)
	}
}

func TestFatalLineSurvivesLaterChatter(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1", "FAKE_SSH_TRAILING=30")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	if got := beforeRetryTime(t, s.LastError()); got != "user@host: Permission denied (publickey)." {
		t.Fatalf("LastError = %q", got)
	}
}

func TestFatalLineBeforeConnectingIsForgotten(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_FLAKY_ONCE=0.3", "FAKE_SSH_EARLY_LINE=debug1: Permission denied (keyboard-interactive), trying next")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Launches() >= 2 && s.Status() == StatusConnected }, "reconnect")
}

// exitMessageOf waits until s has noted why its master exited, as a failed
// attempt, and returns the message. LastError alone does not tell: from the
// moment a connected master is reaped it is the "ssh exited" of dropped,
// until the master's stderr has been read.
func exitMessageOf(t *testing.T, s *Session) string {
	t.Helper()
	var h Health
	waitFor(t, 5*time.Second, func() bool {
		h = s.Health()
		return h.Failures > 0
	}, "an exit message")
	return h.LastError
}

func TestRefusedChannelWithServerErrorIsNotAnAuthFailure(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_FLAKY_ONCE=0.3", "FAKE_SSH_LATE_LINE=channel 3: open failed: connect failed: Permission denied")
	s.baseBackoff, s.maxBackoff = 3*time.Second, 3*time.Second
	s.Start()
	if got := exitMessageOf(t, s); !strings.Contains(got, "Broken pipe") {
		t.Fatalf("LastError = %q, want the reason the master exited, not the refused channel", got)
	}
}

func TestHostKeyMessageNamesTheOffendingKey(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_HOSTKEY_FAIL=1")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	want := "Host key verification failed.\nOffending ECDSA key in /home/u/.ssh/known_hosts:3."
	if got := beforeRetryTime(t, s.LastError()); got != want {
		t.Fatalf("LastError = %q, want %q", got, want)
	}
}

func TestMasterWithOnlyRefusedChannelsExitsPlainly(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_FLAKY_ONCE=0.2", "FAKE_SSH_EXIT_FLOOD=50")
	s.baseBackoff, s.maxBackoff = 3*time.Second, 3*time.Second
	s.Start()
	if got := exitMessageOf(t, s); got != "ssh exited" {
		t.Fatalf("LastError = %q, want \"ssh exited\"", got)
	}
}

func TestHostKeyFailureIsFatal(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_HOSTKEY_FAIL=1")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	if s.Launches() != 3 || !strings.Contains(s.LastError(), "Host key verification failed") {
		t.Fatalf("launches=%d lastErr=%q", s.Launches(), s.LastError())
	}
}

func TestStopIsIdempotentBeforeStart(t *testing.T) {
	s, _ := newFakeSession(t)
	s.Stop()
	s.Stop()
	if s.Status() != StatusDisconnected {
		t.Fatalf("status = %s", s.Status())
	}
}

func TestStartThenImmediateStopDoesNotPanic(t *testing.T) {
	for i := 0; i < 20; i++ {
		s, _ := newFakeSession(t)
		s.Start()
		s.Stop()
		if s.Status() != StatusDisconnected {
			t.Fatalf("iteration %d: status = %s", i, s.Status())
		}
		s.Stop()
	}
}

func TestStartStopStartAgain(t *testing.T) {
	s, _ := newFakeSession(t)
	s.Start()
	s.Stop()
	s.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.WaitConnected(ctx); err != nil {
		t.Fatalf("WaitConnected after restart: %v", err)
	}
}

func TestConnectTimeoutKillsStuckMasterAndRetries(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_HANG=1")
	s.connectTimeout = 150 * time.Millisecond
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Launches() >= 2 }, "second launch after connect timeout")
	if s.Status() == StatusConnected {
		t.Fatalf("status = %s", s.Status())
	}
}

func TestStartDuringStopWaitsForOldSupervisor(t *testing.T) {
	s, _ := newFakeSession(t)
	var mu sync.Mutex
	var events []string
	s.Logf = func(format string, args ...any) {
		mu.Lock()
		events = append(events, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	s.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	// Start as soon as Stop has detached the running supervisor.
	waitFor(t, 2*time.Second, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.cancel == nil
	}, "stop to begin")
	s.Start()
	<-stopped
	if err := s.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	s.Stop()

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

func TestStartAfterSupervisorGaveUpRestarts(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	if s.Launches() != 3 {
		t.Fatalf("launches = %d, want 3", s.Launches())
	}
	// Status and error stay visible until the next Start.
	time.Sleep(50 * time.Millisecond)
	if s.Status() != StatusAuthFailed || !strings.Contains(s.LastError(), "Permission denied") {
		t.Fatalf("status=%s err=%q", s.Status(), s.LastError())
	}
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Launches() > 3 }, "launches to grow after restart")
}

func TestStopAfterSupervisorGaveUpReportsDisconnected(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	s.Stop()
	if s.Status() != StatusDisconnected {
		t.Fatalf("status after stop = %s", s.Status())
	}
}

func TestOrphanedLiveSocketIsReplacedByOwnMaster(t *testing.T) {
	s, logPath := newFakeSession(t)
	// A live socket left behind by a crashed run.
	if err := os.WriteFile(s.SocketPath(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := s.WaitConnected(ctx); err != nil {
		t.Fatal(err)
	}
	log := readLog(t, logPath)
	exitAt := strings.Index(log, "-O exit")
	masterAt := strings.Index(log, "-N -M -S "+s.SocketPath())
	if exitAt < 0 || masterAt < 0 || exitAt > masterAt {
		t.Fatalf("orphan must be told to exit before the new master launches: %q", log)
	}
	if s.Launches() != 1 {
		t.Fatalf("launches = %d", s.Launches())
	}
	// Death of the supervised master is noticed.
	os.Remove(s.SocketPath())
	waitFor(t, 5*time.Second, func() bool { return s.Launches() >= 2 && s.Status() == StatusConnected }, "reconnect after master death")
}

// Refusals count since the last connect, whatever fails between them.
func TestRefusalsCountAcrossOtherFailures(t *testing.T) {
	newSlowRetrySession(t, alternating).refusalsCountAcrossOtherFailures(t)
}

func TestStartRetriesWhenSSHCannotBeLaunched(t *testing.T) {
	s, _ := newFakeSession(t)
	fake := s.SSHPath
	s.SSHPath = filepath.Join(t.TempDir(), "ssh")
	s.baseBackoff = 150 * time.Millisecond
	s.maxBackoff = 300 * time.Millisecond
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusReconnecting || s.Status() == StatusAuthFailed }, "first launch failure")
	if s.Status() == StatusAuthFailed {
		t.Fatalf("one launch failure ended supervision: %q", s.LastError())
	}
	if !strings.Contains(s.LastError(), "start ssh") {
		t.Fatalf("LastError = %q", s.LastError())
	}
	if err := os.Symlink(fake, s.SSHPath); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.WaitConnected(ctx); err != nil {
		t.Fatalf("WaitConnected after ssh became launchable: %v", err)
	}
}

func TestStartGivesUpWhenSSHNeverLaunches(t *testing.T) {
	s, _ := newFakeSession(t)
	s.SSHPath = filepath.Join(t.TempDir(), "ssh")
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "terminal status")
	if s.Launches() != 0 || !strings.Contains(s.LastError(), "start ssh") {
		t.Fatalf("launches=%d lastErr=%q", s.Launches(), s.LastError())
	}
}

func TestSocketPathStaysInsideRunDir(t *testing.T) {
	dir := "/tmp/nh-run" // only named, never created
	if got := NewSession("mini", "mini", dir).SocketPath(); got != filepath.Join(dir, "mini.sock") {
		t.Fatalf("plain name should be kept: %q", got)
	}
	paths := map[string]string{}
	for _, name := range []string{"../escape", "a/b", "a_b", "pct%h", "..", ""} {
		p := NewSession(name, "mini", dir).SocketPath()
		if filepath.Dir(p) != dir {
			t.Errorf("name %q: socket %q is outside %q", name, p, dir)
		}
		if strings.Contains(filepath.Base(p), "%") {
			t.Errorf("name %q: socket file name %q is not safe to pass to ssh -S", name, filepath.Base(p))
		}
		if other, dup := paths[p]; dup {
			t.Errorf("names %q and %q share socket %q", other, name, p)
		}
		paths[p] = name
	}
}

// The user's ssh_config applies to every ssh nearhost runs. These pin the
// options that keep it from changing what each invocation does; an option on
// the command line wins over the configuration files.
func TestCheckIsNotDivertedByUserConfig(t *testing.T) {
	s, logPath := newFakeSession(t)
	if err := s.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := "-o BatchMode=yes -o ConnectTimeout=10 -o RemoteCommand=none -o ClearAllForwardings=yes -o ControlMaster=no -o ControlPath=none -- mini exit"
	if got := logLines(t, logPath); len(got) != 1 || got[0] != want {
		t.Fatalf("check ran\n  %q\nwant\n  %q", got, want)
	}
}

func TestMasterIsNotDivertedByUserConfig(t *testing.T) {
	s, logPath := newFakeSession(t)
	connected(t, s)
	want := "-N -M -S " + s.SocketPath() +
		" -o BatchMode=yes -o ExitOnForwardFailure=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=3" +
		" -o ControlPersist=no -o ClearAllForwardings=yes -o RemoteCommand=none -- mini"
	var masters []string
	for _, l := range logLines(t, logPath) {
		if strings.HasPrefix(l, "-N -M ") {
			masters = append(masters, l)
		}
	}
	if len(masters) != 1 || masters[0] != want {
		t.Fatalf("master ran\n  %q\nwant\n  %q", masters, want)
	}
}

func TestSFTPIsNotDivertedByUserConfig(t *testing.T) {
	s, logPath := newFakeSession(t)
	connected(t, s)
	if f, err := s.OpenSFTP(t.Context()); err == nil {
		f.Close()
	}
	want := "-S " + s.SocketPath() + " -o BatchMode=yes -o RemoteCommand=none -o ClearAllForwardings=yes -o ControlMaster=no -s -- mini sftp"
	var got []string
	for _, l := range logLines(t, logPath) {
		if strings.HasSuffix(l, " sftp") {
			got = append(got, l)
		}
	}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("sftp ran\n  %q\nwant\n  %q", got, want)
	}
}

// ClearAllForwardings on the master must not reach the forwards nearhost
// asks for: those go to the running master over its control socket, and a
// control command that carried the option would drop its own -L. A control
// command must not read the user's configuration either: a mux client sends
// the LocalForward and RemoteForward entries listed for the host to the
// master along with the forward it was asked for.
func TestControlCommandsCarryNoOptions(t *testing.T) {
	s, logPath := newFakeSession(t)
	connected(t, s)
	if err := s.AddForward(context.Background(), 5000, 80); err != nil {
		t.Fatal(err)
	}
	if err := s.CancelForward(context.Background(), 5000, 80); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	sock := s.SocketPath()
	seen := map[string]bool{}
	for _, l := range logLines(t, logPath) {
		if !strings.Contains(l, " -O ") {
			if strings.Contains(l, "-L ") {
				t.Errorf("a forward was given outside a control command: %q", l)
			}
			continue
		}
		seen[l] = true
		if !strings.HasPrefix(l, "-F /dev/null -S "+sock+" -O ") {
			t.Errorf("control command reads the user's configuration: %q", l)
		}
		if strings.Contains(l, " -o ") {
			t.Errorf("control command carries options: %q", l)
		}
	}
	for _, want := range []string{
		"-F /dev/null -S " + sock + " -O check -- mini",
		"-F /dev/null -S " + sock + " -O forward -L 127.0.0.1:5000:localhost:80 -- mini",
		"-F /dev/null -S " + sock + " -O cancel -L 127.0.0.1:5000:localhost:80 -- mini",
		"-F /dev/null -S " + sock + " -O exit -- mini",
	} {
		if !seen[want] {
			t.Errorf("control command %q was not run; got %v", want, seen)
		}
	}
}

// OpenSSH binds a control socket at its path plus a 17-byte temporary suffix,
// and a socket address holds 104 bytes on macOS including the final NUL. So a
// socket path may be at most 86 bytes long.
func TestSocketPathOfALongNameFallsBackToTheHashedName(t *testing.T) {
	dir := "/tmp/nh-run"
	// "/tmp/nh-run/" is 12 bytes and ".sock" 5: a 69-byte name gives 86.
	fits, tooLong := strings.Repeat("a", 69), strings.Repeat("a", 70)
	s := NewSession(fits, "mini", dir)
	if got := s.SocketPath(); got != filepath.Join(dir, fits+".sock") || len(got) != 86 {
		t.Fatalf("a name that still fits must be kept: %q (%d bytes)", got, len(got))
	}
	if err := s.Preflight(); err != nil {
		t.Fatalf("Preflight for a path of 86 bytes: %v", err)
	}

	s = NewSession(tooLong, "mini", dir)
	got := s.SocketPath()
	if filepath.Dir(got) != dir || !strings.HasPrefix(filepath.Base(got), "h-") || len(filepath.Base(got)) != len("h-0123456789abcdef.sock") {
		t.Fatalf("a name that does not fit must become the hashed name, got %q", got)
	}
	if len(got)+17 >= 104 {
		t.Fatalf("hashed socket path %q (%d bytes) does not fit either", got, len(got))
	}
	if err := s.Preflight(); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if again := NewSession(tooLong, "other-host", dir).SocketPath(); again != got {
		t.Fatalf("the socket of one name changed: %q then %q", got, again)
	}
	if other := NewSession(tooLong+"b", "mini", dir).SocketPath(); other == got {
		t.Fatalf("two long names share the socket %q", got)
	}
}

func TestPreflightRefusesALongRunDir(t *testing.T) {
	s, logPath := newFakeSession(t)
	long := filepath.Join(shortDir(t), strings.Repeat("d", 70))
	s.runDir = long
	s.connectTimeout = time.Minute // a wait for ssh would outlast the test

	err := s.Preflight()
	if err == nil {
		t.Fatalf("Preflight accepted %q", s.SocketPath())
	}
	for _, want := range []string{s.SocketPath(), "86 bytes", "XDG_CONFIG_HOME"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	s.Start()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	begin := time.Now()
	werr := s.WaitConnected(ctx)
	if werr == nil || !strings.Contains(werr.Error(), "XDG_CONFIG_HOME") {
		t.Fatalf("WaitConnected = %v, want the socket path error", werr)
	}
	if took := time.Since(begin); took > 2*time.Second {
		t.Fatalf("the failure took %s", took)
	}
	if h := s.Health(); h.Problem == nil || h.Problem.Code != report.SSHSocketPathTooLong || h.Problem.Title != h.LastError {
		t.Fatalf("Health = %+v, want the socket path problem titled with its last error", h)
	}
	if log := readLog(t, logPath); log != "" {
		t.Fatalf("ssh was run although its socket path cannot work:\n%s", log)
	}
	if s.Launches() != 0 {
		t.Fatalf("launches = %d", s.Launches())
	}
	if _, err := os.Stat(long); err == nil {
		t.Fatal("the unusable run directory was created")
	}
	// Stop and a second Start behave as after any start that gave up.
	s.Stop()
	if s.Status() != StatusDisconnected {
		t.Fatalf("status after Stop = %s", s.Status())
	}
	s.Start()
	if s.Status() != StatusAuthFailed || readLog(t, logPath) != "" {
		t.Fatalf("second Start: status %s, log %q", s.Status(), readLog(t, logPath))
	}
}

// A long name is replaced by "h-" and 16 hex digits. A server that is itself
// named like that must not get the socket of the long name it stands for.
func TestSocketPathOfANameThatLooksHashedIsNotALongNamesSocket(t *testing.T) {
	dir := "/tmp/nh-run"
	long := strings.Repeat("a", 70)
	hashed := strings.TrimSuffix(filepath.Base(NewSession(long, "mini", dir).SocketPath()), ".sock")
	for _, literal := range []string{hashed, strings.ToUpper(hashed)} {
		got := NewSession(literal, "mini", dir).SocketPath()
		if strings.EqualFold(got, filepath.Join(dir, hashed+".sock")) {
			t.Errorf("the server named %q shares the socket %q with the long name", literal, got)
		}
		if filepath.Dir(got) != dir || NewSession(literal, "other-host", dir).SocketPath() != got {
			t.Errorf("socket of %q: %q", literal, got)
		}
	}
	// Only the exact hashed form is replaced.
	for _, plain := range []string{"h-mini", "h-0123456789abcdeg", "h-0123456789abcde", "h-0123456789abcdef0"} {
		if got := NewSession(plain, "mini", dir).SocketPath(); got != filepath.Join(dir, plain+".sock") {
			t.Errorf("the plain name %q was not kept: %q", plain, got)
		}
	}
}

// A session that gives up for now says how many attempts failed and when it
// tries again.
func TestHealthCountsFailuresUntilGivingUp(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1")
	before := time.Now()
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "auth failed status")
	h := s.Health()
	if h.Failures != 3 || h.NextAttempt.Before(before.Add(authRetryEvery)) || h.NextAttempt.After(time.Now().Add(authRetryEvery)) ||
		!strings.Contains(h.LastError, "Permission denied") {
		t.Errorf("health %+v", h)
	}
	s.Stop()
	s.Start() // a fresh start counts afresh, and makes one attempt as logins were refused
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusAuthFailed && s.Health().Failures == 1 }, "auth failed again")
}

// A session that is reconnecting says when it tries next; connecting
// clears the count.
func TestHealthSaysWhenTheNextAttemptIs(t *testing.T) {
	s, _ := newFakeSession(t)
	fake := s.SSHPath
	s.SSHPath = filepath.Join(t.TempDir(), "ssh")
	s.baseBackoff = 300 * time.Millisecond
	s.maxBackoff = 300 * time.Millisecond
	before := time.Now()
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusReconnecting }, "a failed launch")
	h := s.Health()
	if h.Failures != 1 || h.NextAttempt.Before(before.Add(300*time.Millisecond)) || h.NextAttempt.After(time.Now().Add(300*time.Millisecond)) {
		t.Errorf("health %+v", h)
	}
	if err := os.Symlink(fake, s.SSHPath); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusConnected }, "connected")
	if h := s.Health(); h.Failures != 0 || !h.NextAttempt.IsZero() {
		t.Errorf("health once connected %+v", h)
	}
}

// TestNewGivesASessionAsConfigured checks that New builds today's Session with
// the configuration applied.
func TestNewGivesASessionAsConfigured(t *testing.T) {
	t.Setenv("NEARHOST_TRANSPORT", "")
	dir := t.TempDir()
	tr := New(Config{Name: "mini", Host: "mini.lan", RunDir: dir, SSHPath: "/x/ssh", Env: []string{"A=1"}, Foreground: true})
	s, ok := tr.(*Session)
	if !ok {
		t.Fatalf("New returned %T, want *Session", tr)
	}
	if s.Host() != "mini.lan" || tr.Host() != "mini.lan" {
		t.Errorf("Host() = %q", s.Host())
	}
	if s.SSHPath != "/x/ssh" {
		t.Errorf("SSHPath = %q", s.SSHPath)
	}
	if len(s.Env) != 1 || s.Env[0] != "A=1" {
		t.Errorf("Env = %v", s.Env)
	}
	if !s.Foreground {
		t.Error("Foreground = false")
	}
	if filepath.Dir(s.SocketPath()) != dir {
		t.Errorf("SocketPath = %q, want it inside %q", s.SocketPath(), dir)
	}

	d := New(Config{Name: "mini", Host: "mini.lan", RunDir: dir}).(*Session)
	if d.SSHPath != "" {
		t.Errorf("default SSHPath = %q, want \"\" (the ssh on PATH)", d.SSHPath)
	}
	d.Logf("ignored %d", 1) // a nil Config.Logf must not panic
}

func TestIsMasterSocketName(t *testing.T) {
	for stem, want := range map[string]bool{
		"mini":                true,
		"h-0123456789abcdef":  true,
		"H-0123456789ABCDEF":  true, // a hash, as a case-blind file system may show it
		".":                   true, // "..sock" is the socket of a server named "."
		"agent-0123456789ab":  false,
		"agent-0123456789AB":  true, // not a name internal/cli gives an agent socket
		"agent-0123456789abc": true,
		"agent":               true,
		"":                    false,
		"a b":                 false,
		"h-0123456789abcdeg":  true, // plain, not a hash
	} {
		if got := isMasterSocketName(stem); got != want {
			t.Errorf("isMasterSocketName(%q) = %v, want %v", stem, got, want)
		}
	}
}

func TestEndStaleMastersTouchesOnlySocketsWithAMasterName(t *testing.T) {
	ssh := testutil.FakeSSH(t)
	logPath := filepath.Join(t.TempDir(), "ssh.log")
	dir := shortDir(t)
	listen := func(path string) {
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		t.Cleanup(func() { ln.Close() })
	}
	// A live socket outside the run directory, for a link in it to point at.
	elsewhere := filepath.Join(shortDir(t), "x.sock")
	listen(elsewhere)
	link := filepath.Join(dir, "x.sock")
	if err := os.Symlink(elsewhere, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "y.sock")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(dir, "agent-0123456789ab.sock")
	listen(agent)
	dots := filepath.Join(dir, "..sock")
	listen(dots)
	upper := filepath.Join(dir, "H-0123456789ABCDEF.sock")
	listen(upper)

	errs := EndStaleMasters(context.Background(), dir, ssh, []string{"FAKE_SSH_LOG=" + logPath})
	if len(errs) != 0 {
		t.Fatalf("EndStaleMasters: %v", errs)
	}
	log := readLog(t, logPath)
	for _, path := range []string{dots, upper} {
		if !strings.Contains(log, "-S "+path+" -O exit") {
			t.Errorf("the master at %s was not asked to exit; ssh log:\n%s", path, log)
		}
	}
	for _, path := range []string{link, file, agent, elsewhere} {
		if strings.Contains(log, path) {
			t.Errorf("ssh was run on %s; ssh log:\n%s", path, log)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("%s is gone: %v", path, err)
		}
	}
}

func TestLeftMasterErrorQuotesThePathForTheShell(t *testing.T) {
	got := leftMasterError("/home/o'neil/run/a.sock", "did not end when asked").Error()
	want := `An ssh connection left by an earlier Nearhost did not end when asked (/home/o'neil/run/a.sock). ` +
		`End it with: pkill -f 'ssh -N -M -S /home/o'\''neil/run/a\.sock'. ` +
		`Nearhost removes the socket the next time it starts.`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

// A ProxyCommand child that holds the master's stderr open must not keep
// Stop waiting once the master has ended.
func TestSessionStopDoesNotWaitOnAChildHoldingStderr(t *testing.T) {
	hold := filepath.Join(t.TempDir(), "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Last in, so it runs first: the holder ends once the file is gone.
	defer os.Remove(hold)
	s, _ := newFakeSession(t, "FAKE_SSH_STDERR_HOLDER="+hold)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusConnected }, "connected")
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(procWaitDelay + 2*time.Second):
		t.Fatal("Stop waited on the child that holds the master's stderr")
	}
}

// newSlowRetrySession is a session that refuses logins as slowRetry says.
func newSlowRetrySession(t *testing.T, mode int) slowRetry {
	t.Helper()
	refuse, hold, env := slowRetryEnv(t, mode)
	s, _ := newFakeSession(t, env...)
	return slowRetry{tr: s, v: &s.supervision, clock: newSlowClock(&s.supervision), refuse: refuse, hold: hold, launches: s.Launches}
}

// After three refused logins in a row the session keeps trying, once every
// 15 minutes, until a login succeeds.
func TestSupervisorRetriesARefusedLoginEvery15Minutes(t *testing.T) {
	newSlowRetrySession(t, refusing).retriesEvery15Minutes(t)
}

// Each revive of a session that gave up for now makes one attempt.
func TestReviveDuringTheLongWaitTriesOnce(t *testing.T) {
	newSlowRetrySession(t, refusing).revivesTryOnceEach(t)
}

// Revives during the attempt a revive made share it.
func TestRevivesShareTheirAttempt(t *testing.T) {
	newSlowRetrySession(t, held).revivesShareAnAttempt(t)
}

// Stop ends the wait of a session that gave up for now.
func TestStopEndsTheLongWait(t *testing.T) {
	newSlowRetrySession(t, refusing).stopEndsTheWait(t)
}

// A wait the computer slept through ends once the wall clock has passed it.
func TestTheLongWaitEndsWhenTheWallClockPassesIt(t *testing.T) {
	newSlowRetrySession(t, refusing).triesWhenTheWallClockPasses(t)
}

// startedWith starts a session on the fake ssh with the given `ssh -G` output
// and returns the log of ssh's arguments once the master has connected.
func startedWith(t *testing.T, env ...string) string {
	t.Helper()
	s, logPath := newFakeSession(t, env...)
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusConnected }, "connected")
	return readLog(t, logPath)
}

// A host whose configuration lists ForkAfterAuthentication gets the option on
// the master's command line, which wins over the file: ssh would fork the
// master away from the supervisor otherwise. Setting it to no does no harm.
func TestMasterTurnsForkAfterAuthenticationOff(t *testing.T) {
	for _, value := range []string{"yes", "no"} {
		log := startedWith(t, "FAKE_SSH_G_CONFIG=forkafterauthentication "+value)
		if !strings.Contains(log, "-o ForkAfterAuthentication=no") {
			t.Fatalf("value %s: master args lack the override: %q", value, log)
		}
	}
}

// Without the key in `ssh -G`, which an ssh that predates the option shows,
// the master starts as before, and so it does when `ssh -G` fails.
func TestMasterLeavesForkAfterAuthenticationAlone(t *testing.T) {
	for _, env := range [][]string{nil, {"FAKE_SSH_G_FAIL=unknown option -- G"}} {
		if log := startedWith(t, env...); strings.Contains(log, "ForkAfterAuthentication") {
			t.Fatalf("env %v: master args have the override: %q", env, log)
		}
	}
}

// A master whose ProxyCommand child holds its stderr is noticed gone as
// soon as it is reaped, not once the child lets go, and its forwards stop
// counting as applied then.
func TestSessionDropIsNoticedWhileAChildHoldsStderr(t *testing.T) {
	s, _ := newFakeSession(t, stderrHolder(t))
	notified, notify := counter()
	s.Notify = notify
	s.Start()
	waitFor(t, 5*time.Second, func() bool { return s.Status() == StatusConnected }, "connected")
	if err := s.AddForward(t.Context(), freePort(t), 80); err != nil {
		t.Fatal(err)
	}
	n0 := notified.Load()
	start := time.Now()
	if err := os.Remove(s.SocketPath()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, noticeBound, func() bool {
		st, states := s.ForwardStates()
		return st != StatusConnected && len(states) == 1 && !states[0].Applied
	}, "the drop to be noticed")
	waitNotified(t, notified, n0, "the drop")
	t.Logf("noticed after %s", time.Since(start).Round(time.Millisecond))
	s.Stop()
	waitNoStderrReaders(t)
}

// A refused login is told from the line ssh writes as it exits, which is
// still read while a child holds the pipe.
func TestSessionRefusedLoginIsClassifiedWhileAChildHoldsStderr(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_AUTH_FAIL=1", stderrHolder(t))
	s.Start()
	waitFor(t, 10*time.Second, func() bool { return s.Status() == StatusAuthFailed }, "the refused logins to count")
	if !strings.Contains(s.LastError(), "Permission denied") {
		t.Errorf("LastError = %q", s.LastError())
	}
	s.Stop()
	waitNoStderrReaders(t)
}

// The connectivity check runs `exit`, which a Windows shell runs as well as
// a POSIX one; `true` is not a command there.
func TestCheckArgsRunsExit(t *testing.T) {
	args := checkArgs("mini")
	if last := args[len(args)-1]; last != "exit" {
		t.Errorf("the check runs %q, want exit", last)
	}
}
