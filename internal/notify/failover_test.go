package notify

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// fakeLinked is the other core. It is down unless answers is set, and then a
// call to it lasts as long as it may. relay is nil while it isn't to be asked.
type fakeLinked struct {
	mu      sync.Mutex
	answers bool
	asked   int
	none    bool // there is no other core
	relay   func(context.Context, Subscription, Notification) (Outcome, error)
}

func (f *fakeLinked) Answers(ctx context.Context) bool {
	f.mu.Lock()
	f.asked++
	answers := f.answers
	f.mu.Unlock()
	if !answers {
		<-ctx.Done()
	}
	return answers
}

func (f *fakeLinked) Linked() bool { return !f.none }

func (f *fakeLinked) Relay() func(context.Context, Subscription, Notification) (Outcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.relay
}

// linkTo gives w another core.
func (w *world) linkTo(f *fakeLinked) *fakeLinked {
	w.SetLinked(f)
	return f
}

// pendingCopy is a record that the other core made now and has yet to push.
func pendingCopy(id string) Notification {
	n := theirs(id, time.Now())
	n.Reason = ReasonPending
	return n
}

// wantTold checks to how many devices each of the other core's records went
// from here, as that core is told.
func (w *world) wantTold(want map[string]int) {
	w.t.Helper()
	if _, pushed := w.store.ReadAndPushed(); !maps.Equal(pushed, want) {
		w.t.Errorf("the other core is told of %v, want %v", pushed, want)
	}
}

// The sender tries the other core again with the same ID, after its own died.
func TestAdoptOnASendersRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		f := w.linkTo(&fakeLinked{})
		w.fromPeer(pendingCopy("a"))
		began := time.Now()
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
		if took := time.Since(began); took != 2*time.Second {
			t.Errorf("the other core had %v to answer, want 2s", took)
		}
		w.wantPushes("phone a")
		w.wantRecord("a", 1, ReasonDelivered)
		w.wantTold(map[string]int{"a": 1})
		w.wantPublished("a 0 pending", "a 1 ")
		// It is known by now, and nobody is asked.
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Delivered: 1})
		w.Adopt("a")
		synctest.Wait()
		w.wantPushes("phone a")
		if f.asked != 1 {
			t.Errorf("the other core was asked %d times", f.asked)
		}
		if got := w.store.Owned("core-1"); len(got) != 0 {
			t.Errorf("this core took it for its own: %v", got)
		}
	})
}

// left is the devices that id, this core's own, is told to be left for, and
// false while that isn't known.
func (w *world) left(id string) ([]string, bool) {
	w.t.Helper()
	for _, n := range w.store.Shared("core-1") {
		if n.ID == id {
			return n.Left, n.Left != nil
		}
	}
	w.t.Fatalf("%s is not among this core's own", id)
	return nil, false
}

// An alert sent while the devices can't be read stays pending, so that the other
// core takes it over if this one dies, and goes out once they can be.
func TestDevicesThatCannotBeReadForAWhile(t *testing.T) {
	for name, send := range map[string]func(w *world){
		"a sender's":      func(w *world) { w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPending}) },
		"Nearhost's own":  func(w *world) { w.SendOwn(Notification{ID: "a", Title: "x"}) },
		"posted, no wait": func(w *world) { _, err := w.Post(leto, Input{ID: "a", Title: "x"}); must(w.t, err) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.linkTo(&fakeLinked{})
				w.setPaired(errors.New("can't be read"))
				send(w)
				synctest.Wait()
				w.wantRecord("a", 0, ReasonPending)
				if left, known := w.left("a"); known {
					t.Errorf("it is left for %v, want that not known", left)
				}
				w.setPaired(nil, "phone")
				time.Sleep(time.Hour)
				w.wantPushes("phone a")
				w.wantRecord("a", 1, ReasonDelivered)
				w.wantPublished("a 0 pending", "a 1 ")
			})
		})
	}
}

