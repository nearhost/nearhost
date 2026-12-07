package tui

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/transport"
)

// request is an access log line of the proxy.
func request(method, uri string, status int) string {
	return fmt.Sprintf(`{"level":"info","msg":"handled request","request":{"method":%q,"host":"myapp.test","uri":%q,`+
		`"headers":{"Accept":["application/json"],"Cookie":["REDACTED"]}},"duration":0.212,"size":412,"status":%d,`+
		`"resp_headers":{"Content-Type":["application/json"]}}`, method, uri, status)
}

// logModel is a 120×36 model with myapp's log full of requests, running on
// mini, and its full-screen log open.
func logModel(t *testing.T, requests int) (*Model, *fakeBackend) {
	t.Helper()
	f := newFake(t, sampleConfig())
	f.servers["mini"] = transport.StatusConnected
	f.setState("myapp", engine.ProjectStatus{State: engine.StateRunning, WebLocalPort: 52114})
	m := New(f, "/work/here")
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	at := time.Date(2026, 10, 15, 12, 4, 0, 0, time.UTC)
	m.Update(eventMsg(engine.Event{Time: at, Project: "myapp", Server: "mini", State: engine.StateRunning, Message: "state: running"}))
	for i := 0; i < requests; i++ {
		status := 200
		if i == 1 {
			status = 500
		}
		m.Update(eventMsg(engine.Event{Time: at.Add(time.Duration(i) * time.Second), Project: "myapp", Server: "mini",
			Message: request("GET", fmt.Sprintf("/api/projects?page=%d", i), status)}))
	}
	m.sel = rowKey(rowProject, "myapp")
	press(m, "l")
	return m, f
}

// l opens a row's log over the whole window, and esc goes back.
func TestLogViewOpensAndCloses(t *testing.T) {
	m, _ := logModel(t, 3)
	lines := strings.Split(screen(m), "\n")
	if len(lines) != 36 {
		t.Fatalf("drew %d lines", len(lines))
	}
	if !strings.HasPrefix(lines[0], " >. nearhost › myapp › log ") || !strings.HasSuffix(lines[0], "● running · https://myapp.test ") {
		t.Errorf("header %q", lines[0])
	}
	wantScreen(t, m, " all   requests   events   errors 1 ", "4 lines · following", "12:04:02  GET       /api/projects?page=2",
		"j/k scroll · enter expand · tab kind · / search")
	press(m, "esc")
	if m.logView != nil {
		t.Fatal("esc left the log open")
	}
	m.sel = homeKey
	press(m, "l")
	wantScreen(t, m, " >. nearhost › log ", "myapp     GET /api/projects?page=2")
}

// tab shows one kind of entry at a time.
func TestLogViewKinds(t *testing.T) {
	m, _ := logModel(t, 3)
	press(m, "tab") // requests
	if s := screen(m); strings.Contains(s, "state: running") || !strings.Contains(s, "3 of 4 lines") {
		t.Errorf("requests:\n%s", s)
	}
	press(m, "tab") // events
	if s := screen(m); !strings.Contains(s, "state: running") || strings.Contains(s, "page=0") {
		t.Errorf("events:\n%s", s)
	}
	press(m, "tab") // errors
	if s := screen(m); !strings.Contains(s, "page=1") || strings.Contains(s, "page=2") {
		t.Errorf("errors:\n%s", s)
	}
}

// / searches the log; enter keeps the search and esc clears it, then goes
// back.
func TestLogViewSearch(t *testing.T) {
	m, _ := logModel(t, 5)
	press(m, "/")
	typeText(m, "page=3")
	press(m, "enter")
	if s := screen(m); !strings.Contains(s, "/ page=3") || !strings.Contains(s, "1 of 6 lines") || strings.Contains(s, "page=2") {
		t.Errorf("searched:\n%s", s)
	}
	press(m, "esc")
	if m.logView == nil || m.logView.search.Value() != "" {
		t.Fatal("esc did not clear the search first")
	}
	press(m, "esc")
	if m.logView != nil {
		t.Error("esc did not go back")
	}
}

