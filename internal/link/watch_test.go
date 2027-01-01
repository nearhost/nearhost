package link

import (
	"crypto/rand"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// watched are two linked cores that check each other all the time, by a clock
// that only the test moves.
func watched(t *testing.T) (c *testCores, leto, mini *testCore) {
	t.Helper()
	c, leto, mini = linkedCores(t, 5*time.Millisecond)
	c.frozen.Store(time.Now().UnixNano())
	// From here on each has heard from the other at that time.
	c.checks(leto)
	c.checks(mini)
	return c, leto, mini
}

// checks waits until the core that watches k has made a whole check of it since.
// Of three calls one was made for the check before the last.
func (c *testCores) checks(k *testCore) {
	c.t.Helper()
	asked := k.count("POST /hello")
	eventually(c.t, k.self.Machine+" is checked", func() bool { return k.count("POST /hello") >= asked+3 })
}

// pass moves the clock by d, in steps that no core takes for a sleep, with a
// check of k after each. What k answered before is dealt with first.
func (c *testCores) pass(d time.Duration, k *testCore) {
	c.t.Helper()
	c.checks(k)
	for d > 0 {
		step := min(d, time.Minute)
		d -= step
		c.ahead.Add(int64(step))
		c.checks(k)
	}
}

// stop ends k as its core does when it is asked to, and then nothing reaches it.
func (k *testCore) stop(c *testCores, forGood bool) {
	k.close()
	k.s.Leave(forGood)
	c.cut.Store(true)
}

// told is what k has told its user of other cores, oldest first.
func (k *testCore) told() []string {
	k.t.Helper()
	// What was sent before this is in the history once this is.
	last := rand.Text()
	k.notes.SendOwn(notify.Notification{ID: last, Event: notify.EventDevices, Title: "the last one"})
	eventually(k.t, "what was sent is listed", func() bool { _, ok := k.store.Get(last); return ok })
	var out []string
	for _, n := range k.store.Owned("core-" + k.self.Machine) {
		if n.Source.Kind == notify.FromNearhost && n.Event == notify.EventProblems {
			out = append(out, string(n.Priority)+" "+n.Title+" "+n.Key)
		}
	}
	slices.Reverse(out)
	return out
}

func (k *testCore) wantTold(when string, want ...string) {
	k.t.Helper()
	if got := k.told(); !slices.Equal(got, want) {
		k.t.Errorf("%s: %s told %q, want %q", when, k.self.Machine, got, want)
	}
}

// watch is what k keeps of how the other core went.
func (k *testCore) watch() Watch {
	k.t.Helper()
	return k.peer().Watch
}

const (
	miniLost = "high mini can't reach leto link:core-leto"
	miniBack = "low mini can reach leto again link:core-leto"
)

func TestWatchTellsOnceEachWay(t *testing.T) {
	c, leto, mini := watched(t)
	leto.pair("phone")
	inStep(t, leto, mini)
	since := c.now().Local().Format("15:04 MST")
	leto.die(c)
	c.pass(3*time.Minute-time.Second, leto)
	mini.wantTold("after 2:59")
	c.pass(time.Second, leto)
	mini.wantTold("after 3:00", miniLost)
	c.pass(time.Hour, leto)
	mini.wantTold("after an hour", miniLost)
	n, ok := mini.store.Latest(notify.Source{Kind: notify.FromNearhost, Name: "mini"}, "", "link:core-leto")
	if want := "It hasn't answered since " + since + ". Alerts sent to leto may not arrive until it is back."; !ok || n.Body != want {
		t.Errorf("the body is %q, want %q", n.Body, want)
	}
	leto.comeBack(c)
	eventually(t, "mini tells that leto is back", func() bool { return !mini.watch().Told })
	c.pass(10*time.Minute, leto)
	mini.wantTold("once it is back", miniLost, miniBack)
	eventually(t, "both are pushed", func() bool { return len(mini.pushed()) >= 2 })
	leto.wantTold("the one that died")
}

func TestWatchLeavingForARestart(t *testing.T) {
	t.Run("back in time", func(t *testing.T) {
		c, leto, mini := watched(t)
		leto.stop(c, false)
		c.pass(9*time.Minute, leto)
		leto.comeBack(c)
		eventually(t, "mini knows that leto is back", func() bool { return mini.watch() == Watch{} })
		c.pass(10*time.Minute, leto)
		mini.wantTold("after a restart")
		// The grace was for that one.
		leto.die(c)
		c.pass(3*time.Minute, leto)
		mini.wantTold("killed after it", miniLost)
	})
	t.Run("not back", func(t *testing.T) {
		c, leto, mini := watched(t)
		leto.stop(c, false)
		c.pass(10*time.Minute-time.Second, leto)
		mini.wantTold("after 9:59")
		c.pass(time.Second, leto)
		mini.wantTold("after 10:00", miniLost)
		leto.comeBack(c)
		eventually(t, "mini tells that leto is back", func() bool { return mini.watch() == Watch{} })
		mini.wantTold("once it is back", miniLost, miniBack)
	})
}

func TestWatchLeavingForGood(t *testing.T) {
	c, leto, mini := watched(t)
	leto.stop(c, true)
	c.pass(time.Hour, leto)
	mini.wantTold("an hour after it was stopped")
	leto.comeBack(c)
	eventually(t, "mini knows that leto is back", func() bool { return mini.watch() == Watch{} })
	leto.die(c)
	c.pass(3*time.Minute-time.Second, leto)
	mini.wantTold("started, and killed 2:59 ago")
	c.pass(time.Second, leto)
	mini.wantTold("started, then killed", miniLost)
}

// What the core that leaves called before may come in after its leave. Only
// another run of it has come back, and a command line on its machine is none.
func TestWatchLeavingOutlastsLateCalls(t *testing.T) {
	c, leto, mini := watched(t)
	token := leto.peer().Token
	leto.stop(c, true)
	c.cut.Store(false)
	// leto is closed but answers yet, as one that stops may: that is no return.
	c.checks(leto)
	left := mini.watch()
	if left.Left.IsZero() || !left.ForGood || left.Run == "" {
		t.Fatalf("mini keeps %+v", left)
	}
	call := func(route, body, run string) int {
		t.Helper()
		method, path, _ := strings.Cut(route, " ")
		r, err := http.NewRequest(method, mini.url+Prefix+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+token)
		if run != "" {
			r.Header.Set(runHeader, run)
		}
		resp, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: insecureTLS(), DisableKeepAlives: true}}).Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	call("POST /hello", "{}", left.Run)
	if code := call("POST /send", `{"machine":"leto","input":{"title":"From its command line"}}`, ""); code != http.StatusOK {
		t.Errorf("POST /send = %d", code)
	}
	if got := mini.watch(); !got.Left.Equal(left.Left) || !got.ForGood {
		t.Errorf("after late calls mini keeps %+v", got)
	}
	if code := call("POST /leaving", "no JSON", "another"); code != http.StatusBadRequest {
		t.Errorf("POST /leaving without JSON = %d", code)
	}
	if code := call("POST /leaving", `{"forGood":false,"why":"unknown"}`, "another"); code != http.StatusNoContent {
		t.Errorf("POST /leaving = %d", code)
	}
	if got := mini.watch(); got.ForGood || got.Run != "another" {
		t.Errorf("after another leave mini keeps %+v", got)
	}
	call("GET /state", "", "a third")
	if got := mini.watch(); got != (Watch{}) {
		t.Errorf("after a call of another run mini keeps %+v", got)
	}
}