// When this core's own devices can't be read for longer, those of the other core
// get the alert all the same, and once.
func TestDevicesThatCannotBeReadAtAll(t *testing.T) {
	start := func(t *testing.T, peers ...string) *world {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		key, err := w.push.PublicKey()
		must(t, err)
		must(t, w.push.SetPeer(subs(t, key, peers...), "digest"))
		w.setPaired(errors.New("can't be read"))
		return w
	}
	t.Run("the other core has one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := start(t, "tablet")
			tries := 0
			w.pusher.answer = func(context.Context, string, int) (Outcome, error) {
				if tries++; tries == 1 { // so that it is looked up again
					return Retry, errors.New("busy")
				}
				return Took, nil
			}
			w.send(Input{ID: "a"})
			time.Sleep(time.Minute)
			synctest.Wait()
			w.wantPushes("tablet a", "tablet a")
			w.wantRecord("a", 1, ReasonDelivered)
			time.Sleep(time.Hour)
			w.wantPushes("tablet a", "tablet a")
		})
	})
	t.Run("nobody has", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := start(t)
			w.send(Input{ID: "a"})
			time.Sleep(9 * time.Minute)
			w.wantRecord("a", 0, ReasonPending)
			time.Sleep(time.Hour)
			synctest.Wait()
			w.wantPushes()
			w.wantRecord("a", 0, ReasonPushFailed)
			if n := w.underWay(); n != 0 {
				t.Errorf("%d deliveries are under way", n)
			}
		})
	})
	t.Run("without a link", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.setPaired(errors.New("can't be read"))
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPushFailed})
			w.wantPublished("a 0 push-failed")
		})
	})
}

// The other core is slow, and answers when it is asked.
func TestRetryLeavesACoreThatAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{answers: true})
		w.fromPeer(pendingCopy("a"))
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Reason: ReasonPending})
		w.wantPushes()
	})
}

// The same ID from another sender is another alert, whatever became of the
// first.
func TestRetryOfAnotherSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		f := w.linkTo(&fakeLinked{})
		w.fromPeer(pendingCopy("a"))
		r := w.sendFrom(mini, Input{ID: "a"})
		w.wantResult(r, Result{ID: r.ID, Delivered: 1})
		if r.ID == "a" || f.asked != 0 {
			t.Errorf("the result is %+v, and the other core was asked %d times", r, f.asked)
		}
		w.wantPushes("phone " + r.ID)
		w.wantTold(nil)
	})
}

// A sender that hangs up while the other core is asked says nothing of that
// core.
func TestRetryGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.fromPeer(pendingCopy("a"))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := w.Send(ctx, leto, Input{ID: "a", Title: "x"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v", err)
		}
		synctest.Wait()
		w.wantPushes()
	})
}

func TestAdopt(t *testing.T) {
	keyed := func(n Notification) Notification { n.Key = "disk"; return n }
	for name, tc := range map[string]struct {
		set  func(w *world) // before Adopt("a")
		want []string
	}{
		"pending":     {func(w *world) { w.fromPeer(pendingCopy("a")) }, []string{"phone a"}},
		"not there":   {func(w *world) {}, nil},
		"delivered":   {func(w *world) { n := theirs("a", time.Now()); n.Delivered = 1; w.fromPeer(n) }, nil},
		"failed":      {func(w *world) { n := theirs("a", time.Now()); n.Reason = ReasonPushFailed; w.fromPeer(n) }, nil},
		"ten minutes": {func(w *world) { w.fromPeer(pendingCopy("a")); time.Sleep(10 * time.Minute) }, []string{"phone a"}},
		"older":       {func(w *world) { w.fromPeer(pendingCopy("a")); time.Sleep(10*time.Minute + time.Second) }, nil},
		"one's own":   {func(w *world) { must(w.t, w.store.Add(Notification{ID: "a", Core: "core-1", Reason: ReasonPending})) }, nil},
		"adopted":     {func(w *world) { w.fromPeer(pendingCopy("a")); w.Adopt("a") }, []string{"phone a"}},
		"replaced": {func(w *world) {
			w.fromPeer(keyed(pendingCopy("a")))
			time.Sleep(time.Second)
			w.send(Input{ID: "b", Key: "disk"})
		}, []string{"phone b"}},
		"replaces": {func(w *world) {
			w.send(Input{ID: "b", Key: "disk"})
			time.Sleep(time.Second)
			w.fromPeer(keyed(pendingCopy("a")))
		}, []string{"phone a", "phone b"}},
		"sent to both":  {func(w *world) { w.send(Input{ID: "a"}); w.fromPeer(pendingCopy("a")) }, []string{"phone a"}},
		"of two alerts": {func(w *world) { w.sendFrom(mini, Input{ID: "a"}); w.fromPeer(pendingCopy("a")) }, []string{"phone a", "phone a"}},
		"expired":       {func(w *world) { n := pendingCopy("a"); n.Expires = time.Now(); w.fromPeer(n) }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.linkTo(&fakeLinked{})
				tc.set(w)
				w.Adopt("a")
				synctest.Wait()
				w.wantPushes(tc.want...)
				if w.underWay() != 0 {
					t.Error("a delivery is left")
				}
			})
		})
	}
}

