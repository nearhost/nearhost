package link

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// how is how k's link is.
func (k *testCore) how() How {
	k.t.Helper()
	return k.s.How(k.peer())
}

// wantHow waits until k's link is in this state for this reason.
func (k *testCore) wantHow(when string, state Standing, reason Reason) How {
	k.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		h := k.how()
		if h.State == state && h.Reason == reason {
			return h
		}
		if time.Now().After(deadline) {
			k.t.Fatalf("%s: %s has the link as %+v, want %s %s", when, k.self.Machine, h, state, reason)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// hangUp is a core that nothing answers for.
func hangUp(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }

func TestHowItAnswers(t *testing.T) {
	c, leto, mini := watched(t)
	h := mini.wantHow("linked", Answering, "")
	if !h.Answered.Equal(c.now()) || !h.Since.IsZero() {
		t.Errorf("it is %+v, want it answered at %v", h, c.now())
	}
	eventually(t, "they are in step", func() bool { return mini.how().InStep && leto.how().InStep })
	if h := mini.how(); !h.Behind.IsZero() || h.Ahead != 0 {
		t.Errorf("in step it is %+v", h)
	}
}

// Before the first check has ended nothing is known, and nothing is wrong.
func TestHowBeforeTheFirstCheck(t *testing.T) {
	c, leto, mini := watched(t)
	mini.close()
	mini.open(c, "mini")
	if h := mini.how(); h.State != Unchecked || h.Reason != "" {
		t.Errorf("before it starts it is %+v", h)
	}
	release := make(chan struct{})
	let := sync.OnceFunc(func() { close(release) })
	defer let()
	leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		<-release
		return false
	})
	asked := leto.count("POST /hello")
	mini.start()
	eventually(t, "leto is asked", func() bool { return leto.count("POST /hello") > asked })
	if h := mini.how(); h.State != Unchecked {
		t.Errorf("during the first check it is %+v", h)
	}
	let()
	mini.wantHow("after it", Answering, "")
}

// It counts from the first call that failed, not from when the user is told.
func TestHowItDoesNotAnswer(t *testing.T) {
	c, leto, mini := watched(t)
	answered := mini.how().Answered
	c.ahead.Add(int64(10 * time.Second))
	leto.die(c)
	failed := c.now()
	h := mini.wantHow("dead", NotAnswering, Unreachable)
	c.pass(2*time.Minute, leto)
	h = mini.how()
	if !h.Since.Equal(failed) || h.Answered.Before(answered) || h.Answered.After(failed) || h.InStep || !h.Behind.IsZero() {
		t.Errorf("after 2 minutes it is %+v, want it since %v", h, failed)
	}
	mini.wantTold("yet")
	leto.comeBack(c)
	h = mini.wantHow("back", Answering, "")
	if !h.Since.IsZero() {
		t.Errorf("back it is %+v", h)
	}
	eventually(t, "they are in step again", func() bool { return mini.how().InStep })
}

func TestHowAfterASleep(t *testing.T) {
	c, leto, mini := watched(t)
	leto.die(c)
	mini.wantHow("dead", NotAnswering, Unreachable)
	c.ahead.Add(int64(8 * time.Hour))
	c.checks(leto)
	if h := mini.how(); !h.Since.Equal(c.now()) {
		t.Errorf("as it wakes it is %+v, want it since %v: nothing was tried while it slept", h, c.now())
	}
}

func TestHowReasons(t *testing.T) {
	problem := func(code report.Code) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			report.WriteProblem(w, report.Errorf(code, "No, by s3cret."), nil)
			return true
		}
	}
	status := func(n int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(n)
			return true
		}
	}
	for what, tc := range map[string]struct {
		before func(http.ResponseWriter, *http.Request) bool
		want   Reason
	}{
		"nothing":                     {hangUp, Unreachable},
		"no such link":                {problem(report.LinkNotLinked), NotLinked},
		"the gate of its API":         {problem(report.ProxyAPISignIn), NotKnown},
		"a 401 that isn't Nearhost's": {status(http.StatusUnauthorized), NotKnown},
		"a proxy before it":           {status(http.StatusBadGateway), Refused},
		"its link file":               {problem(report.LinkFile), TheirFile},
		"another core": {func(w http.ResponseWriter, _ *http.Request) bool {
			json.NewEncoder(w).Encode(helloAnswer{Core: "core-hera"})
			return true
		}, Refused},
	} {
		t.Run(what, func(t *testing.T) {
			_, leto, mini := watched(t)
			leto.close()
			leto.setBefore(tc.before)
			mini.wantHow(what, NotAnswering, tc.want)
		})
	}
	// What can't be called at all has been tried too.
	for what, change := range map[string]func(*Peer){
		"another certificate":       func(p *Peer) { p.RootPEM = newTestRoot(t).pem },
		"a root that can't be read": func(p *Peer) { p.RootPEM = "none" },
	} {
		t.Run(what, func(t *testing.T) {
			c, leto, mini := watched(t)
			leto.close()
			mini.close()
			p := mini.peer()
			change(&p)
			if err := OpenFile(mini.linkPath).Save(p); err != nil {
				t.Fatal(err)
			}
			mini.open(c, "mini")
			mini.start()
			mini.wantHow(what, NotAnswering, Certificate)
		})
	}
}

