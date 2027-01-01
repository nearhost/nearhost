package notify

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// countedPusher is fixedPusher for calls that go on beside each other.
func countedPusher(outcome Outcome, takes time.Duration) (push func(context.Context, Subscription, Notification) (Outcome, error), calls func() int) {
	var mu sync.Mutex
	n := 0
	return func(ctx context.Context, sub Subscription, note Notification) (Outcome, error) {
			mu.Lock()
			n++
			mu.Unlock()
			return (&fixedPusher{outcome: outcome, takes: takes}).Push(ctx, sub, note)
		}, func() int {
			mu.Lock()
			defer mu.Unlock()
			return n
		}
}

// only is a push service that answers for the devices in took at once, and for
// no other before its time is up.
func only(took ...string) func(context.Context, string, int) (Outcome, error) {
	return func(ctx context.Context, device string, _ int) (Outcome, error) {
		if slices.Contains(took, device) {
			return Took, nil
		}
		select {
		case <-time.After(10 * time.Second):
		case <-ctx.Done():
		}
		return Retry, errors.New("the push service didn't answer")
	}
}

// setAnswer changes what the push service answers while pushes are under way.
func (p *fakePusher) setAnswer(answer func(context.Context, string, int) (Outcome, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answer = answer
}

// sendAside is send for a sender that nobody asks what it heard, and that the
// test needn't wait for.
func (w *world) sendAside(in Input) { go w.Send(context.Background(), leto, in) }

// restart closes w, opens it again over its files, and links it with f.
func (w *world) restart(f *fakeLinked) {
	w.t.Helper()
	w.Close()
	w.open()
	w.linkTo(f)
}

// wantLeft checks which devices the other core is told that id, this core's
// own, is still being pushed to.
func (w *world) wantLeft(id string, want ...string) {
	w.t.Helper()
	for _, n := range w.store.Shared("core-1") {
		if n.ID == id {
			if got := slices.Sorted(slices.Values(n.Left)); !slices.Equal(got, want) {
				w.t.Errorf("%s is left for %v, want %v", id, got, want)
			}
			return
		}
	}
	w.t.Errorf("%s is not among this core's own", id)
}

func (w *world) wantReached(want map[string][]string) {
	w.t.Helper()
	if got := w.store.Reached(); !maps.EqualFunc(got, want, slices.Equal) {
		w.t.Errorf("the other core is told of %v, want %v", got, want)
	}
}

// The push service takes 7 seconds, which is longer than this core waits before
// it asks the other one. That one's push is the only other there is.
func TestSlowPushServiceIsNotDoubled(t *testing.T) {
	for name, tc := range map[string]struct {
		outcome Outcome
		takes   time.Duration
		after   time.Duration
	}{
		"the other core can":    {Took, 0, 5 * time.Second},
		"the other core can't":  {Retry, 0, 7 * time.Second},
		"the other core hangs":  {Took, time.Hour, 7 * time.Second},
		"the other is slow too": {Took, 7 * time.Second, 7 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.pusher.answer = taking(7 * time.Second)
				peer, calls := countedPusher(tc.outcome, tc.takes)
				w.linkTo(&fakeLinked{relay: peer})
				began := time.Now()
				w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
				if took := time.Since(began); took != tc.after {
					t.Errorf("the sender heard after %v, want %v", took, tc.after)
				}
				time.Sleep(time.Hour)
				w.wantPushes("phone a")
				if calls() != 1 {
					t.Errorf("the other core was asked %d times", calls())
				}
				w.wantRecord("a", 1, ReasonDelivered)
			})
		})
	}
}

// The other core has this core's own record passed back while its first push is
// under way, and after it.
func TestOwnRecordPassedBackIsPushedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = taking(3 * time.Second)
		w.linkTo(&fakeLinked{})
		w.sendAside(Input{ID: "a", Title: "x"})
		time.Sleep(time.Second)
		own, _ := w.store.Get("a")
		for range 2 {
			if got, err := w.pushFor("phone", own); got != Took {
				t.Errorf("PushFor = %v, %v", got, err)
			}
		}
		w.wantPushes("phone a")
	})
}

// This core adopted an alert, pushed it to one device, and restarts. The other
// device gets it then, and the first not again.
func TestAdoptedGoesOnAfterARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = only("phone")
		w.fromPeer(pendingCopy("a"))
		w.Adopt("a")
		time.Sleep(time.Second)
		w.restart(&fakeLinked{})
		w.pusher.setAnswer(nil)
		w.TakeUp()
		w.TakeUp()
		synctest.Wait()
		w.wantPushes("phone a", "tablet a", "tablet a") // the first was cut off
		w.wantRecord("a", 2, ReasonDelivered)
		w.wantTold(map[string]int{"a": 2})
		w.restart(&fakeLinked{})
		w.TakeUp()
		synctest.Wait()
		w.wantPushes("phone a", "tablet a", "tablet a")
	})
}

func TestAdoptedIsTooOldAfterARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = retrying(-1)
		w.fromPeer(pendingCopy("a"))
		w.Adopt("a")
		synctest.Wait()
		w.Close()
		time.Sleep(10*time.Minute + time.Second)
		w.open()
		w.linkTo(&fakeLinked{})
		w.TakeUp()
		synctest.Wait()
		w.wantPushes("phone a")
		w.wantRecord("a", 0, ReasonPushFailed)
	})
}

// Nobody will push it any more: the sender hears that, and so does the list.
// The record stays the other core's, which is told nothing.
func TestRetryWhenNobodyWillPush(t *testing.T) {
	for name, set := range map[string]func(w *world){
		"over ten minutes old": func(w *world) { time.Sleep(10*time.Minute + time.Second) },
		"given up":             func(w *world) { w.Adopt("a"); time.Sleep(time.Hour) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				f := w.linkTo(&fakeLinked{})
				w.pusher.answer = retrying(-1)
				w.fromPeer(pendingCopy("a"))
				set(w)
				synctest.Wait()
				w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Reason: ReasonPushFailed})
				w.wantRecord("a", 0, ReasonPushFailed)
				w.wantPublished("a 0 pending", "a 0 push-failed")
				w.wantTold(nil)
				// The other core is there after all, and still tries.
				f.mu.Lock()
				f.answers = true
				f.mu.Unlock()
				w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Reason: ReasonPending})
			})
		})
	}
}

// One that is being tried here is pending, whatever its first try gave.
func TestRetryWhileItIsTriedHere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = retrying(-1)
		w.fromPeer(pendingCopy("a"))
		w.Adopt("a")
		time.Sleep(time.Minute)
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Reason: ReasonPending})
		w.wantRecord("a", 0, ReasonPending)
	})
}

// Its own core reached one device and died before the others had it.
func TestAdoptForTheDevicesLeft(t *testing.T) {
	half := func() Shared {
		n := Shared{Notification: theirs("a", time.Now()), Left: []string{"tablet", "unknown"}, Reached: []string{"phone"}}
		n.Delivered = 1
		return n
	}
	t.Run("adopted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet", "watch")
			w.linkTo(&fakeLinked{})
			must(t, w.ApplyPeerRecord(other, half()))
			w.AdoptPending()
			w.AdoptPending()
			synctest.Wait()
			w.wantPushes("tablet a")
			w.wantRecord("a", 2, ReasonDelivered)
			w.wantTold(map[string]int{"a": 2})
			w.wantReached(map[string][]string{"a": {"tablet"}})
			// Its core is back and has taken that in.
			n := half()
			n.Delivered, n.Left, n.Reached = 2, []string{}, []string{"phone", "tablet"}
			must(t, w.ApplyPeerRecord(other, n))
			w.wantTold(nil)
			w.wantReached(nil)
		})
	})
	t.Run("a sender's retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.linkTo(&fakeLinked{})
			must(t, w.ApplyPeerRecord(other, half()))
			began := time.Now()
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Delivered: 1})
			if took := time.Since(began); took != 0 {
				t.Errorf("the sender waited %v", took)
			}
			time.Sleep(3 * time.Second)
			synctest.Wait()
			w.wantPushes("tablet a")
		})
	})
	t.Run("none left", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.linkTo(&fakeLinked{})
			n := half()
			n.Left = []string{}
			must(t, w.ApplyPeerRecord(other, n))
			w.AdoptPending()
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Delivered: 1})
			time.Sleep(time.Minute)
			w.wantPushes()
		})
	})
}

// The other core is told which devices each record is still tried for.
func TestLeftIsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet", "gone")
		w.linkTo(&fakeLinked{})
		release := make(chan struct{})
		w.pusher.answer = func(_ context.Context, device string, _ int) (Outcome, error) {
			switch device {
			case "tablet":
				<-release
			case "gone":
				time.Sleep(time.Second)
				return Gone, errors.New("gone")
			}
			return Took, nil
		}
		w.sendAside(Input{ID: "a", Title: "x"})
		synctest.Wait()
		w.wantLeft("a", "gone", "tablet")
		time.Sleep(time.Second)
		synctest.Wait()
		w.wantLeft("a", "tablet")
		close(release)
		synctest.Wait()
		w.wantLeft("a")
		w.wantRecord("a", 2, ReasonDelivered)
	})
}

