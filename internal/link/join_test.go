package link

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// insecureTLS is for a client that asks a test's own server, whose
// certificate is not what is under test.
func insecureTLS() *tls.Config { return &tls.Config{InsecureSkipVerify: true} }

// testCore is a core's link, served by a real page host on loopback.
type testCore struct {
	t        *testing.T
	s        *Service
	url      string // of its page host
	linkPath string
	pushPath string
	push     *notify.PushStore
	dir      string
	store    *notify.Store
	tokens   *notify.Tokens
	notes    *notify.Service

	mu   sync.Mutex
	self Self
	// selfErr, when set, is why self can't be had.
	selfErr error
	logged  []*report.Message
	got     []string // the requests to its page host: method, path and body
	// before, when set, is given each request first, and returns true when
	// it has answered it.
	before func(w http.ResponseWriter, r *http.Request) bool
	shared sharedFakes
	joins  []string      // the machines that it was told have joined, each with the ID it was given
	tells  bool          // it puts those in its history, as a core does
	slow   chan struct{} // it does so once this is closed, unless nil
	toldOf []string      // the link there was each time that it was told of a change; see whatIsLinked
	missed atomic.Int64  // the checks that a cut kept from it
	skew   atomic.Int64  // of its clock against the others', in nanoseconds
}

// testCores are the cores of one test, which share a clock. The page hosts of
// one process share what answers their link routes, so that is told apart by
// the address asked for.
type testCores struct {
	t       *testing.T
	ahead   atomic.Int64 // of the clock, in nanoseconds
	frozen  atomic.Int64 // what the clock stands at but for ahead, in Unix nanoseconds; 0 when it runs
	cut     atomic.Bool  // no core reaches another
	trusted *x509.CertPool

	mu   sync.Mutex
	byAt map[string]*testCore
}

// coreFolder is the folder that holds a test core's files. Tests look for this
// name, not the whole path, to see whether a text holds a path: a path may be
// written in two forms, as given and with links or Windows' short names
// resolved, and JSON doubles the backslashes in it.
const coreFolder = "files-of-a-core"

func newCores(t *testing.T) *testCores {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	keepWithin(t, time.Millisecond) // most of these cores put no join in their history
	c := &testCores{t: t, trusted: x509.NewCertPool(), byAt: map[string]*testCore{}}
	trustSystem(t, c.trusted)
	proxy.SetAPI(http.NotFoundHandler())
	proxy.SetLink(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		to := c.byAt[r.Host].s
		c.mu.Unlock()
		to.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		proxy.SetLink(nil)
		proxy.SetAPI(nil)
	})
	return c
}

func (c *testCores) now() time.Time {
	now := time.Now()
	if at := c.frozen.Load(); at != 0 {
		now = time.Unix(0, at)
	}
	return now.Add(time.Duration(c.ahead.Load()))
}

// add starts a core called machine, whose certificates are from "acme" or
// "ca".
func (c *testCores) add(machine, certs string) *testCore {
	t := c.t
	t.Helper()
	dir := filepath.Join(t.TempDir(), coreFolder)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	root := newTestRoot(t)
	k := &testCore{t: t, dir: dir, linkPath: filepath.Join(dir, "link.json"), pushPath: filepath.Join(dir, "push.json")}
	home := &proxy.Home{NetworkHost: "127.0.0.1"}
	srv := serve(t, root, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		k.mu.Lock()
		k.got = append(k.got, r.Method+" "+r.URL.Path+" "+string(body))
		before := k.before
		k.mu.Unlock()
		if c.cut.Load() {
			if r.URL.Path == Prefix+"/hello" {
				k.missed.Add(1)
			}
			panic(http.ErrAbortHandler)
		}
		if before != nil && before(w, r) {
			return
		}
		if err := home.ServeHTTP(w, r, nil); err != nil {
			t.Error(err)
		}
	})
	k.url = srv.URL
	k.self = Self{Machine: machine, URL: srv.URL}
	if certs == "ca" {
		k.self.RootPEM = root.pem
	} else {
		c.trusted.AppendCertsFromPEM([]byte(root.pem))
	}
	k.open(c, machine)
	t.Cleanup(k.close)
	c.mu.Lock()
	c.byAt[strings.TrimPrefix(srv.URL, "https://")] = k
	c.mu.Unlock()
	return k
}

// open makes k's services over its files, as a core does when it starts.
func (k *testCore) open(c *testCores, machine string) {
	k.openShared(c, "core-"+machine)
	s := New(Options{
		File: OpenFile(k.linkPath), Core: "core-" + machine, Push: k.push, Now: func() time.Time { return c.now().Add(time.Duration(k.skew.Load())) },
		Notes: k.notes, Store: k.store, Tokens: k.tokens, Paired: k.pairedIDs,
		Self: func() (Self, error) {
			k.mu.Lock()
			defer k.mu.Unlock()
			return k.self, k.selfErr
		},
		Log: func(m *report.Message) {
			k.mu.Lock()
			defer k.mu.Unlock()
			k.logged = append(k.logged, m)
		},
		Changed: func() {
			now := k.whatIsLinked()
			k.mu.Lock()
			defer k.mu.Unlock()
			k.toldOf = append(k.toldOf, now)
		},
		Joined: func(machine, id string) {
			k.mu.Lock()
			defer k.mu.Unlock()
			k.joins = append(k.joins, machine+" "+id)
			if k.tells {
				n, slow := notify.Notification{ID: id, Title: machine + " was linked", Source: notify.Source{Name: k.self.Machine}}, k.slow
				if slow == nil {
					k.notes.SendOwn(n)
					return
				}
				go func() {
					<-slow
					k.notes.SendOwn(n)
				}()
			}
		},
	})
	c.mu.Lock() // a request may come in
	k.s = s
	c.mu.Unlock()
}

func (k *testCore) close() {
	k.s.Close()
	k.notes.Close()
}

func (k *testCore) setBefore(f func(http.ResponseWriter, *http.Request) bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.before = f
}