// The reason is the one of the last call, except that a core which said that it
// has no such link, and then can't be reached, has none yet.
func TestHowTheReasonChanges(t *testing.T) {
	_, leto, mini := watched(t)
	leto.refuse(report.LinkNotLinked)
	mini.wantHow("reset", NotAnswering, NotLinked)
	since := mini.how().Since
	asked := leto.count("POST /hello")
	leto.setBefore(hangUp)
	eventually(t, "it is called in vain", func() bool { return leto.count("POST /hello") > asked+2 })
	if h := mini.how(); h.Reason != NotLinked || !h.Since.Equal(since) {
		t.Errorf("reset, then off, it is %+v", h)
	}
	leto.setBefore(func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusUnauthorized)
		return true
	})
	mini.wantHow("another 401", NotAnswering, NotKnown)
}

// leto's calls reach mini, and not the other way: it is alive, so nobody is told,
// and this alone says it.
func TestHowOneWay(t *testing.T) {
	c, leto, mini := watched(t)
	leto.setBefore(hangUp)
	h := mini.wantHow("cut", OneWay, Unreachable)
	if h.Since.IsZero() || h.Called.IsZero() || h.Answered.IsZero() {
		t.Errorf("it is %+v", h)
	}
	if h := leto.wantHow("the other side", Answering, ""); !h.Since.IsZero() {
		t.Errorf("the other side is %+v", h)
	}
	for range 5 {
		c.ahead.Add(int64(time.Minute))
		c.checks(mini)
		c.checks(leto)
		if got := mini.how(); got.State != OneWay || !got.Since.Equal(h.Since) {
			t.Fatalf("later it is %+v, want it since %v", got, h.Since)
		}
	}
	// It dies too.
	leto.close()
	c.pass(3*time.Minute, leto)
	mini.wantHow("dead", NotAnswering, Unreachable)
	leto.setBefore(nil)
	leto.comeBack(c)
	mini.wantHow("back", Answering, "")
}

// A core that dies right after it called is not one that calls.
func TestHowOneThatCalledBeforeItDied(t *testing.T) {
	c, leto, mini := watched(t)
	c.checks(mini)
	leto.die(c)
	mini.wantHow("dead", NotAnswering, Unreachable)
	c.checks(leto)
	mini.wantHow("dead for longer", NotAnswering, Unreachable)
}

func TestHowItLeft(t *testing.T) {
	c, leto, mini := watched(t)
	leto.stop(c, false)
	left := c.now()
	h := mini.wantHow("restarting", Restarting, "")
	if !h.Since.Equal(left) {
		t.Errorf("it is %+v, want it since %v", h, left)
	}
	c.pass(9*time.Minute, leto)
	mini.wantHow("in its grace", Restarting, "")
	c.pass(time.Minute, leto)
	if h := mini.wantHow("after it", NotAnswering, Unreachable); !h.Since.Equal(left) {
		t.Errorf("after its grace it is %+v, want it since %v", h, left)
	}
	leto.comeBack(c)
	mini.wantHow("back", Answering, "")

	leto.stop(c, true)
	left = c.now()
	c.pass(time.Hour, leto)
	if h := mini.wantHow("stopped", Stopped, ""); !h.Since.Equal(left) {
		t.Errorf("it is %+v, want it since %v", h, left)
	}
	// mini knows it yet when it starts again.
	mini.close()
	mini.open(c, "mini")
	if h := mini.how(); h.State != Stopped || !h.Since.Equal(left) {
		t.Errorf("after a restart here it is %+v", h)
	}
	// What answers now is there, and turns this core away.
	c.cut.Store(false)
	leto.setBefore(func(w http.ResponseWriter, _ *http.Request) bool {
		report.WriteProblem(w, report.Errorf(report.LinkNotLinked, "No."), nil)
		return true
	})
	mini.start()
	mini.wantHow("started without its link", NotAnswering, NotLinked)
}

