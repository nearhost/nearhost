package link

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

func (k *testCore) setOnPush(f func(ctx context.Context, id string) (notify.Outcome, bool)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.shared.onPush = f
}

// hangs is a push service that never answers.
func hangs(ctx context.Context, _ string) (notify.Outcome, bool) {
	<-ctx.Done()
	return notify.Retry, true
}

// cannotPush is a push service that can't be reached.
func cannotPush(context.Context, string) (notify.Outcome, bool) { return notify.Retry, true }

// die ends k at once, as far as the other core can tell: nothing leaves it or
// reaches it any more, and then its services stop where they are.
func (k *testCore) die(c *testCores) {
	c.cut.Store(true)
	k.close()
}

// comeBack starts k again over the files it left.
func (k *testCore) comeBack(c *testCores) {
	k.setOnPush(nil)
	k.open(c, k.self.Machine)
	c.cut.Store(false)
	k.start()
}

// sendAside is send for a sender whose core dies, so that it hears nothing.
func (k *testCore) sendAside(machine string, in notify.Input) {
	in.Title = "Title of " + in.ID
	go k.notes.Send(context.Background(), notify.Source{Kind: notify.FromMachine, Name: machine}, in)
}

// has reports whether k lists the record with id for this reason.
func (k *testCore) has(id string, reason notify.Reason) bool {
	n, ok := k.store.Get(id)
	return ok && n.Reason == reason
}

func allPushes(a, b *testCore) []string {
	out := append(a.pushed(), b.pushed()...)
	slices.Sort(out)
	return out
}

// eitherDies runs f with each of the two cores as the one that dies. Both call
// the sender's machine by name: build-mac on leto is mini on mini.
func eitherDies(t *testing.T, often time.Duration, f func(t *testing.T, c *testCores, first, second *testCore, names map[*testCore]string)) {
	for _, dies := range []string{"leto", "mini"} {
		t.Run(dies+" dies", func(t *testing.T) {
			c, leto, mini := linkedCores(t, often)
			leto.pair("phone")
			inStep(t, leto, mini)
			names := map[*testCore]string{leto: "build-mac", mini: "mini"}
			if dies == "leto" {
				f(t, c, leto, mini, names)
			} else {
				f(t, c, mini, leto, names)
			}
		})
	}
}

// A core takes an alert, copies it, and dies before it has pushed it. The
// sender tries the other core with the same ID.
func TestAdoptCoreDiesBeforePushing(t *testing.T) {
	eitherDies(t, time.Hour, func(t *testing.T, c *testCores, first, second *testCore, names map[*testCore]string) {
		first.setOnPush(hangs)
		first.sendAside(names[first], notify.Input{ID: "a"})
		eventually(t, "the other core has a copy", func() bool { return second.has("a", notify.ReasonPending) })
		first.die(c)
		if r := second.send(names[second], notify.Input{ID: "a"}); r != (notify.Result{ID: "a", Delivered: 1}) {
			t.Errorf("the retry = %+v, want it pushed", r)
		}
		if got := allPushes(first, second); !slices.Equal(got, []string{"phone a"}) {
			t.Errorf("the pushes are %v, want one", got)
		}
	})
}

// Nobody tries again. The other core pushes the alert once the first has missed
// two checks, and not before.
func TestAdoptAfterTwoMissedChecks(t *testing.T) {
	eitherDies(t, 20*time.Millisecond, func(t *testing.T, c *testCores, first, second *testCore, names map[*testCore]string) {
		first.setOnPush(hangs)
		first.sendAside(names[first], notify.Input{ID: "a"})
		eventually(t, "the other core has a copy", func() bool { return second.has("a", notify.ReasonPending) })
		missed := make(chan int64, 1)
		second.setOnPush(func(context.Context, string) (notify.Outcome, bool) {
			missed <- first.missed.Load()
			return 0, false
		})
		first.die(c)
		eventually(t, "the other core has pushed it", func() bool { return second.has("a", notify.ReasonDelivered) })
		if missed := <-missed; missed < 2 {
			t.Errorf("pushed after %d missed checks", missed)
		}
		checks := first.count("POST /hello")
		eventually(t, "two more checks are missed", func() bool { return first.count("POST /hello") > checks+2 })
		if got := allPushes(first, second); !slices.Equal(got, []string{"phone a"}) {
			t.Errorf("the pushes are %v, want one", got)
		}
	})
}