func (k *testCore) setSelf(f func(*Self)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	f(&k.self)
}

// logs is what k has logged.
func (k *testCore) logs() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var b strings.Builder
	for _, m := range k.logged {
		b.WriteString(report.LogText(m) + "\n")
	}
	return b.String()
}

func (k *testCore) requests() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.got...)
}

func (k *testCore) code() string {
	k.t.Helper()
	link, _, err := k.s.NewCode()
	if err != nil {
		k.t.Fatal(err)
	}
	return link
}

// join links k with link, and checks that an error holds none of the secrets.
func (k *testCore) join(link string) error {
	k.t.Helper()
	_, err := k.s.Join(context.Background(), link)
	if err != nil {
		m, ok := report.As(err)
		if !ok {
			k.t.Fatalf("Join = %v, which is no message", err)
		}
		_, private := k.keys()
		for what, secret := range map[string]string{"code": CodeIn(link), "push key": private} {
			if secret != "" && strings.Contains(err.Error()+report.LogText(m), secret) {
				k.t.Errorf("the error holds the %s: %s", what, report.LogText(m))
			}
		}
	}
	return err
}

func (k *testCore) keys() (public, private string) {
	k.t.Helper()
	public, private, err := k.push.Keys()
	if err != nil {
		k.t.Fatal(err)
	}
	return public, private
}

func (k *testCore) peer() Peer {
	k.t.Helper()
	p, _, linked, err := k.s.Other()
	if err != nil || !linked {
		k.t.Fatalf("Other = linked %v, %v, want a link", linked, err)
	}
	return p
}

func (k *testCore) wantUnlinked(what string) {
	k.t.Helper()
	if _, _, linked, err := k.s.Other(); linked || err != nil {
		k.t.Errorf("%s: linked %v, %v, want no link", what, linked, err)
	}
	if _, err := os.Stat(k.linkPath); err == nil {
		k.t.Errorf("%s: link.json is there", what)
	}
}

func wantStep(t *testing.T, err error, command string) {
	t.Helper()
	m, ok := report.As(err)
	if !ok {
		t.Fatalf("%v is no message", err)
	}
	for _, s := range m.Fix {
		if s.Command == command {
			return
		}
	}
	t.Errorf("the steps are %+v, want %q", m.Fix, command)
}

func TestLinkTwoCores(t *testing.T) {
	for _, tc := range []struct{ first, second string }{{"acme", "acme"}, {"ca", "ca"}, {"acme", "ca"}, {"ca", "acme"}} {
		t.Run(tc.first+" and "+tc.second, func(t *testing.T) {
			c := newCores(t)
			leto, mini := c.add("leto", tc.first), c.add("mini", tc.second)
			public, _ := leto.keys()
			if own, _ := mini.keys(); own == public {
				t.Fatal("the cores begin with one key")
			}
			link := leto.code()
			if rest, ok := strings.CutPrefix(link, leto.url+"/link#"); !ok || strings.Contains(rest, ".") != (tc.first == "ca") {
				t.Errorf("link = %q, want it at %s, with a fingerprint only for ca", link, leto.url)
			}
			if st := leto.s.CodeState(CodeIn(link)); st.Linked || st.Expired {
				t.Error("the code is used or expired at first")
			}
			if err := mini.join(link); err != nil {
				t.Fatal(err)
			}
			a, b := leto.peer(), mini.peer()
			if a.Core != "core-mini" || a.Machine != "mini" || a.URL != mini.url || a.Joined || a.Linked.IsZero() {
				t.Errorf("leto has %s at %s as %s, joined %v", a.Machine, a.URL, a.Core, a.Joined)
			}
			if b.Core != "core-leto" || b.Machine != "leto" || b.URL != leto.url || !b.Joined || b.Linked.IsZero() {
				t.Errorf("mini has %s at %s as %s, joined %v", b.Machine, b.URL, b.Core, b.Joined)
			}
			if (a.RootPEM != "") != (tc.second == "ca") || (b.RootPEM != "") != (tc.first == "ca") {
				t.Error("a root is kept for acme, or none for ca")
			}
			if a.Token == b.Token || hashToken(a.Token) != b.Accepts || hashToken(b.Token) != a.Accepts {
				t.Error("the tokens are not one for each way")
			}
			for _, k := range []*testCore{leto, mini} {
				if got, _ := k.keys(); got != public {
					t.Errorf("%s has not leto's public key", k.self.Machine)
				}
				if _, seen, _, _ := k.s.Other(); seen.IsZero() {
					t.Errorf("%s has not seen the other", k.self.Machine)
				}
			}
			if st := leto.s.CodeState(CodeIn(link)); !st.Linked || st.Machine != "mini" {
				t.Errorf("CodeState = %+v, want linked with mini", st)
			}
			// The clients that are made from what was kept work both ways.
			for _, p := range []Peer{a, b} {
				client, err := NewClient(p)
				if err != nil {
					t.Fatal(err)
				}
				if err := client.Call(context.Background(), http.MethodGet, Prefix+"/nothing", nil, nil); err == nil || !strings.Contains(err.Error(), "no such route") {
					t.Errorf("a call to %s = %v, want it let in", p.Machine, err)
				}
			}
		})
	}
}

// A link whose fingerprint isn't the root's ends before anything secret is
// sent.
func TestLinkWrongFingerprint(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "ca"), c.add("mini", "ca")
	own, _ := mini.keys()
	link := leto.code()
	last := "0"
	if strings.HasSuffix(link, last) {
		last = "1"
	}
	err := mini.join(link[:len(link)-1] + last)
	wantCode(t, err, report.LinkCertificate)
	wantStep(t, err, "nearhost link")
	if got := leto.requests(); len(got) != 1 || got[0] != "GET /api/link/v1/root " {
		t.Errorf("leto was asked %q, want only its root", got)
	}
	leto.wantUnlinked("leto")
	mini.wantUnlinked("mini")
	if now, _ := mini.keys(); now != own {
		t.Error("mini's push key changed")
	}
	if err := mini.join(link); err != nil {
		t.Errorf("the right link after it: %v", err)
	}
}