// It goes to the devices of both cores, but for those that muted its sender.
func TestAdoptedGoesToEveryDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "muted")
		key, err := w.push.PublicKey()
		must(t, err)
		devices := subs(t, key, "tablet", "quiet")
		mute := Settings{Muted: []Mute{{Source: leto, All: true}}}
		quiet := devices["quiet"]
		quiet.Settings = mute
		devices["quiet"] = quiet
		must(t, w.push.SetPeer(devices, "digest"))
		must(t, w.push.SetSettings("muted", mute))
		w.SetVisible("phone", true) // its app shows no banner for the other core's
		w.fromPeer(pendingCopy("a"), pendingCopy("b"))
		w.AdoptPending()
		synctest.Wait()
		w.wantPushes("phone a", "phone b", "tablet a", "tablet b")
		w.wantTold(map[string]int{"a": 2, "b": 2})
	})
}

// However many try at once, it is adopted once, and all hear the same.
func TestAdoptedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = taking(time.Second)
		w.fromPeer(pendingCopy("a"))
		var mu sync.Mutex
		var wg sync.WaitGroup
		firsts := 0
		for range 10 {
			wg.Go(func() {
				r, err := w.Send(t.Context(), leto, Input{ID: "a", Title: "x"})
				if err != nil || r.Delivered != 1 {
					t.Errorf("result = %+v, %v", r, err)
				}
				mu.Lock()
				defer mu.Unlock()
				if !r.Duplicate {
					firsts++
				}
			})
			wg.Go(func() { time.Sleep(2 * time.Second); w.AdoptPending() })
		}
		wg.Wait()
		w.wantPushes("phone a")
		if firsts > 1 {
			t.Errorf("%d were told that it was sent for them", firsts)
		}
	})
}

// pendingCopyAt is the copy that w has of id, as the other core gives it.
func pendingCopyAt(w *world, id string) Notification {
	n, _ := w.store.Get(id)
	n.Reason, n.Delivered = ReasonPending, 0
	return n
}

// It is tried no longer than its own core would have.
func TestAdoptedIsTriedForTenMinutesInAll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = retrying(-1)
		w.fromPeer(pendingCopy("a"))
		time.Sleep(4 * time.Minute)
		w.Adopt("a")
		time.Sleep(time.Hour)
		synctest.Wait()
		times := w.pusher.times()
		if last := times[len(times)-1]; last > 10*time.Minute || last < 7*time.Minute || w.underWay() != 0 {
			t.Errorf("pushed at %v", times)
		}
		w.wantTold(nil)
	})
}

// What ends the pushes of one's own ends those of one that was adopted.
func TestAdoptedEnds(t *testing.T) {
	up := func() Notification { n := pendingCopy("up"); n.Key = "disk"; return n }
	for name, end := range map[string]func(w *world, a Notification){
		"replaced here":  func(w *world, _ Notification) { w.pusher.answer = nil; w.send(Input{ID: "up", Key: "disk"}) },
		"replaced there": func(w *world, a Notification) { w.fromPeer(up(), a) },
		"delivered by its own core": func(w *world, a Notification) {
			a.Delivered, a.Reason = 1, ReasonDelivered
			must(w.t, w.ApplyPeer(other, []Shared{{Notification: a, Left: []string{}, Reached: []string{"phone"}}}, "later"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.pusher.answer = retrying(-1)
				a := pendingCopy("a")
				a.Key = "disk"
				w.fromPeer(a)
				w.Adopt("a")
				time.Sleep(time.Second)
				synctest.Wait()
				if w.underWay() != 1 {
					t.Fatal("the adopted one is not under way")
				}
				end(w, a)
				synctest.Wait()
				if w.underWay() != 0 {
					t.Error("its pushes go on")
				}
			})
		})
	}
}