// refuse has k answer every link call with a 401 of this code, and call nobody
// itself any more. It returns how many checks were refused.
func (k *testCore) refuse(code report.Code) *atomic.Int64 {
	refused := new(atomic.Int64)
	k.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == Prefix+"/hello" {
			refused.Add(1)
		}
		report.WriteProblemStatus(w, report.Errorf(code, "No."), http.StatusUnauthorized, nil)
		return true
	})
	k.close()
	return refused
}

// A core that refuses this one, as it was reset or doesn't know the link any
// more, can't say what it pushed. So it is as good as dead, whatever turns the
// calls away: the link, or the gate of its API.
func TestAdoptFromACoreThatRefuses(t *testing.T) {
	for _, code := range []report.Code{report.LinkNotLinked, report.ProxyAPISignIn} {
		pending := func(t *testing.T, often time.Duration) (leto, mini *testCore) {
			t.Helper()
			_, leto, mini = linkedCores(t, often)
			leto.pair("phone")
			inStep(t, leto, mini)
			leto.setOnPush(hangs)
			leto.sendAside("build-mac", notify.Input{ID: "a"})
			eventually(t, "mini has a copy", func() bool { return mini.has("a", notify.ReasonPending) })
			return leto, mini
		}
		t.Run("two checks, "+string(code), func(t *testing.T) {
			leto, mini := pending(t, 20*time.Millisecond)
			var refused atomic.Pointer[atomic.Int64]
			at := make(chan int64, 1)
			mini.setOnPush(func(context.Context, string) (notify.Outcome, bool) {
				if n := refused.Load(); n != nil {
					at <- n.Load()
				} else {
					at <- 0
				}
				return 0, false
			})
			refused.Store(leto.refuse(code))
			eventually(t, "mini has pushed it", func() bool { return mini.has("a", notify.ReasonDelivered) })
			if n := <-at; n < 2 {
				t.Errorf("pushed after %d refused checks", n)
			}
			if got := allPushes(leto, mini); !slices.Equal(got, []string{"phone a"}) {
				t.Errorf("the pushes are %v, want one", got)
			}
			if mini.s.Relay() != nil {
				t.Error("leto is asked to push")
			}
		})
		t.Run("a retry, "+string(code), func(t *testing.T) {
			leto, mini := pending(t, time.Hour)
			leto.refuse(code)
			if r := mini.send("mini", notify.Input{ID: "a"}); r != (notify.Result{ID: "a", Delivered: 1}) {
				t.Errorf("the retry = %+v, want it pushed", r)
			}
			if got := allPushes(leto, mini); !slices.Equal(got, []string{"phone a"}) {
				t.Errorf("the pushes are %v, want one", got)
			}
		})
		t.Run("last seen, "+string(code), func(t *testing.T) {
			c, leto, mini := watched(t)
			leto.refuse(code)
			c.checks(leto)
			_, before, _, err := mini.s.Other()
			if err != nil || before.IsZero() {
				t.Fatalf("leto was last seen at %v, %v", before, err)
			}
			c.pass(2*time.Minute, leto)
			if _, seen, _, err := mini.s.Other(); err != nil || !seen.Equal(before) {
				t.Errorf("leto was last seen %v later, %v", seen.Sub(before), err)
			}
		})
	}
}

