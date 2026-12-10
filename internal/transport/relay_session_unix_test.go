//go:build unix

// These test the relays of a Session, whose dynamic forward is asked of
// its master with ssh -O forward -D. Windows has no ControlMaster;
// relay_perprocess_test.go tests the per-process transport's on every OS.

package transport

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A Windows server's forward is a relay: nearhost listens on the local
// port itself and goes through the master's dynamic forward, so an app
// that listens on [::1] alone answers. ssh is asked for no -L.
func TestWindowsServerForwardIsARelay(t *testing.T) {
	remote := ipv6App(t)
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	connected(t, s)
	local := freePort(t)
	if err := s.AddForward(context.Background(), local, remote); err != nil {
		t.Fatal(err)
	}
	l := readLog(t, log)
	if strings.Contains(l, " -L ") || strings.Count(l, "-O forward -D 127.0.0.1:") != 1 {
		t.Fatalf("want one dynamic forward and no -L in:\n%s", l)
	}
	wantEcho(t, local, "hello")
	if st, fs := s.ForwardStates(); len(fs) != 1 || !fs[0].Applied {
		t.Fatalf("ForwardStates = %s", forwardStatesString(st, fs))
	}
	// A second forward shares the dynamic forward.
	other := freePort(t)
	if err := s.AddForward(context.Background(), other, remote); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(readLog(t, log), "-O forward -D "); n != 1 {
		t.Fatalf("%d dynamic forwards for two relays", n)
	}
	wantEcho(t, other, "again")

	if err := s.CancelForward(context.Background(), local, remote); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, local)
	if f := s.Forwards(); len(f) != 1 || f[0] != [2]int{other, remote} {
		t.Fatalf("Forwards = %v", f)
	}
	wantEcho(t, other, "still")
}

// A POSIX server keeps ssh's -L, byte for byte, and gets no dynamic
// forward.
func TestPOSIXServerForwardKeepsTheLocalForward(t *testing.T) {
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_9.6")
	connected(t, s)
	if err := s.AddForward(context.Background(), 8080, 80); err != nil {
		t.Fatal(err)
	}
	l := readLog(t, log)
	if !strings.Contains(l, "-O forward -L 127.0.0.1:8080:localhost:80 -- mini") || strings.Contains(l, " -D ") {
		t.Fatalf("want the -L and no -D in:\n%s", l)
	}
}

// A reconnect makes the dynamic forward again, on the new master, and the
// relay that was there answers through it.
func TestWindowsServerRelayWorksAfterReconnect(t *testing.T) {
	remote := ipv6App(t)
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	local := freePort(t)
	if err := s.AddForward(context.Background(), local, remote); err != nil {
		t.Fatal(err)
	}
	connected(t, s)
	waitFor(t, 5*time.Second, func() bool { return strings.Count(readLog(t, log), "-O forward -D ") == 1 }, "the dynamic forward")
	wantEcho(t, local, "first")
	if err := os.Remove(s.SocketPath()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		st, fs := s.ForwardStates()
		return s.Launches() >= 2 && st == StatusConnected && len(fs) == 1 && fs[0].Applied
	}, "the forward again after the reconnect")
	if n := strings.Count(readLog(t, log), "-O forward -D "); n != 2 {
		t.Fatalf("%d dynamic forwards after a reconnect, want 2", n)
	}
	wantEcho(t, local, "second")
	s.Stop()
	wantRefused(t, local)
}

// The port picked for the dynamic forward can be taken before ssh binds
// it: another is tried once.
func TestDynamicForwardTriesAnotherPortOnce(t *testing.T) {
	remote := ipv6App(t)
	fail := filepath.Join(t.TempDir(), "dfail")
	if err := os.WriteFile(fail, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5", "FAKE_SSH_DFORWARD_FAIL_FILE="+fail)
	connected(t, s)
	local := freePort(t)
	if err := s.AddForward(context.Background(), local, remote); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(readLog(t, log), "-O forward -D "); n != 2 {
		t.Fatalf("%d dynamic forwards, want 2", n)
	}
	wantEcho(t, local, "hi")

	// Twice taken, the forward fails, and is not kept.
	s2, _ := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5", "FAKE_SSH_DFORWARD_FAIL_FILE="+fail)
	if err := os.WriteFile(fail, []byte("1\n2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	connected(t, s2)
	other := freePort(t)
	if err := s2.AddForward(context.Background(), other, remote); err == nil || !strings.Contains(err.Error(), "Port forwarding failed") {
		t.Fatalf("AddForward = %v, want the dynamic forward's failure", err)
	}
	if f := s2.Forwards(); len(f) != 0 {
		t.Fatalf("Forwards = %v after a failure", f)
	}
	wantRefused(t, other)
}

// A local port that is taken fails the forward as ssh's bind would.
func TestWindowsServerRelayReportsATakenPort(t *testing.T) {
	s, _ := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	connected(t, s)
	held := holdPort(t)
	err := s.AddForward(context.Background(), held, 80)
	if err == nil || !strings.Contains(err.Error(), "Address already in use") {
		t.Fatalf("AddForward = %v, want the port in use", err)
	}
	if f := s.Forwards(); len(f) != 0 {
		t.Fatalf("Forwards = %v after a failure", f)
	}
}
