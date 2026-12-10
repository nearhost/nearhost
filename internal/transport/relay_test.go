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

// fakeLegs stands in for ssh's two -L forwards of a relay: a dial to a
// family reaches the listener its address maps to, and a family with none
// is a connection that ssh accepts, as -L does, then closes after closeIn,
// as it does when the server could not connect.
type fakeLegs struct {
	mu      sync.Mutex
	addrs   [2]string
	closeIn time.Duration
	down    bool
	dialed  []string
}

func (f *fakeLegs) dial(ctx context.Context, family int) (net.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, relayName[family])
	addr, closeIn, down := f.addrs[family], f.closeIn, f.down
	f.mu.Unlock()
	if down {
		return nil, errForwardDown
	}
	if addr == "" {
		a, b := net.Pipe()
		go func() {
			time.Sleep(closeIn)
			b.Close()
		}()
		go io.Copy(io.Discard, b)
		return a, nil
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (f *fakeLegs) set(v4, v6 string) {
	f.mu.Lock()
	f.addrs = [2]string{v4, v6}
	f.dialed = nil
	f.mu.Unlock()
}

func (f *fakeLegs) dials() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.dialed, " ")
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

// logBook collects what a relay logs.
type logBook struct {
	mu    sync.Mutex
	lines []string
}

func (l *logBook) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logBook) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// newTestRelay starts a relay from a free port to remote port 5175
// through fake, with a fallback window of window.
func newTestRelay(t *testing.T, fake *fakeLegs, window time.Duration) (*relay, *logBook) {
	t.Helper()
	local, err := FreePort()
	if err != nil {
		t.Fatal(err)
	}
	book := &logBook{}
	r, err := startRelayWithin(local, 5175, fake.dial, book.logf, window)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.close)
	return r, book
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

// ask sends line through r and returns the answer, "" for a close.
func ask(t *testing.T, r *relay, line string) string {
	t.Helper()
	c := relayConn(t, r)
	fmt.Fprintf(c, "%s\n", line)
	got, err := bufio.NewReader(c).ReadString('\n')
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("no answer nor close to %q", line)
	}
	return got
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
// word, soon, and the relay tries [::1], saying again what the client
// said; from then on it tries [::1] alone.
func TestRelayFallsBackToTheIPv6Loopback(t *testing.T) {
	fake := &fakeLegs{addrs: [2]string{"", echoApp(t)}}
	r, _ := newTestRelay(t, fake, time.Second)
	if got := ask(t, r, "hello"); got != "echo: hello\n" {
		t.Fatalf("got %q", got)
	}
	if got := fake.dials(); got != "127.0.0.1 ::1" {
		t.Fatalf("dialed %s", got)
	}
	fake.set("", fake.addrs[1])
	if got := ask(t, r, "again"); got != "echo: again\n" {
		t.Fatalf("got %q", got)
	}
	if got := fake.dials(); got != "::1" {
		t.Fatalf("dialed %s once ::1 answered", got)
	}
}

// A close later than the window is the app's: the client is told, and
// the other address is not tried.
func TestRelayPassesALateCloseOn(t *testing.T) {
	fake := &fakeLegs{addrs: [2]string{"", echoApp(t)}, closeIn: 300 * time.Millisecond}
	r, _ := newTestRelay(t, fake, 100*time.Millisecond)
	if got := ask(t, r, "hello"); got != "" {
		t.Fatalf("got %q, want a close", got)
	}
	if got := fake.dials(); got != "127.0.0.1" {
		t.Fatalf("dialed %s", got)
	}
}

// Once an address has answered, a close from it without a word reaches
// the client as a close; the next connection tries both again, and the
// flip to the other address is logged once.
func TestRelayFlipsAfterOneFailedRequest(t *testing.T) {
	app := echoApp(t)
	fake := &fakeLegs{addrs: [2]string{app, ""}}
	r, book := newTestRelay(t, fake, time.Second)
	if got := ask(t, r, "one"); got != "echo: one\n" {
		t.Fatalf("got %q", got)
	}
	fake.set("", app) // the app restarted on ::1
	if got := ask(t, r, "two"); got != "" {
		t.Fatalf("got %q, want the close passed on", got)
	}
	if got := fake.dials(); got != "127.0.0.1" {
		t.Fatalf("dialed %s, want the learned address alone", got)
	}
	fake.set("", app)
	if got := ask(t, r, "three"); got != "echo: three\n" {
		t.Fatalf("got %q", got)
	}
	if got := fake.dials(); got != "127.0.0.1 ::1" {
		t.Fatalf("dialed %s, want both again", got)
	}
	ask(t, r, "four")
	if n := strings.Count(book.String(), "answers on ::1 now, not 127.0.0.1"); n != 1 {
		t.Fatalf("logged the flip %d times:\n%s", n, book)
	}
}

