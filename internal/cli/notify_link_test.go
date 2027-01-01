package cli

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/notify"
)

// sentByLink is one call of a linked core's /send.
type sentByLink struct {
	Machine string       `json:"machine"`
	Input   notify.Input `json:"input"`
}

// linkedLeto is the core on leto, which this machine's own is linked with.
type linkedLeto struct {
	answer func(w http.ResponseWriter, r *http.Request, in notify.Input) // nil delivers it to one device

	mu   sync.Mutex
	sent []sentByLink
}

func (l *linkedLeto) got() []sentByLink {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]sentByLink(nil), l.sent...)
}

const letoToken = "s3cret-for-leto"

func (l *linkedLeto) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method+" "+r.URL.Path != "POST /api/link/v1/send" || r.Header.Get("Authorization") != "Bearer "+letoToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var in sentByLink
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	l.mu.Lock()
	l.sent = append(l.sent, in)
	l.mu.Unlock()
	if l.answer == nil {
		answerResult(1, notify.ReasonDelivered)(w, r, in.Input)
		return
	}
	l.answer(w, r, in.Input)
}

// linkWith saves a link to l, as the core of this machine, which is called
// laptop, left it. It returns the server, for a test to stop.
func linkWith(t *testing.T, l *linkedLeto) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(l)
	t.Cleanup(srv.Close)
	was := osHostname
	osHostname = func() (string, error) { return "laptop.lan", nil }
	t.Cleanup(func() { osHostname = was })
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := link.OpenFile(linkFile(t)).Save(link.Peer{Core: "c", Machine: "leto", URL: srv.URL, RootPEM: string(root), Token: letoToken}); err != nil {
		t.Fatal(err)
	}
	return srv
}

func linkFile(t *testing.T) string {
	t.Helper()
	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// This machine's own core is stopped, and the one it is linked with isn't.
func TestNotifyThroughTheLink(t *testing.T) {
	for _, flags := range [][]string{nil, {"--require-push"}} {
		notifyMachine(t)
		leto := &linkedLeto{}
		linkWith(t, leto)
		out, errText, code := runNotify(t, nil, append([]string{"notify", "Backup failed", "Exit status 1", "--id", "run-42"}, flags...)...)
		if code != 0 || errText != "" {
			t.Fatalf("%v: code %d, stderr %q", flags, code, errText)
		}
		want := sentByLink{"laptop", notify.Input{ID: "run-42", Title: "Backup failed", Body: "Exit status 1", Priority: notify.Normal}}
		if got := leto.got(); len(got) != 1 || got[0] != want {
			t.Errorf("leto got %+v, want %+v", got, want)
		}
		wantText(t, out, "Sent to 1 device by Nearhost on leto (ID run-42).")
	}
}

func TestNotifyThroughTheLinkNotPushed(t *testing.T) {
	for _, require := range []bool{false, true} {
		notifyMachine(t)
		linkWith(t, &linkedLeto{answer: answerResult(0, notify.ReasonPending)})
		args, want := []string{"notify", "Hi"}, 0
		if require {
			args, want = append(args, "--require-push"), 1
		}
		_, errText, code := runNotify(t, nil, args...)
		if code != want {
			t.Errorf("require %v: code %d", require, code)
		}
		wantText(t, errText, "listed on leto", "still trying")
	}
}

// With its own core there, whatever that one says, the link isn't used.
func TestNotifyOwnCoreAnswersSoNoLink(t *testing.T) {
	for name, own := range map[string]*sendingCore{
		"delivers":     {push: true},
		"no devices":   {answer: answerResult(0, notify.ReasonNoDevices)},
		"push failed":  {answer: answerResult(0, notify.ReasonPushFailed)},
		"server error": {answer: answerProblem(http.StatusInternalServerError, "boom")},
		"too many":     {answer: answerProblem(http.StatusTooManyRequests, "")},
		"too old":      {lacks: true},
		"no token":     {token: "other"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := notifyMachine(t)
			leto := &linkedLeto{}
			linkWith(t, leto)
			id, err := config.InstallID()
			if err != nil {
				t.Fatal(err)
			}
			own.machine, own.origin = "laptop", config.LocalServer
			serveSender(t, dir, id+".sock", own)
			runNotify(t, nil, "notify", "Hi")
			if got := leto.got(); len(got) != 0 {
				t.Errorf("leto got %+v", got)
			}
		})
	}
}

