package link

import (
	"context"
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
)

// setStuck has the push service answer no push of k's to these devices, and all
// others.
func (k *testCore) setStuck(devices ...string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.shared.stuck = map[string]bool{}
	for _, d := range devices {
		k.shared.stuck[d] = true
	}
}

func (k *testCore) tried() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Sorted(slices.Values(k.shared.tried))
}

// delivered reports whether k has the record with id as delivered to n devices.
func (k *testCore) delivered(id string, n int) bool {
	r, ok := k.store.Get(id)
	return ok && r.Delivered == n
}

// threeDevices has two devices paired with leto and one with mini, each known
// to both.
func threeDevices(t *testing.T, often time.Duration) (c *testCores, leto, mini *testCore) {
	t.Helper()
	c, leto, mini = linkedCores(t, often)
	leto.pair("phone", "tablet")
	if err := mini.s.Subscribe("watch", subAt(t, pushBase+"watch"), true); err != nil {
		t.Fatal(err)
	}
	mini.mu.Lock()
	mini.shared.paired = []string{"watch"}
	mini.mu.Unlock()
	mini.s.changed()
	inStep(t, leto, mini)
	return c, leto, mini
}

// A core dies once one of three devices has its alert. The other core pushes it
// to the two that are left, and to those alone.
func TestAdoptForTheDevicesLeft(t *testing.T) {
	c, leto, mini := threeDevices(t, 20*time.Millisecond)
	leto.setStuck("tablet", "watch")
	leto.sendAside("build-mac", notify.Input{ID: "a"})
	eventually(t, "mini knows that the phone has it", func() bool { return mini.delivered("a", 1) })
	leto.die(c)
	eventually(t, "all have it", func() bool { return mini.delivered("a", 3) })
	if got := mini.pushed(); !slices.Equal(got, []string{"tablet a", "watch a"}) {
		t.Errorf("mini pushed %v", got)
	}
	// Its own core comes back, and has nothing left to do.
	leto.setStuck()
	tried := len(leto.tried())
	leto.comeBack(c)
	eventually(t, "leto knows", func() bool { return leto.delivered("a", 3) })
	inStep(t, leto, mini)
	if got := leto.tried(); len(got) != tried {
		t.Errorf("leto pushed again: %v", got)
	}
}

// The core that adopted an alert restarts while the first is still dead, with
// one of three devices reached.
func TestAdoptedGoesOnAfterARestart(t *testing.T) {
	c, leto, mini := threeDevices(t, 20*time.Millisecond)
	leto.setStuck("phone", "tablet", "watch")
	leto.sendAside("build-mac", notify.Input{ID: "a"})
	eventually(t, "mini has a copy", func() bool { return mini.has("a", notify.ReasonPending) })
	mini.setStuck("tablet", "watch")
	leto.die(c)
	eventually(t, "mini reached the phone", func() bool { return mini.delivered("a", 1) && len(mini.tried()) == 3 })
	mini.close()
	mini.setStuck()
	mini.open(c, "mini")
	mini.start()
	eventually(t, "all have it", func() bool { return mini.delivered("a", 3) })
	asked := leto.missed.Load()
	eventually(t, "more checks are missed", func() bool { return leto.missed.Load() > asked+3 })
	if got := mini.pushed(); !slices.Equal(got, []string{"phone a", "tablet a", "watch a"}) {
		t.Errorf("mini pushed %v", got)
	}
}

// The core that took an alert restarts at once, with one of three devices
// reached. The other one is there all along, and leaves it to it.
func TestOwnGoesOnAfterARestart(t *testing.T) {
	c, leto, mini := threeDevices(t, 20*time.Millisecond)
	leto.setStuck("tablet", "watch")
	leto.sendAside("build-mac", notify.Input{ID: "a"})
	eventually(t, "leto reached the phone", func() bool { return leto.delivered("a", 1) && len(leto.tried()) == 3 })
	leto.close()
	leto.setStuck()
	leto.open(c, "leto")
	leto.start()
	eventually(t, "all have it", func() bool { return leto.delivered("a", 3) && mini.delivered("a", 3) })
	inStep(t, leto, mini)
	if got := leto.pushed(); !slices.Equal(got, []string{"phone a", "tablet a", "watch a"}) || len(mini.pushed()) != 0 {
		t.Errorf("leto pushed %v and mini %v", got, mini.pushed())
	}
}