// A core that knows the link and says why it can't do what it is asked is there.
func TestAdoptLeavesACoreWithAnError(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	inStep(t, leto, mini)
	for code, want := range map[report.Code]bool{
		report.NotifyPushFile: true, report.ControlNoRoute: true, report.CoreNotRunning: true, report.LinkFile: false,
	} {
		leto.setBefore(func(w http.ResponseWriter, _ *http.Request) bool {
			report.WriteProblem(w, report.Errorf(code, "No."), nil)
			return true
		})
		if got := mini.s.Answers(t.Context()); got != want {
			t.Errorf("%s: Answers = %v", code, got)
		}
	}
}

// A core that is only slow, and misses a check now and then, keeps its alert.
func TestAdoptLeavesASlowCore(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	inStep(t, leto, mini)
	release := make(chan struct{})
	leto.setOnPush(func(ctx context.Context, _ string) (notify.Outcome, bool) {
		select {
		case <-release:
			return 0, false
		case <-ctx.Done():
			return notify.Retry, true
		}
	})
	leto.sendAside("build-mac", notify.Input{ID: "a"})
	eventually(t, "mini has a copy", func() bool { return mini.has("a", notify.ReasonPending) })
	// Only what leto answers says that it is there, and that every other time.
	mini.setBefore(func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) })
	odd := false
	leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == Prefix+"/hello" {
			if odd = !odd; odd {
				panic(http.ErrAbortHandler)
			}
		}
		return false
	})
	asked := leto.count("POST /hello")
	eventually(t, "mini has asked a few times", func() bool { return leto.count("POST /hello") > asked+8 })
	leto.setBefore(nil)
	if r := mini.send("mini", notify.Input{ID: "a"}); r != (notify.Result{ID: "a", Duplicate: true, Reason: notify.ReasonPending}) {
		t.Errorf("a retry = %+v, want it left to leto", r)
	}
	if got := mini.pushed(); len(got) != 0 {
		t.Errorf("mini pushed %v", got)
	}
	close(release)
	eventually(t, "mini hears that leto pushed it", func() bool { return mini.has("a", notify.ReasonDelivered) })
	if got := allPushes(leto, mini); !slices.Equal(got, []string{"phone a"}) {
		t.Errorf("the pushes are %v, want one", got)
	}
}

// A core dies once the push service has its push, before anyone knows. The
// other one may push it again, by the same ID, and no more than that.
func TestAdoptCoreDiesAfterPushing(t *testing.T) {
	eitherDies(t, 20*time.Millisecond, func(t *testing.T, c *testCores, first, second *testCore, names map[*testCore]string) {
		pushed := make(chan struct{})
		first.setOnPush(func(context.Context, string) (notify.Outcome, bool) {
			eventually(t, "the other core has a copy", func() bool { return second.has("a", notify.ReasonPending) })
			c.cut.Store(true) // and then the push is taken
			close(pushed)
			return 0, false
		})
		first.sendAside(names[first], notify.Input{ID: "a"})
		<-pushed
		eventually(t, "it is pushed", func() bool { return len(first.pushed()) == 1 })
		first.die(c)
		if r := second.send(names[second], notify.Input{ID: "a"}); r.ID != "a" || r.Delivered != 1 {
			t.Errorf("the retry = %+v", r)
		}
		checks := first.count("POST /hello")
		eventually(t, "more checks are missed", func() bool { return first.count("POST /hello") > checks+3 })
		if got := allPushes(first, second); !slices.Equal(got, []string{"phone a", "phone a"}) {
			t.Errorf("the pushes are %v, want two by one ID", got)
		}
	})
}