// The other core answers, but what it shares can't be used.
func TestHowBehind(t *testing.T) {
	c, leto, mini := watched(t)
	eventually(t, "they are in step", func() bool { return mini.how().InStep })
	leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/state" {
			return false
		}
		io.WriteString(w, "{}")
		return true
	})
	began := c.now()
	leto.send("leto", notify.Input{ID: "a"})
	eventually(t, "they are out of step", func() bool { return !mini.how().InStep })
	c.pass(5*time.Minute, leto)
	if h := mini.how(); h.State != Answering || h.InStep || !h.Behind.Equal(began) {
		t.Errorf("it is %+v, want it behind since %v", h, began)
	}
	leto.setBefore(nil)
	leto.send("leto", notify.Input{ID: "b"})
	eventually(t, "they are in step again", func() bool { h := mini.how(); return h.InStep && h.Behind.IsZero() })
}

func TestHowAheadTheClocksAre(t *testing.T) {
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		what         string
		at, from, to time.Duration // after base
		want         time.Duration
	}{
		{"alike", time.Second, 0, 2 * time.Second, 0},
		{"a minute ahead", time.Minute, 0, 0, 0},
		{"more", time.Minute + time.Second, 0, 0, time.Minute + time.Second},
		{"more, if the call took no time", time.Minute + time.Second, 0, 2 * time.Second, 0},
		{"a minute behind", -time.Minute, 0, 5 * time.Second, 0},
		{"more behind", -2 * time.Minute, 0, 5 * time.Second, -2 * time.Minute},
		{"a slow call between alike clocks", 2 * time.Minute, 0, 4 * time.Minute, 0},
	} {
		if got := clockAhead(base.Add(tc.at), base.Add(tc.from), base.Add(tc.to)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.what, got, tc.want)
		}
	}
	if got := clockAhead(time.Time{}, base, base); got != 0 {
		t.Errorf("with no time: %v", got)
	}
}

// Each of the two sees it, from its own calls.
func TestHowTheClocksDiffer(t *testing.T) {
	_, leto, mini := watched(t)
	leto.skew.Store(int64(3 * time.Minute))
	eventually(t, "mini sees leto ahead", func() bool { return mini.how().Ahead == 3*time.Minute })
	eventually(t, "leto sees mini behind", func() bool { return leto.how().Ahead == -3*time.Minute })
	leto.skew.Store(int64(30 * time.Second))
	eventually(t, "that is near enough", func() bool { return mini.how().Ahead == 0 && leto.how().Ahead == 0 })
	// One that can't call the other goes by the other's calls.
	leto.setBefore(hangUp)
	mini.wantHow("cut", OneWay, Unreachable)
	leto.skew.Store(int64(3 * time.Minute))
	eventually(t, "mini hears leto ahead", func() bool { return mini.how().Ahead == 3*time.Minute })
}