// Both restart, the one that took the alert while the other can't be reached.
func TestOwnGoesOnWithoutTheOtherCore(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.setStuck("phone")
	leto.sendAside("build-mac", notify.Input{ID: "a"})
	eventually(t, "leto pushes it", func() bool { return len(leto.tried()) == 1 })
	mini.close()
	leto.die(c)
	leto.setStuck()
	leto.open(c, "leto")
	if !leto.has("a", notify.ReasonPending) {
		t.Error("it was settled as it was read")
	}
	leto.start()
	eventually(t, "the phone has it", func() bool { return leto.delivered("a", 1) })
}

// The link was ended by hand while the core was down.
func TestOwnIsSettledWithoutALink(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.setStuck("phone")
	leto.sendAside("build-mac", notify.Input{ID: "a"})
	eventually(t, "leto pushes it", func() bool { return len(leto.tried()) == 1 })
	leto.close()
	if err := os.Remove(leto.linkPath); err != nil {
		t.Fatal(err)
	}
	leto.open(c, "leto")
	leto.start()
	if !leto.has("a", notify.ReasonPushFailed) || len(leto.tried()) != 1 {
		t.Errorf("leto lists %v and tried %v", leto.list(), leto.tried())
	}
}

// The push service takes 7 seconds to answer this core: both push, and no more
// than once each.
func TestRelayBesideASlowPush(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	inStep(t, leto, mini)
	slow := func(context.Context, string) (notify.Outcome, bool) { time.Sleep(7 * time.Second); return 0, false }
	leto.setOnPush(slow)
	mini.setOnPush(slow)
	began := time.Now()
	if r := leto.send("leto", notify.Input{ID: "a"}); r != (notify.Result{ID: "a", Delivered: 1}) {
		t.Errorf("the result = %+v", r)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("the sender waited %v", took)
	}
	eventually(t, "both have pushed it", func() bool { return len(allPushes(leto, mini)) == 2 })
	if got := append(leto.tried(), mini.tried()...); !slices.Equal(got, []string{"phone a", "phone a"}) {
		t.Errorf("the pushes are %v", got)
	}
	if !leto.delivered("a", 1) {
		t.Errorf("leto lists %v", leto.list())
	}
}

// A call that runs out of the time it was given for the other core was not
// answered. One that its caller gave up says nothing.
func TestRelayOutOfTime(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	inStep(t, leto, mini)
	asked := make(chan struct{}, 9)
	mini.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		asked <- struct{}{}
		<-r.Context().Done()
		return true
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-asked; cancel() }()
	if leto.s.Answers(ctx) || leto.s.Relay() == nil {
		t.Error("a check that was called off counts as missed")
	}
	ctx, cancel = context.WithTimeoutCause(t.Context(), 50*time.Millisecond, notify.ErrNoAnswer)
	defer cancel()
	relay := leto.s.Relay()
	if got, _ := relay(ctx, notify.Subscription{Endpoint: pushBase + "phone"}, notify.Notification{ID: "a"}); got != notify.Retry {
		t.Errorf("the outcome = %v", got)
	}
	if leto.s.Relay() != nil {
		t.Error("mini didn't answer, and is still asked")
	}
}

// The push service is slow to answer the other core, which says so in time: it
// is there.
func TestRelayToASlowPushService(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.setOnPush(cannotPush)
	mini.setStuck("phone")
	if r := leto.send("leto", notify.Input{ID: "a"}); r != (notify.Result{ID: "a", Reason: notify.ReasonPending}) {
		t.Errorf("the result = %+v", r)
	}
	if leto.s.Relay() == nil {
		t.Error("mini counts as lost")
	}
}

// Listing the machines asks ssh about each, which may take long. A new record
// doesn't wait for that, nor for a State.
func TestSyncRecordWaitsForNothing(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	inStep(t, leto, mini)
	release, listing := make(chan struct{}), make(chan struct{}, 99)
	leto.mu.Lock()
	leto.shared.onList = func(ctx context.Context) {
		listing <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	leto.mu.Unlock()
	defer close(release)
	leto.s.ConfigChanged()
	<-listing
	leto.send("build-mac", notify.Input{ID: "a"})
	leto.send("build-mac", notify.Input{ID: "b"})
	eventually(t, "mini has both", func() bool { return mini.delivered("a", 1) && mini.delivered("b", 1) })
}

// A core that can't read its link can't say that it is the one linked with, so
// its answer is none.
func TestAdoptFromACoreWithoutItsLinkFile(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	inStep(t, leto, mini)
	if !leto.s.Answers(t.Context()) {
		t.Fatal("mini doesn't answer")
	}
	if err := os.WriteFile(mini.linkPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if leto.s.Answers(t.Context()) {
		t.Error("mini answers without its link")
	}
	if leto.s.Relay() != nil {
		t.Error("mini is asked to push")
	}
}
