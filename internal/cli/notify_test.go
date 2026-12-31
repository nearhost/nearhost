package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/transport"
)

var realNotifyToTerminal = notifyToTerminal

// atTerminal has the command take its standard output to be a terminal, or
// not.
func atTerminal(t *testing.T, is bool) {
	t.Helper()
	old := notifyToTerminal
	notifyToTerminal = func(io.Writer) bool { return is }
	t.Cleanup(func() { notifyToTerminal = old })
}

// notifyMachine gives the test a home with an empty ~/.nearhost, and data and
// config directories of its own, and returns ~/.nearhost. The command is at a
// terminal.
func notifyMachine(t *testing.T) string {
	t.Helper()
	home := testutil.TempDir(t, "n-")
	for _, name := range []string{"HOME", "USERPROFILE", "XDG_DATA_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(name, home)
	}
	t.Setenv("NEARHOST_SOCKET", "")
	atTerminal(t, true)
	dir := filepath.Join(home, transport.AgentDir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// shortNotifyLimits makes the command's time limits short for the test.
func shortNotifyLimits(t *testing.T, hello, send time.Duration) {
	t.Helper()
	h, s := notifyHelloLimit, notifySendLimit
	notifyHelloLimit, notifySendLimit = hello, send
	t.Cleanup(func() { notifyHelloLimit, notifySendLimit = h, s })
}

// sendingCore answers as a core's agent API does.
type sendingCore struct {
	machine string
	origin  string // "" is a forwarded server's
	push    bool
	lacks   bool   // no notifications capability
	token   string // what a request must carry, "" for none
	// answer is the answer to a send; nil delivers it to one device.
	answer func(w http.ResponseWriter, r *http.Request, in notify.Input)
	hang   bool // the hello never answers

	mu   sync.Mutex
	sent []notify.Input
}

func (f *sendingCore) got() []notify.Input {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

func (f *sendingCore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.token != "" && r.Header.Get("X-Nearhost-Token") != f.token {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":"no token","code":"agent.no-token","level":"error","title":"The request has no valid token."}`)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /v1":
		if f.hang {
			<-r.Context().Done()
			return
		}
		origin, caps := f.origin, []string{"documents", "notifications"}
		if origin == "" {
			origin = "devbox"
		}
		if f.lacks {
			caps = []string{"documents"}
		}
		json.NewEncoder(w).Encode(map[string]any{
			"api": 1, "origin": origin, "machine": f.machine, "laptop": "dev@" + f.machine,
			"capabilities": caps, "push": f.push,
		})
	case "POST /v1/notifications":
		var in notify.Input
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.sent = append(f.sent, in)
		f.mu.Unlock()
		if f.answer != nil {
			f.answer(w, r, in)
			return
		}
		answerResult(1, notify.ReasonDelivered)(w, r, in)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func answerResult(delivered int, reason notify.Reason) func(http.ResponseWriter, *http.Request, notify.Input) {
	return func(w http.ResponseWriter, _ *http.Request, in notify.Input) {
		json.NewEncoder(w).Encode(notify.Result{ID: in.ID, Delivered: delivered, Reason: reason})
	}
}

func answerProblem(status int, body string) func(http.ResponseWriter, *http.Request, notify.Input) {
	return func(w http.ResponseWriter, _ *http.Request, _ notify.Input) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

// answerHang never answers a send.
func answerHang(_ http.ResponseWriter, r *http.Request, _ notify.Input) { <-r.Context().Done() }

// answerBreak drops the connection after the request was read.
func answerBreak(http.ResponseWriter, *http.Request, notify.Input) { panic(http.ErrAbortHandler) }

// serveSender serves f on the socket called name in dir and returns its path.
func serveSender(t *testing.T, dir, name string, f *sendingCore) string {
	t.Helper()
	path := filepath.Join(dir, name)
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	serveOn(t, l, f)
	return path
}

func serveOn(t *testing.T, l net.Listener, h http.Handler) {
	t.Helper()
	srv := &http.Server{Handler: h}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
}

// runNotify runs nearhost with args as Main does, with in as its standard
// input, or none, and returns what it wrote and its exit status.
func runNotify(t *testing.T, in io.Reader, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	root := NewRoot()
	var out, errOut syncBuffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	if in == nil {
		in = strings.NewReader("")
	}
	root.SetIn(in)
	root.SetArgs(args)
	cmd, err := root.ExecuteC()
	sink, ok := sinkIn(cmd).(*messageOut)
	if !ok {
		sink = newMessageOut(func() io.Writer { return &errOut }, cmd)
	}
	code = sink.exit(err)
	return out.String(), errOut.String(), code
}

func wantText(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(flat(got), w) {
			t.Errorf("output lacks %q:\n%s", w, got)
		}
	}
}

func TestNotifyPrefersACoreThatCanPush(t *testing.T) {
	dir := notifyMachine(t)
	own := &sendingCore{machine: "laptop", origin: config.LocalServer}
	other := &sendingCore{machine: "studio", push: true}
	serveSender(t, dir, "a.sock", own)
	serveSender(t, dir, "b.sock", other)
	out, errText, code := runNotify(t, nil, "notify", "Build done")
	if code != 0 || errText != "" {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	if len(own.got()) != 0 || len(other.got()) != 1 {
		t.Fatalf("own got %d, the other %d; want only the other", len(own.got()), len(other.got()))
	}
	in := other.got()[0]
	if want := "Sent to 1 device by Nearhost on studio (ID " + in.ID + ").\n"; out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
	if in.Title != "Build done" || in.ID == "" || in.Priority != notify.Normal || in.Body != "" {
		t.Errorf("sent %+v", in)
	}
}

// Among cores that can push, and among those that can't, this machine's own
// comes first.
func TestNotifyTakesItsOwnCoreFirst(t *testing.T) {
	for _, push := range []bool{true, false} {
		dir := notifyMachine(t)
		other := &sendingCore{machine: "aaa", push: push}
		own := &sendingCore{machine: "zzz", origin: config.LocalServer, push: push}
		serveSender(t, dir, "a.sock", other)
		serveSender(t, dir, "b.sock", own)
		if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 0 {
			t.Fatalf("code %d, stderr %q", code, errText)
		}
		if len(own.got()) != 1 || len(other.got()) != 0 {
			t.Errorf("push %v: own got %d, the other %d", push, len(own.got()), len(other.got()))
		}
	}
}

func TestNotifyTriesTheNextCoreWithTheSameID(t *testing.T) {
	for name, first := range map[string]func(http.ResponseWriter, *http.Request, notify.Input){
		"push failed":   answerResult(0, notify.ReasonPushFailed),
		"no devices":    answerResult(0, notify.ReasonNoDevices),
		"not networked": answerResult(0, notify.ReasonNotNetworked),
		"server error":  answerProblem(http.StatusInternalServerError, "boom"),
		"no token":      answerProblem(http.StatusUnauthorized, ""),
		"garbled":       answerProblem(http.StatusOK, "<html>"),
		"broken":        answerBreak,
		"hung":          answerHang,
	} {
		t.Run(name, func(t *testing.T) {
			dir := notifyMachine(t)
			shortNotifyLimits(t, 2*time.Second, 500*time.Millisecond)
			a := &sendingCore{machine: "laptop", origin: config.LocalServer, push: true, answer: first}
			b := &sendingCore{machine: "studio", push: true}
			serveSender(t, dir, "a.sock", a)
			serveSender(t, dir, "b.sock", b)
			out, errText, code := runNotify(t, nil, "notify", "Hi")
			if code != 0 || errText != "" {
				t.Fatalf("code %d, stderr %q", code, errText)
			}
			if len(a.got()) != 1 || len(b.got()) != 1 {
				t.Fatalf("got %d and %d sends", len(a.got()), len(b.got()))
			}
			if a.got()[0].ID != b.got()[0].ID {
				t.Errorf("IDs %q and %q, want the same", a.got()[0].ID, b.got()[0].ID)
			}
			wantText(t, out, "by Nearhost on studio")
		})
	}
}

// Dead forwards are asked all at once, with the hello's own short limit.
func TestNotifyIsNotHeldUpByDeadForwards(t *testing.T) {
	dir := notifyMachine(t)
	shortNotifyLimits(t, 2*time.Second, 10*time.Second)
	serveSender(t, dir, "a.sock", &sendingCore{machine: "a", hang: true})
	serveSender(t, dir, "b.sock", &sendingCore{machine: "b", hang: true})
	serveSender(t, dir, "c.sock", &sendingCore{machine: "c", hang: true})
	live := &sendingCore{machine: "studio", push: true}
	serveSender(t, dir, "d.sock", live)
	// Left by a run that has ended.
	if err := os.WriteFile(filepath.Join(dir, "e.sock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v; the hellos did not go at the same time", took)
	}
	if len(live.got()) != 1 {
		t.Errorf("the live core got %d", len(live.got()))
	}
}

func TestNotifyListedButNotPushed(t *testing.T) {
	for _, tc := range []struct {
		reason notify.Reason
		stops  bool // the next core is not tried
		wants  []string
	}{
		{notify.ReasonMuted, true, []string{"muted", "notification settings"}},
		{notify.ReasonPending, true, []string{"still trying"}},
		{notify.ReasonNoDevices, false, []string{"no paired device takes notifications", "nearhost pair"}},
		{notify.ReasonNotNetworked, false, []string{"networked mode is off", "network:"}},
		{notify.ReasonPushFailed, false, []string{"the push failed", "nearhost doctor"}},
		{"something-new", false, []string{"something-new"}},
	} {
		for _, require := range []bool{false, true} {
			t.Run(string(tc.reason)+map[bool]string{true: " required"}[require], func(t *testing.T) {
				dir := notifyMachine(t)
				a := &sendingCore{machine: "laptop", origin: config.LocalServer, answer: answerResult(0, tc.reason)}
				b := &sendingCore{machine: "studio", answer: answerProblem(http.StatusInternalServerError, "")}
				serveSender(t, dir, "a.sock", a)
				serveSender(t, dir, "b.sock", b)
				args := []string{"notify", "Hi"}
				want, label := 0, "Warning:"
				if require {
					args, want, label = append(args, "--require-push"), 1, "Error:"
				}
				out, errText, code := runNotify(t, nil, args...)
				if code != want {
					t.Fatalf("code %d, want %d; stderr %q", code, want, errText)
				}
				wantText(t, errText, append(tc.wants, label, "listed on laptop")...)
				wantText(t, out, "Listed by Nearhost on laptop (ID "+a.got()[0].ID+")")
				if tried := len(b.got()) != 0; tried == tc.stops {
					t.Errorf("the next core tried: %v", tried)
				}
			})
		}
	}
}

func TestNotifyLowPriorityWarnsOfNothing(t *testing.T) {
	dir := notifyMachine(t)
	a := &sendingCore{machine: "laptop", origin: config.LocalServer, answer: answerResult(0, notify.ReasonLow)}
	b := &sendingCore{machine: "studio"}
	serveSender(t, dir, "a.sock", a)
	serveSender(t, dir, "b.sock", b)
	out, errText, code := runNotify(t, nil, "notify", "Hi", "--priority", "low")
	if code != 0 || errText != "" {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	wantText(t, out, "Listed by Nearhost on laptop")
	if len(b.got()) != 0 || a.got()[0].Priority != notify.Low {
		t.Errorf("sent %+v, and %d to the next core", a.got(), len(b.got()))
	}
}

// A routine OK is pushed after a failure, so with no phone every one of them
// comes to nothing: no news for the mail that cron sends of what is written.
func TestNotifyLowPriorityNotPushedWarnsOfNothing(t *testing.T) {
	for _, reason := range []notify.Reason{notify.ReasonNoDevices, notify.ReasonPushFailed, notify.ReasonPending} {
		dir := notifyMachine(t)
		serveSender(t, dir, "a.sock", &sendingCore{machine: "laptop", origin: config.LocalServer, answer: answerResult(0, reason)})
		if _, errText, code := runNotify(t, nil, "notify", "Hi", "--priority", "low"); code != 0 || errText != "" {
			t.Errorf("%s: code %d, stderr %q", reason, code, errText)
		}
		out, errText, code := runNotify(t, nil, "notify", "Hi", "--priority", "low", "--json")
		if code != 0 || errText != "" || !strings.Contains(out, `"delivered":0,"reason":"`+string(reason)+`"`) {
			t.Errorf("%s with --json: code %d, stdout %q, stderr %q", reason, code, out, errText)
		}
	}
}

func TestNotifyRefusesBeforeSending(t *testing.T) {
	for name, args := range map[string][]string{
		"low and require-push": {"notify", "Hi", "--priority", "low", "--require-push"},
		"no title":             {"notify"},
		"too many arguments":   {"notify", "a", "b", "c"},
		"blank title":          {"notify", " "},
		"priority":             {"notify", "Hi", "--priority", "urgent"},
		"link":                 {"notify", "Hi", "--link", "file:///etc/passwd"},
		"id":                   {"notify", "Hi", "--id", "a b"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := notifyMachine(t)
			f := &sendingCore{machine: "laptop", push: true}
			serveSender(t, dir, "a.sock", f)
			_, errText, code := runNotify(t, nil, append(args, "--verbose")...)
			if code != 1 || len(f.got()) != 0 {
				t.Fatalf("code %d, %d sent, stderr %q", code, len(f.got()), errText)
			}
			if name == "low and require-push" {
				wantText(t, errText, "(cli.usage)")
			}
		})
	}
}

func TestNotifySendsItsFlags(t *testing.T) {
	dir := notifyMachine(t)
	f := &sendingCore{machine: "laptop", push: true}
	serveSender(t, dir, "a.sock", f)
	_, errText, code := runNotify(t, nil, "notify", "Backup failed", "Exit status 1", "--priority", "high",
		"--app", "backup", "--key", "nightly", "--link", "https://example.com/log", "--id", "run-42")
	if code != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	want := notify.Input{ID: "run-42", Title: "Backup failed", Body: "Exit status 1", Priority: notify.High,
		App: "backup", Key: "nightly", Link: "https://example.com/log"}
	if got := f.got()[0]; got != want {
		t.Errorf("sent %+v, want %+v", got, want)
	}
}

func TestNotifyWithNoCore(t *testing.T) {
	notifyMachine(t)
	_, errText, code := runNotify(t, nil, "notify", "Hi", "--verbose")
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	wantText(t, errText, "Nearhost is not running.", "(core.not-running)", "nearhost -d", "Or open its interface:")
}

// Only a missing ~/.nearhost means there are no cores.
func TestNotifyWhenItCannotReadTheSockets(t *testing.T) {
	dir := notifyMachine(t)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	_, errText, code := runNotify(t, nil, "notify", "Hi", "--verbose")
	if code != 1 {
		t.Fatalf("no directory: code %d, stderr %q", code, errText)
	}
	wantText(t, errText, "(core.not-running)")

	// A file in its place can't be read as one, even by root.
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, errText, code = runNotify(t, nil, "notify", "Hi", "--verbose")
	if code != 1 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	wantText(t, errText, "Nearhost can't read", transport.AgentDir, "(notify.sockets-unreadable)")
	if strings.Contains(errText, "not running") {
		t.Errorf("stderr = %q", errText)
	}
}

// Windows says that a file read as a directory does not exist, so the path
// itself is looked at.
func TestNotifySocketsDirThatDoesNotExist(t *testing.T) {
	notExist := &fs.PathError{Op: "readdir", Path: "x", Err: fs.ErrNotExist}
	root := testutil.TempDir(t, "n-")
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := func(t *testing.T, path string) {
		t.Helper()
		m, ok := report.As(socketsDirError(notExist, path))
		if !ok || m.Code != report.NotifySocketsUnreadable {
			t.Errorf("error = %v, want notify.sockets-unreadable", m)
		}
	}
	t.Run("nothing there", func(t *testing.T) {
		if err := socketsDirError(notExist, filepath.Join(root, "gone")); err != nil {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("a file", func(t *testing.T) { unreadable(t, file) })
	t.Run("a link to nothing", func(t *testing.T) {
		link := filepath.Join(root, "link")
		if err := os.Symlink(filepath.Join(root, "gone"), link); err != nil {
			t.Skipf("no symlinks here: %v", err)
		}
		unreadable(t, link)
	})
	t.Run("a path that can't be looked at", func(t *testing.T) {
		// A name with a zero byte is refused on every system.
		err := socketsDirError(notExist, "a\x00b")
		if _, ok := report.As(err); ok || err == nil || errors.Is(err, fs.ErrNotExist) {
			t.Errorf("error = %v, want Lstat's own", err)
		}
	})
}

// The named socket needs nothing of ~/.nearhost.
func TestNotifyWithNearhostSocketAndAFileForTheDirectory(t *testing.T) {
	dir := notifyMachine(t)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f := &sendingCore{machine: "studio", push: true}
	t.Setenv("NEARHOST_SOCKET", serveSender(t, filepath.Dir(dir), "n.sock", f))
	if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 0 || len(f.got()) != 1 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
}

func TestNotifyWhenNoCoreTakesIt(t *testing.T) {
	dir := notifyMachine(t)
	shortNotifyLimits(t, 2*time.Second, 500*time.Millisecond)
	serveSender(t, dir, "a.sock", &sendingCore{machine: "laptop", origin: config.LocalServer, answer: answerHang})
	serveSender(t, dir, "b.sock", &sendingCore{machine: "studio", answer: answerProblem(http.StatusServiceUnavailable,
		`{"code":"core.not-running","level":"error","title":"Nearhost is stopping, so it can't deliver the notification."}`)})
	out, errText, code := runNotify(t, nil, "notify", "Hi", "--verbose")
	if code != 1 || out != "" {
		t.Fatalf("code %d, stdout %q", code, out)
	}
	wantText(t, errText, "(core.not-running)", "No Nearhost took the notification.",
		"Nearhost on laptop didn't answer", "Nearhost on studio: Nearhost is stopping", "nearhost -d")
}

func TestNotifySkipsACoreWithoutNotifications(t *testing.T) {
	dir := notifyMachine(t)
	old := &sendingCore{machine: "laptop", origin: config.LocalServer, lacks: true, push: true}
	serveSender(t, dir, "a.sock", old)
	_, errText, code := runNotify(t, nil, "notify", "Hi")
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	wantText(t, errText, "Nearhost on laptop doesn't support notifications yet.", "Update Nearhost there")

	newer := &sendingCore{machine: "studio"}
	serveSender(t, dir, "b.sock", newer)
	if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 0 || errText != "" {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	if len(old.got()) != 0 || len(newer.got()) != 1 {
		t.Errorf("the old core got %d, the newer %d", len(old.got()), len(newer.got()))
	}
}

func TestNotifyStopsAtARefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"invalid": {400, `{"code":"notify.invalid","level":"error","title":"The app name is not allowed."}`, "The app name is not allowed."},
		"limited": {429, `{"code":"notify.rate-limited","level":"error","title":"Too many notifications in 5 minutes; try again in 90 s.","data":{"seconds":90}}`, "try again in 90 s."},
		"bare":    {429, `slow down`, "429"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := notifyMachine(t)
			a := &sendingCore{machine: "laptop", origin: config.LocalServer, push: true, answer: answerProblem(tc.status, tc.body)}
			b := &sendingCore{machine: "studio", push: true}
			serveSender(t, dir, "a.sock", a)
			serveSender(t, dir, "b.sock", b)
			_, errText, code := runNotify(t, nil, "notify", "Hi")
			if code != 1 || len(b.got()) != 0 {
				t.Fatalf("code %d, %d sent on, stderr %q", code, len(b.got()), errText)
			}
			wantText(t, errText, tc.want)
		})
	}
}

// The best answer is reported, not the last: a core that listed it beats
// ones that didn't take it.
func TestNotifyReportsTheBestAnswer(t *testing.T) {
	for _, last := range []int{http.StatusBadRequest, http.StatusTooManyRequests, http.StatusInternalServerError} {
		dir := notifyMachine(t)
		a := &sendingCore{machine: "laptop", origin: config.LocalServer, answer: answerResult(0, notify.ReasonNoDevices)}
		serveSender(t, dir, "a.sock", a)
		serveSender(t, dir, "b.sock", &sendingCore{machine: "studio", answer: answerResult(0, notify.ReasonPushFailed)})
		serveSender(t, dir, "c.sock", &sendingCore{machine: "tower", answer: answerProblem(last, "")})
		out, errText, code := runNotify(t, nil, "notify", "Hi")
		if code != 0 {
			t.Fatalf("%d: code %d, stderr %q", last, code, errText)
		}
		wantText(t, out, "Listed by Nearhost on laptop")
		wantText(t, errText, "no paired device")
	}
}

// Another machine may have used the ID, so the core answers with another.
func TestNotifyReportsTheResultsID(t *testing.T) {
	dir := notifyMachine(t)
	serveSender(t, dir, "a.sock", &sendingCore{machine: "laptop", push: true, answer: func(w http.ResponseWriter, _ *http.Request, _ notify.Input) {
		json.NewEncoder(w).Encode(notify.Result{ID: "derived", Duplicate: true, Delivered: 2})
	}})
	out, errText, code := runNotify(t, nil, "notify", "Hi", "--id", "mine")
	if code != 0 || errText != "" {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	if want := "Nearhost on laptop already had ID derived, so nothing new was sent.\n"; out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
}

func TestNotifyJSON(t *testing.T) {
	dir := notifyMachine(t)
	f := &sendingCore{machine: "laptop", answer: answerResult(0, notify.ReasonNoDevices)}
	serveSender(t, dir, "a.sock", f)
	out, errText, code := runNotify(t, nil, "notify", "Hi", "--json")
	if code != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	want := `{"id":"` + f.got()[0].ID + `","duplicate":false,"delivered":0,"reason":"no-devices","core":"laptop"}` + "\n"
	if out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
	// Messages are JSON lines, as every command's are with --json.
	out, errText, code = runNotify(t, nil, "notify", "Hi", "--json", "--require-push")
	var m struct{ Code, Level string }
	if err := json.Unmarshal([]byte(errText), &m); err != nil || m.Code != "notify.push-required" || code != 1 {
		t.Errorf("code %d, stderr %q (%v)", code, errText, err)
	}
	if !strings.Contains(out, `"core":"laptop"`) {
		t.Errorf("stdout = %q, want the result too", out)
	}
}

// addrCore serves f on a loopback port named in dir's name.addr, with token in
// name.token, as a Windows server has.
func addrCore(t *testing.T, dir, name, token string, f *sendingCore) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveOn(t, l, f)
	addr := filepath.Join(dir, name+".addr")
	for path, text := range map[string]string{
		addr:                              l.Addr().String() + "\r\n",
		filepath.Join(dir, name+".token"): "X-Nearhost-Token: " + token + "\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return addr
}

func TestNotifyCallsAnAddressWithItsToken(t *testing.T) {
	dir := notifyMachine(t)
	f := &sendingCore{machine: "laptop", push: true, token: "right-token"}
	addrCore(t, dir, "a", "right-token", f)
	if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 0 || len(f.got()) != 1 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
}

// A socket a Windows laptop forwards has a token beside it too.
func TestNotifyCallsASocketWithItsToken(t *testing.T) {
	dir := notifyMachine(t)
	f := &sendingCore{machine: "laptop", push: true, token: "right-token"}
	serveSender(t, dir, "a.sock", f)
	if err := os.WriteFile(filepath.Join(dir, "a.token"), []byte("X-Nearhost-Token: right-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 0 || len(f.got()) != 1 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
}

func TestNotifyNeverShowsAToken(t *testing.T) {
	dir := notifyMachine(t)
	addrCore(t, dir, "a", "secret-stale", &sendingCore{machine: "laptop", token: "right-token"})
	out, errText, code := runNotify(t, nil, "notify", "Hi", "--verbose")
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	wantText(t, errText, "The request has no valid token.")
	if strings.Contains(out+errText, "secret-stale") {
		t.Errorf("the token is shown:\n%s%s", out, errText)
	}
}

// The token goes to a loopback port only.
func TestNotifyIgnoresAnAddressElsewhere(t *testing.T) {
	dir := notifyMachine(t)
	f := &sendingCore{machine: "laptop", push: true}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveOn(t, l, f)
	_, port, _ := net.SplitHostPort(l.Addr().String())
	for name, addr := range map[string]string{"a.addr": "localhost:" + port, "b.addr": "127.0.0.1:" + port + "/x", "c.addr": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(addr+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 1 || len(f.got()) != 0 {
		t.Fatalf("code %d, %d sent, stderr %q", code, len(f.got()), errText)
	}
}

func TestNotifyWithNearhostSocket(t *testing.T) {
	dir := notifyMachine(t)
	better := &sendingCore{machine: "laptop", push: true}
	named := &sendingCore{machine: "studio"}
	serveSender(t, dir, "a.sock", better)
	sock := serveSender(t, filepath.Dir(dir), "n.sock", named)
	t.Setenv("NEARHOST_SOCKET", sock)
	if _, errText, code := runNotify(t, nil, "notify", "Hi"); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	if len(better.got()) != 0 || len(named.got()) != 1 {
		t.Errorf("got %d and %d, want only the named one", len(better.got()), len(named.got()))
	}

	t.Setenv("NEARHOST_SOCKET", filepath.Join(dir, "gone.sock"))
	_, errText, code := runNotify(t, nil, "notify", "Hi")
	if code != 1 || len(better.got()) != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	wantText(t, errText, "Nothing answers on NEARHOST_SOCKET")
}

// sentBody runs notify with args and in as standard input, and returns the
// body the core got.
func sentBody(t *testing.T, in io.Reader, args ...string) string {
	t.Helper()
	dir := notifyMachine(t)
	f := &sendingCore{machine: "laptop", push: true}
	serveSender(t, dir, "a.sock", f)
	start := time.Now()
	if _, errText, code := runNotify(t, in, append([]string{"notify", "Hi"}, args...)...); code != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %v", took)
	}
	return f.got()[0].Body
}

func pipe(t *testing.T) (r, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close(); r.Close() })
	return r, w
}

func TestNotifyReadsABodyFromStandardInput(t *testing.T) {
	t.Run("pipe", func(t *testing.T) {
		r, w := pipe(t)
		io.WriteString(w, "one\ntwo\n")
		w.Close()
		if got := sentBody(t, r); got != "one\ntwo" {
			t.Errorf("body = %q", got)
		}
	})
	t.Run("pipe written while being read", func(t *testing.T) {
		r, w := pipe(t)
		io.WriteString(w, "one\n")
		go func() {
			time.Sleep(400 * time.Millisecond)
			io.WriteString(w, "two\n")
			w.Close()
		}()
		if got := sentBody(t, r); got != "one\ntwo" {
			t.Errorf("body = %q", got)
		}
	})
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(testutil.TempDir(t, "n-"), "body")
		if err := os.WriteFile(path, []byte("from a file\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if got := sentBody(t, f); got != "from a file" {
			t.Errorf("body = %q", got)
		}
	})
	t.Run("an open, empty pipe", func(t *testing.T) {
		r, _ := pipe(t)
		if got := sentBody(t, r); got != "" {
			t.Errorf("body = %q", got)
		}
	})
	t.Run("a character device", func(t *testing.T) {
		f, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if got := sentBody(t, f); got != "" {
			t.Errorf("body = %q", got)
		}
	})
	t.Run("dash waits", func(t *testing.T) {
		r, w := pipe(t)
		go func() {
			time.Sleep(400 * time.Millisecond)
			io.WriteString(w, "late\n")
			w.Close()
		}()
		if got := sentBody(t, r, "-"); got != "late" {
			t.Errorf("body = %q", got)
		}
	})
	t.Run("an argument wins", func(t *testing.T) {
		in := strings.NewReader("piped")
		if got := sentBody(t, in, "given"); got != "given" || in.Len() != 5 {
			t.Errorf("body = %q, %d bytes of input left", got, in.Len())
		}
	})
	t.Run("too long is cut", func(t *testing.T) {
		// Far over what one request may hold.
		got := sentBody(t, bytes.NewReader(bytes.Repeat([]byte("<"), 1<<20)))
		if n := len([]rune(got)); n != 4000 || !strings.HasSuffix(got, "…") {
			t.Errorf("body has %d characters", n)
		}
	})
}

// cron mails whatever is written, so the line that says all went well is for a
// terminal alone.
func TestNotifySaysItWentWellOnATerminalOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter, *http.Request, notify.Input)
		args   []string
		code   int
		errs   string
	}{
		"sent": {answer: answerResult(1, notify.ReasonDelivered)},
		"duplicate": {answer: func(w http.ResponseWriter, _ *http.Request, in notify.Input) {
			json.NewEncoder(w).Encode(notify.Result{ID: in.ID, Duplicate: true, Delivered: 1})
		}},
		"low":      {answer: answerResult(0, notify.ReasonLow)},
		"warned":   {answer: answerResult(0, notify.ReasonNoDevices), errs: "Warning:"},
		"required": {answer: answerResult(0, notify.ReasonNoDevices), args: []string{"--require-push"}, code: 1, errs: "Error:"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := notifyMachine(t)
			// The check itself: a test's output is no terminal.
			notifyToTerminal = realNotifyToTerminal
			serveSender(t, dir, "a.sock", &sendingCore{machine: "laptop", push: true, answer: tc.answer})
			out, errText, code := runNotify(t, nil, append([]string{"notify", "Hi"}, tc.args...)...)
			if code != tc.code || out != "" {
				t.Fatalf("code %d, stdout %q, stderr %q", code, out, errText)
			}
			if tc.errs == "" && errText != "" {
				t.Errorf("stderr = %q", errText)
			}
			wantText(t, errText, tc.errs)
			out, _, _ = runNotify(t, nil, append([]string{"notify", "Hi", "--json"}, tc.args...)...)
			if !strings.Contains(out, `"core":"laptop"`) {
				t.Errorf("--json printed %q", out)
			}
		})
	}
}

func TestNotifyNeverHangsOnAnOpenPipe(t *testing.T) {
	// open is a pipe that gives text and is never closed.
	open := func(t *testing.T, text []byte) *os.File {
		r, w := pipe(t)
		go w.Write(text)
		return r
	}
	for name, tc := range map[string]struct {
		text []byte
		want string
	}{
		"a line":                  {[]byte("one\n"), "one"},
		"half a character":        {[]byte("caf\xc3"), "caf"},
		"half a longer character": {[]byte("a \xf0\x9f\x98"), "a"},
	} {
		t.Run(name, func(t *testing.T) {
			shortNotifyInput(t, 2*time.Second)
			if got := sentBody(t, open(t, tc.text)); strings.TrimSpace(got) != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
		})
	}
	// It does not wait for the limit once it has all a request may hold.
	t.Run("more than a request holds", func(t *testing.T) {
		shortNotifyInput(t, time.Minute)
		got := sentBody(t, open(t, bytes.Repeat([]byte("x"), 1<<20)))
		if n := len([]rune(got)); n != 4000 {
			t.Errorf("body has %d characters", n)
		}
	})
}

func shortNotifyInput(t *testing.T, limit time.Duration) {
	t.Helper()
	old := notifyInputLimit
	notifyInputLimit = limit
	t.Cleanup(func() { notifyInputLimit = old })
}

// The end of what was read is never half a character, however it was cut.
func TestNotifyBodyKeepsWholeCharacters(t *testing.T) {
	// The 64 KiB end falls inside the é.
	text := strings.Repeat("x", notify.MaxRequest-1) + "é and more"
	if got := notifyBody(strings.NewReader(text), true); got != text[:notify.MaxRequest-1] {
		t.Errorf("body ends %q", got[len(got)-4:])
	}
}

func TestNotifyHelpSaysHowStandardInputIsRead(t *testing.T) {
	out, _, code := runNotify(t, nil, "notify", "--help")
	if code != 0 {
		t.Fatalf("code %d", code)
	}
	wantText(t, out, "piped or redirected in", "</dev/null",
		"hasn't started at once is left out",
		"read for up to 5 seconds",
		"- as the body it waits for a command that takes time",
		`log=$(make 2>&1) || printf '%s\n' "$log" | tail -n 20 | nearhost notify "Build failed" -`)
}

// Input that is there when the wait for it ends is read, however late the
// reader gets to it.
func TestNotifyBodyLooksOnceMoreForData(t *testing.T) {
	within, last := notifyDataWithin, notifyLastLook
	// The wait is over at once, and the last look is long enough for the
	// reader to be scheduled on the busiest machine.
	notifyDataWithin, notifyLastLook = 0, time.Minute
	t.Cleanup(func() { notifyDataWithin, notifyLastLook = within, last })
	for range 200 {
		if got := notifyBody(strings.NewReader("here"), false); got != "here" {
			t.Fatalf("body = %q", got)
		}
	}
}
