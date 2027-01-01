package link

import (
	"errors"
	"os"
	"slices"
	"strings"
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