// Moving up stops following; new lines are counted until G follows again.
func TestLogViewFollow(t *testing.T) {
	m, _ := logModel(t, 3)
	press(m, "k")
	wantScreen(t, m, "4 lines · paused")
	at := time.Date(2026, 10, 15, 12, 5, 0, 0, time.UTC)
	for i := 0; i < 2; i++ {
		m.Update(eventMsg(engine.Event{Time: at, Project: "myapp", Server: "mini", Message: request("GET", "/new", 200)}))
	}
	wantScreen(t, m, "▼ 2 new lines below", "G jump to the end and follow")
	press(m, "G")
	if s := screen(m); strings.Contains(s, "new lines below") || !strings.Contains(s, "6 lines · following") {
		t.Errorf("after G:\n%s", s)
	}
}

// enter opens the request under the cursor; c copies it as curl.
func TestLogViewOpensARequest(t *testing.T) {
	m, _ := logModel(t, 3)
	press(m, "k") // page=1, the 500
	press(m, "enter")
	wantScreen(t, m, "│ request  host: myapp.test · accept: application/json · cookie: REDACTED",
		"│ response 500 · application/json · 412 B", "│ route    80 web → 127.0.0.1:52114 → mini:80 over ssh", "c copy as curl · enter collapse")
	if got := clipboardOf(press(m, "c")); got != wantCurl("curl -i --globoff 'https://myapp.test/api/projects?page=1' -H 'Accept: application/json'",
		"url = \"https://myapp.test/api/projects?page=1\"\nheader = \"Accept: application/json\"\ngloboff\ninclude\n") {
		t.Errorf("copied %q", got)
	}
	press(m, "enter")
	if s := screen(m); strings.Contains(s, "│ request") {
		t.Errorf("enter did not close the request:\n%s", s)
	}
}

// A long log has a scrollbar.
func TestLogViewScrollbar(t *testing.T) {
	m, _ := logModel(t, 80)
	if s := screen(m); !strings.Contains(s, "┃") {
		t.Errorf("no scrollbar:\n%s", s)
	}
	m2, _ := logModel(t, 3)
	if s := screen(m2); strings.Contains(s, "┃") {
		t.Errorf("a short log has a scrollbar:\n%s", s)
	}
}

