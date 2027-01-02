package link

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

const token = "s3cret-link-token"

// testRoot is a certificate authority, and a server certificate from it for
// 127.0.0.1.
type testRoot struct {
	pem  string
	pool *x509.CertPool
	leaf tls.Certificate
}

func newTestRoot(t *testing.T) testRoot {
	t.Helper()
	key := func() *ecdsa.PrivateKey {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	sign := func(c, parent *x509.Certificate, pub, priv *ecdsa.PrivateKey) []byte {
		c.NotBefore, c.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
		der, err := x509.CreateCertificate(rand.Reader, c, parent, &pub.PublicKey, priv)
		if err != nil {
			t.Fatal(err)
		}
		return der
	}
	caKey, leafKey := key(), key()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test root"},
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER := sign(ca, ca, caKey, caKey)
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafDER := sign(&x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "leto"},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, caCert, leafKey, caKey)
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return testRoot{
		pem:  string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})),
		pool: pool,
		leaf: tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey},
	}
}

// serve starts a TLS server with a certificate from root.
func serve(t *testing.T, root testRoot, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(h)
	s.TLS = &tls.Config{Certificates: []tls.Certificate{root.leaf}}
	s.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// trustSystem makes pool stand for the system's roots until the test ends.
func trustSystem(t *testing.T, pool *x509.CertPool) {
	was := systemRoots
	systemRoots = pool
	t.Cleanup(func() { systemRoots = was })
}

func limit(t *testing.T, d time.Duration) {
	was := callTimeout
	callTimeout = d
	t.Cleanup(func() { callTimeout = was })
}

func newClient(t *testing.T, url, rootPEM string) *Client {
	t.Helper()
	c, err := NewClient(Peer{Machine: "mini", URL: url, RootPEM: rootPEM, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// wantFailure checks err's code, and that none of what it says holds the
// token.
func wantFailure(t *testing.T, err error, code report.Code) *report.Message {
	t.Helper()
	wantCode(t, err, code)
	m, _ := report.As(err)
	if s := err.Error() + report.LogText(m); strings.Contains(s, token) {
		t.Errorf("the error holds the token: %s", s)
	}
	return m
}

func TestCall(t *testing.T) {
	root := newTestRoot(t)
	s := serve(t, root, func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		if r.ContentLength > 0 {
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
		}
		json.NewEncoder(w).Encode(map[string]string{
			"got":  r.Method + " " + r.URL.Path + " " + in["digest"],
			"auth": r.Header.Get("Authorization"),
			"type": r.Header.Get("Content-Type"),
		})
	})
	c := newClient(t, s.URL+"/", root.pem)
	var out map[string]string
	if err := c.Call(context.Background(), http.MethodPost, "/api/link/v1/hello", map[string]string{"digest": "ab"}, &out); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"got": "POST /api/link/v1/hello ab", "auth": "Bearer " + token, "type": "application/json"}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("%s = %q, want %q", k, out[k], v)
		}
	}
}

