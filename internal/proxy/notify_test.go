package proxy

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	nhapi "github.com/nearhost/nearhost/api"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// senders is a Sender as the core's is: real tokens, and a real service that
// no device can reach, whose history says what was sent.
type senders struct {
	*notify.Tokens
	*notify.Service
	history *notify.Store
	token   string // of the sender "server"
}

// setSenders sets a Sender for the test, with paired devices and an API too.
func setSenders(t *testing.T) *senders {
	t.Helper()
	freshSecret(t)
	setFakeDevices(t)
	setFakeAPI(t)
	dir := t.TempDir()
	s := &senders{
		Tokens:  notify.OpenTokens(filepath.Join(dir, "notify-tokens.json"), time.Now),
		history: notify.OpenStore(filepath.Join(dir, "notifications.json"), time.Now),
	}
	s.Service = notify.New(notify.Options{
		Store:     s.history,
		Push:      notify.OpenPushStore(filepath.Join(dir, "push.json"), time.Now),
		Pusher:    noPush{},
		Paired:    func() ([]string, error) { return nil, nil },
		Networked: func() bool { return false },
		Publish:   func(notify.Notification) {},
		Now:       time.Now,
	})
	t.Cleanup(s.Close)
	var err error
	if s.token, err = s.Add("server"); err != nil {
		t.Fatal(err)
	}
	SetSender(s)
	t.Cleanup(func() { SetSender(nil) })
	return s
}

type noPush struct{}

func (noPush) Push(context.Context, notify.Subscription, notify.Notification) (notify.Outcome, error) {
	return notify.Refused, errors.New("no push in tests")
}

// only is the one notification listed.
func (s *senders) only(t *testing.T, what string) notify.Notification {
	t.Helper()
	list := s.history.List()
	if len(list) != 1 {
		t.Fatalf("%s: %d notifications are listed, want 1", what, len(list))
	}
	return list[0]
}

func (s *senders) wantNone(t *testing.T, what string) {
	t.Helper()
	if n := len(s.history.List()); n != 0 {
		t.Errorf("%s: %d notifications are listed, want none", what, n)
	}
}