func TestCurlFor(t *testing.T) {
	a := proxy.Access{Method: "POST", Host: "myapp.test", URI: "/it's", Headers: map[string][]string{
		"Host": {"myapp.test"}, "Content-Type": {"application/json"}, "Authorization": {"REDACTED"},
	}}
	want := wantCurl(`curl -i --globoff -X POST 'https://myapp.test/it'\''s' -H 'Content-Type: application/json'`,
		"url = \"https://myapp.test/it's\"\nrequest = \"POST\"\nheader = \"Content-Type: application/json\"\ngloboff\ninclude\n")
	if got, err := curlFor(a); err != nil || got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestSizeText(t *testing.T) {
	for n, want := range map[int]string{0: "", 412: "412 B", 3100: "3.1 kB", 1_200_000: "1.2 MB"} {
		if got := sizeText(n); got != want {
			t.Errorf("sizeText(%d) = %q, want %q", n, got, want)
		}
	}
}

// The log fills a small window exactly.
func TestLogViewInASmallWindow(t *testing.T) {
	m, _ := logModel(t, 40)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	press(m, "k")
	press(m, "enter")
	lines := strings.Split(screen(m), "\n")
	if len(lines) != minHeight {
		t.Fatalf("drew %d lines", len(lines))
	}
	for i, l := range lines {
		if w := ansi.StringWidth(l); w != minWidth {
			t.Errorf("line %d is %d cells wide: %q", i, w, l)
		}
	}
}

// The log of a row with nothing in it yet takes every key.
func TestEmptyLogView(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	m.sel = rowKey(rowServer, "mini")
	press(m, "l")
	for _, k := range []string{"j", "k", "enter", "c", "G", "g", "tab", "w", "space"} {
		press(m, k)
	}
	wantScreen(t, m, "nearhost › mini › log", "0 of 0 lines · following")
}

// capturedModel is logModel whose request page=1 was kept by the proxy, a
// POST answered with JSON, with its cookie.
func capturedModel(t *testing.T) *Model {
	t.Helper()
	f := newFake(t, sampleConfig())
	f.servers["mini"] = transport.StatusConnected
	f.setState("myapp", engine.ProjectStatus{State: engine.StateRunning, WebLocalPort: 52114})
	f.edit.captured = map[string]proxy.Exchange{"ab12": {
		ID: "ab12", Method: "POST", Host: "myapp.test", URI: "/api/projects",
		ReqHeader: http.Header{"Cookie": {"session=secret"}, "Content-Type": {"application/json"}},
		ReqBody:   []byte(`{"owner":1}`), ReqBodySize: 11, Status: 500,
		RespHeader: http.Header{"Content-Type": {"application/json"}},
		RespBody:   []byte(`{"message":"SQLSTATE[42S22]: Column not found: owner"}`), RespBodySize: 54,
	}}
	m := New(f, "/work/here")
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	at := time.Date(2026, 10, 15, 12, 4, 0, 0, time.UTC)
	for _, id := range []string{"ab12", "gone"} {
		line := `{"level":"error","msg":"handled request","request":{"method":"POST","host":"myapp.test","uri":"/api/projects",` +
			`"headers":{"Cookie":["REDACTED"]}},"duration":0.2,"size":54,"status":500,"nearhost_id":"` + id + `"}`
		m.Update(eventMsg(engine.Event{Time: at, Project: "myapp", Server: "mini", Message: line}))
	}
	m.sel = rowKey(rowProject, "myapp")
	press(m, "l")
	return m
}

// An opened request the proxy kept shows what was sent and what came back,
// its cookie hidden until v.
func TestLogViewShowsKeptBodies(t *testing.T) {
	m := capturedModel(t)
	press(m, "k")
	press(m, "enter")
	wantScreen(t, m, "│ request  host: myapp.test · content-type: application/json · cookie: •••",
		"│ sent     {", `"owner": 1`, "│ body     {", `"message": "SQLSTATE[42S22]: Column not found: owner"`,
		"c copy as curl · r replay · v reveal · enter collapse")
	press(m, "v")
	wantScreen(t, m, "cookie: session=secret", "v hide")
	want := wantCurl(`curl -i --globoff -X POST 'https://myapp.test/api/projects' -H 'Content-Type: application/json' -H 'Cookie: session=secret' --data-raw '{"owner":1}'`,
		"url = \"https://myapp.test/api/projects\"\nrequest = \"POST\"\nheader = \"Content-Type: application/json\"\nheader = \"Cookie: session=secret\"\n"+
			`data-raw = "{\"owner\":1}"`+"\ngloboff\ninclude\n")
	if got := clipboardOf(press(m, "c")); got != want {
		t.Errorf("copied %s\nwant   %s", got, want)
	}
	wantScreen(t, m, "Copied POST /api/projects as curl.")
}

// A kept request whose body was cut is copied without it, and the toast
// says why.
func TestLogViewCopiesACutBodyAsCurl(t *testing.T) {
	m := capturedModel(t)
	ex := m.b.(*fakeBackend).edit.captured["ab12"]
	ex.ReqBodySize = 100 << 10
	m.b.(*fakeBackend).edit.captured["ab12"] = ex
	press(m, "k")
	want := wantCurl(`curl -i --globoff -X POST 'https://myapp.test/api/projects' -H 'Content-Type: application/json' -H 'Cookie: session=secret'`,
		"url = \"https://myapp.test/api/projects\"\nrequest = \"POST\"\nheader = \"Content-Type: application/json\"\nheader = \"Cookie: session=secret\"\ngloboff\ninclude\n")
	if got := clipboardOf(press(m, "c")); got != want {
		t.Errorf("copied %s\nwant   %s", got, want)
	}
	wantScreen(t, m, "Copied POST /api/projects as curl, without its body: only its start was kept.")
}

// A kept request with a NUL byte in its body is not copied, and the toast
// says so.
func TestLogViewRefusesToCopyANUL(t *testing.T) {
	m := capturedModel(t)
	ex := m.b.(*fakeBackend).edit.captured["ab12"]
	ex.ReqBody, ex.ReqBodySize = []byte("a\x00b"), 3
	m.b.(*fakeBackend).edit.captured["ab12"] = ex
	press(m, "k")
	if cmd := press(m, "c"); cmd != nil {
		if got := clipboardOf(cmd); got != "" {
			t.Errorf("copied %q", got)
		}
	}
	wantScreen(t, m, "This request cannot be copied as curl.")
}

// A kept request whose body would erase the pasted line is not copied.
func TestLogViewRefusesToCopyControlCharacters(t *testing.T) {
	m := capturedModel(t)
	ex := m.b.(*fakeBackend).edit.captured["ab12"]
	ex.ReqBody = []byte("\x1b[201~\x15echo PWNED; : \\")
	ex.ReqBodySize = int64(len(ex.ReqBody))
	m.b.(*fakeBackend).edit.captured["ab12"] = ex
	press(m, "k")
	if cmd := press(m, "c"); cmd != nil {
		if got := clipboardOf(cmd); got != "" {
			t.Errorf("copied %q", got)
		}
	}
	wantScreen(t, m, "This request cannot be copied as curl.")
}

// A request whose exchange is no longer kept says so.
func TestLogViewRequestNoLongerKept(t *testing.T) {
	m := capturedModel(t)
	press(m, "enter")
	wantScreen(t, m, "the bodies are no longer kept", "cookie: REDACTED")
}

// r sends a kept request again: a POST only after y, and the answer shows.
func TestLogViewReplays(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	press(m, "k") // the kept POST
	press(m, "r")
	wantScreen(t, m, "Send POST /api/projects again? It may change something.", "y send · any other key keeps it")
	press(m, "n")
	if len(f.edit.replayed) != 0 {
		t.Fatalf("sent on n: %v", f.edit.replayed)
	}
	if s := screen(m); strings.Contains(s, "again?") {
		t.Errorf("still asking after n:\n%s", s)
	}
	press(m, "r")
	run(m, press(m, "y"))
	if strings.Join(f.edit.replayed, ",") != "ab12" {
		t.Errorf("replayed %v", f.edit.replayed)
	}
	wantScreen(t, m, "Sent POST /api/projects again: 500.")

	// A GET goes at once; a request no longer kept says it cannot.
	f.edit.captured["ab12"] = proxy.Exchange{ID: "ab12", Method: "GET", URI: "/api/projects", ReqHeader: http.Header{}}
	run(m, press(m, "r"))
	if len(f.edit.replayed) != 2 {
		t.Errorf("a GET waited: %v", f.edit.replayed)
	}
	press(m, "j")
	press(m, "r")
	wantScreen(t, m, "That request is no longer kept, so it cannot be sent again.")
}

// An upgrade, or a request whose body was cut, cannot be sent again.
func TestLogViewRefusesReplays(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	press(m, "k")
	f.edit.captured["ab12"] = proxy.Exchange{ID: "ab12", Method: "GET", Upgraded: true}
	press(m, "r")
	wantScreen(t, m, "It is an upgraded connection, such as a WebSocket, so it cannot be sent again.")
	if len(f.edit.replayed) != 0 {
		t.Errorf("replayed %v", f.edit.replayed)
	}
}

// A body the app stopped reading says how much of it the app read and
// cannot be sent again; a short body is left out of the curl command.
func TestLogViewMarksAShortBody(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	ex := f.edit.captured["ab12"]
	ex.ReqBody, ex.ReqBodySize, ex.ReqBodyLength, ex.ReqBodyShort = []byte(strings.Repeat("x", 8192)), 8192, 30720, true
	f.edit.captured["ab12"] = ex
	press(m, "k")
	press(m, "enter")
	wantScreen(t, m, "(app read 8.2 kB of 30.7 kB)", "c copy as curl · v reveal · enter collapse")
	press(m, "r")
	wantScreen(t, m, "The app stopped reading this request's body, so Nearhost cannot send it again.")
	if len(f.edit.replayed) != 0 {
		t.Errorf("replayed %v", f.edit.replayed)
	}

	// With no length given, the view says where the app stopped.
	ex.ReqBodyLength = -1
	f.edit.captured["ab12"] = ex
	wantScreen(t, m, "(app read 8.2 kB, then stopped)")

	// A body that never reached the app is not blamed on it.
	ex.ReqBody, ex.ReqBodySize, ex.ReqBodyLength = nil, 0, 30720
	f.edit.captured["ab12"] = ex
	wantScreen(t, m, "(none of 30.7 kB reached the app)")
	press(m, "r")
	wantScreen(t, m, "This request's body never reached the app, so Nearhost has none of it to send again.")
	ex.ReqBodyLength = -1
	f.edit.captured["ab12"] = ex
	wantScreen(t, m, "(none of the body reached the app)")
	ex.ReqBodyLength = 30720

	// A client that gave up is named as the one that stopped.
	ex.ReqBody, ex.ReqBodySize, ex.ReqBodyAborted = []byte(strings.Repeat("x", 8192)), 8192, true
	f.edit.captured["ab12"] = ex
	wantScreen(t, m, "(client sent 8.2 kB of 30.7 kB, then stopped)")
	press(m, "r")
	wantScreen(t, m, "The client stopped sending this request's body, so Nearhost cannot send it again.")
	if got := clipboardOf(press(m, "c")); strings.Contains(got, "--data-raw") || strings.Contains(got, "data-raw =") {
		t.Errorf("copied the short body, %d bytes of command", len(got))
	}
	wantScreen(t, m, "Copied POST /api/projects as curl, without its body: the client stopped sending it.")
}

// Copying a request whose body was cut says why the command has none.
func TestLogViewSaysWhyACurlHasNoBody(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	ex := f.edit.captured["ab12"]
	ex.ReqBodySize = 100000
	f.edit.captured["ab12"] = ex
	press(m, "k")
	press(m, "c")
	wantScreen(t, m, "as curl, without its body: only its start was kept.")
}

// An upgraded exchange carries no marker, even with a body flagged short.
func TestLogViewNoMarkerOnAnUpgrade(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	ex := f.edit.captured["ab12"]
	ex.Upgraded, ex.ReqBodyShort, ex.ReqBodyLength = true, true, -1
	f.edit.captured["ab12"] = ex
	press(m, "k")
	press(m, "enter")
	if s := screen(m); strings.Contains(s, "reached the app") || strings.Contains(s, "app read") {
		t.Errorf("an upgrade shows a marker:\n%s", s)
	}
}

// Headers too long for a line wrap under it, so none is cut off.
func TestLogViewWrapsLongHeaders(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	ex := f.edit.captured["ab12"]
	ex.ReqHeader.Set("Accept", strings.Repeat("text/html, ", 15)) // before the cookie
	press(m, "k")
	press(m, "enter")
	press(m, "v")
	wantScreen(t, m, "accept: text/html, ", "cookie: session=secret")
}

// Why a replay failed is text from outside, and is cleaned before it is
// drawn.
func TestLogViewCleansAReplayError(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	f.edit.replayErr = errors.New("dial tcp: bad\x1b[2J host")
	f.edit.captured["ab12"] = proxy.Exchange{ID: "ab12", Method: "GET", URI: "/api/projects", ReqHeader: http.Header{}}
	press(m, "k")
	run(m, press(m, "r"))
	if s := m.View().Content; strings.Contains(s, "\x1b[2J") {
		t.Errorf("the error's escape sequence reached the screen: %q", s)
	}
	wantText(t, m, "Could not send POST /api/projects again: dial tcp: bad host") // the method of the log line
}

// An opened request's bodies are decoded once, not on every frame.
func TestLogViewDecodesBodiesOnce(t *testing.T) {
	calls := 0
	defer func(f func([]byte, http.Header, bool) (string, string)) { bodyText = f }(bodyText)
	bodyText = func(b []byte, h http.Header, cut bool) (string, string) {
		calls++
		return proxy.BodyText(b, h, cut)
	}
	m := capturedModel(t)
	press(m, "k")
	press(m, "enter")
	for i := 0; i < 5; i++ {
		m.View()
	}
	if calls != 2 { // what was sent, and what came back
		t.Errorf("decoded the bodies %d times over six frames, want 2", calls)
	}
}

// logClickModel is logModel with a clock the test moves, and the opener
// replaced.
func logClickModel(t *testing.T, requests int) (*Model, *time.Time, *[]string) {
	t.Helper()
	opened := opens(t)
	m, _ := logModel(t, requests)
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return at }
	return m, &at, opened
}