// Only the one certificate the link names is taken as a root, whatever else
// answers.
func TestFetchRoot(t *testing.T) {
	root, other := newTestRoot(t), newTestRoot(t)
	print, err := rootPrint(root.pem)
	if err != nil {
		t.Fatal(err)
	}
	leaf := string(pemOf(root.leaf.Certificate[0]))
	leafPrint := printOf(root.leaf.Certificate[0])
	for name, tc := range map[string]struct {
		print  [32]byte
		answer func(w http.ResponseWriter, r *http.Request)
		ok     bool
	}{
		"the root":       {print, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, root.pem) }, true},
		"another root":   {print, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, other.pem) }, false},
		"two roots":      {print, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, root.pem+other.pem) }, false},
		"text before it": {print, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "x\n"+root.pem) }, false},
		"no authority":   {leafPrint, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, leaf) }, false},
		"nothing":        {print, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, false},
		"an error":       {print, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(500); io.WriteString(w, root.pem) }, false},
		"too much": {print, func(w http.ResponseWriter, _ *http.Request) {
			io.WriteString(w, root.pem+strings.Repeat("\n", maxSmall))
		}, false},
		"somewhere else?": {print, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			var asked atomic.Int32
			s := serve(t, root, func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if r.Header.Get("Authorization") != "" || r.ContentLength != 0 {
					t.Error("something was sent")
				}
				tc.answer(w, r)
			})
			got, err := fetchRoot(context.Background(), s.URL, tc.print)
			if tc.ok != (err == nil) || tc.ok && got != root.pem {
				t.Errorf("fetchRoot = %q, %v", got, err)
			}
			if n := asked.Load(); n != 1 {
				t.Errorf("asked %d times", n)
			}
		})
	}
}

func TestLinkCodeWorksOnce(t *testing.T) {
	c := newCores(t)
	leto, mini, hera := c.add("leto", "acme"), c.add("mini", "acme"), c.add("hera", "acme")
	link := leto.code()
	if err := mini.join(strings.ToLower(link)); err != nil {
		t.Fatalf("in lower case: %v", err)
	}
	if _, err := leto.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	err := hera.join(link)
	wantCode(t, err, report.LinkCodeInvalid)
	wantStep(t, err, "nearhost link")
	hera.wantUnlinked("hera")

	link = leto.code()
	c.ahead.Add(int64(10*time.Minute + time.Second))
	wantCode(t, hera.join(link), report.LinkCodeInvalid)
	if st := leto.s.CodeState(CodeIn(link)); st.Linked || !st.Expired {
		t.Error("the code has not expired")
	}
	// A core that has started again knows none of its codes.
	if st := leto.s.CodeState("K7Q2MFXD"); !st.Expired {
		t.Error("an unknown code has not expired")
	}
}

// A code that runs out while the first core calls back still links, and isn't
// said to have expired meanwhile. When that join fails it has.
func TestLinkCodeExpiresDuringTheJoin(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	link := leto.code()
	works := false
	mini.setBefore(func(w http.ResponseWriter, _ *http.Request) bool {
		c.ahead.Add(int64(11 * time.Minute))
		if st := leto.s.CodeState(CodeIn(link)); st.Linked || st.Expired {
			t.Errorf("during the join the code is %+v", st)
		}
		if !works {
			w.WriteHeader(http.StatusNotFound)
		}
		return !works
	})
	wantCode(t, mini.join(link), report.LinkRefused)
	if st := leto.s.CodeState(CodeIn(link)); st.Linked || !st.Expired {
		t.Errorf("after a join that failed the code is %+v, want it expired", st)
	}
	link, works = leto.code(), true
	if err := mini.join(link); err != nil {
		t.Fatal(err)
	}
	if st := leto.s.CodeState(CodeIn(link)); !st.Linked || st.Expired || st.Failed {
		t.Errorf("after the join the code is %+v, want it linked", st)
	}
}

// Ten wrong codes from one address are all it may try in ten minutes.
func TestLinkTooManyWrongCodes(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	link := leto.code()
	for range 10 {
		wantCode(t, mini.join(leto.url+"/link#WRONG234"), report.LinkCodeInvalid)
	}
	wantCode(t, mini.join(leto.url+"/link#WRONG234"), report.PairTooManyTries)
	wantCode(t, mini.join(link), report.PairTooManyTries)
	leto.wantUnlinked("leto")
	c.ahead.Add(int64(10*time.Minute + time.Second))
	if err := mini.join(leto.code()); err != nil {
		t.Errorf("ten minutes later: %v", err)
	}
}

// Two joins with one code overlap, and one wins.
func TestLinkTwoJoinsAtOnce(t *testing.T) {
	c := newCores(t)
	leto, mini, hera := c.add("leto", "acme"), c.add("mini", "acme"), c.add("hera", "acme")
	link := leto.code()
	own, _ := hera.keys()
	var second error
	// mini is called back while leto takes its join: hera comes then.
	mini.setBefore(func(http.ResponseWriter, *http.Request) bool {
		second = hera.join(link)
		return false
	})
	if err := mini.join(link); err != nil {
		t.Fatal(err)
	}
	wantCode(t, second, report.LinkExists)
	if p := leto.peer(); p.Machine != "mini" {
		t.Errorf("leto is linked with %s", p.Machine)
	}
	hera.wantUnlinked("hera")
	if now, _ := hera.keys(); now != own {
		t.Error("hera's push key changed")
	}
}

