package transport

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"
)

// ipv4App starts an app on 127.0.0.1 alone, as one bound there or to
// 0.0.0.0 on Windows is, that answers as ipv6App does, and returns its
// port.
func ipv4App(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveEcho(t, ln)
	return ln.Addr().(*net.TCPAddr).Port
}

// ipv6App starts an app on [::1] alone, as Node on Windows binds
// "localhost", that answers each line with "echo: " and the line, and
// returns its port. A machine without an IPv6 loopback skips the test.
func ipv6App(t *testing.T) int {
	t.Helper()
	// The port is one free on 127.0.0.1 too, so that nothing else on this
	// machine answers there first, as another program would on the server.
	for range 20 {
		v4, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := v4.Addr().(*net.TCPAddr).Port
		ln, err := net.Listen("tcp", fmt.Sprintf("[::1]:%d", port))
		v4.Close()
		if err != nil {
			probe, err := net.Listen("tcp", "[::1]:0")
			if err != nil {
				t.Skipf("no IPv6 loopback: %v", err)
			}
			probe.Close()
			continue
		}
		serveEcho(t, ln)
		return port
	}
	t.Fatal("no port free on both loopback addresses")
	return 0
}

// serveEcho answers each line on ln's connections with "echo: " and the
// line, until the test ends.
func serveEcho(t *testing.T, ln net.Listener) {
	t.Helper()
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				sc := bufio.NewScanner(c)
				for sc.Scan() {
					fmt.Fprintf(c, "echo: %s\n", sc.Text())
				}
			}()
		}
	}()
}

// wantEcho checks that a line sent to 127.0.0.1:local comes back from an
// ipv6App.
func wantEcho(t *testing.T, local int, msg string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", local), 3*time.Second)
	if err != nil {
		t.Fatalf("dial %d: %v", local, err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(c, "%s\n", msg)
	line, err := bufio.NewReader(c).ReadString('\n')
	if want := "echo: " + msg + "\n"; err != nil || line != want {
		t.Fatalf("through %d: got %q, %v, want %q", local, line, err, want)
	}
}

// wantRefused checks that nothing listens on 127.0.0.1:local.
func wantRefused(t *testing.T, local int) {
	t.Helper()
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", local), time.Second)
	if err == nil {
		c.Close()
		t.Fatalf("port %d still listens", local)
	}
}

// holdPort listens on a free loopback port for the rest of the test and
// returns it.
func holdPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port
}

// relayProcs counts the processes the fake was started as that carry a
// relay's two forwards to remote.
func (f *perProcessFake) relayProcs(t *testing.T, remote int) int {
	t.Helper()
	legs := regexp.MustCompile(fmt.Sprintf(` -N -L 127\.0\.0\.1:\d+:127\.0\.0\.1:%d -L 127\.0\.0\.1:\d+:\[::1\]:%d -- mini$`, remote, remote))
	n := 0
	for _, line := range logLines(t, f.log) {
		if legs.MatchString(line) {
			n++
		}
	}
	return n
}

// The per-process transport to a Windows server relays a forward through
// one ssh with two -L forwards from free loopback ports, to the server's
// 127.0.0.1 and ::1, relaunched with each link; none goes to localhost.
func TestPerProcessWindowsServerForwardIsARelay(t *testing.T) {
	for _, app := range []struct {
		name string
		port func(*testing.T) int
	}{{"::1", ipv6App}, {"127.0.0.1", ipv4App}} {
		remote := app.port(t)
		p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
		p.Start()
		waitPerProcessConnected(t, p)
		local := freePort(t)
		if err := p.AddForward(t.Context(), local, remote); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(readLog(t, p.log), "localhost") || p.relayProcs(t, remote) != 1 {
			t.Fatalf("%s: want one relay's ssh and no localhost in:\n%s", app.name, readLog(t, p.log))
		}
		wantEcho(t, local, "hello")
		if st, fs := p.ForwardStates(); len(fs) != 1 || !fs[0].Applied {
			t.Fatalf("%s: ForwardStates = %s", app.name, forwardStatesString(st, fs))
		}

		p.drop(t, p.linkPid())
		waitFor(t, 5*time.Second, func() bool { return p.relayProcs(t, remote) == 2 }, "the relay's ssh again")
		waitFor(t, 5*time.Second, func() bool {
			st, fs := p.ForwardStates()
			return st == StatusConnected && len(fs) == 1 && fs[0].Applied
		}, "the forward again after the reconnect")
		wantEcho(t, local, "again")

		if err := p.CancelForward(t.Context(), local, remote); err != nil {
			t.Fatal(err)
		}
		wantRefused(t, local)
		p.Stop()
		if n := p.running(); n != 0 {
			t.Fatalf("%s: %d ssh processes after Stop", app.name, n)
		}
	}
}

// While a relay's ssh is down its forward is retried, and says so, as a
// -L's is; the relay listens on, closing what comes, then answers again.
func TestPerProcessRelayIsRetriedWhileItsSSHIsDown(t *testing.T) {
	remote := ipv6App(t)
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	p.baseBackoff = time.Second
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, remote); err != nil {
		t.Fatal(err)
	}
	p.drop(t, p.forwardPid(local, remote))
	waitFor(t, 3*time.Second, func() bool {
		_, fs := p.ForwardStates()
		return len(fs) == 1 && fs[0].Retrying && !fs[0].Applied
	}, "the forward retrying")
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", local), time.Second)
	if err != nil {
		t.Fatalf("the relay stopped listening: %v", err)
	}
	c.SetDeadline(time.Now().Add(3 * time.Second))
	if b, _ := io.ReadAll(c); len(b) != 0 {
		t.Fatalf("got %q while the ssh is down", b)
	}
	c.Close()
	waitFor(t, 5*time.Second, func() bool {
		_, fs := p.ForwardStates()
		return len(fs) == 1 && fs[0].Applied
	}, "the forward again")
	wantEcho(t, local, "back")
}