// seqOf is the seq of the shown entry whose line holds text.
func seqOf(t *testing.T, m *Model, text string) int {
	t.Helper()
	for _, e := range m.shown() {
		if strings.Contains(strings.Join(entryLines(e, 200, false), "\n"), text) {
			return e.seq
		}
	}
	t.Fatalf("no entry holds %q", text)
	return 0
}

// A click on a line of an entry moves the cursor to it and stops following,
// as moving with the arrow keys does.
func TestClickLogEntrySelects(t *testing.T) {
	m, _, _ := logClickModel(t, 3)
	run(m, clickText(t, m, "page=1"))
	if v := m.logView; v.follow || v.cursor != seqOf(t, m, "page=1") || v.open != 0 {
		t.Errorf("follow %v, cursor %d, open %d", v.follow, v.cursor, v.open)
	}
	wantScreen(t, m, "4 lines · paused")
	// A click on the event above it, a line that is not a request, selects
	// that instead.
	run(m, clickText(t, m, "state: running"))
	if v := m.logView; v.follow || v.cursor != seqOf(t, m, "state: running") {
		t.Errorf("follow %v, cursor %d", v.follow, v.cursor)
	}
	// A click on the newest entry follows again, as j onto it does.
	run(m, clickText(t, m, "page=2"))
	if !m.logView.follow {
		t.Error("a click on the newest entry did not follow")
	}
	wantScreen(t, m, "4 lines · following")
}