// This core lost its network, and the other one pushed meanwhile.
func TestAdoptedByTheOtherCore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.pusher.answer = retrying(-1)
		done := make(chan Result)
		go func() { done <- w.send(Input{ID: "a"}) }()
		time.Sleep(time.Second)
		must(t, w.ApplyOwn(nil, map[string]int{"a": 1}, map[string][]string{"a": {"phone"}}))
		must(t, w.ApplyOwn(nil, map[string]int{"a": 5}, nil)) // an older core names none
		synctest.Wait()
		if w.underWay() != 1 {
			t.Fatal("the other device is given up")
		}
		must(t, w.ApplyOwn(nil, map[string]int{"a": 2}, map[string][]string{"a": {"phone", "tablet"}}))
		synctest.Wait()
		if w.underWay() != 0 {
			t.Error("the pushes go on")
		}
		<-done
		w.wantRecord("a", 5, ReasonDelivered)
		if n := len(w.pusher.sent()); n != 2 {
			t.Errorf("%d pushes, want one try for each device", n)
		}
	})
}

// The other core was only slow, and says that it has pushed what is being pushed
// here in vain. The sender, who still waits, hears that.
func TestAdoptedWhileTheOtherCorePushedIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = func(context.Context, string, int) (Outcome, error) {
			time.Sleep(3 * time.Second)
			return Retry, errors.New("couldn't reach the push service")
		}
		w.fromPeer(pendingCopy("a"))
		done := make(chan Result)
		go func() { done <- w.send(Input{ID: "a"}) }()
		time.Sleep(peerWithin + time.Second)
		n := pendingCopyAt(w, "a")
		n.Delivered, n.Reason = 1, ReasonDelivered
		must(t, w.ApplyPeer(other, []Shared{{Notification: n, Left: []string{}, Reached: []string{"phone"}}}, "later"))
		w.wantResult(<-done, Result{ID: "a", Delivered: 1})
		time.Sleep(time.Hour)
		w.wantPushes("phone a")
	})
}

// fixedPusher gives outcome after takes, or Retry when its time is up first.
type fixedPusher struct {
	outcome Outcome
	takes   time.Duration

	mu    sync.Mutex
	calls int
}

func (p *fixedPusher) asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *fixedPusher) Push(ctx context.Context, _ Subscription, _ Notification) (Outcome, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	select {
	case <-time.After(p.takes):
	case <-ctx.Done():
		return Retry, ctx.Err()
	}
	if p.outcome == Took {
		return Took, nil
	}
	return p.outcome, fmt.Errorf("outcome %d", p.outcome)
}