// The first core comes back: it knows that its alert was pushed, doesn't push
// it, and so tells of the recovery.
func TestAdoptedCoreComesBack(t *testing.T) {
	eitherDies(t, 20*time.Millisecond, func(t *testing.T, c *testCores, first, second *testCore, names map[*testCore]string) {
		first.setOnPush(hangs)
		first.sendAside(names[first], notify.Input{ID: "down", Key: "disk"})
		eventually(t, "the other core has a copy", func() bool { return second.has("down", notify.ReasonPending) })
		first.die(c)
		eventually(t, "the other core has pushed it", func() bool { return second.has("down", notify.ReasonDelivered) })
		first.comeBack(c)
		eventually(t, "its own record says so", func() bool { return first.has("down", notify.ReasonDelivered) })
		if r := first.send(names[first], notify.Input{ID: "up", Key: "disk", Priority: notify.Low}); r.Delivered != 1 {
			t.Errorf("the recovery = %+v, want it pushed", r)
		}
		inStep(t, first, second)
		if got := allPushes(first, second); !slices.Equal(got, []string{"phone down", "phone up"}) {
			t.Errorf("the pushes are %v", got)
		}
		for _, k := range []*testCore{first, second} {
			if got := k.ids(); !slices.Equal(got, []string{"up"}) {
				t.Errorf("%s lists %v", k.self.Machine, got)
			}
			if n := len(k.store.Owned("core-" + k.self.Machine)); (k == first) != (n == 2) {
				t.Errorf("%s has %d of its own", k.self.Machine, n)
			}
		}
	})
}

// One core can't reach the push service and the other can: one push, and the
// sender hears of it in time. The device may be of either.
func TestRelayThroughTheOtherCore(t *testing.T) {
	for what, push := range map[string]func(context.Context, string) (notify.Outcome, bool){"can't reach it": cannotPush, "no answer": hangs} {
		for _, of := range []string{"leto", "mini"} {
			t.Run(what+", a device of "+of, func(t *testing.T) {
				_, leto, mini := linkedCores(t, time.Hour)
				if of == "leto" {
					leto.pair("phone")
				} else if err := mini.s.Subscribe("phone", subAt(t, pushBase+"phone"), true); err != nil {
					t.Fatal(err)
				} else {
					mini.mu.Lock()
					mini.shared.paired = []string{"phone"}
					mini.mu.Unlock()
					mini.s.changed()
				}
				eventually(t, "both can push", func() bool { return leto.notes.CanPush() && mini.notes.CanPush() })
				leto.setOnPush(push)
				began := time.Now()
				if r := leto.send("leto", notify.Input{ID: "a"}); r != (notify.Result{ID: "a", Delivered: 1}) {
					t.Errorf("the result = %+v", r)
				}
				if took := time.Since(began); took > 10*time.Second {
					t.Errorf("the sender waited %v", took)
				}
				if got := allPushes(leto, mini); !slices.Equal(got, []string{"phone a"}) || len(leto.pushed()) != 0 {
					t.Errorf("leto pushed %v and mini %v, want mini's alone", leto.pushed(), mini.pushed())
				}
			})
		}
	}
}

func subAt(t *testing.T, endpoint string) notify.Subscription {
	t.Helper()
	sub := browserSub(t)
	sub.Endpoint = endpoint
	return sub
}

// The subscription has ended, which the other core finds out.
func TestRelayGone(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.setOnPush(cannotPush)
	mini.mu.Lock()
	mini.shared.ended = map[string]bool{pushBase + "phone": true}
	mini.mu.Unlock()
	if r := leto.send("leto", notify.Input{ID: "a"}); r.Reason != notify.ReasonPushFailed {
		t.Errorf("the result = %+v", r)
	}
	if d, err := leto.push.Device("phone"); err != nil || d.Sub != nil {
		t.Errorf("leto still has the subscription, %v", err)
	}
	eventually(t, "mini has it no more", func() bool { return !mini.notes.CanPush() })
}