// A forward added before the link to a Windows server is up is relayed
// once it is.
func TestPerProcessWindowsServerRelaysAForwardAddedBeforeStart(t *testing.T) {
	remote := ipv6App(t)
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, remote); err != nil {
		t.Fatal(err)
	}
	p.Start()
	waitPerProcessConnected(t, p)
	if st, fs := p.ForwardStates(); len(fs) != 1 || !fs[0].Applied {
		t.Fatalf("ForwardStates = %s", forwardStatesString(st, fs))
	}
	wantEcho(t, local, "hello")
}

// The per-process transport to a POSIX server keeps its -L processes,
// byte for byte.
func TestPerProcessPOSIXServerForwardKeepsTheLocalForward(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_9.6")
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, p.log), fmt.Sprintf(" -N -L 127.0.0.1:%d:localhost:80 -- mini", local)) || p.relayProcs(t, 80) != 0 {
		t.Fatalf("want the -L alone in:\n%s", readLog(t, p.log))
	}
}

// Picked ports that come out the same every time fail the launch, rather
// than launch nothing and say it worked.
func TestPerProcessRelayNeedsTwoPorts(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	same := freePort(t)
	p.freePort = func() (int, error) { return same, nil }
	f := &perProcessForward{local: freePort(t), remote: 80, relayed: true}
	defer p.closeRelay(f)
	proc, up, err := p.launchForward(t.Context(), f)
	if err == nil || proc != nil || up != ([2]int{}) {
		t.Fatalf("launchForward = %v, %v, %v; want an error", proc, up, err)
	}
}

// A relay whose port is taken when the link comes up is retried, and says
// its port is refused, as a -L whose bind failed does; once the port is
// free it listens and answers.
func TestPerProcessRelayRetriesATakenPort(t *testing.T) {
	remote := ipv6App(t)
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	local := ln.Addr().(*net.TCPAddr).Port
	if err := p.AddForward(t.Context(), local, remote); err != nil {
		t.Fatal(err)
	}
	p.Start()
	waitPerProcessConnected(t, p)
	if st, fs := p.ForwardStates(); len(fs) != 1 || fs[0].Applied || !fs[0].Retrying || !fs[0].PortRefused {
		t.Fatalf("with the port taken, ForwardStates = %s", forwardStatesString(st, fs))
	}
	ln.Close()
	waitFor(t, 5*time.Second, func() bool {
		_, fs := p.ForwardStates()
		return len(fs) == 1 && fs[0].Applied
	}, "the relay once its port is free")
	wantEcho(t, local, "free")
}