// logEntryAt finds, on every row of the body, the entry whose text is drawn
// there, whatever is above the body: it reads the row logScreen drew the
// body from, not a count of the header's rows.
func TestLogEntryAtMatchesDrawnRows(t *testing.T) {
	m, _, _ := logClickModel(t, 3)
	check := func(label string) {
		t.Helper()
		for _, text := range []string{"state: running", "page=0", "page=1", "page=2"} {
			_, y := find(t, m, text)
			if seq, ok := m.logEntryAt(y); !ok || seq != seqOf(t, m, text) {
				t.Errorf("%s: row %d of %q is entry %d (%v), want %d", label, y, text, seq, ok, seqOf(t, m, text))
			}
		}
		if _, ok := m.logEntryAt(0); ok {
			t.Errorf("%s: the header is an entry", label)
		}
	}
	check("plain")
	press(m, "k")
	press(m, "enter") // page=1 opens, and the rows below it move down
	check("opened")
	press(m, "?")
	check("help")
}

// The keys an opened request draws are controls: a click on one presses it.
func TestClickOpenedRequestKeys(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	press(m, "k") // the kept POST
	press(m, "enter")
	if got := clipboard(clickText(t, m, "copy as curl")); !strings.Contains(got, "/api/projects") {
		t.Errorf("a click on copy as curl copied %q", got)
	}
	run(m, clickText(t, m, "reveal"))
	if !m.logView.reveal {
		t.Error("a click on reveal did not reveal")
	}
	run(m, clickText(t, m, "hide"))
	if m.logView.reveal {
		t.Error("a click on hide did not hide")
	}
	run(m, clickText(t, m, "replay"))
	wantScreen(t, m, "Send POST /api/projects again? It may change something.")
	press(m, "n")
	if len(f.edit.replayed) != 0 {
		t.Errorf("sent %v", f.edit.replayed)
	}
	// The tags end with the keys: the cells after them do nothing.
	x, y := find(t, m, "enter collapse")
	lines := m.screenLines()
	for cx := x + len("enter collapse"); cx < len(lines[y]); cx++ {
		if u := lines[y][cx].Link.URL; u != "" {
			t.Errorf("cell %d after the keys links to %q", cx, u)
		}
	}
	run(m, click(m, x+1, y)) // the key itself, enter
	if m.logView.open != 0 {
		t.Error("a click on enter did not collapse the request")
	}
}