// Without a link nothing of this is in the file.
func TestLeftIsNotKeptWithoutALink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.linkTo(&fakeLinked{none: true})
		w.pusher.answer = only("phone")
		w.sendAside(Input{ID: "a", Title: "x"})
		synctest.Wait()
		data, err := os.ReadFile(w.storePath)
		must(t, err)
		if strings.Contains(string(data), "tablet") || strings.Contains(string(data), `"pushes"`) {
			t.Errorf("the file is %s", data)
		}
	})
}

// This core restarts while it pushes an alert of its own, which one of two
// devices has.
func TestOwnGoesOnAfterARestart(t *testing.T) {
	twin := func(delivered int, reached ...string) Shared {
		n := Shared{Notification: theirs("a", time.Now()), Left: []string{}, Reached: reached}
		n.Delivered, n.Source = delivered, leto
		return n
	}
	all := []string{"phone a", "tablet a", "tablet a"} // the first was cut off
	for name, tc := range map[string]struct {
		set       func(w *world)
		want      []string
		delivered int
	}{
		"nothing is heard": {func(w *world) {}, all, 2},
		"the other core reached it": {func(w *world) {
			must(w.t, w.ApplyOwn(nil, map[string]int{"a": 2}, map[string][]string{"a": {"tablet"}}))
		}, all[:2], 2},
		"the other core says how many": {func(w *world) { must(w.t, w.ApplyOwn(nil, map[string]int{"a": 2}, nil)) }, all, 2},
		"the other core made it too":   {func(w *world) { must(w.t, w.ApplyPeerRecord(other, twin(2))) }, all, 2},
		"and says to which":            {func(w *world) { must(w.t, w.ApplyPeerRecord(other, twin(1, "tablet"))) }, all[:2], 2},
		"and not to the one left":      {func(w *world) { must(w.t, w.ApplyPeerRecord(other, twin(1, "phone"))) }, all, 2},
		"its twin reached nobody":      {func(w *world) { must(w.t, w.ApplyPeerRecord(other, twin(0))) }, all, 2},
		"a newer one replaces it":      {func(w *world) { w.send(Input{ID: "b", Key: "disk"}) }, []string{"phone a", "phone b", "tablet a", "tablet b"}, 1},
		"ten minutes have passed":      {func(w *world) { time.Sleep(10 * time.Minute) }, all[:2], 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone", "tablet")
				w.linkTo(&fakeLinked{})
				w.pusher.answer = only("phone")
				w.sendAside(Input{ID: "a", Title: "x", Key: "disk"})
				time.Sleep(time.Second)
				w.restart(&fakeLinked{})
				w.pusher.setAnswer(nil)
				w.wantLeft("a", "tablet")
				tc.set(w)
				w.TakeUp()
				w.TakeUp()
				synctest.Wait()
				w.wantPushes(tc.want...)
				if n, ok := w.store.own("a"); !ok || n.Delivered != tc.delivered || n.Reason != ReasonDelivered {
					t.Errorf("the record = %+v, want it delivered to %d", n, tc.delivered)
				}
				w.wantLeft("a")
			})
		})
	}
}

// One that reached no device yet isn't settled as it is read, unless nothing
// will take it up.
func TestOwnPendingAfterARestart(t *testing.T) {
	start := func(t *testing.T) *world {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = only()
		w.sendAside(Input{ID: "a", Title: "x"})
		time.Sleep(time.Second)
		return w
	}
	t.Run("taken up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := start(t)
			w.restart(&fakeLinked{})
			w.pusher.setAnswer(nil)
			w.wantRecord("a", 0, ReasonPending)
			w.TakeUp()
			synctest.Wait()
			w.wantPushes("phone a", "phone a")
			w.wantRecord("a", 1, ReasonDelivered)
			if got := w.published[len(w.published)-1]; got.Delivered != 1 {
				t.Errorf("the apps were told last of %+v", got)
			}
		})
	})
	t.Run("unlinked", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := start(t)
			w.restart(&fakeLinked{none: true})
			w.Settle()
			w.TakeUp()
			synctest.Wait()
			w.wantPushes("phone a")
			w.wantRecord("a", 0, ReasonPushFailed)
			w.wantLeft("a")
		})
	})
	t.Run("older", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := start(t)
			w.Close()
			time.Sleep(10 * time.Minute)
			w.open()
			w.wantRecord("a", 0, ReasonPushFailed)
		})
	})
	t.Run("the devices can't be read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := start(t)
			w.restart(&fakeLinked{})
			w.pusher.setAnswer(nil)
			w.setPaired(errors.New("can't be read"))
			w.TakeUp()
			synctest.Wait()
			w.wantRecord("a", 0, ReasonPending)
			w.setPaired(nil, "phone")
			w.TakeUp()
			time.Sleep(lookUpEvery)
			synctest.Wait()
			w.wantRecord("a", 1, ReasonDelivered)
		})
	})
	t.Run("an approval", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.linkTo(&fakeLinked{})
			w.pusher.answer = only()
			w.SendOwn(Notification{ID: "a", Title: "Approve?", Approval: "42"})
			time.Sleep(time.Second)
			w.restart(&fakeLinked{})
			w.TakeUp()
			synctest.Wait()
			w.wantPushes("phone a") // what it asks for went with the core
			w.wantRecord("a", 0, ReasonPushFailed)
		})
	})
}

