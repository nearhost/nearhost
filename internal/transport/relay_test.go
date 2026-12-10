package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSocks stands in for ssh's dynamic forward: each dial reaches the
// listener its target maps to, and a target with none is a connection
// that ssh accepts, as it does every SOCKS request, and then closes, as
// it does when the server could not connect.
type fakeSocks struct {
	mu      sync.Mutex
	targets map[string]string // target → the address that answers for it
	dialed  []string
}

func (f *fakeSocks) dial(ctx context.Context, socks, target string) (net.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, target)
	addr := f.targets[target]
	f.mu.Unlock()
	if addr == "" {
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (f *fakeSocks) dials() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dialed...)
}

// echoApp is an app that answers each line with "echo: " and the line,
// and closes when its client half-closes.
func echoApp(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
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
	return ln.Addr().String()
}

// newTestRelay starts a relay from a free port to remote port 5175
// through fake.
func newTestRelay(t *testing.T, fake *fakeSocks) *relay {
	t.Helper()
	return newTestRelayVia(t, fake, "socks")
}

// newTestRelayVia is newTestRelay with the dynamic forward at socks, ""
// for none.
func newTestRelayVia(t *testing.T, fake *fakeSocks, socks string) *relay {
	t.Helper()
	local, err := FreePort()
	if err != nil {
		t.Fatal(err)
	}
	r, err := startRelay(local, 5175, func() string { return socks }, fake.dial)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	return r
}

func relayConn(t *testing.T, r *relay) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", r.local))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(5 * time.Second))
	return c
}

// wantClosed checks that c is closed, with an end or a reset as a client
// of ssh's -L sees when nothing answers, before anything is said on it.
func wantClosed(t *testing.T, c net.Conn) {
	t.Helper()
	b, err := io.ReadAll(c)
	var ne net.Error
	if len(b) != 0 || (errors.As(err, &ne) && ne.Timeout()) {
		t.Fatalf("got %q, %v, want the connection closed", b, err)
	}
}

// An app on [::1] alone: the connection to 127.0.0.1 closes without a
// word, and the relay tries [::1], saying again what the client said.
func TestRelayFallsBackToTheIPv6Loopback(t *testing.T) {
	fake := &fakeSocks{targets: map[string]string{"[::1]:5175": echoApp(t)}}
	r := newTestRelay(t, fake)
	c := relayConn(t, r)
	fmt.Fprintf(c, "hello\n")
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "echo: hello\n" {
		t.Fatalf("got %q, %v", line, err)
	}
	if got := strings.Join(fake.dials(), " "); got != "127.0.0.1:5175 [::1]:5175" {
		t.Fatalf("dialed %s", got)
	}
}

// An app on 127.0.0.1 answers at once; and once [::1] has answered, the
// relay tries it first.
func TestRelayTriesTheAddressThatAnsweredFirst(t *testing.T) {
	app := echoApp(t)
	fake := &fakeSocks{targets: map[string]string{"127.0.0.1:5175": app}}
	r := newTestRelay(t, fake)
	c := relayConn(t, r)
	fmt.Fprintf(c, "one\n")
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "echo: one\n" {
		t.Fatalf("got %q, %v", line, err)
	}
	if got := strings.Join(fake.dials(), " "); got != "127.0.0.1:5175" {
		t.Fatalf("dialed %s", got)
	}

	fake.mu.Lock()
	fake.targets = map[string]string{"[::1]:5175": app}
	fake.dialed = nil
	fake.mu.Unlock()
	for _, want := range []string{"127.0.0.1:5175 [::1]:5175", "[::1]:5175"} {
		c := relayConn(t, r)
		fmt.Fprintf(c, "two\n")
		if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "echo: two\n" {
			t.Fatalf("got %q, %v", line, err)
		}
		if got := strings.Join(fake.dials(), " "); got != want {
			t.Fatalf("dialed %s, want %s", got, want)
		}
		fake.mu.Lock()
		fake.dialed = nil
		fake.mu.Unlock()
	}
}