// The machine that watches slept: nothing says how long the other was tried.
func TestWatchAfterASleep(t *testing.T) {
	c, leto, mini := watched(t)
	leto.die(c)
	c.pass(2*time.Minute, leto)
	c.ahead.Add(int64(time.Hour))
	c.checks(leto)
	mini.wantTold("as it wakes")
	c.pass(3*time.Minute-time.Second, leto)
	mini.wantTold("2:59 later")
	c.pass(time.Second, leto)
	mini.wantTold("3:00 later", miniLost)
}

// It slept while it waited for an answer.
func TestWatchAfterASleepDuringACheck(t *testing.T) {
	c, leto, mini := watched(t)
	leto.close()
	slept := false
	leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == Prefix+"/hello" && !slept {
			slept = true
			c.ahead.Add(int64(time.Hour))
		}
		panic(http.ErrAbortHandler)
	})
	c.checks(leto)
	mini.wantTold("as it wakes")
	c.pass(3*time.Minute-time.Second, leto)
	mini.wantTold("2:59 later")
	c.pass(time.Second, leto)
	mini.wantTold("3:00 later", miniLost)
}

// The watching core restarts, and knows what it told and what it was told.
func TestWatchOutlivesARestart(t *testing.T) {
	restart := func(c *testCores, k *testCore) {
		k.close()
		k.open(c, k.self.Machine)
		k.start()
	}
	t.Run("told", func(t *testing.T) {
		c, leto, mini := watched(t)
		leto.die(c)
		c.pass(3*time.Minute, leto)
		mini.wantTold("before", miniLost)
		restart(c, mini)
		c.pass(10*time.Minute, leto)
		mini.wantTold("after its restart", miniLost)
		leto.comeBack(c)
		eventually(t, "mini tells that leto is back", func() bool { return !mini.watch().Told })
		mini.wantTold("once it is back", miniLost, miniBack)
	})
	t.Run("left for good", func(t *testing.T) {
		c, leto, mini := watched(t)
		leto.stop(c, true)
		restart(c, mini)
		c.pass(time.Hour, leto)
		mini.wantTold("after an hour")
	})
	t.Run("in a grace", func(t *testing.T) {
		c, leto, mini := watched(t)
		leto.stop(c, false)
		c.pass(5*time.Minute, leto)
		restart(c, mini)
		c.pass(5*time.Minute-time.Second, leto)
		mini.wantTold("after 9:59")
		c.pass(time.Second, leto)
		mini.wantTold("after 10:00", miniLost)
	})
}