func TestRelayPusher(t *testing.T) {
	const slow = time.Hour
	for name, tc := range map[string]struct {
		direct, peer *fixedPusher
		want         Outcome
		asked        int
		took         time.Duration
	}{
		"taken":               {&fixedPusher{outcome: Took}, &fixedPusher{outcome: Took}, Took, 0, 0},
		"gone":                {&fixedPusher{outcome: Gone}, &fixedPusher{outcome: Took}, Gone, 0, 0},
		"refused":             {&fixedPusher{outcome: Refused}, &fixedPusher{outcome: Took}, Refused, 0, 0},
		"relayed":             {&fixedPusher{outcome: Retry}, &fixedPusher{outcome: Took}, Took, 1, 0},
		"gone there":          {&fixedPusher{outcome: Retry}, &fixedPusher{outcome: Gone}, Gone, 1, 0},
		"neither can":         {&fixedPusher{outcome: Retry}, &fixedPusher{outcome: Retry}, Retry, 1, 0},
		"refused there":       {&fixedPusher{outcome: Retry}, &fixedPusher{outcome: Refused}, Retry, 1, 0},
		"nothing answers":     {&fixedPusher{takes: slow}, &fixedPusher{outcome: Took}, Took, 1, 5 * time.Second},
		"nothing answers us":  {&fixedPusher{outcome: Retry, takes: 10 * time.Second}, &fixedPusher{takes: slow}, Retry, 1, 10 * time.Second},
		"slow, and relayed":   {&fixedPusher{takes: 7 * time.Second}, &fixedPusher{outcome: Took}, Took, 1, 5 * time.Second},
		"slow, not relayed":   {&fixedPusher{takes: 7 * time.Second}, &fixedPusher{outcome: Retry}, Took, 1, 7 * time.Second},
		"slow, relay hangs":   {&fixedPusher{takes: 7 * time.Second}, &fixedPusher{takes: slow}, Took, 1, 7 * time.Second},
		"slow, gone there":    {&fixedPusher{takes: 7 * time.Second}, &fixedPusher{outcome: Gone}, Took, 1, 7 * time.Second},
		"hangs, gone there":   {&fixedPusher{outcome: Retry, takes: 10 * time.Second}, &fixedPusher{outcome: Gone}, Gone, 1, 10 * time.Second},
		"not linked":          {&fixedPusher{outcome: Retry}, nil, Retry, 0, 0},
		"slow and not linked": {&fixedPusher{takes: 9 * time.Second}, nil, Took, 0, 9 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := RelayPusher{Direct: tc.direct}
				if tc.peer != nil {
					p.Peer = tc.peer.Push
				}
				began := time.Now()
				got, err := p.Push(t.Context(), Subscription{}, Notification{})
				if got != tc.want || (err == nil) != (got == Took) || time.Since(began) != tc.took {
					t.Errorf("Push = %v, %v after %v, want %v after %v", got, err, time.Since(began), tc.want, tc.took)
				}
				if tc.peer != nil && tc.peer.asked() != tc.asked {
					t.Errorf("the other core was asked %d times, want %d", tc.peer.asked(), tc.asked)
				}
			})
		})
	}
}

// A push that was called off is not relayed.
func TestRelayPusherCalledOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		peer := &fixedPusher{}
		got, err := RelayPusher{Direct: &fixedPusher{takes: time.Hour}, Peer: peer.Push}.Push(ctx, Subscription{}, Notification{})
		if got != Retry || err == nil || peer.asked() != 0 {
			t.Errorf("Push = %v, %v, and the other core was asked %d times", got, err, peer.asked())
		}
	})
}

// This core can't reach the push service, and the other one can. The sender
// hears of it in time though nothing answers this core.
func TestRelayedPushIsDelivered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		peer := &fixedPusher{takes: 3 * time.Second}
		w.linkTo(&fakeLinked{relay: peer.Push})
		w.pusher.answer = taking(time.Hour)
		began := time.Now()
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
		if took := time.Since(began); took > answerWithin || peer.asked() != 1 {
			t.Errorf("after %v and %d calls", took, peer.asked())
		}
		if d := held(t, w.push, "phone"); d.LastPush.IsZero() || d.LastError != "" {
			t.Errorf("the phone's push is kept as %+v", d)
		}
	})
}

// A device that this core reaches waits for no other.
func TestRelayDelaysNoOtherDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		began := time.Now()
		var phone time.Duration
		w.pusher.answer = func(_ context.Context, device string, _ int) (Outcome, error) {
			if device == "tablet" {
				return Retry, errors.New("down")
			}
			phone = time.Since(began)
			return Took, nil
		}
		w.linkTo(&fakeLinked{relay: (&fixedPusher{takes: time.Hour}).Push})
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
		if phone != 0 || time.Since(began) != 4*time.Second {
			t.Errorf("the phone had it after %v, and the sender heard after %v", phone, time.Since(began))
		}
	})
}

