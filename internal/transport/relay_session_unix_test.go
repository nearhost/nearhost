//go:build unix

// These test the relays of a Session, whose two forwards per route are
// asked of its master with ssh -O forward -L from unix sockets. Windows has
// no ControlMaster; relay_perprocess_test.go tests the per-process
// transport's on every OS.

package transport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// relayLegs are the argv of the master's two forwards for a relay from
// local to remote.
func relayLegs(s *Session, local, remote int) [2]string {
	dir := filepath.Join(s.runDir, "r")
	return [2]string{
		fmt.Sprintf("-O forward -L %s/%d.4:127.0.0.1:%d -- mini", dir, local, remote),
		fmt.Sprintf("-O forward -L %s/%d.6:[::1]:%d -- mini", dir, local, remote),
	}
}

// A Windows server's forward is a relay: nearhost listens on the local
// port itself and goes through two unix-socket forwards of the master, to
// the server's 127.0.0.1 and ::1, so an app on either answers. No forward
// listens on a TCP port, nor goes to localhost.
func TestWindowsServerForwardIsARelay(t *testing.T) {
	for _, app := range []struct {
		name string
		port func(*testing.T) int
	}{{"::1", ipv6App}, {"127.0.0.1", ipv4App}} {
		remote := app.port(t)
		s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
		connected(t, s)
		local := freePort(t)
		if err := s.AddForward(context.Background(), local, remote); err != nil {
			t.Fatal(err)
		}
		l := readLog(t, log)
		for _, leg := range relayLegs(s, local, remote) {
			if !strings.Contains(l, leg) {
				t.Fatalf("%s: no %q in:\n%s", app.name, leg, l)
			}
		}
		if strings.Contains(l, "localhost") || strings.Contains(l, " -D ") {
			t.Fatalf("%s: a forward to localhost, or a -D, in:\n%s", app.name, l)
		}
		if fi, err := os.Stat(filepath.Join(s.runDir, "r")); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: the sockets' folder: %v, %v", app.name, fi, err)
		}
		wantEcho(t, local, "hello")
		if st, fs := s.ForwardStates(); len(fs) != 1 || !fs[0].Applied {
			t.Fatalf("%s: ForwardStates = %s", app.name, forwardStatesString(st, fs))
		}
		if err := s.CancelForward(context.Background(), local, remote); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, local)
		l = readLog(t, log)
		for _, leg := range relayLegs(s, local, remote) {
			if cancel := strings.Replace(leg, "-O forward", "-O cancel", 1); !strings.Contains(l, cancel) {
				t.Fatalf("%s: no %q in:\n%s", app.name, cancel, l)
			}
		}
		if _, err := os.Stat(filepath.Join(s.runDir, "r", fmt.Sprintf("%d.4", local))); !os.IsNotExist(err) {
			t.Fatalf("%s: the socket is left: %v", app.name, err)
		}
		s.Stop()
	}
}

// A POSIX server keeps ssh's -L, byte for byte.
func TestPOSIXServerForwardKeepsTheLocalForward(t *testing.T) {
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_9.6")
	connected(t, s)
	if err := s.AddForward(context.Background(), 8080, 80); err != nil {
		t.Fatal(err)
	}
	l := readLog(t, log)
	if !strings.Contains(l, "-O forward -L 127.0.0.1:8080:localhost:80 -- mini") || strings.Count(l, "-O forward -L") != 1 {
		t.Fatalf("want the one -L in:\n%s", l)
	}
}

// A reconnect makes the relay's forwards again, on the new master, and the
// route answers through them.
func TestWindowsServerRelayWorksAfterReconnect(t *testing.T) {
	remote := ipv6App(t)
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	local := freePort(t)
	if err := s.AddForward(context.Background(), local, remote); err != nil {
		t.Fatal(err)
	}
	connected(t, s)
	leg := relayLegs(s, local, remote)[1]
	waitFor(t, 5*time.Second, func() bool { return strings.Count(readLog(t, log), leg) == 1 }, "the forwards")
	wantEcho(t, local, "first")
	if err := os.Remove(s.SocketPath()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		st, fs := s.ForwardStates()
		return s.Launches() >= 2 && st == StatusConnected && len(fs) == 1 && fs[0].Applied
	}, "the forward again after the reconnect")
	if n := strings.Count(readLog(t, log), leg); n != 2 {
		t.Fatalf("%d forwards to ::1 after a reconnect, want 2", n)
	}
	wantEcho(t, local, "second")
	s.Stop()
	wantRefused(t, local)
}

// A local port that is taken fails the forward as ssh's bind would, and
// cancels the forwards made for it.
func TestWindowsServerRelayReportsATakenPort(t *testing.T) {
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	connected(t, s)
	held := holdPort(t)
	err := s.AddForward(context.Background(), held, 80)
	if err == nil || !strings.Contains(err.Error(), "Address already in use") {
		t.Fatalf("AddForward = %v, want the port in use", err)
	}
	if f := s.Forwards(); len(f) != 0 {
		t.Fatalf("Forwards = %v after a failure", f)
	}
	// Each forward is cancelled before it is made, and again once the
	// relay failed.
	if n := strings.Count(readLog(t, log), "-O cancel -L "); n != 4 {
		t.Fatalf("%d cancels, want 4:\n%s", n, readLog(t, log))
	}
}

// A relay made for a master whose relays have been closed is not kept.
func TestARelayForAClosedMasterIsNotKept(t *testing.T) {
	remote := ipv6App(t)
	s, log := newFakeSession(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	connected(t, s)
	s.closeRelays() // as the master's end does, without fwdMu
	local := freePort(t)
	if err := s.AddForward(context.Background(), local, remote); err == nil {
		t.Fatal("AddForward kept a relay for a closed master")
	}
	wantRefused(t, local)
	// Its forwards are cancelled before their sockets go, so the master
	// keeps none listening at a socket that is gone.
	l := readLog(t, log)
	for _, leg := range relayLegs(s, local, remote) {
		cancel := strings.Replace(leg, "-O forward", "-O cancel", 1)
		if strings.LastIndex(l, cancel) < strings.Index(l, leg) {
			t.Fatalf("no %q after the forward in:\n%s", cancel, l)
		}
	}
}