// An older core says no time, and a newer one may say more.
func TestHowTheClocksOfAnOlderCore(t *testing.T) {
	_, leto, mini := watched(t)
	leto.skew.Store(int64(3 * time.Minute))
	eventually(t, "mini sees leto ahead", func() bool { return mini.how().Ahead != 0 })
	leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/hello" {
			return false
		}
		io.WriteString(w, `{"digest":"","core":"core-leto","later":1}`)
		return true
	})
	eventually(t, "nothing is known", func() bool { return mini.how().Ahead == 0 })
	// And one that calls without it is answered.
	r, err := http.NewRequest(http.MethodPost, mini.url+Prefix+"/hello", strings.NewReader(`{"digest":"","later":1}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+leto.peer().Token)
	resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: insecureTLS(), DisableKeepAlives: true}}).Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Time time.Time }
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK || out.Time.IsZero() {
		t.Errorf("POST /hello = %d with the time %v, %v", resp.StatusCode, out.Time, err)
	}
}

// Nothing of a link that has ended is said of the next.
func TestHowEndsWithTheLink(t *testing.T) {
	_, leto, mini := watched(t)
	leto.setBefore(hangUp)
	old := mini.peer()
	mini.wantHow("cut", OneWay, Unreachable)
	if _, err := mini.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	if h := mini.s.How(old); h != (How{State: Unchecked}) {
		t.Errorf("once unlinked it is %+v", h)
	}
}

// Read is for a command beside a core, or without one: it changes nothing, and
// says what File.Peer does.
func TestReadChangesNothing(t *testing.T) {
	_, leto, _ := linkedCores(t, time.Hour)
	if err := os.Chmod(leto.linkPath, 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(leto.linkPath)
	if err != nil {
		t.Fatal(err)
	}
	p, linked, err := Read(leto.linkPath)
	if err != nil || !linked || p.Machine != "mini" {
		t.Errorf("Read = %s, %v, %v", p.Machine, linked, err)
	}
	if after, err := os.Stat(leto.linkPath); err != nil || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("the file was changed: %v, %v", after.Mode(), err)
	}
	if _, linked, err := Read(leto.linkPath + "-none"); linked || err != nil {
		t.Errorf("with no file Read = %v, %v", linked, err)
	}
	if err := os.WriteFile(leto.linkPath, []byte(`{"token":"s3cret"`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = Read(leto.linkPath)
	wantCode(t, err, report.LinkFile)
	if !strings.Contains(err.Error(), leto.linkPath) || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("Read = %v", err)
	}
}

// A core that calls after it was away is called back at once, not at the next
// check: until then it would be said not to answer.
func TestHowOneThatComesBackIsCalledAtOnce(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.setBefore(hangUp)
	mini.send("mini", notify.Input{ID: "a"})
	// Not for which state: a late call of leto's makes it one-way.
	eventually(t, "mini's calls fail", func() bool { return mini.how().Reason == Unreachable })
	leto.setBefore(nil)
	eventually(t, "leto has all of mini's", func() bool { return leto.how().InStep && leto.store.PeerDigest() == leto.peer().Digest })
	leto.s.wake(func(w *work) { w.ask = true }) // with nothing new
	mini.wantHow("once it called", Answering, "")
}

// A call that only asks whether the other core is there is told nothing of what
// it shares, so what was known of that stands.
func TestHowAPingLeavesThemInStep(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	eventually(t, "they are in step", func() bool { return mini.how().InStep })
	c, err := mini.s.client(mini.peer())
	if err != nil {
		t.Fatal(err)
	}
	if !mini.s.ping(t.Context(), c, mini.peer()) {
		t.Fatal("leto doesn't answer")
	}
	mini.idle(leto)
	if h := mini.how(); !h.InStep || !h.Behind.IsZero() {
		t.Errorf("after a ping mini has the link as %+v, want it in step", h)
	}
}

// idle has k's loop make a round in which it asks other nothing, as k has nothing
// new, and waits until it has ended.
func (k *testCore) idle(other *testCore) {
	k.t.Helper()
	taken := func() bool {
		k.s.workMu.Lock()
		defer k.s.workMu.Unlock()
		return !k.s.waiting.changed
	}
	// A late call of other may have k ask all the same: then it is tried again.
	eventually(k.t, k.self.Machine+" makes a round that asks nothing", func() bool {
		asked := other.count("POST /hello")
		// The second is taken up once the round for the first has ended.
		for range 2 {
			k.s.changed()
			eventually(k.t, "the loop takes up what waits", taken)
		}
		return other.count("POST /hello") == asked
	})
}

// stateFails has k answer all but what it shares, for which it does f.
func (k *testCore) stateFails(f func(http.ResponseWriter, *http.Request) bool) {
	k.setBefore(func(w http.ResponseWriter, r *http.Request) bool { return r.URL.Path == Prefix+"/state" && f(w, r) })
}

// Only a round that compared what is held with what the other core has, or took
// it, says that the two are in step. What is held may be incomplete though its
// digest is the one that the other core gave.
func TestHowARoundThatAsksNothingChangesNothing(t *testing.T) {
	c, leto, mini := linkedCores(t, time.Hour)
	c.frozen.Store(time.Now().UnixNano())
	eventually(t, "they are in step", func() bool { return mini.how().InStep })
	leto.stateFails(hangUp)
	mini.s.mu.Lock()
	mini.s.came++ // as when a record comes that the State may have lacked
	mini.s.mu.Unlock()
	began := c.now()
	ask := func() {
		asked := leto.count("GET /state")
		mini.s.wake(func(w *work) { w.ask = true })
		eventually(t, "what leto shares is asked for", func() bool { return leto.count("GET /state") > asked })
	}
	ask()
	eventually(t, "mini is behind", func() bool { return !mini.how().Behind.IsZero() })
	for range 3 {
		c.ahead.Add(int64(20 * time.Second))
		mini.idle(leto)
		if h := mini.how(); h.InStep || !h.Behind.Equal(began) {
			t.Fatalf("after a round that asked nothing it is %+v, want it behind since %v", h, began)
		}
		ask()
		if h := mini.how(); h.InStep || !h.Behind.Equal(began) {
			t.Fatalf("after one that asked in vain it is %+v, want it behind since %v", h, began)
		}
	}
	leto.setBefore(nil)
	ask()
	eventually(t, "they are in step again", func() bool { h := mini.how(); return h.InStep && h.Behind.IsZero() && h.Lag == "" })
}

func TestHowWhyItIsBehind(t *testing.T) {
	const arrived, shared = "but not all that it shares arrives", "couldn't share notifications with the other core"
	answers := func(status int, body string) func(*testing.T, *testCore, *testCore) {
		return func(_ *testing.T, leto, _ *testCore) {
			leto.stateFails(func(w http.ResponseWriter, _ *http.Request) bool {
				w.WriteHeader(status)
				io.WriteString(w, body)
				return true
			})
		}
	}
	// Without its notifications too it is more than an answer holds.
	tooMuch := func(k *testCore) {
		k.mu.Lock()
		keys := slices.Repeat([]string{strings.Repeat("€", maxListed)}, maxHostKeys) // as long as they may be
		k.shared.machines = slices.Clone(k.shared.machines)
		for i := range maxAnswer/(maxHostKeys*maxListed*len("€")) + 1 {
			k.shared.machines = append(k.shared.machines, Machine{Name: fmt.Sprint("apollo", i), Keys: keys})
		}
		k.mu.Unlock()
		k.s.ConfigChanged()
	}
	for what, tc := range map[string]struct {
		do   func(t *testing.T, leto, mini *testCore)
		want Lag
	}{
		"cut off": {func(_ *testing.T, leto, _ *testCore) { leto.stateFails(hangUp) }, CutOff},
		"cut off on the way": {func(_ *testing.T, leto, _ *testCore) {
			leto.stateFails(func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Length", "1000")
				io.WriteString(w, "s3cret")
				return true
			})
		}, CutOff},
		"a proxy's 502":                {answers(http.StatusBadGateway, "<h1>s3cret</h1>"), CutOff},
		"a proxy's 504":                {answers(http.StatusGatewayTimeout, `{"title":"s3cret","status":504}`), CutOff},
		"a proxy's 413":                {answers(http.StatusRequestEntityTooLarge, ""), CutOff},
		"a page of a proxy's":          {answers(http.StatusOK, "<h1>s3cret</h1>"), CutOff},
		"too long":                     {answers(http.StatusOK, strings.Repeat("s3cret", maxAnswer/6+1)), TooLong},
		"a refusal of a newer release": {answers(http.StatusInternalServerError, `{"code":"link.later","title":"No.","level":"error"}`), TheirState},
		"leto has too much":            {func(_ *testing.T, leto, _ *testCore) { tooMuch(leto) }, TheirSize},
		"mini has too much":            {func(_ *testing.T, _, mini *testCore) { tooMuch(mini) }, OwnSize},
		"leto can't say": {func(_ *testing.T, leto, _ *testCore) {
			leto.stateFails(func(w http.ResponseWriter, _ *http.Request) bool {
				report.WriteProblem(w, report.Errorf(report.NotifyPushFile, "No."), nil)
				return true
			})
		}, TheirState},
		"leto can't say, and so not whether it has more": {func(_ *testing.T, leto, _ *testCore) {
			leto.mu.Lock()
			defer leto.mu.Unlock()
			leto.shared.pairedErr = report.Errorf(report.NotifyPushFile, "No.")
		}, TheirState},
		"not usable": {func(_ *testing.T, leto, _ *testCore) {
			leto.stateFails(func(w http.ResponseWriter, _ *http.Request) bool {
				io.WriteString(w, "{}")
				return true
			})
		}, Unusable},
		"mini can't say": {func(_ *testing.T, _, mini *testCore) {
			mini.mu.Lock()
			defer mini.mu.Unlock()
			mini.shared.pairedErr = errors.New("s3cret")
		}, OwnState},
		"not saved": {func(t *testing.T, _, mini *testCore) {
			t.Cleanup(func() {
				mini.close() // which makes it private, as it would a file
				os.Chmod(mini.historyPath(), 0o700)
			})
			// Nothing takes the place of a folder that holds a file.
			eventually(t, "the history gives way", func() bool {
				return os.RemoveAll(mini.historyPath()) == nil && os.MkdirAll(filepath.Join(mini.historyPath(), "in-the-way"), 0o700) == nil
			})
		}, NotSaved},
	} {
		t.Run(what, func(t *testing.T) {
			c, leto, mini := watched(t)
			tc.do(t, leto, mini)
			leto.send("leto", notify.Input{ID: "a"})
			eventually(t, "the reason is known", func() bool {
				h := mini.how()
				return h.State == Answering && !h.InStep && !h.Behind.IsZero() && h.Lag == tc.want
			})
			c.pass(logAgain+time.Minute, leto)
			want := [2]int{0, 1} // for the spell, not for each check
			if tc.want == CutOff {
				want = [2]int{1, 0}
			}
			if got := [2]int{strings.Count(mini.logs(), arrived), strings.Count(mini.logs(), shared)}; got != want {
				t.Errorf("it is logged %v times, want %v:\n%.2000s", got, want, mini.logs())
			}
			if tc.want == CutOff && (strings.Contains(mini.logs(), leto.url) || strings.Contains(mini.logs(), "s3cret")) {
				t.Errorf("the log holds the error:\n%s", mini.logs())
			}
			if tc.want != CutOff {
				return
			}
			leto.setBefore(nil)
			eventually(t, "they are in step again", func() bool { h := mini.how(); return h.InStep && h.Lag == "" })
			leto.stateFails(hangUp)
			leto.send("leto", notify.Input{ID: "b"})
			eventually(t, "the next spell is logged", func() bool { return strings.Count(mini.logs(), arrived) == 2 })
		})
	}
}

// Nothing was asked while this machine slept, so none of that counts.
func TestHowBehindAfterASleep(t *testing.T) {
	c, leto, mini := watched(t)
	leto.stateFails(hangUp)
	leto.send("leto", notify.Input{ID: "a"})
	eventually(t, "mini is behind", func() bool { return !mini.how().Behind.IsZero() })
	c.ahead.Add(int64(8 * time.Hour))
	c.checks(leto)
	if h := mini.how(); h.InStep || !h.Behind.Equal(c.now()) {
		t.Errorf("as it wakes it is %+v, want it behind since %v", h, c.now())
	}
}

// A core that was to be back by now is tried from when this machine wakes.
func TestHowAfterASleepPastTheGrace(t *testing.T) {
	c, leto, mini := watched(t)
	leto.stop(c, false)
	mini.wantHow("restarting", Restarting, "")
	c.ahead.Add(int64(8 * time.Hour))
	c.checks(leto)
	woke := c.now()
	if h := mini.wantHow("awake", NotAnswering, Unreachable); !h.Since.Equal(woke) {
		t.Errorf("as it wakes it is %+v, want it since %v", h, woke)
	}
	c.pass(2*time.Minute, leto)
	if h := mini.how(); !h.Since.Equal(woke) {
		t.Errorf("later it is %+v, want it since %v", h, woke)
	}
}

// What came after the time it is now says nothing of whether the other core calls.
func TestHowAfterTheClockWasSetBack(t *testing.T) {
	c, leto, mini := watched(t)
	leto.setBefore(hangUp)
	mini.wantHow("cut", OneWay, Unreachable)
	leto.close()
	c.ahead.Add(-int64(time.Hour))
	c.pass(2*time.Minute, leto) // a call that leto made before it died may come late
	if h := mini.how(); h.State != NotAnswering || h.Since.After(c.now()) {
		t.Errorf("once leto is dead and the clock went back it is %+v, want it not answering", h)
	}
}

// The other core's call may have this one make a round before its next check is
// due. That round sees the sleep too.
func TestHowBehindAfterASleepThatACallEnds(t *testing.T) {
	c, leto, mini := linkedCores(t, time.Hour)
	c.frozen.Store(time.Now().UnixNano())
	leto.stateFails(hangUp)
	leto.send("leto", notify.Input{ID: "a"})
	mini.s.wake(func(w *work) { w.ask = true })
	eventually(t, "mini is behind", func() bool { return !mini.how().Behind.IsZero() })
	c.ahead.Add(int64(8 * time.Hour))
	asked := leto.count("GET /state")
	mini.s.wake(func(w *work) { w.ask = true })
	eventually(t, "mini asks again", func() bool { return leto.count("GET /state") > asked })
	mini.idle(leto) // so that round has ended
	if h := mini.how(); !h.Behind.Equal(c.now()) {
		t.Errorf("as it wakes it is %+v, want it behind since %v", h, c.now())
	}
}

// The times are told from the clock on the wall: the monotonic one stops on some
// systems while the machine sleeps.
func TestHowGivesTimesOfTheWallClock(t *testing.T) {
	_, leto, mini := linkedCores(t, 5*time.Millisecond)
	check := func(when string) {
		t.Helper()
		h := mini.how()
		_, seen, _, err := mini.s.Other()
		if err != nil {
			t.Fatal(err)
		}
		for what, at := range map[string]time.Time{"Answered": h.Answered, "Called": h.Called, "Since": h.Since, "Behind": h.Behind, "last seen": seen} {
			if at != at.Round(0) {
				t.Errorf("%s: %s is %v", when, what, at)
			}
		}
	}
	check("just linked")
	eventually(t, "each has called", func() bool { h := mini.how(); return h.InStep && !h.Called.IsZero() })
	check("in step")
	leto.stateFails(hangUp)
	leto.send("leto", notify.Input{ID: "a"})
	eventually(t, "mini is behind", func() bool { return !mini.how().Behind.IsZero() })
	check("behind")
	leto.setBefore(hangUp)
	mini.wantHow("cut", OneWay, Unreachable)
	check("cut")
}

// Two cores that can't take what the other shares each try again at the next
// check, and not each time that the other calls: they would never rest.
func TestTwoThatAreBehindRest(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	for _, k := range []*testCore{leto, mini} {
		k.stateFails(func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusBadGateway)
			return true
		})
	}
	leto.pair("phone")
	mini.pair("tablet")
	eventually(t, "both are behind", func() bool { return leto.how().Lag == CutOff && mini.how().Lag == CutOff })
	calls := func() int { return leto.count("POST /hello") + mini.count("POST /hello") }
	eventually(t, "they rest", func() bool {
		before := calls()
		time.Sleep(100 * time.Millisecond)
		return calls() == before
	})
}

// Two cores that hear each other's calls, but neither of which gets an answer
// that it can use, call no more often for it: a call is no cause for another one
// without end.
func TestTwoWhoseAnswersAreLostRest(t *testing.T) {
	const checks = 8
	for what, answer := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"cut off": hangUp,
		"a proxy's 502": func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusBadGateway)
			return true
		},
		"a page of a proxy's": func(w http.ResponseWriter, _ *http.Request) bool {
			io.WriteString(w, "<h1>No.</h1>")
			return true
		},
	} {
		for _, news := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, news %v", what, news), func(t *testing.T) {
				// The test makes the checks, each time the clock has gone on.
				c, leto, mini := linkedCores(t, 30*time.Second)
				c.frozen.Store(time.Now().UnixNano())
				for _, k := range []*testCore{leto, mini} {
					k.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
						k.s.ServeHTTP(httptest.NewRecorder(), r)
						return answer(w, r)
					})
				}
				calls := func() int { return leto.count("POST /hello") + mini.count("POST /hello") }
				began := calls()
				if news {
					leto.pair("phone")
					mini.pair("tablet")
				}
				for i := range checks {
					c.ahead.Add(int64(syncEvery))
					for _, k := range []*testCore{leto, mini} {
						k.s.wake(func(w *work) { w.ask = true })
					}
					// Each makes its check, and is called back for one once. What is
					// new makes for a few more.
					most := 4*(i+1) + 6
					last, since := 0, time.Now()
					eventually(t, "they rest", func() bool {
						n := calls() - began
						if n > most {
							t.Fatalf("they called %d times in %d checks, want %d at most", n, i+1, most)
						}
						if n != last {
							last, since = n, time.Now()
						}
						return n >= 2*(i+1) && time.Since(since) > 100*time.Millisecond
					})
				}
				if h := mini.how(); h.State != OneWay {
					t.Errorf("mini has the link as %+v, want it %s", h, OneWay)
				}
			})
		}
	}
}

// A core that comes back is called at once each time, also while no call to it
// has been answered since it first went.
func TestHowOneThatComesBackAgainIsCalledAtOnce(t *testing.T) {
	c, leto, mini := linkedCores(t, 30*time.Second)
	c.frozen.Store(time.Now().UnixNano())
	leto.setBefore(hangUp)
	mini.s.wake(func(w *work) { w.ask = true })
	eventually(t, "mini's calls fail", func() bool { return mini.how().Reason == Unreachable })
	back := func(when string, comes func()) {
		t.Helper()
		asked, since := leto.count("POST /hello"), time.Now()
		eventually(t, "no earlier call is under way", func() bool {
			if n := leto.count("POST /hello"); n != asked {
				asked, since = n, time.Now()
			}
			return time.Since(since) > 50*time.Millisecond
		})
		comes()
		eventually(t, when+" leto is called", func() bool { return leto.count("POST /hello") > asked })
	}
	for range 3 {
		back("as it starts again", func() { leto.restart(c) })
	}
	for range 2 {
		back("as it can call again", func() {
			c.ahead.Add(int64(syncEvery))
			leto.s.wake(func(w *work) { w.ask = true })
		})
	}
	leto.setBefore(nil)
	leto.restart(c)
	mini.wantHow("once it answers", Answering, "")
}

// What a core couldn't give before it died it may give once it has started again,
// though it is the same.
func TestSyncAfterARestartWithTheSameDigest(t *testing.T) {
	c, leto, mini := linkedCores(t, time.Hour)
	leto.stateFails(hangUp)
	leto.pair("phone")
	eventually(t, "mini lacks what is new", func() bool { h := mini.how(); return h.State == Answering && h.Lag == CutOff })
	_, before, err := leto.s.state(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	leto.close()
	leto.setBefore(nil)
	leto.open(c, "leto")
	leto.start()
	eventually(t, "mini has it all", func() bool { return mini.how().InStep })
	if got := mini.peer().Digest; got != before {
		t.Errorf("leto has the digest %q since it started again, want %q as before", got, before)
	}
}

// That this core can't say what it shares is logged once until it can, whatever
// has it try.
func TestHowOwnStateIsLoggedOnce(t *testing.T) {
	for lag, err := range map[Lag]error{OwnState: errors.New("No."), OwnSize: report.Errorf(report.LinkTooMuch, "No.")} {
		for _, first := range []string{"a check", "a change"} {
			t.Run(string(lag)+" found by "+first, func(t *testing.T) {
				c, leto, mini := linkedCores(t, time.Hour)
				c.frozen.Store(time.Now().UnixNano())
				set := func(err error) {
					mini.mu.Lock()
					defer mini.mu.Unlock()
					mini.shared.pairedErr = err
				}
				check := func() {
					asked := leto.count("POST /hello")
					mini.s.wake(func(w *work) { w.ask = true })
					eventually(t, "mini makes a check", func() bool { return leto.count("POST /hello") > asked })
				}
				logged := func(want int) {
					t.Helper()
					if n := strings.Count(mini.logs(), "couldn't share notifications with the other core"); n != want {
						t.Fatalf("it is logged %d times, want %d:\n%s", n, want, mini.logs())
					}
				}
				set(err)
				if first == "a check" {
					check()
				}
				for range 3 {
					mini.idle(leto)
					logged(1)
					c.ahead.Add(int64(logAgain + time.Minute))
					check()
				}
				eventually(t, "the reason is known", func() bool { return mini.how().Lag == lag })
				logged(1)
				set(nil)
				check()
				eventually(t, "they are in step", func() bool { return mini.how().InStep })
				set(err)
				c.ahead.Add(int64(logAgain + time.Minute))
				mini.idle(leto)
				logged(2)
			})
		}
	}
}

// It is logged too while the other core is down, which says nothing of why.
func TestHowOwnStateIsLoggedWithoutTheOther(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.setBefore(hangUp)
	mini.mu.Lock()
	mini.shared.pairedErr = errors.New("No.")
	mini.mu.Unlock()
	mini.s.wake(func(w *work) { w.ask = true })
	eventually(t, "it is logged", func() bool {
		return strings.Count(mini.logs(), "couldn't share notifications with the other core") == 1
	})
	if h := mini.how(); h.Reason != Unreachable || h.Lag != "" {
		t.Errorf("mini has the link as %+v, want leto not to answer", h)
	}
}