// Data goes both ways, and the client's half-close reaches the app, whose
// close then reaches the client.
func TestRelayCopiesBothWaysAndHalfCloses(t *testing.T) {
	fake := &fakeLegs{addrs: [2]string{echoApp(t), ""}}
	r, _ := newTestRelay(t, fake, time.Second)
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
// closed, as with ssh's -L, and that is logged once.
func TestRelayClosesWhenNothingAnswers(t *testing.T) {
	fake := &fakeLegs{}
	r, book := newTestRelay(t, fake, time.Second)
	for range 2 {
		c := relayConn(t, r)
		fmt.Fprintf(c, "GET / HTTP/1.1\r\n\r\n")
		wantClosed(t, c)
	}
	if got := fake.dials(); got != "127.0.0.1 ::1 127.0.0.1 ::1" {
		t.Fatalf("dialed %s", got)
	}
	if n := strings.Count(book.String(), "nothing answers on port 5175"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, book)
	}
}

// While ssh's forwards are down, a connection is closed at once.
func TestRelayClosesWhileTheForwardsAreDown(t *testing.T) {
	fake := &fakeLegs{addrs: [2]string{echoApp(t), ""}, down: true}
	r, _ := newTestRelay(t, fake, time.Second)
	wantClosed(t, relayConn(t, r))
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
	fake := &fakeLegs{addrs: [2]string{ln.Addr().String(), ""}}
	r, _ := newTestRelay(t, fake, time.Second)
	c := relayConn(t, r)
	if b, err := io.ReadAll(c); string(b) != "bye\n" || err != nil {
		t.Fatalf("got %q, %v", b, err)
	}
}

// An app that answers before it reads gets its answer to the client while
// the client is still sending, more than the app's side holds.
func TestRelayDoesNotHoldAnEarlyAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		// Answers once the client has said more than the connection holds,
		// and reads nothing.
		time.Sleep(500 * time.Millisecond)
		c.Write([]byte("early\n"))
		time.Sleep(3 * time.Second)
	}()
	fake := &fakeLegs{addrs: [2]string{ln.Addr().String(), ""}}
	r, _ := newTestRelay(t, fake, time.Second)
	c := relayConn(t, r)
	go func() {
		chunk := make([]byte, 64<<10)
		for range 256 { // 16 MiB
			if _, err := c.Write(chunk); err != nil {
				return
			}
		}
	}()
	c.SetReadDeadline(time.Now().Add(2500 * time.Millisecond))
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "early\n" {
		t.Fatalf("got %q, %v", line, err)
	}
}

// Closing the relay stops listening and ends the connections it carries.
func TestRelayCloseEndsItsConnections(t *testing.T) {
	fake := &fakeLegs{addrs: [2]string{echoApp(t), ""}, closeIn: time.Minute}
	r, _ := newTestRelay(t, fake, time.Minute)
	c := relayConn(t, r)
	fmt.Fprintf(c, "x\n")
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "echo: x\n" {
		t.Fatalf("got %q, %v", line, err)
	}
	fake.set("", "")
	r.learned.Store(relayUnknown)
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

// A client that leaves having said nothing, as a browser's spare
// connection does, has the app close after it: that is not the app
// failing. The relay keeps the address it learned, tries nothing else,
// and logs nothing.
func TestRelayIgnoresAClientThatSaidNothing(t *testing.T) {
	fake := &fakeLegs{addrs: [2]string{"", echoApp(t)}}
	r, book := newTestRelay(t, fake, time.Second)
	if got := ask(t, r, "learn"); got != "echo: learn\n" {
		t.Fatalf("got %q", got)
	}
	empty := func() string {
		fake.set("", fake.addrs[1])
		c := relayConn(t, r)
		c.(*net.TCPConn).CloseWrite()
		wantClosed(t, c)
		return fake.dials()
	}
	if got := empty(); got != "::1" {
		t.Fatalf("an empty client dialed %s, want ::1", got)
	}
	fake.set("", fake.addrs[1])
	if got := ask(t, r, "real"); got != "echo: real\n" {
		t.Fatalf("got %q", got)
	}
	if got := fake.dials(); got != "::1" {
		t.Fatalf("the real request dialed %s, want ::1 alone", got)
	}
	// Before it has learned, 127.0.0.1's close can come before the
	// client's: ::1 is then tried too, and closes after the client.
	r.learned.Store(relayUnknown)
	if got := empty(); got != "127.0.0.1" && got != "127.0.0.1 ::1" {
		t.Fatalf("an empty client dialed %s before the relay learned", got)
	}
	if b := book.String(); b != "" {
		t.Fatalf("logged:\n%s", b)
	}
}