// With neither core reaching the push service, each tries for as long as one
// alone.
func TestNeitherCoreCanPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		alone := newWorld(t, "phone")
		alone.pusher.answer = retrying(-1)
		alone.send(Input{ID: "a"})
		time.Sleep(time.Hour)
		w := newWorld(t, "phone")
		w.pusher.answer = retrying(-1)
		peer := &fixedPusher{outcome: Retry}
		w.linkTo(&fakeLinked{relay: peer.Push})
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPending})
		time.Sleep(time.Hour)
		synctest.Wait()
		if got, want := w.pusher.times(), alone.pusher.times(); !slices.Equal(got, want) || peer.asked() != len(want) {
			t.Errorf("pushed at %v and relayed %d times, want %v", got, peer.asked(), want)
		}
		w.wantRecord("a", 0, ReasonPushFailed)
	})
}

// A record that a newer one has replaced during the push isn't relayed.
func TestReplacedIsNotRelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = func(ctx context.Context, _ string, _ int) (Outcome, error) {
			select {
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
			}
			return Retry, errors.New("down")
		}
		var mu sync.Mutex
		var relayed []string
		w.linkTo(&fakeLinked{relay: func(_ context.Context, _ Subscription, n Notification) (Outcome, error) {
			mu.Lock()
			defer mu.Unlock()
			relayed = append(relayed, n.ID)
			return Took, nil
		}})
		go w.send(Input{ID: "down", Key: "disk"})
		time.Sleep(time.Second)
		w.send(Input{ID: "up", Key: "disk"})
		synctest.Wait()
		if !slices.Equal(relayed, []string{"up"}) {
			t.Errorf("relayed %v", relayed)
		}
	})
}

// pushFor asks w for a push as the other core does.
func (w *world) pushFor(device string, n Notification) (Outcome, error) {
	return w.PushFor(w.t.Context(), endpointBase+device, n)
}

// What the other core asks for goes straight to the push service, once for each
// device.
func TestPushFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		peer := &fixedPusher{}
		w.linkTo(&fakeLinked{relay: peer.Push})
		key, err := w.push.PublicKey()
		must(t, err)
		must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))
		n := theirs("a", time.Now())
		for range 2 {
			for _, device := range []string{"phone", "tablet"} {
				if got, err := w.pushFor(device, n); got != Took || err != nil {
					t.Errorf("%s: %v, %v", device, got, err)
				}
			}
			time.Sleep(10*time.Minute - time.Second)
		}
		w.wantPushes("phone a", "tablet a")
		time.Sleep(time.Second)
		if got, _ := w.pushFor("phone", n); got != Took {
			t.Error("not pushed after ten minutes")
		}
		// One of another core's with the same ID is another alert.
		own := n
		own.Core = "core-1"
		if got, _ := w.pushFor("tablet", own); got != Took {
			t.Error("another core's is not pushed")
		}
		w.wantPushes("phone a", "phone a", "tablet a", "tablet a")
		if len(w.store.List()) != 0 {
			t.Error("it was listed")
		}

		w.pusher.answer = retrying(-1)
		for try := range 2 {
			if got, err := w.pushFor("phone", theirs("b", time.Now())); got != Retry || err == nil {
				t.Errorf("when it can't: %v, %v", got, err)
			}
			if n := len(w.pusher.sent()); n != 5+try {
				t.Errorf("%d pushes: what wasn't taken is to be tried each time", n)
			}
		}
		if peer.asked() != 0 {
			t.Error("it was passed back")
		}
	})
}

// An address that no device here has is not called, and why it has none is not
// told.
func TestPushForAnAddressNotHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "revoked")
		must(t, w.push.SetPeer(subs(t, "another key", "tablet"), "digest"))
		w.setPaired(nil, "phone")
		var said []string
		ask := func(endpoint string) {
			t.Helper()
			got, err := w.PushFor(t.Context(), endpoint, theirs("a", time.Now()))
			if got == Took || !errors.Is(err, ErrNotHeld) {
				t.Errorf("PushFor = %v, %v", got, err)
			}
			said = append(said, fmt.Sprint(err))
		}
		for _, endpoint := range []string{"", "https://hera.example.dev/x", endpointBase + "unknown", endpointBase + "revoked", endpointBase + "tablet"} {
			ask(endpoint)
		}
		w.setPaired(errors.New("can't be read"))
		ask(endpointBase + "phone")
		w.setPaired(nil, "phone")
		w.networked = false
		ask(endpointBase + "phone")
		if len(slices.Compact(said)) != 1 {
			t.Errorf("the reasons are told apart: %q", said)
		}
		w.wantPushes()
	})
}

