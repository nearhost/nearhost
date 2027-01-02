package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
)

// ask has k's core say that a request waits for its user, from a machine as k
// calls it.
func (k *testCore) ask(id, machine string) {
	k.notes.SendOwn(notify.Notification{
		ID: id, Title: "A request", Link: "/approve/" + id, Approval: id, Priority: notify.High,
		Event: notify.EventRequests, Source: notify.Source{Name: machine},
	})
}

// seenAs is what n says of where it is from and leads.
func seenAs(n notify.Notification, from string) string {
	return strings.Join([]string{"link " + n.Link, "approval " + n.Approval, "on " + n.Source.Name, "from " + from}, ", ")
}

// wantPushed waits for the push of the record with id by k, and checks it.
func (k *testCore) wantPushed(id, want string) {
	k.t.Helper()
	got := ""
	eventually(k.t, k.self.Machine+" has pushed "+id, func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		i := slices.IndexFunc(k.shared.shown, func(n notify.Notification) bool { return n.ID == id })
		if i >= 0 {
			got = seenAs(k.shared.shown[i], "")
		}
		return i >= 0
	})
	if got != want {
		k.t.Errorf("%s pushed %s as\n%s, want\n%s", k.self.Machine, id, got, want)
	}
}

// wantListed waits until k lists the record with id, and checks it.
func (k *testCore) wantListed(id, want string) {
	k.t.Helper()
	got := ""
	eventually(k.t, k.self.Machine+" lists "+id, func() bool {
		list := k.notes.List()
		i := slices.IndexFunc(list, func(n notify.Seen) bool { return n.ID == id })
		if i >= 0 {
			got = seenAs(list[i].Notification, list[i].From)
		}
		return i >= 0
	})
	if got != want {
		k.t.Errorf("%s lists %s as\n%s, want\n%s", k.self.Machine, id, got, want)
	}
}

// A request opens on the core that it waits on, whichever core lists or pushes
// it, and each core calls its machine by its own name. leto calls mini
// build-mac.
func TestSeenOnBothCores(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	inStep(t, leto, mini)

	mini.ask("m1", "mini")
	on := mini.self.URL
	mini.wantPushed("m1", "link "+on+"/approve/m1, approval , on build-mac, from ")
	leto.wantListed("m1", "link "+on+"/approve/m1, approval , on build-mac, from mini")
	mini.wantListed("m1", "link /approve/m1, approval m1, on mini, from ")
	if n, _ := leto.store.Get("m1"); n.Link != "/approve/m1" || n.Approval != "m1" {
		t.Errorf("leto keeps the link %q and approval %q, want them as mini gave them", n.Link, n.Approval)
	}

	// leto can't push, so mini pushes leto's to leto's own phone.
	leto.setOnPush(cannotPush)
	leto.ask("l1", "build-mac")
	mini.wantPushed("l1", "link /approve/l1, approval l1, on build-mac, from ")
	leto.wantListed("l1", "link /approve/l1, approval l1, on build-mac, from ")
	mini.wantListed("l1", "link "+leto.self.URL+"/approve/l1, approval , on mini, from leto")
}

// A device of mini's, which joined leto, is shown what is leto's with leto's
// address, whichever pushes it.
func TestSeenOnADeviceOfTheCoreThatJoined(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	mini.pair("tablet")
	inStep(t, leto, mini)
	want := "link " + leto.self.URL + "/approve/%, approval , on mini, from "
	leto.ask("l1", "build-mac")
	leto.wantPushed("l1", strings.ReplaceAll(want, "%", "l1"))
	leto.setOnPush(cannotPush)
	leto.ask("l2", "build-mac")
	mini.wantPushed("l2", strings.ReplaceAll(want, "%", "l2"))

	// While leto can't say where it is, its request leads nowhere.
	leto.setOnPush(nil)
	leto.mu.Lock()
	leto.selfErr = errors.New("not on the network")
	leto.mu.Unlock()
	leto.ask("l3", "build-mac")
	leto.wantPushed("l3", "link , approval , on mini, from ")
}

// What is shown follows the link as its file now is.
func TestSeenFollowsTheLink(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	mini.ask("m1", "mini")
	leto.wantListed("m1", "link "+mini.self.URL+"/approve/m1, approval , on build-mac, from mini")
	whole, err := os.ReadFile(leto.linkPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ file, want string }{
		{"{damaged", "link , approval , on build-mac, from "},
		{strings.Replace(string(whole), mini.self.URL, "https://nearhost.apollo.example.dev/", 1), "link https://nearhost.apollo.example.dev/approve/m1, approval , on build-mac, from mini"},
	} {
		if err := os.WriteFile(leto.linkPath, []byte(c.file), 0o600); err != nil {
			t.Fatal(err)
		}
		leto.wantListed("m1", c.want)
	}
	if _, err := leto.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	if o, linked := leto.s.OtherCore(); linked || o.Core != "" {
		t.Errorf("once unlinked the other core is %+v", o)
	}
}