// When the first core can't call the joining one back, neither keeps
// anything, and the same link works once it can.
func TestLinkOneWayIsRefused(t *testing.T) {
	c := newCores(t)
	leto, mini, hera := c.add("leto", "ca"), c.add("mini", "ca"), c.add("hera", "ca")
	gone := httptest.NewServer(nil)
	gone.Close()
	own, _ := mini.keys()
	right := mini.self
	link := leto.code()
	for name, tc := range map[string]struct {
		self func(*Self)
		code report.Code
	}{
		"nobody there":      {func(s *Self) { s.URL = strings.Replace(gone.URL, "http:", "https:", 1) }, report.LinkUnreachable},
		"another root":      {func(s *Self) { s.RootPEM = hera.self.RootPEM }, report.LinkCertificate},
		"another core":      {func(s *Self) { s.URL = hera.url }, report.LinkCertificate},
		"not https":         {func(s *Self) { s.URL = strings.Replace(s.URL, "https:", "http:", 1) }, report.LinkUnreachable},
		"a root that isn't": {func(s *Self) { s.RootPEM = "x" }, report.ControlBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			mini.setSelf(tc.self)
			defer mini.setSelf(func(s *Self) { *s = right })
			err := mini.join(link)
			wantCode(t, err, tc.code)
			if tc.code != report.ControlBadRequest && !strings.Contains(err.Error(), "leto can't reach mini") {
				t.Errorf("the error does not say who can't reach whom: %v", err)
			}
			leto.wantUnlinked("leto")
			mini.wantUnlinked("mini")
			if now, _ := mini.keys(); now != own {
				t.Error("mini's push key changed")
			}
		})
	}
	// A server that isn't Nearhost is told apart.
	mini.setBefore(func(w http.ResponseWriter, _ *http.Request) bool {
		io.WriteString(w, "<html>")
		return true
	})
	wantCode(t, mini.join(link), report.LinkRefused)
	leto.wantUnlinked("leto, after a page")
	mini.setBefore(nil)
	if err := mini.join(link); err != nil {
		t.Errorf("the same link, once leto can: %v", err)
	}
}

