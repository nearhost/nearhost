package transport

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// ipv6App starts an app on [::1] alone, as Node on Windows binds
// "localhost", that answers each line with "echo: " and the line, and
// returns its port. A machine without an IPv6 loopback skips the test.
func ipv6App(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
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
	return ln.Addr().(*net.TCPAddr).Port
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

// dynamicForwards counts the processes the fake was started as that carry
// a dynamic forward.
func (f *perProcessFake) dynamicForwards(t *testing.T) int {
	t.Helper()
	n := 0
	for _, line := range logLines(t, f.log) {
		if strings.Contains(" "+line+" ", " -N -D 127.0.0.1:") {
			n++
		}
	}
	return n
}

// The per-process transport to a Windows server relays its forwards
// through one more ssh, its dynamic forward, made again with each link;
// ssh is asked for no -L.
func TestPerProcessWindowsServerForwardIsARelay(t *testing.T) {
	remote := ipv6App(t)
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_for_Windows_9.5")
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, remote); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readLog(t, p.log), " -L ") || p.dynamicForwards(t) != 1 {
		t.Fatalf("want one dynamic forward and no -L in:\n%s", readLog(t, p.log))
	}
	wantEcho(t, local, "hello")
	if st, fs := p.ForwardStates(); len(fs) != 1 || !fs[0].Applied {
		t.Fatalf("ForwardStates = %s", forwardStatesString(st, fs))
	}

	p.drop(t, p.linkPid())
	waitFor(t, 5*time.Second, func() bool { return p.dynamicForwards(t) == 2 }, "the dynamic forward again")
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
		t.Fatalf("%d ssh processes after Stop", n)
	}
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
	if strings.Contains(readLog(t, p.log), " -L ") {
		t.Fatalf("a -L in:\n%s", readLog(t, p.log))
	}
}

// The per-process transport to a POSIX server keeps its -L processes, and
// makes no dynamic forward.
func TestPerProcessPOSIXServerForwardKeepsTheLocalForward(t *testing.T) {
	p := newTestPerProcess(t, "FAKE_SSH_SOFTWARE=OpenSSH_9.6")
	p.Start()
	waitPerProcessConnected(t, p)
	local := freePort(t)
	if err := p.AddForward(t.Context(), local, 80); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, p.log), fmt.Sprintf(" -N -L 127.0.0.1:%d:localhost:80 -- mini", local)) || p.dynamicForwards(t) != 0 {
		t.Fatalf("want the -L and no -D in:\n%s", readLog(t, p.log))
	}
}