// Its own core hangs, or goes before it has answered.
func TestNotifyOwnCoreIsLost(t *testing.T) {
	for name, own := range map[string]*sendingCore{
		"hangs":              {hang: true},
		"dies with it":       {push: true, answer: answerBreak},
		"hangs with it":      {push: true, answer: answerHang},
		"its socket is left": nil,
	} {
		t.Run(name, func(t *testing.T) {
			dir := notifyMachine(t)
			shortNotifyLimits(t, 500*time.Millisecond, 500*time.Millisecond)
			leto := &linkedLeto{}
			linkWith(t, leto)
			if own == nil {
				if err := os.WriteFile(filepath.Join(dir, "a.sock"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				own.machine, own.origin = "laptop", config.LocalServer
				serveSender(t, dir, "a.sock", own)
			}
			out, errText, code := runNotify(t, nil, "notify", "Hi", "--require-push")
			if code != 0 || errText != "" {
				t.Fatalf("code %d, stderr %q", code, errText)
			}
			wantText(t, out, "by Nearhost on leto")
			if got := leto.got(); len(got) != 1 {
				t.Errorf("leto got %+v", got)
			} else if own != nil && len(own.got()) == 1 && own.got()[0].ID != got[0].Input.ID {
				t.Error("leto was given another ID")
			}
		})
	}
}

// A core connected over SSH is tried before the link, which is for when that one
// can't push either.
func TestNotifyOverSSHBeforeTheLink(t *testing.T) {
	for reason, asked := range map[notify.Reason]int{notify.ReasonDelivered: 0, notify.ReasonNoDevices: 1} {
		dir := notifyMachine(t)
		leto := &linkedLeto{}
		linkWith(t, leto)
		delivered := 1 - asked
		hera := &sendingCore{machine: "hera", answer: answerResult(delivered, reason)}
		serveSender(t, dir, "a.sock", hera)
		out, errText, code := runNotify(t, nil, "notify", "Hi")
		if code != 0 || errText != "" || len(leto.got()) != asked || len(hera.got()) != 1 {
			t.Errorf("%q: code %d, stderr %q, leto got %d", reason, code, errText, len(leto.got()))
		}
		wantText(t, out, "by Nearhost on "+map[int]string{0: "hera", 1: "leto"}[asked])
	}
}

// NEARHOST_SOCKET names the only one to use.
func TestNotifySocketNamedSoNoLink(t *testing.T) {
	dir := notifyMachine(t)
	leto := &linkedLeto{}
	linkWith(t, leto)
	serveSender(t, dir, "dies.sock", &sendingCore{machine: "laptop", origin: config.LocalServer, push: true, answer: answerBreak})
	for _, name := range []string{"gone.sock", "dies.sock"} {
		t.Setenv("NEARHOST_SOCKET", filepath.Join(dir, name))
		if _, _, code := runNotify(t, nil, "notify", "Hi"); code != 1 || len(leto.got()) != 0 {
			t.Errorf("%s: code %d, leto got %d", name, code, len(leto.got()))
		}
	}
}

// A link file that is damaged is said beside what a stopped core gives.
func TestNotifyDamagedLink(t *testing.T) {
	notifyMachine(t)
	path := linkFile(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"token": "`+letoToken+`"`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errText, code := runNotify(t, nil, "notify", "Hi", "--verbose")
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	wantText(t, errText, "Nearhost is not running.", "(core.not-running)", "nearhost -d", "holds the link to another core")
	if strings.Contains(errText, letoToken) {
		t.Error("the error holds the token")
	}
}

// Neither core takes it.
func TestNotifyTheLinkFails(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter, *http.Request, notify.Input)
		down   bool
		wants  []string
	}{
		"down":       {nil, true, []string{"No Nearhost took the notification.", "(core.not-running)", "leto", "nearhost -d"}},
		"stopping":   {answerProblem(http.StatusServiceUnavailable, `{"code":"core.not-running","level":"error","title":"Nearhost is stopping."}`), false, []string{"No Nearhost took", "leto", "is stopping"}},
		"older":      {answerProblem(http.StatusNotFound, ""), false, []string{"No Nearhost took", "leto", "404"}},
		"too many":   {answerProblem(http.StatusTooManyRequests, `{"code":"notify.rate-limited","level":"error","title":"Too many notifications in 5 minutes; try again in 9 s."}`), false, []string{"try again in 9 s", "(notify.rate-limited)"}},
		"no such ID": {func(w http.ResponseWriter, _ *http.Request, _ notify.Input) { io.WriteString(w, "{}") }, false, []string{"No Nearhost took", "did not understand"}},
	} {
		t.Run(name, func(t *testing.T) {
			notifyMachine(t)
			srv := linkWith(t, &linkedLeto{answer: tc.answer})
			if tc.down {
				srv.Close()
			}
			_, errText, code := runNotify(t, nil, "notify", "Hi", "--verbose")
			if code != 1 {
				t.Errorf("code %d", code)
			}
			wantText(t, errText, tc.wants...)
			if strings.Contains(errText, letoToken) {
				t.Error("the error holds the token")
			}
		})
	}
}

// What a core connected over SSH listed for nobody is worth less than what the
// linked one is still pushing.
func TestNotifyTheLinkIsStillTrying(t *testing.T) {
	for reason, by := range map[notify.Reason]string{notify.ReasonNoDevices: "leto", notify.ReasonPushFailed: "leto", notify.ReasonPending: "hera"} {
		dir := notifyMachine(t)
		linkWith(t, &linkedLeto{answer: answerResult(0, notify.ReasonPending)})
		serveSender(t, dir, "a.sock", &sendingCore{machine: "hera", answer: answerResult(0, reason)})
		_, errText, code := runNotify(t, nil, "notify", "Hi")
		if code != 0 {
			t.Errorf("%s: code %d", reason, code)
		}
		wantText(t, errText, "listed on "+by, "still trying")
	}
}

// A core connected over SSH that has had too many says nothing of the linked
// one.
func TestNotifyTooManyOverSSHBeforeTheLink(t *testing.T) {
	many := answerProblem(http.StatusTooManyRequests, `{"code":"notify.rate-limited","level":"error","title":"Too many notifications in 5 minutes; try again in 9 s."}`)
	for _, down := range []bool{false, true} {
		dir := notifyMachine(t)
		leto := &linkedLeto{}
		srv := linkWith(t, leto)
		if down {
			srv.Close()
		}
		serveSender(t, dir, "a.sock", &sendingCore{machine: "hera", push: true, answer: many})
		out, errText, code := runNotify(t, nil, "notify", "Hi", "--verbose")
		if down {
			if code != 1 {
				t.Errorf("with leto down: code %d", code)
			}
			wantText(t, errText, "try again in 9 s", "(notify.rate-limited)")
			continue
		}
		if code != 0 || len(leto.got()) != 1 {
			t.Errorf("code %d, stderr %q, leto got %d", code, errText, len(leto.got()))
		}
		wantText(t, out, "by Nearhost on leto")
	}
}