// parsed is the request the text raw makes, read as the server reads one, so
// its headers are as they come off the wire. It is at the network host.
func parsed(t *testing.T, raw, body string) *http.Request {
	t.Helper()
	head := strings.ReplaceAll(strings.TrimSpace(raw), "\n", "\r\n")
	r, err := http.ReadRequest(bufio.NewReader(strings.NewReader(head + "\r\nHost: " + netPageHost + "\r\n\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	out := netRequest(r.Method, r.URL.String(), strings.NewReader(body))
	out.Header = r.Header
	return out
}

func apiSend(token, body string) *http.Request {
	r := withBearer(netRequest("POST", "/api/v1/notifications", strings.NewReader(body)), token)
	r.Header.Set("Content-Type", "application/json")
	return r
}

func ntfySend(token, path, body string) *http.Request {
	return withBearer(netRequest("POST", path, strings.NewReader(body)), token)
}

func asBasic(r *http.Request, user, password string) *http.Request {
	r.SetBasicAuth(user, password)
	return r
}

// wantNtfyError fails the test unless w is an error in ntfy's form.
func wantNtfyError(t *testing.T, what string, w *httptest.ResponseRecorder, status int) {
	t.Helper()
	var e map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Errorf("%s: status %d, body %s", what, w.Code, w.Body.String())
		return
	}
	text, _ := e["error"].(string)
	if w.Code != status || e["http"] != float64(status) || e["code"] != float64(status*100+1) || text == "" || len(e) != 3 {
		t.Errorf("%s: status %d, body %s, want %d in ntfy's form", what, w.Code, w.Body.String(), status)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("%s: Content-Type %q", what, ct)
	}
}

func TestSenderAPI(t *testing.T) {
	s := setSenders(t)
	w := serveNet(t, netHome(), apiSend(s.token, `{"id": "b1", "title": "Build done", "body": "All green", "link": "https://ci.example.com/7",
		"priority": "high", "app": "ci", "key": "build", "source": {"kind": "nearhost", "name": "forged"}, "newer": true}`))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"id":"b1","duplicate":false,"delivered":0,"reason":"not-networked"}` {
		t.Fatalf("status %d, body %s", w.Code, w.Body.String())
	}
	wantAPIHeaders(t, "a send", w)
	n := s.only(t, "a send")
	if n.Source != (notify.Source{Kind: notify.FromToken, Name: "server"}) || n.Title != "Build done" || n.Body != "All green" ||
		n.Link != "https://ci.example.com/7" || n.Priority != notify.High || n.App != "ci" || n.Key != "build" {
		t.Errorf("listed %+v", n)
	}
	if w := serveNet(t, netHome(), apiSend(s.token, `{"id": "b1", "title": "Build done"}`)); !strings.Contains(w.Body.String(), `"duplicate":true`) {
		t.Errorf("a repeat: %d %s", w.Code, w.Body.String())
	}
}

func TestSenderAPIRefusals(t *testing.T) {
	s := setSenders(t)
	for _, c := range []struct{ name, body, code string }{
		{"not JSON", `{"title": `, "control.bad-request"},
		{"over 128 KiB", `{"title": "t", "body": "` + strings.Repeat("x", 128<<10) + `"}`, "control.bad-request"},
		{"no title", `{"body": "b"}`, "notify.invalid"},
		{"the reserved app", `{"title": "t", "app": "NearHost"}`, "notify.invalid"},
		{"link", `{"title": "t", "link": "file:///etc/passwd"}`, "notify.invalid"},
	} {
		wantProblem(t, c.name, serveNet(t, netHome(), apiSend(s.token, c.body)), http.StatusBadRequest, c.code)
	}
	form := apiSend(s.token, `{"title": "t"}`)
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wantProblem(t, "a form", serveNet(t, netHome(), form), http.StatusForbidden, "proxy.api-write-refused")
	s.wantNone(t, "refused sends")

	for range 30 {
		serveNet(t, netHome(), apiSend(s.token, `{"title": "t"}`))
	}
	w := serveNet(t, netHome(), apiSend(s.token, `{"title": "t"}`))
	wantProblem(t, "past the limit", w, http.StatusTooManyRequests, "notify.rate-limited")
	if w.Header().Get("Retry-After") == "" {
		t.Error("a 429 has no Retry-After")
	}
}

// Every field at its longest is taken, all emoji and written as \u escapes, as
// Python's json.dumps writes anything outside ASCII.
func TestSenderAPITakesTheLongestInput(t *testing.T) {
	s := setSenders(t)
	emoji := func(n int) string { return strings.Repeat(`\ud83d\ude00`, n) }
	id := strings.Repeat("i", 64)
	body := `{"id": "` + id + `", "title": "` + emoji(200) + `", "body": "` + emoji(4000) + `", "link": "/` + emoji(2047) +
		`", "priority": "normal", "app": "` + emoji(64) + `", "key": "` + emoji(64) + `"}`
	if w := serveNet(t, netHome(), apiSend(s.token, body)); w.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", w.Code, w.Body.String())
	}
	n := s.only(t, "the longest input")
	kept := func(n int) string { return strings.Repeat("\U0001F600", n) }
	if n.ID != id || n.Title != kept(200) || n.Body != kept(4000) || n.Link != "/"+kept(2047) || n.App != kept(64) || n.Key != kept(64) {
		t.Errorf("kept %d, %d, %d, %d and %d bytes of the title, body, link, app and key", len(n.Title), len(n.Body), len(n.Link), len(n.App), len(n.Key))
	}
}

// A sender's token opens nothing but the sends: every other operation of the
// schema is 401, as with no credential.
func TestSenderTokenOpensNothingElse(t *testing.T) {
	s := setSenders(t)
	api := setFakeAPI(t)
	doc, err := openapi3.NewLoader().LoadFromData(nhapi.Schema)
	if err != nil {
		t.Fatal(err)
	}
	tried := 0
	try := func(method, path string) {
		t.Helper()
		r := withBearer(netRequest(method, "/api"+path, strings.NewReader("{}")), s.token)
		r.Header.Set("Content-Type", "application/json")
		wantProblem(t, method+" "+path, serveNet(t, netHome(), r), http.StatusUnauthorized, "proxy.api-sign-in")
		tried++
	}
	for path, item := range doc.Paths.Map() {
		for method := range item.Operations() {
			switch method + " " + path {
			case "POST /v1/notifications", "POST /v1/devices/pair": // the send itself, and the route with no credential
			default:
				try(method, path)
			}
		}
	}
	if tried < 50 {
		t.Errorf("only %d operations were tried", tried)
	}
	try("PUT", "/v1/notifications")
	try("POST", "/v1/notifications/")
	try("POST", "/v1/%6eotifications")
	if calls := api.called(); len(calls) != 0 {
		t.Errorf("the API was sent %v", calls)
	}
	// Nor is it a device's cookie.
	if w := serveNet(t, netHome(), withDevice(netRequest("GET", "/api/v1/state", nil), s.token)); w.Code != http.StatusUnauthorized {
		t.Errorf("as a cookie: %d", w.Code)
	}
}

// Nothing but a sender's token sends, whichever way it is given.
func TestSenderNeedsItsToken(t *testing.T) {
	s := setSenders(t)
	removed, err := s.Add("old")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("old"); err != nil {
		t.Fatal(err)
	}
	secret, err := pageSecret()
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*http.Request){
		"no credential":       func(r *http.Request) { r.Header.Del("Authorization") },
		"a device's token":    func(r *http.Request) { withBearer(r, "good-token") },
		"a device's password": func(r *http.Request) { r.SetBasicAuth("", "good-token") },
		"a device's cookie":   func(r *http.Request) { r.Header.Del("Authorization"); withDevice(r, "good-token") },
		"the page's cookie": func(r *http.Request) {
			r.Header.Del("Authorization")
			r.AddCookie(&http.Cookie{Name: pageCookie, Value: secret})
		},
		"the token as a cookie":  func(r *http.Request) { r.Header.Del("Authorization"); withDevice(r, s.token) },
		"a removed token":        func(r *http.Request) { withBearer(r, removed) },
		"an empty bearer":        func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") },
		"another scheme":         func(r *http.Request) { r.Header.Set("Authorization", "Digest "+s.token) },
		"the bare token":         func(r *http.Request) { r.Header.Set("Authorization", s.token) },
		"the token as user name": func(r *http.Request) { r.SetBasicAuth(s.token, "") },
		"two credentials":        func(r *http.Request) { r.Header.Add("Authorization", "Bearer good-token") },
	} {
		r := apiSend(s.token, `{"title": "t"}`)
		change(r)
		w := serveNet(t, netHome(), r)
		wantProblem(t, name, w, http.StatusUnauthorized, "proxy.api-sign-in")
		for _, path := range []string{"/ntfy", "/ntfy/", "/ntfy/alerts"} {
			r := ntfySend(s.token, path, `{"topic": "alerts"}`)
			change(r)
			w := serveNet(t, netHome(), r)
			wantNtfyError(t, name+" at "+path, w, http.StatusUnauthorized)
			if strings.Contains(w.Body.String(), s.token) || strings.Contains(w.Body.String(), "good-token") {
				t.Errorf("%s: the answer holds a token", name)
			}
		}
	}
	wantProblem(t, "basic auth at the API", serveNet(t, netHome(), asBasic(apiSend("", `{"title": "t"}`), "", s.token)), http.StatusUnauthorized, "proxy.api-sign-in")
	s.wantNone(t, "refused sends")
}

func TestSenderOnlyAtTheNetworkHost(t *testing.T) {
	setTestApp(t)
	s := setSenders(t)
	local := &Home{Version: "1.2.3", WebPort: 7443}
	for _, path := range []string{"/ntfy", "/ntfy/", "/ntfy/alerts"} {
		at := func(host string) *http.Request {
			r := asBasic(pageRequestWith("POST", path, strings.NewReader(`{"topic": "alerts"}`)), "", s.token)
			r.Host = host
			return r
		}
		for what, w := range map[string]*httptest.ResponseRecorder{
			"at the page's host":      serveNet(t, netHome(), at("nearhost.localhost:7443")),
			"at localhost":            serveNet(t, netHome(), at("localhost:7443")),
			"on a core not networked": serveNet(t, local, ntfySend(s.token, path, `{"topic": "alerts"}`)),
			"a GET there":             serveNet(t, local, pageRequest("GET", path)),
		} {
			if w.Code != http.StatusNotFound || w.Body.String() == appIndex {
				t.Errorf("%s %s: %d", path, what, w.Code)
			}
		}
	}
	r := apiSend(s.token, `{"title": "t"}`)
	r.Host, r.RemoteAddr = "nearhost.localhost:7443", "127.0.0.1:1"
	wantProblem(t, "the API at the page's host", serveNet(t, netHome(), r), http.StatusUnauthorized, "proxy.api-sign-in")
	wantProblem(t, "the API not networked", serveNet(t, local, apiSend(s.token, `{"title": "t"}`)), http.StatusUnauthorized, "proxy.api-sign-in")
	s.wantNone(t, "sends elsewhere")

	// A path that only looks like it is the app's.
	for _, path := range []string{"/ntfyx", "/ntfyx/alerts"} {
		if w := serveNet(t, netHome(), netRequest("GET", path, nil)); w.Code != http.StatusOK || w.Body.String() != appIndex {
			t.Errorf("GET %s: %d, want the app", path, w.Code)
		}
	}
}

// With no sender set, as while the core starts and stops, a send says so.
func TestSenderNotSet(t *testing.T) {
	s := setSenders(t)
	SetSender(nil)
	wantProblem(t, "the API", serveNet(t, netHome(), apiSend(s.token, `{"title": "t"}`)), http.StatusServiceUnavailable, "core.not-running")
	wantNtfyError(t, "ntfy", serveNet(t, netHome(), ntfySend(s.token, "/ntfy/alerts", "x")), http.StatusServiceUnavailable)
}

// The requests of tools that send to ntfy today, as they come off the wire.
func TestNtfySenders(t *testing.T) {
	for _, c := range []struct {
		name, head, body string
		want             notify.Notification
		priority         int
	}{
		{
			name: "a shell script with curl",
			head: `POST /ntfy/alerts HTTP/1.1
User-Agent: curl/8.15.0
Accept: */*
Title: [server] Backup failed
Priority: 4
Tags: warning
Authorization: Bearer TOKEN
Content-Type: application/x-www-form-urlencoded`,
			body:     "exit 1",
			want:     notify.Notification{App: "alerts", Title: "[server] Backup failed", Body: "exit 1", Priority: notify.High},
			priority: 4,
		},
		{
			name: "Python's urllib, which sends headers in Latin-1",
			head: `POST /ntfy/alerts HTTP/1.1
Accept-Encoding: identity
Content-Type: application/x-www-form-urlencoded
User-Agent: Python-urllib/3.13
Title: [server] B` + "\xfc" + `ro is offline?
Priority: 3
Tags: white_check_mark
Authorization: Bearer TOKEN
Connection: close`,
			body:     "Büro – since 12:00",
			want:     notify.Notification{App: "alerts", Title: "[server] Büro is offline?", Body: "Büro – since 12:00", Priority: notify.Normal},
			priority: 3,
		},
		{
			name: "a PHP app that posts JSON",
			head: `POST /ntfy HTTP/1.1
User-Agent: GuzzleHttp/7
Content-Type: application/json
Authorization: Bearer TOKEN`,
			body:     `{"topic":"alerts","title":"Example App","message":"example.com is down. https:\/\/app.example.com\/i\/7","priority":4}`,
			want:     notify.Notification{App: "alerts", Title: "Example App", Body: "example.com is down. https://app.example.com/i/7", Priority: notify.High},
			priority: 4,
		},
		{
			name: "a sign-in link to tap",
			head: `POST /ntfy/alerts HTTP/1.1
User-Agent: curl/8.15.0
Accept: */*
Authorization: Bearer TOKEN
Title: Cloud sign-in: example
Tags: key
Priority: 4
Click: https://device.example.com/?user_code=ABCD-EFGH
Content-Type: application/x-www-form-urlencoded`,
			body: "Tap to sign in. Code ABCD-EFGH",
			want: notify.Notification{App: "alerts", Title: "Cloud sign-in: example", Body: "Tap to sign in. Code ABCD-EFGH",
				Link: "https://device.example.com/?user_code=ABCD-EFGH", Priority: notify.High},
			priority: 4,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := setSenders(t)
			before := time.Now().Unix()
			w := serveNet(t, netHome(), parsed(t, strings.ReplaceAll(c.head, "TOKEN", s.token), c.body))
			if w.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", w.Code, w.Body.String())
			}
			got := s.only(t, c.name)
			if got.Source != (notify.Source{Kind: notify.FromToken, Name: "server"}) {
				t.Errorf("source %+v", got.Source)
			}
			if got.App != c.want.App || got.Title != c.want.Title || got.Body != c.want.Body || got.Link != c.want.Link || got.Priority != c.want.Priority {
				t.Errorf("listed %+v, want %+v", got, c.want)
			}

			var reply map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
				t.Fatal(err)
			}
			sent, _ := reply["time"].(float64)
			if int64(sent) < before || int64(sent) > time.Now().Unix() {
				t.Errorf("time %v", reply["time"])
			}
			delete(reply, "time")
			want := map[string]any{"id": got.ID, "event": "message", "topic": "alerts", "title": c.want.Title, "message": c.want.Body, "priority": float64(c.priority)}
			if gotJSON, wantJSON := mustJSON(t, reply), mustJSON(t, want); gotJSON != wantJSON {
				t.Errorf("reply %s, want %s", gotJSON, wantJSON)
			}
			wantAPIHeaders(t, "the reply", w)
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v) // a map's keys are sorted
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// sendText sends body to the topic alerts with headers, each "Name: value",
// and returns what was listed.
func sendText(t *testing.T, body string, headers ...string) notify.Notification {
	t.Helper()
	s := setSenders(t)
	head := "PUT /ntfy/alerts HTTP/1.1\nAuthorization: Bearer " + s.token
	for _, h := range headers {
		head += "\n" + h
	}
	if w := serveNet(t, netHome(), parsed(t, head, body)); w.Code != http.StatusOK {
		t.Fatalf("%q: status %d, body %s", headers, w.Code, w.Body.String())
	}
	return s.only(t, strings.Join(headers, ", "))
}

func TestNtfyTitles(t *testing.T) {
	for raw, want := range map[string]string{
		"Büro":                          "Büro",
		"=?UTF-8?B?QsO8cm8=?=":          "Büro",
		"=?utf-8?q?B=C3=BCro?=":         "Büro",
		"=?ISO-8859-1?Q?B=FCro?=":       "Büro",
		"B\xfcro":                       "Büro",
		"[a] =?UTF-8?B?QsO8cm8=?= down": "[a] Büro down",
		// What isn't a whole encoded word is kept.
		"=?UTF-8?B?QsO8cm8":        "=?UTF-8?B?QsO8cm8",
		"=?UTF-8?B?!!!?=":          "=?UTF-8?B?!!!?=",
		"=?x-unknown?B?QsO8cm8=?=": "=?x-unknown?B?QsO8cm8=?=",
		"Is it up?=":               "Is it up?=",
		// Control characters that were encoded are taken out.
		"=?UTF-8?Q?a=0D=0ASet-Cookie:_b=1B[31m?=": "a  Set-Cookie: b[31m",
		"=?UTF-8?Q?=0A?=":                         "alerts",
		// So are invisible ones, by the test Clean has.
		"\u200d": "alerts", "=?UTF-8?Q?=E2=80=8D=EF=B8=8F?=": "alerts",
	} {
		if got := sendText(t, "x", "Title: "+raw).Title; got != want {
			t.Errorf("title %q gives %q, want %q", raw, got, want)
		}
	}
}

func TestNtfyHeaderNames(t *testing.T) {
	for _, h := range []string{"Title", "title", "X-Title", "x-title", "t", "T"} {
		if n := sendText(t, "x", h+": Hello"); n.Title != "Hello" {
			t.Errorf("%s gives the title %q", h, n.Title)
		}
	}
	for _, h := range []string{"Priority", "priority", "X-Priority", "prio", "Prio", "p", "P"} {
		if n := sendText(t, "x", h+": 5"); n.Priority != notify.High {
			t.Errorf("%s gives the priority %q", h, n.Priority)
		}
	}
	for _, h := range []string{"Click", "click", "X-Click"} {
		if n := sendText(t, "x", h+": https://example.com/a?b=c&d=%20e#f"); n.Link != "https://example.com/a?b=c&d=%20e#f" {
			t.Errorf("%s gives the link %q", h, n.Link)
		}
	}
	for _, h := range []string{"Message", "message", "X-Message", "m", "M"} {
		if n := sendText(t, "", h+": =?UTF-8?B?QsO8cm8=?="); n.Body != "Büro" {
			t.Errorf("%s gives the body %q", h, n.Body)
		}
	}
	// The first that isn't empty wins, in the names' order.
	n := sendText(t, "", "t: third", "X-Title: second", "Title:", "Title: first", "Title: later",
		"p: 1", "X-Priority: 5", "X-Click: https://example.com/2", "Click: https://example.com/1", "m: the header")
	if n.Title != "first" || n.Priority != notify.High || n.Link != "https://example.com/1" || n.Body != "the header" {
		t.Errorf("repeated headers give %+v", n)
	}
	// A body beats a message in a header, as in ntfy.
	if n := sendText(t, "the body", "Message: the header"); n.Body != "the body" {
		t.Errorf("a body beside a header gives %q", n.Body)
	}
}

func TestNtfyPriorities(t *testing.T) {
	for value, want := range map[string]notify.Priority{
		"1": notify.Low, "2": notify.Low, "3": notify.Normal, "4": notify.High, "5": notify.High,
		"min": notify.Low, "low": notify.Low, "default": notify.Normal, "high": notify.High, "max": notify.High, "urgent": notify.High,
		"HIGH": notify.High, "0": notify.Normal, "6": notify.Normal, "-1": notify.Normal, "u=1": notify.Normal, "": notify.Normal,
	} {
		if got := sendText(t, "x", "Priority: "+value).Priority; got != want {
			t.Errorf("priority %q gives %q, want %q", value, got, want)
		}
	}
}

func TestNtfyDefaults(t *testing.T) {
	if n := sendText(t, ""); n.Title != "alerts" || n.Body != "triggered" || n.Priority != notify.Normal || n.Link != "" {
		t.Errorf("an empty send gives %+v", n)
	}
	if n := sendText(t, " \n"); n.Body != "triggered" {
		t.Errorf("a blank body gives %q", n.Body)
	}
	if n := sendText(t, "one\n  two\n"); n.Body != "one\n  two" {
		t.Errorf("the body is %q", n.Body)
	}
	for _, click := range []string{"mailto:a@example.com", "javascript:alert(1)", "https://user:pw@example.com/", "https://b\xfcro.example.com/"} {
		if n := sendText(t, "x", "Click: "+click); n.Link != "" || n.Body != "x" {
			t.Errorf("click %q gives %+v", click, n)
		}
	}
}

func TestNtfyJSON(t *testing.T) {
	for body, want := range map[string]notify.Notification{
		`{"topic": "alerts"}`: {Title: "alerts", Body: "triggered", Priority: notify.Normal},
		`{"topic": "alerts", "title": "T", "message": "M", "click": "https://example.com/", "priority": 1, "tags": ["a"], "actions": [{}], "markdown": true, "new": {"x": 1}}`: {
			Title: "T", Body: "M", Link: "https://example.com/", Priority: notify.Low},
		`{"topic": "alerts", "title": null, "priority": null, "delay": null}`:   {Title: "alerts", Body: "triggered", Priority: notify.Normal},
		`{"topic": "alerts", "priority": 9, "delay": "", "click": "tel:1"}`:     {Title: "alerts", Body: "triggered", Priority: notify.Normal},
		`{"topic": "alerts", "title": "=?UTF-8?B?QsO8cm8=?=", "priority": 5.0}`: {Title: "=?UTF-8?B?QsO8cm8=?=", Body: "triggered", Priority: notify.High},
	} {
		for _, path := range []string{"/ntfy", "/ntfy/"} {
			s := setSenders(t)
			// The token is the password, whatever the user name.
			if w := serveNet(t, netHome(), asBasic(netRequest("POST", path, strings.NewReader(body)), "anyone", s.token)); w.Code != http.StatusOK {
				t.Fatalf("%s: status %d, body %s", body, w.Code, w.Body.String())
			}
			n := s.only(t, body)
			if n.App != "alerts" || n.Title != want.Title || n.Body != want.Body || n.Link != want.Link || n.Priority != want.Priority {
				t.Errorf("%s gives %+v", body, n)
			}
		}
	}
}

func TestNtfyRefusals(t *testing.T) {
	s := setSenders(t)
	for _, body := range []string{
		``, `null`, `[]`, `{"topic": `, `text`, `{}`, `{"topic": 1}`, `{"topic": "a b"}`, `{"topic": "NearHost"}`,
		`{"topic": "alerts", "priority": "4"}`, `{"topic": "alerts", "priority": true}`, `{"topic": "alerts", "title": 1}`,
		`{"topic": "alerts", "delay": "30m"}`, `{"topic": "alerts", "delay": 1893456000}`,
	} {
		wantNtfyError(t, body, serveNet(t, netHome(), ntfySend(s.token, "/ntfy", body)), http.StatusBadRequest)
	}
	for _, topic := range []string{"nearhost", "Nearhost", "NEARHOST", "a.b", "a/b", "a%2Fb", "a%20b", "b%C3%BCro", "%zz", "..", strings.Repeat("a", 65)} {
		r := ntfySend(s.token, "/ntfy/x", "x")
		r.URL.Path, r.URL.RawPath = "/ntfy/"+strings.NewReplacer("%2F", "/", "%20", " ", "%C3%BC", "ü").Replace(topic), "/ntfy/"+topic
		wantNtfyError(t, "topic "+topic, serveNet(t, netHome(), r), http.StatusBadRequest)
	}
	for _, h := range []string{"Delay", "X-Delay", "At", "X-At", "In", "X-In", "in", "x-in"} {
		r := ntfySend(s.token, "/ntfy/alerts", "x")
		r.Header.Set(h, "30m")
		wantNtfyError(t, h, serveNet(t, netHome(), r), http.StatusBadRequest)
		// So it is as a parameter, and beside JSON.
		q := "?" + strings.ToLower(h) + "=30m"
		wantNtfyError(t, q, serveNet(t, netHome(), ntfySend(s.token, "/ntfy/alerts"+q, "x")), http.StatusBadRequest)
		wantNtfyError(t, q+" with JSON", serveNet(t, netHome(), ntfySend(s.token, "/ntfy"+q, `{"topic": "alerts"}`)), http.StatusBadRequest)
		r = ntfySend(s.token, "/ntfy", `{"topic": "alerts"}`)
		r.Header.Set(h, "30m")
		wantNtfyError(t, h+" with JSON", serveNet(t, netHome(), r), http.StatusBadRequest)
	}
	long := strings.Repeat("x", 128<<10+1)
	wantNtfyError(t, "a long text", serveNet(t, netHome(), ntfySend(s.token, "/ntfy/alerts", long)), http.StatusRequestEntityTooLarge)
	wantNtfyError(t, "long JSON", serveNet(t, netHome(), ntfySend(s.token, "/ntfy", `{"topic": "alerts", "message": "`+long+`"}`)), http.StatusRequestEntityTooLarge)
	s.wantNone(t, "refused sends")

	for _, c := range []struct{ method, path, allow string }{
		{"GET", "/ntfy/x", "POST, PUT"}, {"HEAD", "/ntfy/x", "POST, PUT"}, {"DELETE", "/ntfy/x", "POST, PUT"}, {"OPTIONS", "/ntfy/x", "POST, PUT"},
		{"GET", "/ntfy", "POST, PUT"}, {"DELETE", "/ntfy/", "POST, PUT"},
	} {
		r := netRequest(c.method, c.path, nil)
		r.Header.Set("Origin", "https://example.com")
		w := serveNet(t, netHome(), r)
		wantNtfyError(t, c.method+" "+c.path, w, http.StatusMethodNotAllowed)
		if got := w.Header().Get("Allow"); got != c.allow {
			t.Errorf("%s %s: Allow %q, want %q", c.method, c.path, got, c.allow)
		}
		for name := range w.Header() {
			if strings.HasPrefix(name, "Access-Control-") {
				t.Errorf("%s %s: the answer has %s", c.method, c.path, name)
			}
		}
	}
}

// A body of exactly 128 KiB is taken, and cut as any other.
func TestNtfyTakesALongText(t *testing.T) {
	if n := sendText(t, strings.Repeat("x", 128<<10)); len([]rune(n.Body)) != 4000 || !strings.HasSuffix(n.Body, "…") {
		t.Errorf("the body has %d characters", len([]rune(n.Body)))
	}
}

func TestNtfyRateLimit(t *testing.T) {
	s := setSenders(t)
	for range 30 {
		if w := serveNet(t, netHome(), ntfySend(s.token, "/ntfy/alerts", "x")); w.Code != http.StatusOK {
			t.Fatalf("status %d, body %s", w.Code, w.Body.String())
		}
	}
	w := serveNet(t, netHome(), ntfySend(s.token, "/ntfy/alerts", "x"))
	wantNtfyError(t, "past the limit", w, http.StatusTooManyRequests)
	if after := w.Header().Get("Retry-After"); after == "" || after == "0" {
		t.Errorf("Retry-After %q", after)
	}
	if w := serveNet(t, netHome(), ntfySend(s.token, "/ntfy/other", "x")); w.Code != http.StatusOK {
		t.Errorf("another topic: %d", w.Code)
	}
}

// slowSender takes every token, and its sends wait until release is closed
// or their sender hangs up.
type slowSender struct{ entered, release chan struct{} }

func (s slowSender) Check(token string) (string, bool) { return "server", token != "" }

// Post never waits, whatever the title.
func (s slowSender) Post(notify.Source, notify.Input) (notify.Notification, error) {
	return notify.Notification{ID: "posted"}, nil
}

func (s slowSender) Send(ctx context.Context, _ notify.Source, in notify.Input) (notify.Result, error) {
	if in.Title != "slow" {
		return notify.Result{ID: "quick"}, nil
	}
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return notify.Result{}, report.Errorf(report.CoreNotRunning, "Nearhost is stopping.")
	case <-ctx.Done():
		return notify.Result{}, ctx.Err()
	}
}

