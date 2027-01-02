package link

import (
	"net/http"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// endedByLeto is two cores of which mini joined leto and dropped its devices'
// subscriptions with that, and was off when leto ended the link. leto can't say so
// before c.cut is off.
func endedByLeto(t *testing.T) (c *testCores, leto, mini *testCore) {
	t.Helper()
	c, leto, mini = watched(t)
	mini.mu.Lock()
	mini.shared.paired = []string{"ipad"}
	mini.toldOf = nil
	mini.mu.Unlock()
	mini.close()
	c.cut.Store(true)
	if told, err := leto.s.Unlink(); err != nil || told {
		t.Fatalf("Unlink = %v, %v", told, err)
	}
	mini.open(c, "mini")
	mini.start()
	return c, leto, mini
}

// turnOn is what an app does to take pushes from k, without asking for them
// anyway.
func (k *testCore) turnOn(device string) error {
	sub := browserSub(k.t)
	sub.Endpoint = pushBase + device
	return k.s.Subscribe(device, sub, false)
}

func (k *testCore) wantThrough(when, want string) {
	k.t.Helper()
	if got, err := k.s.Through("ipad"); err != nil || got != want {
		k.t.Errorf("%s: notifications come through %q, %v, want %q", when, got, err, want)
	}
}

// alertsPushed is how many of what k has told of the other core went to device.
func (k *testCore) alertsPushed(device string) int {
	k.t.Helper()
	n := 0
	for _, r := range k.store.Shared("core-" + k.self.Machine) {
		if r.Event == notify.EventProblems && slices.Contains(k.pushed(), device+" "+r.ID) {
			n++
		}
	}
	return n
}

// Once the first core says that there is no link, what joined it pushes to its own
// devices again, and its open apps are told to ask.
func TestDisownedCoreTakesItsDevicesBack(t *testing.T) {
	c, _, mini := endedByLeto(t)
	mini.wantThrough("before leto has said so", "leto")
	wantCode(t, mini.turnOn("ipad"), report.NotifyThroughLink)
	c.cut.Store(false)
	eventually(t, "leto disowns mini", mini.disowned)
	mini.wantToldOfAll("disowned", "joined leto"+disowns)
	mini.wantThrough("disowned", "")
	if err := mini.turnOn("ipad"); err != nil {
		t.Fatal(err)
	}
	if r := mini.send("mini", notify.Input{ID: "a"}); r.Delivered != 1 {
		t.Errorf("the next alert = %+v, want it on the iPad", r)
	}

	// Started again, it doesn't know that yet, and turns no device back.
	c.cut.Store(true)
	mini.restart(c)
	mini.wantThrough("after a restart", "")
	if r := mini.send("mini", notify.Input{ID: "b"}); r.Delivered != 1 {
		t.Errorf("after a restart the next alert = %+v, want it on the iPad", r)
	}
}

// The alert that the link has ended reaches a device that is back by then, and one
// that comes back after it.
func TestDisownedCoreTellsItsDevices(t *testing.T) {
	t.Run("before the alert", func(t *testing.T) {
		c, leto, mini := endedByLeto(t)
		c.cut.Store(false)
		eventually(t, "leto disowns mini", mini.disowned)
		if err := mini.turnOn("ipad"); err != nil {
			t.Fatal(err)
		}
		c.pass(3*time.Minute, leto)
		mini.wantTold("after 3:00", miniLost)
		eventually(t, "the iPad has the alert", func() bool { return mini.alertsPushed("ipad") == 1 })
	})
	t.Run("after it", func(t *testing.T) {
		c, leto, mini := endedByLeto(t)
		c.cut.Store(false)
		c.pass(4*time.Minute, leto)
		mini.wantTold("after 4:00", miniLost)
		if err := mini.turnOn("ipad"); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the iPad has the alert", func() bool { return mini.alertsPushed("ipad") == 1 })
		// An app renews what it has, which is no reason to tell it again.
		for range 2 {
			if err := mini.turnOn("ipad"); err != nil {
				t.Fatal(err)
			}
			c.checks(leto)
		}
		mini.wantTold("after all of it", miniLost, miniLost)
		if n := mini.alertsPushed("ipad"); n != 1 {
			t.Errorf("the iPad had %d alerts, want one", n)
		}
	})
}

// Apps are told again once the link turns out to be there.
func TestDisownedNoMore(t *testing.T) {
	c, leto, mini := watched(t)
	mini.mu.Lock()
	mini.toldOf = nil
	mini.mu.Unlock()
	leto.close()
	held, err := os.ReadFile(leto.linkPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(leto.linkPath); err != nil {
		t.Fatal(err)
	}
	leto.open(c, "leto")
	leto.start()
	mini.wantToldOfAll("disowned", "joined leto"+disowns)
	leto.close()
	if err := os.WriteFile(leto.linkPath, held, 0o600); err != nil {
		t.Fatal(err)
	}
	leto.open(c, "leto")
	leto.start()
	mini.wantToldOfAll("linked after all", "joined leto"+disowns, "joined leto")
}

// A 401 that isn't Nearhost's own says nothing of the link, whatever was said
// before it.
func TestDisownedByNobodyElse(t *testing.T) {
	stranger := func(w http.ResponseWriter, _ *http.Request) bool {
		http.Error(w, "Sign in to the proxy.", http.StatusUnauthorized)
		return true
	}
	t.Run("linked", func(t *testing.T) {
		c, leto, mini := watched(t)
		mini.mu.Lock()
		mini.toldOf = nil
		mini.mu.Unlock()
		leto.setBefore(stranger)
		c.checks(leto)
		mini.wantThrough("turned away by a proxy", "leto")
		mini.wantToldOfAll("turned away by a proxy")
	})
	t.Run("disowned", func(t *testing.T) {
		c, leto, mini := endedByLeto(t)
		c.cut.Store(false)
		eventually(t, "leto disowns mini", mini.disowned)
		leto.setBefore(stranger)
		c.checks(leto)
		mini.wantThrough("turned away by a proxy", "")
		mini.wantToldOfAll("turned away by a proxy", "joined leto"+disowns)
	})
}