// Data goes both ways, and the client's half-close reaches the app, whose
// close then reaches the client.
func TestRelayCopiesBothWaysAndHalfCloses(t *testing.T) {
	fake := &fakeSocks{targets: map[string]string{"127.0.0.1:5175": echoApp(t)}}
	r := newTestRelay(t, fake)
	c := relayConn(t, r)
	fmt.Fprintf(c, "a\nb\n")
	rd := bufio.NewReader(c)
	for _, want := range []string{"echo: a\n", "echo: b\n"} {
		if line, err := rd.ReadString('\n'); err != nil || line != want {
			t.Fatalf("got %q, %v, want %q", line, err, want)
		}
	}
	fmt.Fprintf(c, "c\n")
	c.(*net.TCPConn).CloseWrite()
	rest, err := io.ReadAll(rd)
	if err != nil || string(rest) != "echo: c\n" {
		t.Fatalf("after the half-close: %q, %v", rest, err)
	}
}

// Nothing listens on either address: the client sees its connection
// closed, as with ssh's -L.
func TestRelayClosesWhenNothingAnswers(t *testing.T) {
	fake := &fakeSocks{targets: map[string]string{}}
	r := newTestRelay(t, fake)
	c := relayConn(t, r)
	fmt.Fprintf(c, "GET / HTTP/1.1\r\n\r\n")
	wantClosed(t, c)
	if got := strings.Join(fake.dials(), " "); got != "127.0.0.1:5175 [::1]:5175" {
		t.Fatalf("dialed %s", got)
	}
}

// Without a dynamic forward, as while the server is not connected, a
// connection is closed at once.
func TestRelayClosesWithoutADynamicForward(t *testing.T) {
	fake := &fakeSocks{targets: map[string]string{"127.0.0.1:5175": echoApp(t)}}
	r := newTestRelayVia(t, fake, "")
	c := relayConn(t, r)
	wantClosed(t, c)
	if d := fake.dials(); len(d) != 0 {
		t.Fatalf("dialed %v", d)
	}
}

// The app closing its side reaches the client.
func TestRelayPassesTheAppsClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Write([]byte("bye\n"))
			c.Close()
		}
	}()
	fake := &fakeSocks{targets: map[string]string{"127.0.0.1:5175": ln.Addr().String()}}
	r := newTestRelay(t, fake)
	c := relayConn(t, r)
	if b, err := io.ReadAll(c); string(b) != "bye\n" || err != nil {
		t.Fatalf("got %q, %v", b, err)
	}
}

// Closing the relay stops listening and ends the connections it carries.
func TestRelayCloseEndsItsConnections(t *testing.T) {
	fake := &fakeSocks{targets: map[string]string{"127.0.0.1:5175": echoApp(t)}}
	r := newTestRelay(t, fake)
	c := relayConn(t, r)
	fmt.Fprintf(c, "x\n")
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "echo: x\n" {
		t.Fatalf("got %q, %v", line, err)
	}
	idle := relayConn(t, r) // a connection still waiting for its first answer
	time.Sleep(50 * time.Millisecond)
	done := make(chan struct{})
	go func() { r.close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("close did not return")
	}
	for i, conn := range []net.Conn{c, idle} {
		if _, err := conn.Read(make([]byte, 1)); err == nil {
			t.Fatalf("connection %d still open", i)
		}
	}
	if _, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", r.local), time.Second); err == nil {
		t.Fatal("still listening")
	}
}

// The SOCKS5 client speaks to a server as ssh's dynamic forward answers.
func TestSocks5DialAsksForTheTarget(t *testing.T) {
	for _, tc := range []struct{ target, want string }{
		{"127.0.0.1:5175", "\x05\x01\x00\x01\x7f\x00\x00\x01\x14\x37"},
		{"[::1]:5175", "\x05\x01\x00\x04" + strings.Repeat("\x00", 15) + "\x01\x14\x37"},
	} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan string, 1)
		go func() {
			c, err := ln.Accept()
			if err != nil {
				got <- err.Error()
				return
			}
			defer c.Close()
			hello := make([]byte, 3)
			io.ReadFull(c, hello)
			c.Write([]byte{5, 0})
			req := make([]byte, len(tc.want))
			io.ReadFull(c, req)
			got <- string(hello) + string(req)
			c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
			c.Write([]byte("hi"))
		}()
		c, err := socks5Dial(context.Background(), ln.Addr().String(), tc.target)
		if err != nil {
			t.Fatalf("%s: %v", tc.target, err)
		}
		if g := <-got; g != "\x05\x01\x00"+tc.want {
			t.Fatalf("%s: the server got %q", tc.target, g)
		}
		if b, _ := io.ReadAll(c); string(b) != "hi" {
			t.Fatalf("%s: read %q", tc.target, b)
		}
		c.Close()
		ln.Close()
	}
}