func TestWatchOff(t *testing.T) {
	c, leto, mini := watched(t)
	set := func(on bool) {
		t.Helper()
		if err := mini.s.SetWatch(on); err != nil {
			t.Fatal(err)
		}
	}
	set(false)
	if !mini.peer().Unwatched || leto.peer().Unwatched {
		t.Error("it is not kept, or on both")
	}
	leto.die(c)
	c.pass(10*time.Minute, leto)
	leto.comeBack(c)
	leto.send("leto", notify.Input{ID: "a"})
	eventually(t, "they share yet", func() bool { _, ok := mini.store.Get("a"); return ok })
	mini.wantTold("while it is off")

	leto.die(c)
	c.pass(10*time.Minute, leto)
	set(true)
	c.pass(3*time.Minute-time.Second, leto)
	mini.wantTold("on for 2:59")
	c.pass(time.Second, leto)
	mini.wantTold("on for 3:00", miniLost)
	set(true) // as it was
	set(false)
	leto.comeBack(c)
	c.checks(leto)
	set(true)
	c.pass(10*time.Minute, leto)
	mini.wantTold("turned off while it was open", miniLost)
}

func TestWatchNeedsALink(t *testing.T) {
	c := newCores(t)
	leto := c.add("leto", "ca")
	leto.start()
	wantCode(t, leto.s.SetWatch(false), report.LinkNone)
	leto.s.Leave(true) // nobody to tell
	if _, err := os.Stat(leto.linkPath); err == nil {
		t.Error("link.json was made")
	}
}

func TestWatchEndsWithTheLink(t *testing.T) {
	c, leto, mini := watched(t)
	leto.die(c)
	c.pass(3*time.Minute, leto)
	mini.wantTold("before", miniLost)
	if _, err := mini.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	c.ahead.Add(int64(time.Hour))
	mini.wantTold("unlinked", miniLost)
	// A later link knows nothing of this.
	c.cut.Store(false)
	leto.open(c, "leto")
	leto.start()
	if _, err := leto.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	c.checks(leto)
	mini.wantTold("linked again", miniLost)
	if got := mini.watch(); got != (Watch{}) {
		t.Errorf("mini keeps %+v", got)
	}
}

// answers has k answer every link call with a problem, as if by its core.
func (k *testCore) answers(m *report.Message) {
	k.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		report.WriteProblem(w, m, nil)
		return true
	})
}

func TestWatchWhatAnswers(t *testing.T) {
	t.Run("it has no such link", func(t *testing.T) {
		c, leto, mini := watched(t)
		leto.close() // and so calls no more
		leto.answers(notLinked().(*report.Message))
		c.pass(10*time.Minute, leto)
		mini.wantTold("while it says so")
		if !mini.s.Disowned() {
			t.Error("nothing says that leto isn't linked any more")
		}
		// That it then dies is told all the same.
		c.cut.Store(true)
		c.pass(3*time.Minute, leto)
		mini.wantTold("once it is down", miniLost)
		leto.setBefore(nil)
		leto.comeBack(c)
		eventually(t, "it is linked after all", func() bool { return !mini.s.Disowned() && !mini.watch().Told })
	})
	for what, before := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"a proxy before it": func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusBadGateway)
			return true
		},
		"a 401 that is not Nearhost's": func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusUnauthorized)
			return true
		},
		"another core": func(w http.ResponseWriter, _ *http.Request) bool {
			json.NewEncoder(w).Encode(helloAnswer{Core: "core-hera"})
			return true
		},
	} {
		t.Run(what, func(t *testing.T) {
			c, leto, mini := watched(t)
			leto.close()
			leto.setBefore(before)
			c.pass(3*time.Minute, leto)
			mini.wantTold("with "+what, miniLost)
		})
	}
	t.Run("another certificate", func(t *testing.T) {
		c, leto, mini := watched(t)
		leto.close()
		p := mini.peer()
		p.RootPEM = newTestRoot(t).pem
		mini.close()
		if err := OpenFile(mini.linkPath).Save(p); err != nil {
			t.Fatal(err)
		}
		mini.open(c, "mini")
		mini.start()
		// No call comes through, so the checks are told by when they were made.
		c.frozen.Store(0)
		for range 4 {
			mini.looks(3)
			c.ahead.Add(int64(time.Minute))
		}
		eventually(t, "mini tells it", func() bool { return mini.watch().Told })
		mini.wantTold("with another certificate", miniLost)
	})
}