// A subscription found to have ended is dropped, or told to the core whose
// device it is.
func TestPushForGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		key, err := w.push.PublicKey()
		must(t, err)
		must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))
		w.pusher.answer = func(context.Context, string, int) (Outcome, error) { return Gone, errors.New("gone") }
		for _, device := range []string{"phone", "tablet"} {
			if got, _ := w.pushFor(device, theirs("a", time.Now())); got != Gone {
				t.Errorf("%s: %v", device, got)
			}
			if _, err := w.pushFor(device, theirs("a", time.Now())); !errors.Is(err, ErrNotHeld) {
				t.Errorf("%s is still held: %v", device, err)
			}
		}
		if _, _, gone, _ := w.push.Own(nil); len(gone) != 1 || gone[0].Device != "tablet" {
			t.Errorf("the other core is told of %v", gone)
		}
	})
}

// The other core stops waiting before the push service answers. Its next try
// finds the push made, and two tries at once make one.
func TestPushForGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = taking(5 * time.Second)
		n := theirs("a", time.Now())
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		if got, err := w.PushFor(ctx, endpointBase+"phone", n); got != Retry || err == nil {
			t.Errorf("the first = %v, %v", got, err)
		}
		for range 2 {
			if got, err := w.pushFor("phone", n); got != Took || err != nil {
				t.Errorf("the next = %v, %v", got, err)
			}
		}
		w.wantPushes("phone a")
	})
}

// It has the limits of a send, whatever number of devices and tries one record
// takes, and takes nothing from what may be sent here.
func TestPushForHasLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.pusher.answer = retrying(1)
		for i := range limitPerApp {
			for range 2 {
				for _, device := range []string{"phone", "tablet"} {
					if _, err := w.pushFor(device, theirs(fmt.Sprint(i), time.Now())); err != nil && RetryAfter(err) != 0 {
						t.Fatalf("record %d: %v", i, err)
					}
				}
			}
		}
		_, err := w.pushFor("phone", theirs("more", time.Now()))
		if m, ok := report.As(err); !ok || m.Code != report.NotifyLimited || RetryAfter(err) == 0 {
			t.Errorf("one more = %v", err)
		}
		own := theirs("own", time.Now())
		own.Source = Source{Kind: FromNearhost, Name: "mini"}
		for i := range limitPerApp + 1 {
			own.ID = fmt.Sprint("own", i)
			if _, err := w.pushFor("phone", own); RetryAfter(err) != 0 {
				t.Fatal("Nearhost's own have no limit")
			}
		}
		w.wantResult(w.send(Input{ID: "here"}), Result{ID: "here", Reason: ReasonPending})
	})
}

// The other core had this one push, and died before it could say so.
func TestAdoptWhatWasRelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		n := pendingCopy("a")
		w.fromPeer(n)
		if got, err := w.pushFor("phone", n); got != Took {
			t.Fatal(err)
		}
		w.Adopt("a")
		synctest.Wait()
		w.wantPushes("phone a", "tablet a")
		w.wantTold(map[string]int{"a": 2})
	})
}

// A linked core can push though the only devices are the other's, which is what
// the agents' socket says of it.
func TestCanPushToThePeersDevicesAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		key, err := w.push.PublicKey()
		must(t, err)
		if w.CanPush() {
			t.Error("it can push to no device")
		}
		must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))
		if !w.CanPush() {
			t.Error("it can't push to the other core's device")
		}
	})
}

// A later recovery is pushed on either core once the failure was adopted.
func TestRecoveryAfterAnAdoptedFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		down := pendingCopy("down")
		down.Key = "disk"
		w.fromPeer(down)
		w.Adopt("down")
		time.Sleep(time.Minute)
		w.wantResult(w.send(Input{ID: "up", Key: "disk", Priority: Low}), Result{ID: "up", Delivered: 1})
	})
}