// postJoin sends body to k's /join, as no core would.
func (k *testCore) postJoin(contentType, body string) (int, string) {
	k.t.Helper()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: insecureTLS(), DisableKeepAlives: true}}
	resp, err := client.Post(k.url+Prefix+"/join", contentType, strings.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// Without a good code no address makes a core call anything.
func TestJoinCallsNobodyWithoutACode(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	leto.code()
	body := func(code string) string {
		data, _ := json.Marshal(map[string]any{"code": code, "core": "core-mini", "machine": "mini", "url": mini.url, "token": "t", "later": true})
		return string(data)
	}
	for _, code := range []string{"", "WRONG234"} {
		if status, answer := leto.postJoin("application/json", body(code)); status != http.StatusBadRequest || !strings.Contains(answer, string(report.LinkCodeInvalid)) {
			t.Errorf("code %q = %d %s", code, status, answer)
		}
	}
	code := CodeIn(leto.code())
	if status, _ := leto.postJoin("text/plain", body(code)); status != http.StatusForbidden {
		t.Errorf("not JSON = %d", status)
	}
	if status, answer := leto.postJoin("application/json", "{"+code); status != http.StatusBadRequest || strings.Contains(answer, code) {
		t.Errorf("not a request = %d %s", status, answer)
	}
	if got := mini.requests(); len(got) != 0 {
		t.Errorf("mini was asked %q", got)
	}
	// A field from a later release is no reason to refuse.
	if status, answer := leto.postJoin("application/json", body(code)); status != http.StatusOK {
		t.Errorf("with a field leto doesn't know = %d %s", status, answer)
	}
}

func TestLinkToTheSameCore(t *testing.T) {
	c := newCores(t)
	leto, twin := c.add("leto", "ca"), c.add("mini", "ca")
	wantCode(t, leto.join(leto.code()), report.LinkSameCore)
	leto.wantUnlinked("leto")
	twin.s.o.Core = leto.s.o.Core
	link := leto.code()
	wantCode(t, twin.join(link), report.LinkSameCore)
	twin.wantUnlinked("its twin")
}

func TestLinkOnlyOne(t *testing.T) {
	c := newCores(t)
	leto, mini, hera := c.add("leto", "acme"), c.add("mini", "acme"), c.add("hera", "acme")
	spare := leto.code()
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	// A linked core makes no code, takes none it made before, and joins none.
	_, _, err := leto.s.NewCode()
	wantCode(t, err, report.LinkExists)
	wantStep(t, err, "nearhost unlink")
	err = hera.join(spare)
	wantCode(t, err, report.LinkExists)
	wantStep(t, err, "nearhost unlink")
	wantCode(t, mini.join(hera.code()), report.LinkExists)
	if leto.peer().Machine != "mini" || mini.peer().Machine != "leto" {
		t.Error("the link changed")
	}
	hera.wantUnlinked("hera")
}

func TestJoinRefusesWhatIsNoLink(t *testing.T) {
	c := newCores(t)
	mini := c.add("mini", "acme")
	for _, link := range []string{
		"", "K7Q2MFXD", "https://nearhost.lab.example.dev/link", "https://nearhost.lab.example.dev/link#",
		"http://nearhost.lab.example.dev/link#K7Q2MFXD", "https://nearhost.lab.example.dev/pair#K7Q2MFXD",
		"https://nearhost.lab.example.dev/link?x#K7Q2MFXD", "https://u@nearhost.lab.example.dev/link#K7Q2MFXD",
		"https://nearhost.lab.example.dev/link#K7Q2MFXD.abcd", "https://nearhost.lab.example.dev/link#K7Q2MFXD." + strings.Repeat("x", 64),
		"https:///link#K7Q2MFXD", "https://nearhost.lab.example.dev:port/link#K7Q2MFXD",
	} {
		wantCode(t, mini.join(link), report.LinkCodeInvalid)
	}
}

// cmd.exe passes single quotes on as part of the link.
func TestJoinTakesAQuotedLink(t *testing.T) {
	to, err := parseLink(" 'https://nearhost.lab.example.dev:6327/link#K7Q2MFXD' ")
	if err != nil || to.base != "https://nearhost.lab.example.dev:6327" || to.code != "K7Q2MFXD" || to.print != nil {
		t.Errorf("parseLink = %+v, %v", to, err)
	}
}

// When the answer to a join is lost, the first core is linked and the joining
// one isn't, and is told how to put that right.
func TestLinkAnswerLost(t *testing.T) {
	for name, lose := range map[string]func(w http.ResponseWriter){
		"cut off":    func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
		"not JSON":   func(w http.ResponseWriter) { io.WriteString(w, "<html>") },
		"incomplete": func(w http.ResponseWriter) { io.WriteString(w, `{"core": "core-leto"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCores(t)
			leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
			own, _ := mini.keys()
			leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != Prefix+"/join" {
					return false
				}
				leto.s.ServeHTTP(httptest.NewRecorder(), r)
				lose(w)
				return true
			})
			err := mini.join(leto.code())
			if err == nil {
				t.Fatal("linked")
			}
			wantStep(t, err, "nearhost unlink")
			mini.wantUnlinked("mini")
			if now, _ := mini.keys(); now != own {
				t.Error("mini's push key changed")
			}
			if leto.peer().Machine != "mini" {
				t.Error("leto is not linked with mini")
			}
			leto.setBefore(nil)
			// mini has no link, so there is nothing more to do there.
			if told, err := leto.s.Unlink(); err != nil || !told {
				t.Errorf("Unlink = %v, %v", told, err)
			}
			if err := mini.join(leto.code()); err != nil {
				t.Errorf("trying again: %v", err)
			}
		})
	}
}

// block puts a folder that isn't empty at path, where no file can be saved
// then, and returns what takes it away.
func block(t *testing.T, path string) (unblock func()) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, "in the way"), 0o700); err != nil {
		t.Error(err)
	}
	return func() {
		// Trying to save there can have made the folder unreadable.
		_ = os.Chmod(path, 0o700)
		if err := os.RemoveAll(path); err != nil {
			t.Error(err)
		}
	}
}

// A first core that can't save the link says so, keeps its code good, and
// neither is linked.
func TestLinkFirstCoreCannotSave(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	own, _ := mini.keys()
	link := leto.code()
	var unblock func()
	mini.setBefore(func(http.ResponseWriter, *http.Request) bool {
		unblock = block(t, leto.linkPath)
		return false
	})
	err := mini.join(link)
	if err == nil || !strings.Contains(err.Error(), "leto could not save the link") {
		t.Fatalf("Join = %v", err)
	}
	if strings.Contains(err.Error(), coreFolder) {
		t.Errorf("mini was told of leto's files: %v", err)
	}
	if !strings.Contains(leto.logs(), filepath.Join(coreFolder, "link.json")) {
		t.Errorf("leto did not log why: %q", leto.logs())
	}
	mini.wantUnlinked("mini")
	if now, _ := mini.keys(); now != own {
		t.Error("mini's push key changed")
	}
	mini.setBefore(nil)
	unblock()
	leto.wantUnlinked("leto")
	if err := mini.join(link); err != nil {
		t.Errorf("the same link, once leto can: %v", err)
	}
}

// A joining core that can't keep the link has the first one drop it too.
func TestLinkJoiningCoreCannotSave(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	own, _ := mini.keys()
	// The first core's push keys can't be used.
	leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/join" {
			return false
		}
		rec := httptest.NewRecorder()
		leto.s.ServeHTTP(rec, r)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Error(err)
		}
		out["vapid"] = map[string]string{"public": "x", "private": "s3cret-key"}
		json.NewEncoder(w).Encode(out)
		return true
	})
	link := leto.code()
	err := mini.join(link)
	if err == nil || strings.Contains(err.Error(), "s3cret-key") {
		t.Fatalf("Join = %v", err)
	}
	if st := leto.s.CodeState(CodeIn(link)); st.Linked || !st.Failed || st.Machine != "mini" {
		t.Errorf("leto's code is %+v, want it to have failed on mini", st)
	}
	mini.wantUnlinked("mini")
	leto.wantUnlinked("leto")
	if now, _ := mini.keys(); now != own {
		t.Error("mini's push key changed")
	}

	// Its link file can't be saved.
	var unblock func()
	leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == Prefix+"/join" {
			unblock = block(t, mini.linkPath)
		}
		return false
	})
	if err := mini.join(leto.code()); err == nil || !strings.Contains(err.Error(), "mini could not save the link") {
		t.Fatalf("Join = %v", err)
	}
	unblock()
	mini.wantUnlinked("mini")
	leto.wantUnlinked("leto")
	if now, _ := mini.keys(); now != own {
		t.Error("mini's push key changed")
	}
	leto.setBefore(nil)
	if err := mini.join(leto.code()); err != nil {
		t.Errorf("once it can: %v", err)
	}
}

// A push key file that can't be read refuses the link on either side, and
// changes nothing.
func TestLinkNeedsThePushKeys(t *testing.T) {
	c := newCores(t)
	leto, mini, hera := c.add("leto", "acme"), c.add("mini", "acme"), c.add("hera", "acme")
	link := leto.code()
	for _, k := range []*testCore{leto, mini} {
		if err := os.WriteFile(k.pushPath, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		k.s.o.Push = notify.OpenPushStore(k.pushPath, c.now)
	}
	_, _, err := leto.s.NewCode()
	wantCode(t, err, report.NotifyPushFile)
	before := len(leto.requests())
	_, err = mini.s.Join(context.Background(), link)
	wantCode(t, err, report.NotifyPushFile)
	if n := len(leto.requests()); n != before {
		t.Error("mini asked leto all the same")
	}
	// leto's file broke after it gave the code.
	err = hera.join(link)
	wantCode(t, err, report.NotifyPushFile)
	if strings.Contains(err.Error(), coreFolder) || !strings.Contains(leto.logs(), filepath.Join(coreFolder, "push.json")) {
		t.Errorf("hera was told %v, and leto logged %q", err, leto.logs())
	}
	if got := hera.requests(); len(got) != 0 {
		t.Errorf("hera was called back: %q", got)
	}
	for _, k := range []*testCore{leto, mini, hera} {
		k.wantUnlinked(k.self.Machine)
	}
	for _, k := range []*testCore{leto, mini} {
		if data, err := os.ReadFile(k.pushPath); err != nil || string(data) != "{broken" {
			t.Errorf("%s's push file is now %q, %v", k.self.Machine, data, err)
		}
	}
}

// Only the link token opens the routes, and it opens nothing else.
func TestLinkTokenAlone(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	store := devices.Open(filepath.Join(t.TempDir(), "devices.json"), []byte(strings.Repeat("k", 32)))
	device, err := store.Pair(store.NewPairCode().Code, "iPad", "192.168.77.9")
	if err != nil {
		t.Fatal(err)
	}
	proxy.SetDevices(store)
	tokens := notify.OpenTokens(filepath.Join(t.TempDir(), "notify-tokens.json"), time.Now)
	sender, err := tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	proxy.SetSender(onlyCheck{tokens})
	t.Cleanup(func() {
		proxy.SetDevices(nil)
		proxy.SetSender(nil)
	})
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: insecureTLS(), DisableKeepAlives: true}}
	ask := func(method, path, token string, cookie bool) (int, string) {
		t.Helper()
		r, err := http.NewRequest(method, leto.url+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		if cookie {
			r.AddCookie(&http.Cookie{Name: "__Host-nearhost-device", Value: token})
		} else if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	good := mini.peer().Token
	for what, token := range map[string]string{
		"nothing": "", "a device's token": device, "a sender's token": sender,
		"the other way's token": leto.peer().Token, "the token's hash": leto.peer().Accepts,
	} {
		for _, route := range []string{"POST /unlink", "POST /hello", "GET /state", "POST /record", "POST /push", "POST /send", "POST /root", "GET /join", "GET /"} {
			method, path, _ := strings.Cut(route, " ")
			if status, body := ask(method, Prefix+path, token, false); status != http.StatusUnauthorized {
				t.Errorf("%s with %s = %d %s, want 401", route, what, status, body)
			}
		}
	}
	if status, _ := ask(http.MethodPost, Prefix+"/unlink", good, true); status != http.StatusUnauthorized {
		t.Errorf("the link token as a cookie = %d, want 401", status)
	}
	for _, route := range []string{"GET /api/v1/state", "GET /api/v1/notifications", "POST /api/v1/notifications", "GET /api/v1/session", "POST /api/v1/link/code"} {
		method, path, _ := strings.Cut(route, " ")
		status, body := ask(method, path, good, false)
		bareStatus, bare := ask(method, path, "", false)
		if status != http.StatusUnauthorized || status != bareStatus || body != bare {
			t.Errorf("%s with the link token = %d %s, want what no credential gets: %d %s", route, status, body, bareStatus, bare)
		}
	}
	for _, route := range []string{"GET /other", "POST /state", "GET /hello", "GET /record", "GET /push", "GET /send", "GET /unlink"} {
		method, path, _ := strings.Cut(route, " ")
		if status, body := ask(method, Prefix+path, good, false); status != http.StatusNotFound {
			t.Errorf("%s with the link token = %d %s, want 404", route, status, body)
		}
	}
	for route, want := range map[string]int{"GET /state": http.StatusOK, "POST /hello": http.StatusOK, "POST /record": http.StatusBadRequest, "POST /push": http.StatusBadRequest, "POST /send": http.StatusBadRequest} {
		method, path, _ := strings.Cut(route, " ")
		if status, body := ask(method, Prefix+path, good, false); status != want {
			t.Errorf("%s with the link token = %d %s, want %d", route, status, body, want)
		}
	}
	leto.peer() // still linked, after all of it
	if status, body := ask(http.MethodPost, Prefix+"/unlink", good, false); status != http.StatusNoContent {
		t.Errorf("/unlink with the link token = %d %s", status, body)
	}
	if status, _ := ask(http.MethodGet, Prefix+"/state", good, false); status != http.StatusUnauthorized {
		t.Errorf("the token after unlinking = %d, want 401", status)
	}
}

// onlyCheck is a sender that checks tokens and sends nothing.
type onlyCheck struct{ *notify.Tokens }

func (onlyCheck) Send(context.Context, notify.Source, notify.Input) (notify.Result, error) {
	return notify.Result{}, nil
}
func (onlyCheck) Post(notify.Source, notify.Input) (notify.Notification, error) {
	return notify.Notification{}, nil
}

func TestUnlink(t *testing.T) {
	for _, by := range []string{"leto", "mini"} {
		t.Run("by "+by, func(t *testing.T) {
			c := newCores(t)
			leto, mini := c.add("leto", "ca"), c.add("mini", "acme")
			if err := mini.join(leto.code()); err != nil {
				t.Fatal(err)
			}
			shared, _ := leto.keys()
			runs, other := leto, mini
			if by == "mini" {
				runs, other = mini, leto
			}
			told, err := runs.s.Unlink()
			if err != nil || !told {
				t.Fatalf("Unlink = %v, %v", told, err)
			}
			leto.wantUnlinked("leto")
			mini.wantUnlinked("mini")
			if now, _ := runs.keys(); now == shared {
				t.Error("the core that unlinked keeps the shared key")
			}
			if now, _ := other.keys(); now != shared {
				t.Error("the other core's key changed")
			}
			_, err = runs.s.Unlink()
			wantCode(t, err, report.LinkNone)
		})
	}
}

func TestUnlinkWithTheOtherDown(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	shared, _ := leto.keys()
	leto.setBefore(func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) })
	if told, err := mini.s.Unlink(); err != nil || told {
		t.Fatalf("Unlink = %v, %v, want leto not told", told, err)
	}
	mini.wantUnlinked("mini")
	if now, _ := mini.keys(); now == shared {
		t.Error("mini keeps the shared key")
	}
	leto.peer()
}

// A link file that can't be understood is no reason to stay linked.
func TestUnlinkWithADamagedFile(t *testing.T) {
	c := newCores(t)
	mini := c.add("mini", "acme")
	own, _ := mini.keys()
	if err := os.WriteFile(mini.linkPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	wantCode(t, mini.join("https://nearhost.lab.example.dev/link#K7Q2MFXD"), report.LinkFile)
	if told, err := mini.s.Unlink(); err != nil || told {
		t.Fatalf("Unlink = %v, %v, want nobody told", told, err)
	}
	mini.wantUnlinked("mini")
	if now, _ := mini.keys(); now == own {
		t.Error("the push key is the same")
	}
}

// A push key that can't be renewed leaves the link as it is, so that
// unlinking can be tried again.
func TestUnlinkNeedsThePushKeys(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mini.pushPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	mini.s.o.Push = notify.OpenPushStore(mini.pushPath, c.now)
	_, err := mini.s.Unlink()
	wantCode(t, err, report.NotifyPushFile)
	wantStillLinked(t, err, "leto")
	mini.peer()
	leto.peer()
}

// wantStillLinked wants err to say that the link stays, what that leaves machine
// with, and how to end it, and nothing of a key that hasn't changed.
func wantStillLinked(t *testing.T, err error, machine string) {
	t.Helper()
	wantStep(t, err, "nearhost unlink")
	m, _ := report.As(err)
	if !strings.Contains(m.Title, "still linked") || !strings.Contains(m.Why, machine+" keeps its access") || strings.Contains(m.Why, "has a new push key") {
		t.Errorf("the error is %q because %q", m.Title, m.Why)
	}
}

// Nor does a disk that takes no new key end the link, and the error says so.
func TestUnlinkWhenThePushKeyCannotBeSaved(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	own, _ := mini.keys()
	if err := os.Remove(mini.pushPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(mini.pushPath, 0o700); err != nil { // no file can replace it
		t.Fatal(err)
	}
	_, err := mini.s.Unlink()
	wantCode(t, err, report.LinkFile)
	wantStillLinked(t, err, "leto")
	if now, _ := mini.keys(); now != own {
		t.Error("the push key changed")
	}
	p := mini.peer()
	leto.peer()
	m, _ := report.As(err)
	for _, secret := range []string{p.Token, p.Accepts, p.URL} {
		if text := m.Title + m.Why + err.Error(); secret != "" && strings.Contains(text, secret) {
			t.Error("the error holds a secret or an address")
		}
	}
	if err := os.Remove(mini.pushPath); err != nil {
		t.Fatal(err)
	}
	if told, err := mini.s.Unlink(); err != nil || !told {
		t.Errorf("once it can: %v, %v", told, err)
	}
}

// A device of a core that joined takes its pushes there only when its user
// asked for it, and from then on renews as on any core.
func TestSubscribeOnACoreThatJoined(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	sub := browserSub(t)
	for _, k := range []*testCore{leto, mini} {
		if err := k.s.Subscribe("ipad", sub, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	if d, err := leto.push.Device("ipad"); err != nil || d.Sub == nil {
		t.Errorf("leto dropped its device: %v", err)
	}
	through := func(k *testCore, device, want string) {
		t.Helper()
		if got, err := k.s.Through(device); err != nil || got != want {
			t.Errorf("Through(%s) on %s = %q, %v, want %q", device, k.self.Machine, got, err, want)
		}
	}
	through(leto, "ipad", "")
	if err := leto.s.Subscribe("iphone", sub, false); err != nil {
		t.Errorf("on the first core: %v", err)
	}
	for _, device := range []string{"ipad", "iphone"} {
		through(mini, device, "leto")
		err := mini.s.Subscribe(device, sub, false)
		wantCode(t, err, report.NotifyThroughLink)
		if !strings.Contains(err.Error(), "leto") {
			t.Errorf("the refusal does not name leto: %v", err)
		}
		if d, err := mini.push.Device(device); err != nil || d.Sub != nil {
			t.Errorf("%s was subscribed: %v", device, err)
		}
	}
	if err := mini.s.Subscribe("ipad", sub, true); err != nil {
		t.Fatal(err)
	}
	through(mini, "ipad", "")
	if err := mini.s.Subscribe("ipad", sub, false); err != nil {
		t.Errorf("a renewal: %v", err)
	}
	through(mini, "iphone", "leto")
	wantCode(t, mini.s.Subscribe("iphone", sub, false), report.NotifyThroughLink)

	if _, err := leto.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	through(mini, "iphone", "")
	if err := mini.s.Subscribe("iphone", sub, false); err != nil {
		t.Errorf("after unlinking: %v", err)
	}
}

// browserSub is a subscription a browser could give.
func browserSub(t *testing.T) notify.Subscription {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return notify.Subscription{
		Endpoint: "https://web.push.apple.com/secret",
		P256dh:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
	}
}

// A core that stops ends a join under way, and nothing is written after Close.
func TestCloseEndsAJoin(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	link := leto.code()
	asked := make(chan struct{})
	leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		close(asked)
		<-r.Context().Done()
		return true
	})
	joined := make(chan error, 1)
	go func() {
		_, err := mini.s.Join(context.Background(), link)
		joined <- err
	}()
	<-asked
	mini.s.Close()
	if err := <-joined; err == nil {
		t.Error("linked")
	}
	mini.wantUnlinked("mini")
	if err := mini.join(link); err == nil {
		t.Error("a closed core joined")
	}
}

// A first core that stops during its call back links nothing.
func TestCloseDuringTheCallBack(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	own, _ := mini.keys()
	closed := make(chan struct{})
	mini.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		go func() {
			leto.s.Close()
			close(closed)
		}()
		<-r.Context().Done()
		return true
	})
	if err := mini.join(leto.code()); err == nil {
		t.Error("linked")
	}
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not end")
	}
	leto.wantUnlinked("leto")
	mini.wantUnlinked("mini")
	if now, _ := mini.keys(); now != own {
		t.Error("mini's push key changed")
	}
}

// A link that can't be deleted is still there, and so is what it means for
// the devices: those of a core that joined get nothing from it until then.
func TestUnlinkCannotDeleteTheLink(t *testing.T) {
	for _, by := range []string{"leto", "mini"} {
		t.Run("by "+by, func(t *testing.T) {
			c := newCores(t)
			leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
			if err := mini.join(leto.code()); err != nil {
				t.Fatal(err)
			}
			runs := leto
			if by == "mini" {
				runs = mini
			}
			remove := removeFile
			removeFile = func(string) error { return errors.New("in use") }
			defer func() { removeFile = remove }()
			_, err := runs.s.Unlink()
			wantCode(t, err, report.LinkFile)
			wantStep(t, err, "nearhost unlink")
			again := runs.s.Subscribe("ipad", browserSub(t), false) == nil
			if says := strings.Contains(err.Error(), "get notifications again once"); says != again {
				t.Errorf("devices can subscribe: %v, but the error is %v", again, err)
			}
			if by == "mini" && !strings.Contains(err.Error(), "get none from this") {
				t.Errorf("the error doesn't say that devices get nothing: %v", err)
			}
			removeFile = remove
			if told, err := runs.s.Unlink(); err != nil || !told {
				t.Errorf("once it can: %v, %v", told, err)
			}
		})
	}
}

// unlinkWith sends k's /unlink the token, or none for "".
func (k *testCore) unlinkWith(token string) (int, string) {
	k.t.Helper()
	r, err := http.NewRequest(http.MethodPost, k.url+Prefix+"/unlink", strings.NewReader("{}"))
	if err != nil {
		k.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: insecureTLS(), DisableKeepAlives: true}}
	resp, err := client.Do(r)
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// Only the link's own refusal says that the other core holds no link. Its API
// turns every unknown caller away.
func TestUnlinkTold(t *testing.T) {
	for code, want := range map[report.Code]bool{report.LinkNotLinked: true, report.ProxyAPISignIn: false} {
		t.Run(string(code), func(t *testing.T) {
			_, leto, mini := watched(t)
			leto.setBefore(func(w http.ResponseWriter, _ *http.Request) bool {
				report.WriteProblemStatus(w, report.Errorf(code, "No."), http.StatusUnauthorized, nil)
				return true
			})
			if told, err := mini.s.Unlink(); err != nil || told != want {
				t.Errorf("Unlink = %v, %v, want told %v", told, err, want)
			}
		})
	}
}

// While a core is being linked it can't say that it has no such link, as it
// may save one yet.
func TestUnlinkWhileTheOtherIsLinking(t *testing.T) {
	c := newCores(t)
	leto, mini, hera := c.add("leto", "acme"), c.add("mini", "acme"), c.add("hera", "acme")
	if err := mini.s.o.File.Save(Peer{Core: "core-leto", Machine: "leto", URL: leto.url, Token: "s3cret", Joined: true}); err != nil {
		t.Fatal(err)
	}
	hera.setBefore(func(http.ResponseWriter, *http.Request) bool {
		if told, err := mini.s.Unlink(); err != nil || told {
			t.Errorf("Unlink = %v, %v, want leto not told", told, err)
		}
		status, body := leto.unlinkWith("another")
		if status != http.StatusConflict || strings.Contains(body, "leto") || strings.Contains(body, "hera") {
			t.Errorf("/unlink with a wrong token = %d %s", status, body)
		}
		if status, body := leto.unlinkWith(""); status != http.StatusUnauthorized {
			t.Errorf("/unlink with no token = %d %s, want 401", status, body)
		}
		return false
	})
	if err := hera.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	if status, body := leto.unlinkWith("another"); status != http.StatusUnauthorized {
		t.Errorf("/unlink with a wrong token, once linked = %d %s, want 401", status, body)
	}
	leto.peer()
}

// A core that can't read its link can't say that it has none either.
func TestUnlinkWithTheOthersFileDamaged(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leto.linkPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	status, body := leto.unlinkWith("another")
	if status != http.StatusInternalServerError || !strings.Contains(body, string(report.LinkFile)) {
		t.Errorf("/unlink = %d %s, want %s", status, body, report.LinkFile)
	}
	for _, s := range []string{coreFolder, "link.json", "broken", "mini", "leto"} {
		if strings.Contains(body, s) {
			t.Errorf("the answer holds %q: %s", s, body)
		}
	}
	if status, body := leto.unlinkWith(""); status != http.StatusUnauthorized {
		t.Errorf("/unlink with no token = %d %s, want 401", status, body)
	}
	if told, err := mini.s.Unlink(); err != nil || told {
		t.Errorf("Unlink = %v, %v, want leto not told", told, err)
	}
	if data, err := os.ReadFile(leto.linkPath); err != nil || string(data) != "{broken" {
		t.Errorf("leto's file is now %q, %v", data, err)
	}
}

// Why a core can't answer for its root is for its own log: anyone may ask.
func TestRootErrorIsNotSent(t *testing.T) {
	c := newCores(t)
	leto := c.add("leto", "ca")
	leto.mu.Lock()
	leto.selfErr = report.Errorf(report.CAUnreadable, "Nearhost could not read its root certificate.").Because("open /home/someone/root.crt: denied")
	leto.mu.Unlock()
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: insecureTLS(), DisableKeepAlives: true}}
	for range 3 {
		resp, err := client.Get(leto.url + Prefix + "/root")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(body), string(report.CAUnreadable)) || strings.Contains(string(body), "someone") {
			t.Errorf("GET /root = %d %s", resp.StatusCode, body)
		}
	}
	if n := strings.Count(leto.logs(), "/home/someone/root.crt"); n != 1 {
		t.Errorf("the cause was logged %d times, want once: %q", n, leto.logs())
	}
}

// A wrong code is told nothing of the core, its machine's name included.
func TestWrongCodeIsToldNothing(t *testing.T) {
	c := newCores(t)
	leto := c.add("leto", "acme")
	if status, body := leto.postJoin("application/json", `{"code": "WRONG"}`); status != http.StatusBadRequest || strings.Contains(body, "leto") {
		t.Errorf("a wrong code = %d %s", status, body)
	}
}