// An older core has no such route, and one that is down answers nothing. The
// sender hears what it would without a link, as soon.
func TestRelayThatIsNone(t *testing.T) {
	for name, spoil := range map[string]func(c *testCores, mini *testCore){
		"an older core": func(_ *testCores, mini *testCore) {
			mini.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != Prefix+"/push" {
					return false
				}
				report.WriteProblem(w, report.Errorf(report.ControlNoRoute, "no such route"), nil)
				return true
			})
		},
		"a dead one": func(c *testCores, _ *testCore) { c.cut.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			c, leto, mini := linkedCores(t, time.Hour)
			leto.pair("phone")
			inStep(t, leto, mini)
			leto.setOnPush(cannotPush)
			spoil(c, mini)
			began := time.Now()
			if r := leto.send("leto", notify.Input{ID: "a"}); r != (notify.Result{ID: "a", Reason: notify.ReasonPending}) {
				t.Errorf("the result = %+v", r)
			}
			if took := time.Since(began); took > 3*time.Second {
				t.Errorf("the sender waited %v", took)
			}
			if logs := leto.logs(); strings.Contains(logs, "/push") || strings.Contains(logs, pushBase) {
				t.Errorf("leto logs %s", logs)
			}
		})
	}
}

// A core that is known to be down isn't asked to push, until it is heard from.
func TestRelayNotToADeadCore(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	if leto.s.Relay() == nil {
		t.Fatal("leto has nobody to ask")
	}
	c.cut.Store(true)
	eventually(t, "leto asks mini no more", func() bool { return leto.s.Relay() == nil })
	c.cut.Store(false)
	eventually(t, "leto asks mini again", func() bool { return leto.s.Relay() != nil })
	if _, err := mini.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	if leto.s.Relay() != nil || mini.s.Relay() != nil {
		t.Error("there is somebody to ask without a link")
	}
}

// What stands before a dead core may take anything with a 200. That is not the
// answer of the routes that give none, so nobody is there.
func TestRelayIsNotFooledByAProxy(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	eventually(t, "leto asks mini", func() bool { return leto.s.Relay() != nil })
	mini.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		_, _ = w.Write([]byte("{}"))
		return true
	})
	leto.send("leto", notify.Input{ID: "a"})
	eventually(t, "leto asks mini no more", func() bool { return leto.s.Relay() == nil })
	if h := leto.how(); h.State != NotAnswering || h.Reason != Refused {
		t.Errorf("leto has the link as %+v", h)
	}
	if told, err := leto.s.Unlink(); err != nil || told {
		t.Errorf("Unlink = %v, %v, want mini not told", told, err)
	}
}

// A core that can't make its own State still checks on the other one.
func TestRelayChecksWithoutAState(t *testing.T) {
	c, leto, _ := linkedCores(t, 20*time.Millisecond)
	leto.mu.Lock()
	leto.shared.pairedErr = errors.New("can't read the devices")
	leto.mu.Unlock()
	c.cut.Store(true)
	eventually(t, "leto asks mini no more", func() bool { return leto.s.Relay() == nil })
}

// A sender gives one ID to both cores.
func TestPeerOneIDSentToBoth(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.send("build-mac", notify.Input{ID: "linked"})
	eventually(t, "mini has it", func() bool { return mini.has("linked", notify.ReasonDelivered) })
	if r := mini.send("mini", notify.Input{ID: "linked"}); r != (notify.Result{ID: "linked", Duplicate: true, Delivered: 1}) {
		t.Errorf("the second = %+v", r)
	}
	if got := allPushes(leto, mini); !slices.Equal(got, []string{"phone linked"}) || len(mini.store.Owned("core-mini")) != 0 {
		t.Errorf("linked, the pushes are %v and mini's own %v", got, mini.store.Owned("core-mini"))
	}

	c.cut.Store(true)
	leto.send("build-mac", notify.Input{ID: "cut"})
	mini.send("mini", notify.Input{ID: "cut"})
	c.cut.Store(false)
	inStep(t, leto, mini)
	if got := allPushes(leto, mini); !slices.Equal(got, []string{"phone cut", "phone cut", "phone linked"}) {
		t.Errorf("cut off, the pushes are %v", got)
	}
	for _, k := range []*testCore{leto, mini} {
		if got := k.ids(); !slices.Equal(got, []string{"cut", "linked"}) || len(k.store.Owned("core-"+k.self.Machine)) == 0 {
			t.Errorf("%s lists %v", k.self.Machine, got)
		}
	}
}