// The other core's clock is not this one's: what counts is when the copy came.
func TestAdoptGoesByWhenTheCopyCame(t *testing.T) {
	for name, tc := range map[string]struct {
		made  time.Duration // by this core's clock
		after time.Duration
		want  []string
	}{
		"behind":             {-9 * time.Minute, 5 * time.Minute, []string{"phone a"}},
		"behind, too late":   {-9 * time.Minute, 10*time.Minute + time.Second, nil},
		"ahead":              {9 * time.Minute, 9 * time.Minute, []string{"phone a"}},
		"ahead, too late":    {9 * time.Minute, 10*time.Minute + time.Second, nil},
		"behind, given anew": {-9 * time.Minute, 11 * time.Minute, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.linkTo(&fakeLinked{})
				n := theirs("a", time.Now().Add(tc.made))
				n.Reason = ReasonPending
				w.fromPeer(n)
				if name == "behind, given anew" {
					time.Sleep(5 * time.Minute)
					w.fromPeer(n, theirs("b", time.Now()))
					time.Sleep(tc.after - 5*time.Minute)
				} else {
					time.Sleep(tc.after)
				}
				w.Adopt("a")
				synctest.Wait()
				w.wantPushes(tc.want...)
			})
		})
	}
}

// Two devices, of which the other core pushes to one meanwhile.
func TestOtherCoreReachesOneDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = retrying(-1)
		w.sendAside(Input{ID: "a", Title: "x"})
		time.Sleep(time.Second)
		must(t, w.ApplyOwn(nil, map[string]int{"a": 1}, map[string][]string{"a": {"tablet"}}))
		synctest.Wait()
		w.wantLeft("a", "phone")
		w.pusher.setAnswer(nil)
		time.Sleep(time.Minute)
		w.wantPushes("phone a", "phone a", "tablet a")
		w.wantRecord("a", 2, ReasonDelivered)
	})
}

// An older core says only that it pushed the same alert, and not to whom. So this
// one goes on with its own, which the apps are told has reached somebody, whatever
// becomes of that.
func TestTakeUpPublishesWhatReachedSomebody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = retrying(-1)
		w.sendAside(Input{ID: "a", Title: "x"})
		time.Sleep(time.Second)
		w.restart(&fakeLinked{})
		twin := theirs("a", time.Now())
		twin.Delivered = 1
		w.fromPeer(twin)
		w.mu.Lock()
		w.published = nil
		w.mu.Unlock()
		w.TakeUp()
		time.Sleep(time.Second)
		if w.underWay() != 1 {
			t.Fatal("it doesn't go on")
		}
		w.wantPublished("a 1 ")
		time.Sleep(retryFor)
		synctest.Wait()
		w.wantPublished("a 1 ")
	})
}

// What is ended before TakeUp goes on with it is pushed no more, and that is told
// of. Only Nearhost's own can be ended.
func TestEndBeforeTakeUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = retrying(-1)
		w.SendOwn(Notification{ID: "own", Title: "x"})
		w.sendAside(Input{ID: "a", Title: "x"})
		time.Sleep(time.Second)
		w.restart(&fakeLinked{})
		w.mu.Lock()
		w.published = nil
		w.mu.Unlock()
		w.pusher.setAnswer(nil)
		w.End("own")
		w.End("a")
		synctest.Wait()
		w.wantRecord("own", 0, ReasonPushFailed)
		w.wantRecord("a", 0, ReasonPending)
		w.wantPublished("own 0 push-failed")
		w.TakeUp()
		synctest.Wait()
		w.wantRecord("own", 0, ReasonPushFailed)
		w.wantRecord("a", 1, ReasonDelivered)
		w.wantLeft("own")
	})
}