// holdList has k's machines take until the function it returns is called to be
// listed.
func (k *testCore) holdList() (release func()) {
	held := make(chan struct{})
	k.mu.Lock()
	defer k.mu.Unlock()
	k.shared.listed = 0
	k.shared.onList = func(ctx context.Context) {
		select {
		case <-held:
		case <-ctx.Done():
		}
	}
	release = sync.OnceFunc(func() { close(held) })
	k.t.Cleanup(release)
	return release
}

// Those that wait for the first list of the machines share it.
func TestMachinesAreFirstListedOnce(t *testing.T) {
	c := newCores(t)
	leto := c.add("leto", "ca")
	leto.shared.machines = []Machine{{Name: "leto"}}
	release := leto.holdList()
	leto.start()
	var waiting sync.WaitGroup
	for range 5 {
		waiting.Go(func() {
			if list := leto.s.ownMachines(t.Context()); len(list) != 1 {
				t.Errorf("the machines are %v", list)
			}
		})
	}
	eventually(t, "all wait", func() bool {
		stacks := make([]byte, 1<<20)
		return strings.Count(string(stacks[:runtime.Stack(stacks, true)]), ").ownMachines(") == 5
	})
	release()
	waiting.Wait()
	leto.mu.Lock()
	defer leto.mu.Unlock()
	if leto.shared.listed != 1 {
		t.Errorf("listed %d times, want once", leto.shared.listed)
	}
}

// restartedUnlisted is two linked cores, of which leto has just started again and
// has yet to list its machines. The tablet is mini's.
func restartedUnlisted(t *testing.T) (leto, mini *testCore, release func()) {
	t.Helper()
	c, leto, mini := linkedCores(t, time.Hour)
	mini.pair("tablet")
	inStep(t, leto, mini)
	leto.close()
	release = leto.holdList()
	leto.open(c, "leto")
	leto.start()
	return leto, mini, release
}

// within waits for f no longer than that, and for what it holds up besides once
// release is called.
func within(t *testing.T, what string, limit time.Duration, release, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(limit):
		t.Errorf("%s takes over %v", what, limit)
		release()
		<-done
	}
}

// A push waits for the machines' first list for 2 seconds at most, and then has
// the name that this core has. Later ones have the other core's.
func TestPushWaitsLittleForTheMachines(t *testing.T) {
	leto, _, release := restartedUnlisted(t)
	within(t, "a send", 5*time.Second, release, func() {
		if r := leto.send("build-mac", notify.Input{ID: "a"}); r.Delivered != 1 {
			t.Errorf("the send = %+v", r)
		}
	})
	leto.wantPushed("a", "link , approval , on build-mac, from ")
	release()
	eventually(t, "leto has listed its machines", func() bool { return leto.s.own.Load() != nil })
	leto.send("build-mac", notify.Input{ID: "b"})
	leto.wantPushed("b", "link , approval , on mini, from ")
}

// The other core's call to push is answered in its 3 seconds, with names that
// are waited for among them.
func TestPushRouteWaitsLittleForTheMachines(t *testing.T) {
	leto, mini, release := restartedUnlisted(t)
	within(t, "/push", pushAnswerWithin+time.Second, release, func() {
		status, got := leto.call(mini, http.MethodPost, "/push", pushJSON(t, pushBase+"tablet", "core-mini", "a"))
		if status != http.StatusOK || strings.TrimSpace(got) != `{"outcome":"took"}` {
			t.Errorf("/push = %d %s", status, got)
		}
	})
}