// pushJSON is the body of /push for a record of core.
func pushJSON(t *testing.T, endpoint, core, id string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"endpoint": endpoint, "later": 1, "record": notify.Notification{
		ID: id, Title: "x", Priority: notify.Normal, Core: core, Created: time.Now(), Source: notify.Source{Kind: notify.FromMachine, Name: "mini"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPushRoute(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone", "revoked")
	leto.revoke("revoked")
	post := func(body string) (int, string) {
		t.Helper()
		return leto.call(mini, http.MethodPost, "/push", body)
	}
	for range 2 {
		if status, got := post(pushJSON(t, pushBase+"phone", "core-mini", "a")); status != http.StatusOK || strings.TrimSpace(got) != `{"outcome":"took"}` {
			t.Errorf("/push = %d %s", status, got)
		}
	}
	if status, _ := post(pushJSON(t, pushBase+"phone", "core-leto", "b")); status != http.StatusOK {
		t.Errorf("a record of leto's own = %d", status)
	}
	refusals := map[string]bool{}
	for _, endpoint := range []string{pushBase + "s3cret", pushBase + "revoked", "https://hera.example.dev/s3cret", "http://127.0.0.1:1/", ""} {
		status, got := post(pushJSON(t, endpoint, "core-mini", "c"))
		if status != http.StatusNotFound || !strings.Contains(got, string(report.LinkNoDevice)) || strings.Contains(got, "s3cret") {
			t.Errorf("an address that leto doesn't hold = %d %s", status, got)
		}
		refusals[got] = true
	}
	if len(refusals) != 1 {
		t.Errorf("the refusals are told apart: %v", refusals)
	}
	for what, body := range map[string]string{
		"another core's": pushJSON(t, pushBase+"phone", "core-hera", "d"),
		"no record":      `{"endpoint": "` + pushBase + `phone"}`,
		"no JSON":        "{",
		"over 64 KiB":    `{"later": "` + strings.Repeat("x", maxSmall) + `"}`,
	} {
		if status, got := post(body); status != http.StatusBadRequest {
			t.Errorf("%s = %d %s", what, status, got)
		}
	}
	if got := leto.pushed(); !slices.Equal(got, []string{"phone a", "phone b"}) || len(leto.ids()) != 0 {
		t.Errorf("leto pushed %v and lists %v", got, leto.ids())
	}
	// A failure is told by its kind alone.
	leto.setOnPush(cannotPush)
	if status, got := post(pushJSON(t, pushBase+"phone", "core-mini", "e")); status != http.StatusOK || strings.TrimSpace(got) != `{"outcome":"retry"}` {
		t.Errorf("when leto can't = %d %s", status, got)
	}
	if n := mini.count("POST /push"); n != 0 {
		t.Errorf("leto asked mini to push %d times", n)
	}
	for _, k := range []*testCore{leto, mini} {
		if strings.Contains(k.logs(), "push.apple.com") {
			t.Errorf("%s logs an address: %s", k.self.Machine, k.logs())
		}
	}
}

func TestSendRoute(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	send := func(machine, id string) (int, string) {
		t.Helper()
		return leto.call(mini, http.MethodPost, "/send", fmt.Sprintf(`{"machine": %q, "later": 1, "input": {"id": %q, "title": "x", "source": {"kind": "nearhost"}}}`, machine, id))
	}
	source := func(id string) notify.Source {
		n, _ := leto.store.Get(id)
		return n.Source
	}
	want := notify.Source{Kind: notify.FromMachine, Name: "build-mac"}
	status, got := send("mini", "a")
	var r notify.Result
	if err := json.Unmarshal([]byte(got), &r); err != nil || status != http.StatusOK || r != (notify.Result{ID: "a", Delivered: 1}) {
		t.Errorf("/send = %d %s, %v", status, got, err)
	}
	if s := source("a"); s != want {
		t.Errorf("its source is %+v, want %+v", s, want)
	}
	// A name that mini doesn't list, such as leto's for another machine, is mini.
	for i, name := range []string{"hera", "build-mac", "", "Nearhost"} {
		id := fmt.Sprint("b", i)
		if status, got := send(name, id); status != http.StatusOK {
			t.Errorf("as %q = %d %s", name, status, got)
		}
		if s := source(id); s != want {
			t.Errorf("as %q the source is %+v, want %+v", name, s, want)
		}
	}
	if status, got := leto.call(mini, http.MethodPost, "/send", `{"machine": "mini", "input": {"body": "x"}}`); status != http.StatusBadRequest || !strings.Contains(got, string(report.NotifyInvalid)) {
		t.Errorf("without a title = %d %s", status, got)
	}
	for what, body := range map[string]string{"no JSON": "{", "over 64 KiB": `{"later": "` + strings.Repeat("x", maxSmall) + `"}`} {
		if status, got := leto.call(mini, http.MethodPost, "/send", body); status != http.StatusBadRequest {
			t.Errorf("%s = %d %s", what, status, got)
		}
	}
	// It has the limits that a machine's sends have.
	for i := range 40 {
		if status, got = send("mini", fmt.Sprint("c", i)); status != http.StatusOK {
			break
		}
	}
	if status != http.StatusTooManyRequests || !strings.Contains(got, string(report.NotifyLimited)) {
		t.Errorf("after many = %d %s", status, got)
	}
}

// A machine whose core has stopped sends with the link that core left.
func TestClientSend(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	c, err := NewClient(mini.peer())
	if err != nil {
		t.Fatal(err)
	}
	for _, duplicate := range []bool{false, true} {
		r, err := c.Send(t.Context(), "mini", notify.Input{ID: "a", Title: strings.Repeat("<", 200), Body: strings.Repeat("\u2028", 4000), Link: "/" + strings.Repeat("&", 2047)})
		if err != nil || r != (notify.Result{ID: "a", Duplicate: duplicate, Delivered: 1}) {
			t.Errorf("Send = %+v, %v", r, err)
		}
	}
	if got := leto.list(); len(got) != 1 || !strings.HasPrefix(got[0], "a from build-mac") {
		t.Errorf("leto lists %v", got)
	}
	_, err = c.Send(t.Context(), "mini", notify.Input{})
	wantCode(t, err, report.NotifyInvalid)
}

// What a dead core's machine sends through the link is no sign that the core is
// alive.
func TestAdoptThoughItsMachineSends(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	inStep(t, leto, mini)
	mini.setOnPush(hangs)
	mini.sendAside("mini", notify.Input{ID: "a"})
	eventually(t, "leto has a copy", func() bool { return leto.has("a", notify.ReasonPending) })
	token := mini.peer().Token
	mini.die(c)
	i := 0
	eventually(t, "leto has pushed mini's alert", func() bool {
		i++
		body, _ := json.Marshal(map[string]any{"machine": "mini", "input": notify.Input{ID: fmt.Sprint("n", i), Title: "x", App: fmt.Sprint(i)}})
		leto.direct(http.MethodPost, "/send", string(body), token)
		return leto.has("a", notify.ReasonDelivered)
	})
}

// Nothing is asked and nobody is there without a link.
func TestRelayWithoutALink(t *testing.T) {
	c := newCores(t)
	leto := c.add("leto", "acme")
	leto.pair("phone")
	leto.start()
	if leto.s.Relay() != nil {
		t.Error("there is somebody to ask")
	}
	leto.setOnPush(cannotPush)
	if r := leto.send("leto", notify.Input{ID: "a"}); r.Reason != notify.ReasonPending {
		t.Errorf("the result = %+v", r)
	}
}

// direct gives the link's handler of k a request past its page host, and so past
// a cut, and returns the status of the answer.
func (k *testCore) direct(method, route, body, token string) int {
	r := httptest.NewRequest(method, Prefix+route, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	k.s.ServeHTTP(w, r)
	return w.Code
}