// A double-click on a request opens it, as enter does, and a second
// double-click leaves it open: a double-click only opens. Once it is open,
// a double-click copies a word, as on other text.
func TestDoubleClickRequestOpensIt(t *testing.T) {
	m, at, _ := logClickModel(t, 3)
	x, y := find(t, m, "page=1")
	run(m, click(m, x, y))
	run(m, click(m, x, y))
	if v := m.logView; v.open != seqOf(t, m, "page=1") {
		t.Fatalf("open %d", v.open)
	}
	wantScreen(t, m, "│ response 500 · application/json · 412 B")
	*at = at.Add(time.Second)
	run(m, click(m, x, y))
	run(m, click(m, x, y))
	if v := m.logView; v.open != seqOf(t, m, "page=1") {
		t.Errorf("a second double-click closed the request: open %d", v.open)
	}
	// In the lines it opened, a double-click copies the word there.
	*at = at.Add(time.Second)
	hx, hy := find(t, m, "application/json · 412 B")
	click(m, hx+2, hy)
	if got := clipboard(click(m, hx+2, hy)); got != "application/json" {
		t.Errorf("a double-click in the opened request copied %q", got)
	}
}

// A double-click on an entry that is not a request copies the word there,
// as it does on other text.
func TestDoubleClickPlainEntryCopiesWord(t *testing.T) {
	m, _, _ := logClickModel(t, 3)
	x, y := find(t, m, "running")
	if got := clipboard(click(m, x+2, y)); got != "" {
		t.Errorf("one click copied %q", got)
	}
	if got := clipboard(click(m, x+2, y)); got != "running" {
		t.Errorf("a double-click copied %q", got)
	}
	if m.logView.open != 0 {
		t.Errorf("open %d", m.logView.open)
	}
}

