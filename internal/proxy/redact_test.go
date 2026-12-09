package proxy

import (
	"strings"
	"sync"
	"testing"
)

// sinkLines collects what reaches the log sink.
type sinkLines struct {
	mu    sync.Mutex
	lines []string
}

func (s *sinkLines) Log(_, line string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, line)
}

func (s *sinkLines) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lines...)
}

// TestLogLinesCarryNoSecrets checks that the sign-in token, the page key and
// a pairing code never reach the log sink, whichever writer a line comes
// through, and that the rest of each line survives.
func TestLogLinesCarryNoSecrets(t *testing.T) {
	rec := &sinkLines{}
	SetSink(rec)
	t.Cleanup(func() { SetSink(nil) })

	access, err := Writer{Access: true}.OpenWriter()
	if err != nil {
		t.Fatal(err)
	}
	errs, err := Writer{}.OpenWriter()
	if err != nil {
		t.Fatal(err)
	}
	accessLine := func(uri, referer string) string {
		return `{"level":"info","ts":1.5,"logger":"http.log.access.nearhost","msg":"handled request",` +
			`"request":{"method":"GET","host":"web.test","uri":"` + uri + `","headers":{"Referer":["` + referer + `"]}},` +
			`"duration":0.001,"size":0,"status":302,"nearhost_alias":"web.test"}` + "\n"
	}
	errorLine := func(uri string) string {
		return `{"level":"error","ts":1.5,"logger":"http.log.error","msg":"dial tcp [::1]:7480: connect: connection refused",` +
			`"request":{"method":"GET","host":"web.test","uri":"` + uri + `"},"status":502}` + "\n"
	}
	uris := []string{
		"/.nearhost/auth?t=SECRET1&to=%2Fdash%3Fx%3D1",
		"/.nearhost/auth?to=%2F&t=SECRET2",
		"/?k=SECRET3&keep=1",
		"/pair/ABCD1234",
		"/pair/ABCD1234?from=qr",
	}
	for _, uri := range uris {
		if _, err := access.Write([]byte(accessLine(uri, "https://nearhost.example.test:7443/?k=SECRET4"))); err != nil {
			t.Fatal(err)
		}
		if _, err := errs.Write([]byte(errorLine(uri))); err != nil {
			t.Fatal(err)
		}
	}
	// Lines through the standard log package, and Nearhost's own.
	_, _ = stdLog{}.Write([]byte("http: TLS handshake error from GET /.nearhost/auth?t=SECRET5\n"))
	emit("", "could not finish https://web.test/.nearhost/auth?t=SECRET6&to=%2F")

	got := rec.all()
	if len(got) != 2*len(uris)+2 {
		t.Fatalf("sink got %d lines, want %d: %q", len(got), 2*len(uris)+2, got)
	}
	for _, line := range got {
		for _, secret := range []string{"SECRET", "ABCD1234"} {
			if strings.Contains(line, secret) {
				t.Errorf("line carries %s: %s", secret, line)
			}
		}
	}
	joined := strings.Join(got, "\n")
	for _, want := range []string{
		`"uri":"/.nearhost/auth?t=REDACTED&to=%2Fdash%3Fx%3D1"`,
		`"uri":"/.nearhost/auth?to=%2F&t=REDACTED"`,
		`"uri":"/?k=REDACTED&keep=1"`,
		`"uri":"/pair/REDACTED"`,
		`"uri":"/pair/REDACTED?from=qr"`,
		`"Referer":["https://nearhost.example.test:7443/?k=REDACTED"]`,
		"GET /.nearhost/auth?t=REDACTED",
		"https://web.test/.nearhost/auth?t=REDACTED&to=%2F",
		`"nearhost_alias":"web.test"`,
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("no line has %s; lines:\n%s", want, joined)
		}
	}
}

func TestRedactSecretsLeavesOtherLinesAlone(t *testing.T) {
	for _, line := range []string{
		`{"msg":"handled request","request":{"uri":"/search?t=1&k=2"}}`, // t and k of an app's own pages
		`{"msg":"handled request","request":{"uri":"/pairs/ABCD"}}`,
		`{"msg":"handled request","request":{"uri":"/api/pair/ABCD"}}`,
		`{"msg":"handled request","request":{"uri":"/pair"}}`,
		"GET / 200 in 1ms",
		"",
	} {
		if got := redactSecrets(line); got != line {
			t.Errorf("redactSecrets(%q) = %q, want it unchanged", line, got)
		}
	}
}

// A parameter given more than once has every value redacted: the redeem
// reads the first, and a greedy match would only find the last.
func TestRedactSecretsRedactsEveryRepeatedValue(t *testing.T) {
	cases := []struct{ in, want string }{
		{`"uri":"/.nearhost/auth?t=A1&t=B2&to=%2F"`, `"uri":"/.nearhost/auth?t=REDACTED&t=REDACTED&to=%2F"`},
		{`"uri":"/.nearhost/auth?to=%2F&t=A1&x=1&t=B2"`, `"uri":"/.nearhost/auth?to=%2F&t=REDACTED&x=1&t=REDACTED"`},
		{`"uri":"/?k=A1&keep=1&k=B2"`, `"uri":"/?k=REDACTED&keep=1&k=REDACTED"`},
		{`GET /?k=A1&k=B2 200 in 1ms`, `GET /?k=REDACTED&k=REDACTED 200 in 1ms`},
		{`"uri":"/.nearhost/auth?at=1&t=A1&tt=2"`, `"uri":"/.nearhost/auth?at=1&t=REDACTED&tt=2"`},
	}
	for _, tc := range cases {
		if got := redactSecrets(tc.in); got != tc.want {
			t.Errorf("redactSecrets(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