// So is what a machine of the other core sends, which that one's command waits
// for, and a new record of its. The record has the name that this core has for its
// machine once that is known.
func TestSendAndRecordRoutesWaitLittleForTheMachines(t *testing.T) {
	leto, mini, release := restartedUnlisted(t)
	within(t, "/send", listWithin+time.Second, release, func() {
		if status, got := leto.call(mini, http.MethodPost, "/send", `{"machine":"mini","input":{"id":"s","title":"x"}}`); status != http.StatusOK || !strings.Contains(got, `"delivered":1`) {
			t.Errorf("/send = %d %s", status, got)
		}
	})
	record, err := json.Marshal(recordBody{Record: notify.Shared{Notification: notify.Notification{
		ID: "r", Title: "x", Priority: notify.Normal, Core: "core-mini", Created: time.Now(), Source: notify.Source{Kind: notify.FromMachine, Name: "mini"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	within(t, "/record", time.Second, release, func() {
		if status, got := leto.call(mini, http.MethodPost, "/record", string(record)); status != http.StatusNoContent {
			t.Errorf("/record = %d %s", status, got)
		}
	})
	if n, ok := leto.store.Get("r"); !ok || n.Source.Name != "mini" {
		t.Errorf("leto lists %+v", n)
	}
	mini.send("mini", notify.Input{ID: "b"})
	release()
	eventually(t, "leto has listed its machines", func() bool { return leto.s.own.Load() != nil })
	eventually(t, "leto calls mini's machine build-mac", func() bool {
		n, ok := leto.store.Get("b")
		return ok && n.Source.Name == "build-mac"
	})
	if status, got := leto.call(mini, http.MethodPost, "/send", `{"machine":"mini","input":{"id":"t","title":"x"}}`); status != http.StatusOK {
		t.Errorf("/send = %d %s", status, got)
	}
	if n, _ := leto.store.Get("t"); n.Source.Name != "build-mac" {
		t.Errorf("leto lists %+v", n)
	}
}

// What was sent before this core had listed its machines is kept by the other
// core's name for the sender. Sent again once this one has its own name for it,
// it is still the same. Another sender's with its ID is another.
func TestSendAgainOnceTheMachinesAreListed(t *testing.T) {
	leto, mini, release := restartedUnlisted(t)
	send := func(id string) notify.Result {
		t.Helper()
		status, body := leto.call(mini, http.MethodPost, "/send", `{"machine":"mini","input":{"id":"`+id+`","title":"x"}}`)
		var r notify.Result
		if err := json.Unmarshal([]byte(body), &r); status != http.StatusOK || err != nil {
			t.Fatalf("/send = %d %s", status, body)
		}
		return r
	}
	first := send("s")
	release()
	eventually(t, "leto has listed its machines", func() bool { return leto.s.own.Load() != nil })
	if again := send("s"); again.ID != first.ID {
		t.Errorf("sent again it is %q, want %q as at first", again.ID, first.ID)
	}
	leto.send("hera", notify.Input{ID: "h"})
	if r := send("h"); r.ID == "h" {
		t.Error("mini's has the ID of hera's")
	}
	if got := leto.ids(); len(got) != 3 {
		t.Errorf("leto lists %q, want s, h and another", got)
	}
}

// This core may have a machine of its own with the name that the other one gives
// the sender. What that one sent is no reason to keep back the other's alert.
func TestSendWithTheIDOfANamesake(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.mu.Lock()
	leto.shared.machines = []Machine{{Name: "leto", Keys: []string{"ssh-ed25519 L"}}, {Name: "mini", Keys: []string{"ssh-ed25519 N"}}}
	leto.mu.Unlock()
	leto.s.ConfigChanged()
	eventually(t, "leto has listed its own mini", func() bool {
		own := leto.s.own.Load()
		return own != nil && slices.ContainsFunc(*own, func(m Machine) bool { return m.Name == "mini" })
	})
	leto.send("mini", notify.Input{ID: "backup"})
	status, body := leto.call(mini, http.MethodPost, "/send", `{"machine":"mini","input":{"id":"backup","title":"x"}}`)
	var r notify.Result
	if err := json.Unmarshal([]byte(body), &r); status != http.StatusOK || err != nil {
		t.Fatalf("/send = %d %s", status, body)
	}
	if n, _ := leto.store.Get(r.ID); r.Duplicate || r.ID == "backup" || n.Source.Name != "mini (mini)" {
		t.Errorf("/send = %+v, listed from %q, want an alert of its own from mini (mini)", r, n.Source.Name)
	}
}

// A call that outlives the link leaves nothing of it for the next one.
func TestHelloThatOutlivesTheLink(t *testing.T) {
	leto, mini, release := restartedUnlisted(t)
	token := mini.peer().Token
	answered := make(chan int, 1)
	go func() {
		answered <- leto.direct(http.MethodPost, "/hello", `{"digest":"another"}`, token)
	}()
	eventually(t, "the loop and the call wait for the machines", func() bool {
		stacks := make([]byte, 1<<20)
		return strings.Count(string(stacks[:runtime.Stack(stacks, true)]), ").ownMachines(") == 1 &&
			strings.Count(string(stacks[:runtime.Stack(stacks, true)]), ").serveHello(") == 1
	})
	if _, err := leto.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	release()
	<-answered
	leto.s.mu.Lock()
	defer leto.s.mu.Unlock()
	if leto.s.failedOn != (offer{}) {
		t.Errorf("leto keeps that it lacks %+v", leto.s.failedOn)
	}
}

// A record that claims to be leto's own is pushed as leto has it, and once leto
// has it no more, with nothing to open.
func TestPushRouteKnowsItsOwnRecords(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond) // a record that comes after the State waits for a check
	leto.ask("l1", "leto")                               // no device has it yet
	leto.pair("phone")
	inStep(t, leto, mini)
	for id, want := range map[string]string{
		"l1":   "link /approve/l1, approval l1, on leto, from ",
		"gone": "link , approval , on apollo, from ",
	} {
		body, err := json.Marshal(pushBody{Endpoint: pushBase + "phone", Record: notify.Notification{
			ID: id, Title: "x", Link: "/approve/forged", Approval: "forged", Priority: notify.High, Core: "core-leto",
			Source: notify.Source{Kind: notify.FromNearhost, Name: "apollo"}, Created: time.Now(),
		}})
		if err != nil {
			t.Fatal(err)
		}
		if status, got := leto.call(mini, http.MethodPost, "/push", string(body)); status != http.StatusOK {
			t.Errorf("%s = %d %s", id, status, got)
		}
		leto.wantPushed(id, want)
	}
}