// A send that waits for the devices holds up no other, an error while it
// waits is answered, and a sender that hangs up is answered nothing. A message
// in ntfy's format doesn't wait.
func TestSenderWaits(t *testing.T) {
	setSenders(t)
	slow := slowSender{make(chan struct{}), make(chan struct{})}
	SetSender(slow)
	ctx, hangUp := context.WithCancel(context.Background())
	defer hangUp()
	answers := make(chan *httptest.ResponseRecorder, 4)
	start := func(r *http.Request) {
		go func() {
			w := httptest.NewRecorder()
			_ = netHome().ServeHTTP(w, r, nil)
			answers <- w
		}()
		select {
		case <-slow.entered:
		case <-time.After(10 * time.Second):
			t.Fatal("the send never began")
		}
	}
	start(apiSend("x", `{"title": "slow"}`).WithContext(ctx))
	if w := serveNet(t, netHome(), apiSend("x", `{"title": "quick"}`)); w.Code != http.StatusOK {
		t.Errorf("a send beside the slow one: %d", w.Code)
	}
	if w := serveNet(t, netHome(), ntfySend("x", "/ntfy/alerts?title=slow", "x")); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"posted"`) {
		t.Errorf("in ntfy's format: %d %s", w.Code, w.Body.String())
	}
	hangUp()
	if w := <-answers; w.Body.Len() != 0 {
		t.Errorf("a sender that hung up was answered %s", w.Body.String())
	}

	start(apiSend("x", `{"title": "slow"}`))
	close(slow.release)
	if w := <-answers; w.Code != http.StatusServiceUnavailable {
		t.Errorf("a send the core's stop ended: %d, want 503", w.Code)
	}
}

// sendTo sends body to path by method, with pairs of a header and its value,
// and returns the answer and what was listed.
func sendTo(t *testing.T, method, path, body string, headers ...string) (ntfyReply, notify.Notification) {
	t.Helper()
	s := setSenders(t)
	r := withBearer(netRequest(method, path, strings.NewReader(body)), s.token)
	for i := 0; i < len(headers); i += 2 {
		r.Header.Add(headers[i], headers[i+1])
	}
	w := serveNet(t, netHome(), r)
	var reply ntfyReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != http.StatusOK {
		t.Fatalf("%s %s: status %d, body %s", method, path, w.Code, w.Body.String())
	}
	return reply, s.only(t, path)
}

func TestNtfyQuery(t *testing.T) {
	for query, want := range map[string]notify.Notification{
		"title=B%C3%BCro+down&message=a+b&priority=5&click=https%3A%2F%2Fexample.com%2F%3Fa%3D1%26b%3D2": {
			Title: "Büro down", Body: "a b", Priority: notify.High, Link: "https://example.com/?a=1&b=2"},
		"x-title=T&x-message=M&x-priority=low&x-click=/projects": {Title: "T", Body: "M", Priority: notify.Low, Link: "/projects"},
		"t=T&m=M&p=max":     {Title: "T", Body: "M", Priority: notify.High},
		"t=T&prio=1":        {Title: "T", Body: "triggered", Priority: notify.Low},
		"title=&t=T&prio=4": {Title: "T", Body: "triggered", Priority: notify.High},
		// ntfy's names are in lower case there, and encoded words are not read.
		"Title=T&PRIORITY=5":              {Title: "alerts", Body: "triggered", Priority: notify.Normal},
		"title=%3D%3FUTF-8%3FQ%3Fa%3F%3D": {Title: "=?UTF-8?Q?a?=", Body: "triggered", Priority: notify.Normal},
	} {
		if _, n := sendTo(t, "POST", "/ntfy/alerts?"+query, ""); n.App != "alerts" || n.Title != want.Title || n.Body != want.Body || n.Priority != want.Priority || n.Link != want.Link {
			t.Errorf("?%s gives %+v, want %+v", query, n, want)
		}
	}
	// A header comes first, whichever of a field's names each uses.
	if _, n := sendTo(t, "PUT", "/ntfy/alerts?title=query&message=query&priority=1", "", "t", "header", "m", "header", "p", "5"); n.Title != "header" || n.Body != "header" || n.Priority != notify.High {
		t.Errorf("headers beside a query give %+v", n)
	}
	if _, n := sendTo(t, "POST", "/ntfy/alerts?message=query", "body"); n.Body != "body" {
		t.Errorf("a body beside a query gives %q", n.Body)
	}
	// The Priority header of RFC 9218, which proxies and browsers add, says
	// nothing of the message.
	for _, value := range []string{"u=1, i", "u=3", "i", "u=5,i=?0"} {
		if _, n := sendTo(t, "POST", "/ntfy/alerts?priority=5", "body", "Priority", value); n.Priority != notify.High {
			t.Errorf("Priority: %s beside a query gives %q", value, n.Priority)
		}
	}
	// Headers and then the query give what JSON leaves out, but for the text.
	if _, n := sendTo(t, "PUT", "/ntfy?title=query&priority=5&click=/query&message=query", `{"topic": "alerts", "title": "json"}`, "Click", "/header"); n.Title != "json" || n.Priority != notify.High || n.Link != "/header" || n.Body != "triggered" {
		t.Errorf("JSON beside a query gives %+v", n)
	}
	// The token is not taken from the query.
	s := setSenders(t)
	r := netRequest("POST", "/ntfy/alerts?auth="+s.token, strings.NewReader("x"))
	wantNtfyError(t, "a token in the query", serveNet(t, netHome(), r), http.StatusUnauthorized)
}

// The two characters \n are a line break where a value can't hold one.
func TestNtfyLineBreaks(t *testing.T) {
	const broken = `one\ntwo`
	if _, n := sendTo(t, "POST", "/ntfy/alerts", "", "Message", broken); n.Body != "one\ntwo" {
		t.Errorf("a header gives %q", n.Body)
	}
	if _, n := sendTo(t, "POST", "/ntfy/alerts?m=one%5Cntwo", ""); n.Body != "one\ntwo" {
		t.Errorf("a query gives %q", n.Body)
	}
	if _, n := sendTo(t, "POST", "/ntfy/alerts", broken); n.Body != broken {
		t.Errorf("a body gives %q", n.Body)
	}
	if _, n := sendTo(t, "POST", "/ntfy", `{"topic": "alerts", "message": "C:\\new"}`); n.Body != `C:\new` {
		t.Errorf("JSON gives %q", n.Body)
	}
	if _, n := sendTo(t, "POST", "/ntfy/alerts", "x", "Title", broken); n.Title != broken {
		t.Errorf("a title gives %q", n.Title)
	}
}

// The reply says what was kept.
func TestNtfyReplyIsWhatWasKept(t *testing.T) {
	reply, n := sendTo(t, "POST", "/ntfy/alerts?title=a%0Ab%1B"+strings.Repeat("x", 300), "one\x1b\n"+strings.Repeat("y", 5000))
	if reply.Title != n.Title || reply.Message != n.Body || reply.ID != n.ID || reply.Time != n.Created.Unix() {
		t.Errorf("the reply %+v is not the record %+v", reply, n)
	}
	if !strings.HasPrefix(n.Title, "a b") || !strings.HasSuffix(n.Title, "…") || !strings.HasPrefix(n.Body, "one\ny") || !strings.HasSuffix(n.Body, "…") {
		t.Errorf("kept %q and %q", n.Title, n.Body)
	}
}

// Basic auth as ntfy's documentation has it: an empty user name.
func TestNtfyBasicAuth(t *testing.T) {
	s := setSenders(t)
	r := netRequest("POST", "/ntfy/alerts", strings.NewReader("x"))
	r.Header.Set("Authorization", "basic "+base64.StdEncoding.EncodeToString([]byte(":"+s.token)))
	if w := serveNet(t, netHome(), r); w.Code != http.StatusOK {
		t.Errorf("status %d, body %s", w.Code, w.Body.String())
	}
}