// looks waits until k has looked at its clock, which runs, n times more.
func (k *testCore) looks(n int) {
	k.t.Helper()
	looked := func() time.Time {
		k.s.mu.Lock()
		defer k.s.mu.Unlock()
		return k.s.looked
	}
	for range n {
		was := looked()
		eventually(k.t, k.self.Machine+" looks", func() bool { return looked().After(was) })
	}
}

// leto can call mini, though not the other way: it is alive.
func TestWatchHearsOneThatItCannotReach(t *testing.T) {
	c, leto, mini := watched(t)
	leto.setBefore(func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) })
	for range 10 {
		c.ahead.Add(int64(time.Minute))
		c.checks(mini)
		c.checks(leto)
	}
	mini.wantTold("while it is called")
	leto.close()
	c.pass(3*time.Minute, leto)
	mini.wantTold("once it isn't", miniLost)
}

func TestLeavingHoldsNothingUp(t *testing.T) {
	_, leto, mini := watched(t)
	release := make(chan struct{})
	defer close(release)
	mini.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		<-release
		return true
	})
	leto.close()
	began := time.Now()
	leto.s.Leave(true)
	if took := time.Since(began); took < leaveWithin || took > leaveWithin+2*time.Second {
		t.Errorf("leaving took %v, want %v", took, leaveWithin)
	}
}

// A core too old for the route is told in vain, and that is all.
func TestLeavingToAnOlderCore(t *testing.T) {
	_, leto, mini := watched(t)
	mini.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/leaving" {
			return false
		}
		report.WriteProblem(w, report.Errorf(report.ControlNoRoute, "no such route: %s", r.URL.Path), nil)
		return true
	})
	logs := leto.logs()
	leto.close()
	leto.s.Leave(true)
	if n := mini.count("POST /leaving"); n != 1 || leto.logs() != logs {
		t.Errorf("mini was told %d times, and leto logged %s", n, leto.logs())
	}
}

// link.json is written when what is kept changes, and then keeps all the rest.
func TestWatchKeepsTheFile(t *testing.T) {
	c, leto, mini := watched(t)
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(mini.linkPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	inStep(t, leto, mini)
	info, err := os.Stat(mini.linkPath)
	if err != nil {
		t.Fatal(err)
	}
	if text := read(); strings.Contains(text, "watch") {
		t.Errorf("link.json of a link that nothing happened to: %s", text)
	}
	c.pass(5*time.Minute, leto)
	if now, err := os.Stat(mini.linkPath); err != nil || !now.ModTime().Equal(info.ModTime()) {
		t.Errorf("it was written again: %v", err)
	}
	// A State that is asked for while the watch is turned off, and applied after.
	turned := make(chan error, 1)
	leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == Prefix+"/state" && len(turned) == 0 {
			turned <- mini.s.SetWatch(false)
		}
		return false
	})
	before := mini.peer().Digest
	leto.send("leto", notify.Input{ID: "a"})
	eventually(t, "a new State is applied", func() bool { return len(turned) == 1 && mini.peer().Digest != before })
	if err := <-turned; err != nil {
		t.Fatal(err)
	}
	if !mini.peer().Unwatched {
		t.Error("the State undid what was set meanwhile")
	}
}

// What can't be saved holds for the run, and is saved once it can be.
func TestWatchThatIsNotSaved(t *testing.T) {
	c, leto, mini := watched(t)
	leto.die(c)
	c.pass(2*time.Minute, leto)
	setWrite := func(write func(string, []byte) error) {
		f := mini.s.o.File
		f.mu.Lock()
		defer f.mu.Unlock()
		f.write = write
	}
	setWrite(func(string, []byte) error { return os.ErrPermission })
	c.pass(5*time.Minute, leto)
	mini.wantTold("unsaved", miniLost)
	if mini.watch().Told {
		t.Fatal("it was saved")
	}
	setWrite(config.WritePrivate)
	eventually(t, "it is saved", func() bool { return mini.watch().Told })
}