// An address in an entry still needs its second click, and that click
// opens the address and not the request.
func TestClickAddressInLogViewStillTwoClick(t *testing.T) {
	m, _, opened := logClickModel(t, 3)
	m.Update(eventMsg(engine.Event{Time: time.Date(2026, 10, 15, 12, 5, 0, 0, time.UTC), Project: "myapp", Server: "mini",
		Message: request("GET", "/go?to=https://evil.example/x", 302)}))
	press(m, "k") // the cursor leaves the request with the address
	cursor := m.logView.cursor
	x, y := find(t, m, "https://evil.example/x")
	run(m, click(m, x+5, y))
	if len(*opened) != 0 {
		t.Fatalf("one click opened %v", *opened)
	}
	wantScreen(t, m, "Click again to open https://evil.example/x")
	run(m, click(m, x+5, y))
	if strings.Join(*opened, " ") != "https://evil.example/x" {
		t.Errorf("the second click opened %v", *opened)
	}
	if v := m.logView; v.open != 0 || v.cursor != cursor {
		t.Errorf("a click on the address opened %d and moved the cursor to %d", v.open, v.cursor)
	}
}

// The replay prompt's y is a key a click presses.
func TestClickReplayPromptSends(t *testing.T) {
	m := capturedModel(t)
	f := m.b.(*fakeBackend)
	press(m, "k") // the kept POST
	press(m, "r")
	run(m, clickText(t, m, "y send"))
	if strings.Join(f.edit.replayed, ",") != "ab12" {
		t.Errorf("a click on y sent %v", f.edit.replayed)
	}
}

// The hint under a paused log, G, is a key a click presses.
func TestClickNewLinesHintFollows(t *testing.T) {
	m, _ := logModel(t, 3)
	press(m, "k")
	m.Update(eventMsg(engine.Event{Time: time.Date(2026, 10, 15, 12, 5, 0, 0, time.UTC), Project: "myapp", Server: "mini",
		Message: request("GET", "/new", 200)}))
	run(m, clickText(t, m, "jump to the end"))
	if !m.logView.follow {
		t.Error("a click on the G hint did not follow")
	}
}