func TestCallWithoutToken(t *testing.T) {
	root := newTestRoot(t)
	s := serve(t, root, func(w http.ResponseWriter, r *http.Request) {
		if v, ok := r.Header["Authorization"]; ok {
			t.Errorf("Authorization = %q, want none", v)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	c, err := NewClient(Peer{URL: s.URL, RootPEM: root.pem})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Call(context.Background(), http.MethodGet, "/api/link/v1/root", nil, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCallVerifiesTheCertificate(t *testing.T) {
	own, system := newTestRoot(t), newTestRoot(t)
	trustSystem(t, system.pool)
	var reached atomic.Int32
	h := func(w http.ResponseWriter, _ *http.Request) { reached.Add(1); w.WriteHeader(http.StatusNoContent) }
	ownServer, systemServer := serve(t, own, h), serve(t, system, h)
	call := func(url, rootPEM string) error {
		return newClient(t, url, rootPEM).Call(context.Background(), http.MethodGet, "/", nil, nil)
	}
	if err := call(ownServer.URL, own.pem); err != nil {
		t.Errorf("the other core's root: %v", err)
	}
	if err := call(systemServer.URL, ""); err != nil {
		t.Errorf("system roots: %v", err)
	}
	reached.Store(0)
	// A system root does not stand in for the other core's.
	wantFailure(t, call(systemServer.URL, own.pem), report.LinkCertificate)
	wantFailure(t, call(ownServer.URL, ""), report.LinkCertificate)
	if n := reached.Load(); n != 0 {
		t.Errorf("%d requests reached a server with an unverified certificate", n)
	}
}

func TestNewClientRefuses(t *testing.T) {
	root := newTestRoot(t)
	for name, p := range map[string]Peer{
		"http":     {URL: "http://nearhost.mini.example.dev"},
		"no host":  {URL: "https://"},
		"no URL":   {},
		"a path":   {URL: "https://nearhost.mini.example.dev/link"},
		"a code":   {URL: "https://nearhost.mini.example.dev#" + token},
		"a query":  {URL: "https://nearhost.mini.example.dev?x=" + token},
		"a user":   {URL: "https://" + token + "@nearhost.mini.example.dev"},
		"unparsed": {URL: "https://nearhost.mini.example.dev:port/" + token},
	} {
		t.Run(name, func(t *testing.T) {
			p.RootPEM, p.Token = root.pem, token
			_, err := NewClient(p)
			wantFailure(t, err, report.LinkUnreachable)
		})
	}
	_, err := NewClient(Peer{URL: "https://nearhost.mini.example.dev", RootPEM: "not PEM", Token: token})
	wantFailure(t, err, report.LinkCertificate)
}

func TestCallFollowsNoRedirect(t *testing.T) {
	root := newTestRoot(t)
	var reached atomic.Int32
	target := serve(t, root, func(http.ResponseWriter, *http.Request) { reached.Add(1) })
	s := serve(t, root, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})
	err := newClient(t, s.URL, root.pem).Call(context.Background(), http.MethodPost, "/", map[string]string{}, nil)
	wantFailure(t, err, report.LinkRefused)
	if n := reached.Load(); n != 0 {
		t.Errorf("the redirect's target got %d requests", n)
	}
}

func TestCallUsesNoProxy(t *testing.T) {
	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	var reached atomic.Int32
	go func() {
		for {
			conn, err := proxy.Accept()
			if err != nil {
				return
			}
			reached.Add(1)
			conn.Close()
		}
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())
	t.Setenv("NO_PROXY", "")
	limit(t, 200*time.Millisecond)
	// Not a loopback address, which is never proxied; nothing answers on it.
	c := newClient(t, "https://192.0.2.1", "")
	wantFailure(t, c.Call(context.Background(), http.MethodGet, "/", nil, nil), report.LinkUnreachable)
	if n := reached.Load(); n != 0 {
		t.Errorf("the proxy got %d connections", n)
	}
	if c.http.Transport.(*http.Transport).Proxy != nil {
		t.Error("the transport has a proxy")
	}
}

func TestCallTimesOut(t *testing.T) {
	if callTimeout != 5*time.Second {
		t.Errorf("callTimeout = %v", callTimeout)
	}
	limit(t, 100*time.Millisecond)
	root := newTestRoot(t)
	release := make(chan struct{})
	s := serve(t, root, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // before the server is closed
	err := newClient(t, s.URL, root.pem).Call(context.Background(), http.MethodGet, "/", nil, nil)
	wantFailure(t, err, report.LinkUnreachable)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error does not say the deadline passed: %v", err)
	}
	if m, _ := report.As(err); m.Why != "It did not answer within 100ms." {
		t.Errorf("why = %q", m.Why)
	}
}

func TestCallEndedByTheCaller(t *testing.T) {
	root := newTestRoot(t)
	arrived, release := make(chan struct{}, 2), make(chan struct{})
	s := serve(t, root, func(http.ResponseWriter, *http.Request) {
		arrived <- struct{}{}
		<-release
	})
	t.Cleanup(func() { close(release) }) // before the server is closed
	c := newClient(t, s.URL, root.pem)

	// The caller's own context error, and nothing about this package's limit.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := c.Call(ctx, http.MethodGet, "/", nil, nil); err != context.DeadlineExceeded {
		t.Errorf("past the caller's deadline: %v", err)
	}

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	for len(arrived) > 0 {
		<-arrived
	}
	go func() {
		<-arrived
		cancel()
	}()
	if err := c.Call(ctx, http.MethodGet, "/", nil, nil); err != context.Canceled {
		t.Errorf("cancelled by the caller: %v", err)
	}
}

// What isn't HTTP is said to be that, and none of it is quoted, whether it comes
// to a call or to what fetches the root.
func TestCallAnsweredByWhatIsNotHTTP(t *testing.T) {
	root := newTestRoot(t)
	var raw string
	s := serve(t, root, func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, raw)
	})
	c := newClient(t, s.URL, root.pem)
	for what, sent := range map[string]string{
		"another protocol":  "SSH-2.0-s3cret\r\n\r\n",
		"a broken status":   "HTTP/1.1 s3cret OK\r\n\r\n",
		"a broken version":  "HTTP/s3cret 200 OK\r\n\r\n",
		"a broken header":   "HTTP/1.1 200 OK\r\ns3cret\r\n\r\n",
		"a folded header":   "HTTP/1.1 200 OK\r\n s3cret: x\r\n\r\n",
		"a broken length":   "HTTP/1.1 200 OK\r\nContent-Length: s3cret\r\n\r\n",
		"a broken encoding": "HTTP/1.1 200 OK\r\nTransfer-Encoding: s3cret\r\n\r\n",
	} {
		raw = sent
		_, rootErr := fetchRoot(t.Context(), s.URL, [sha256.Size]byte{})
		for _, err := range []error{c.Call(t.Context(), http.MethodGet, "/x", nil, nil), rootErr} {
			m := wantFailure(t, err, report.LinkUnreachable)
			if said := err.Error() + report.LogText(m); strings.Contains(said, "s3cret") || !strings.Contains(said, "not HTTP that") {
				t.Errorf("%s: it says %s", what, said)
			}
		}
	}
	raw = "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nshort"
	if m := wantFailure(t, c.Call(t.Context(), http.MethodGet, "/x", nil, nil), report.LinkUnreachable); m.Why != "unexpected EOF" {
		t.Errorf("for one that was cut off it says %q", m.Why)
	}
}

func TestCallNobodyListening(t *testing.T) {
	root := newTestRoot(t)
	s := serve(t, root, func(http.ResponseWriter, *http.Request) {})
	c := newClient(t, s.URL, root.pem)
	s.Close()
	m := wantFailure(t, c.Call(context.Background(), http.MethodGet, "/", nil, nil), report.LinkUnreachable)
	if !strings.Contains(m.Title, "mini") || m.Why == "" {
		t.Errorf("the error does not say which machine, and why: %q, %q", m.Title, m.Why)
	}
}

func TestCallAnswers(t *testing.T) {
	root := newTestRoot(t)
	var answer http.HandlerFunc
	s := serve(t, root, func(w http.ResponseWriter, r *http.Request) { answer(w, r) })
	c := newClient(t, s.URL, root.pem)
	call := func(out any) error { return c.Call(context.Background(), http.MethodGet, "/", nil, out) }

	answer = func(w http.ResponseWriter, _ *http.Request) {
		report.WriteProblem(w, report.Errorf(report.LinkExists, "leto is already linked.").Then("Unlink it first."), nil)
	}
	m := wantFailure(t, call(nil), report.LinkExists)
	if m.Title != "leto is already linked." || m.Level != report.Error || len(m.Fix) != 1 || m.Context != "mini answered 409" {
		t.Errorf("the problem became %+v", m)
	}

	// A core of another release may leave out the code, or send one or a
	// level that this one does not know: its words are kept.
	for name, body := range map[string]string{
		"no code":       `{"title":"mini says no.","level":"error"}`,
		"unknown code":  `{"title":"mini says no.","level":"error","code":"link.from-the-future"}`,
		"unknown level": `{"title":"mini says no.","level":"fatal","code":"link.from-the-future"}`,
	} {
		answer = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, body)
		}
		m := wantFailure(t, call(nil), report.LinkRefused)
		if m.Title != "mini says no." || m.Level != report.Error || m.Context != "mini answered 409" {
			t.Errorf("%s: the problem became %+v", name, m)
		}
	}

	// Nor does a level that isn't known, or isn't one, take the rest from it.
	for _, level := range []string{`"fatal"`, `7`} {
		answer = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"title":"mini says no.","detail":"It is late.","fix":[{"text":"Go on:","command":"nearhost doctor"}],"level":`+level+`,"code":"link.none"}`)
		}
		m := wantFailure(t, call(nil), report.LinkNone)
		if m.Title != "mini says no." || m.Level != report.Error || m.Why != "It is late." || !slices.Equal(m.Fix, []report.Step{{Text: "Go on:", Command: "nearhost doctor"}}) {
			t.Errorf("with the level %s the problem became %+v", level, m)
		}
	}

	for name, body := range map[string]string{
		"no body": "", "not JSON": "<h1>gone</h1>", "no title": `{"code":"link.none"}`,
	} {
		answer = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, body)
		}
		m := wantFailure(t, call(nil), report.LinkRefused)
		if !strings.Contains(m.Title, "mini answered 401") {
			t.Errorf("%s: title = %q", name, m.Title)
		}
	}

	answer = func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "<h1>hello</h1>") }
	var out map[string]string
	wantFailure(t, call(&out), report.LinkRefused)
	wantFailure(t, call(nil), report.LinkRefused) // as a proxy's, where none is given
	answer = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	if err := call(nil); err != nil {
		t.Errorf("no answer: %v", err)
	}

	// Decoding some types quotes what they were given, and answers carry
	// secrets.
	answer = func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"at":"push-private-key"}`) }
	var dated struct {
		At time.Time `json:"at"`
	}
	m = wantFailure(t, call(&dated), report.LinkRefused)
	if s := m.Error() + report.LogText(m); strings.Contains(s, "push-private-key") {
		t.Errorf("the error quotes the answer: %s", s)
	}

	// 8 MiB is taken, and one byte more is not.
	size := 8 << 20
	answer = func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `"`+strings.Repeat("a", size-2)+`"`)
	}
	var text string
	if err := call(&text); err != nil || len(text) != size-2 {
		t.Errorf("an answer of 8 MiB: %d read, %v", len(text), err)
	}
	size++
	wantFailure(t, call(&text), report.LinkRefused)
	wantFailure(t, call(nil), report.LinkRefused)
}
