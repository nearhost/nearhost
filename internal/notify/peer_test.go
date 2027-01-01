package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

const other = "core-2" // the other core

// theirs is a record of the other core's, made at created.
func theirs(id string, created time.Time) Notification {
	return Notification{ID: id, Title: id, Priority: Normal, Source: leto, Core: other, Created: created}
}

// apply gives s the other core's records, and returns the IDs of those that
// changed.
func apply(t *testing.T, s *Store, records ...Notification) []string {
	t.Helper()
	changed, err := s.ApplyPeer(other, records)
	must(t, err)
	return ids(changed)
}

func TestApplyPeerReplacesTheCopies(t *testing.T) {
	s, c, path := tempStore(t)
	add(t, s, c, Notification{ID: "own", Core: "core-1", Source: leto})
	wantIDs(t, apply(t, s, theirs("b", c.t), theirs("a", c.t.Add(-time.Minute))), "b", "a")
	wantIDs(t, ids(s.List()), "b", "own", "a")
	wantIDs(t, ids(s.Owned("core-1")), "own")
	wantIDs(t, apply(t, s, theirs("b", c.t), theirs("a", c.t.Add(-time.Minute))))
	// A record that the other core says is this one's is not taken.
	forged := Notification{ID: "own", Title: "changed", Core: "core-1", Created: c.t}
	wantIDs(t, apply(t, s, theirs("c", c.t), forged), "c")
	wantIDs(t, ids(s.List()), "c", "own")
	if n, _ := s.Get("own"); n.Title != "" {
		t.Errorf("own = %+v, want it as it was", n)
	}
	for what, s := range map[string]*Store{"now": s, "after a restart": OpenStore(path, c.now)} {
		if got := ids(s.List()); !slices.Equal(got, []string{"c", "own"}) || !slices.Equal(ids(s.Owned("core-1")), []string{"own"}) {
			t.Errorf("%s the list is %v", what, got)
		}
	}
	apply(t, s)
	wantIDs(t, ids(OpenStore(path, c.now).List()), "own")
}

// A core with no link has the file it always had.
func TestHistoryWithoutCopiesIsAsBefore(t *testing.T) {
	s, c, path := tempStore(t)
	add(t, s, c, Notification{ID: "own", Core: "core-1", Source: leto})
	before, err := os.ReadFile(path)
	must(t, err)
	apply(t, s)
	if after, err := os.ReadFile(path); err != nil || string(after) != string(before) || strings.Contains(string(after), "copies") {
		t.Errorf("the file is %s, %v, want %s", after, err, before)
	}
}

// Each core may have a record with one ID. Both list the same one.
func TestOneIDOnBothCores(t *testing.T) {
	now := newClock().t
	record := func(core string, created time.Time) Notification {
		return Notification{ID: "a", Title: core, Core: core, Source: leto, Created: created}
	}
	for name, tc := range map[string]struct {
		one, two time.Time
		want     string
	}{
		"the earlier":        {now, now.Add(-time.Second), "core-2"},
		"the earlier, of 1":  {now.Add(-time.Second), now, "core-1"},
		"the lower, at once": {now, now, "core-1"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, own := range []string{"core-1", "core-2"} {
				s, _, _ := tempStore(t)
				mine, copied := record("core-1", tc.one), record("core-2", tc.two)
				if own == "core-2" {
					mine, copied = copied, mine
				}
				must(t, s.Add(mine))
				_, err := s.ApplyPeer(copied.Core, []Notification{copied})
				must(t, err)
				list := s.List()
				n, _ := s.Get("a")
				if len(list) != 1 || list[0].Title != tc.want || n.Title != tc.want || s.Unread() != 1 {
					t.Errorf("on %s the list is %+v, want the one of %s", own, list, tc.want)
				}
				changed, err := s.MarkRead([]string{"a"})
				must(t, err)
				if !slices.Equal(changed, []string{"a"}) || s.Unread() != 0 || !s.Owned(own)[0].Read {
					t.Errorf("on %s MarkRead = %v, want both read", own, changed)
				}
			}
		})
	}
}

// Records made at one moment are in one order on both cores.
func TestSameMomentSameOrder(t *testing.T) {
	one, c, _ := tempStore(t)
	two, _, _ := tempStore(t)
	for i := range 3 {
		must(t, one.Add(Notification{ID: fmt.Sprint("one", i), Core: "core-1", Created: c.t}))
		must(t, two.Add(Notification{ID: fmt.Sprint("two", i), Core: other, Created: c.t}))
	}
	_, err := one.ApplyPeer(other, two.Owned(other))
	must(t, err)
	_, err = two.ApplyPeer("core-1", one.Owned("core-1"))
	must(t, err)
	wantIDs(t, ids(two.List()), ids(one.List())...)
}

// Neither core's records push out the other's own, and the list stays as long
// as its clients hold it.
func TestCopiesPushOutNoOwnRecord(t *testing.T) {
	s, c, _ := tempStore(t)
	add(t, s, c, Notification{ID: "own", Core: "core-1", Source: leto})
	var many []Notification
	for i := range MaxRecords + 1 {
		many = append(many, theirs(fmt.Sprint(i), c.t))
	}
	apply(t, s, many...)
	if got := len(s.List()); got != MaxRecords {
		t.Errorf("the list has %d records, want %d", got, MaxRecords)
	}
	wantIDs(t, ids(s.Owned("core-1")), "own")
}

// What is read or delivered here of the other's records is told until that
// core says so itself.
func TestReadAndPushedGoUpUntilTold(t *testing.T) {
	s, c, path := tempStore(t)
	told := func(what string, read []string, pushed map[string]int) {
		t.Helper()
		gotRead, gotPushed := s.ReadAndPushed()
		if !slices.Equal(gotRead, read) || !maps.Equal(gotPushed, pushed) {
			t.Errorf("%s: told %v and %v, want %v and %v", what, gotRead, gotPushed, read, pushed)
		}
	}
	a, b := theirs("a", c.t), theirs("b", c.t.Add(-time.Second))
	a.Delivered = 2
	apply(t, s, a, b)
	told("at first", nil, nil)
	must(t, second(s.MarkRead([]string{"a", "b"})))
	told("once read", []string{"a", "b"}, nil)

	// The other core restarted from an older file: neither goes down here.
	a.Delivered, a.Reason = 0, ReasonPushFailed
	wantIDs(t, apply(t, s, a, b))
	told("with an older record", []string{"a", "b"}, map[string]int{"a": 2})
	s = OpenStore(path, c.now)
	told("after a restart", []string{"a", "b"}, map[string]int{"a": 2})
	if n, _ := s.Get("a"); !n.Read || n.Delivered != 2 || n.Reason != ReasonDelivered {
		t.Errorf("a = %+v, want it read and delivered", n)
	}

	a.Read, a.Delivered, a.Reason = true, 2, ReasonDelivered
	wantIDs(t, apply(t, s, a, b))
	told("once it knows", []string{"b"}, nil)
	apply(t, s, a)
	told("once b is gone", nil, nil)
}

// load settles only this core's own pending records: the other's may be on
// their way yet.
func TestLoadLeavesCopiesPending(t *testing.T) {
	s, c, path := tempStore(t)
	add(t, s, c, Notification{ID: "own", Core: "core-1", Reason: ReasonPending})
	n := theirs("a", c.t)
	n.Reason = ReasonPending
	apply(t, s, n)
	s = OpenStore(path, c.now)
	own, _ := s.Get("own")
	copied, _ := s.Get("a")
	if own.Reason != ReasonPushFailed || copied.Reason != ReasonPending {
		t.Errorf("own is %q and the copy %q", own.Reason, copied.Reason)
	}
}

// Copies in a file that can't be read could come back, so dropping them fails.
func TestCopiesOfAnUnreadableFile(t *testing.T) {
	c := newClock()
	s, _, _ := unreadable(t, c)
	if _, err := s.ApplyPeer(other, nil); err == nil {
		t.Error("copies were dropped from a file that can't be read")
	}
}

func TestStoreTellsOfChanges(t *testing.T) {
	s, c, _ := tempStore(t)
	var got []string
	s.OnChange(func(own []string) { got = append(got, fmt.Sprint(own)) })
	want := func(what string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Errorf("%s: told %q, want %q", what, got, want)
		}
		got = nil
	}
	add(t, s, c, Notification{ID: "own", Core: "core-1"})
	want("Add", "[own]")
	must(t, s.Update("own", func(n *Notification) { n.Delivered = 1 }))
	want("Update", "[own]")
	apply(t, s, theirs("a", c.t))
	want("ApplyPeer", "[]")
	apply(t, s, theirs("a", c.t))
	want("the same again")
	must(t, second(s.MarkRead(nil)))
	want("MarkRead", "[own]", "[]")
	must(t, second(s.MarkRead(nil)))
	want("MarkRead of nothing")
}

// subs is the devices a State would hold, each at endpointBase and its ID.
func subs(t *testing.T, key string, ids ...string) map[string]PushDevice {
	t.Helper()
	out := map[string]PushDevice{}
	for _, id := range ids {
		sub := browserSub(t, endpointBase+id)
		out[id] = PushDevice{Sub: &sub, Key: key}
	}
	return out
}

func deviceIDs(t *testing.T, s *PushStore, paired ...string) []string {
	t.Helper()
	list, err := s.Subscribed(paired)
	must(t, err)
	var out []string
	for _, d := range list {
		id := d.DeviceID
		if d.Peer {
			id = "their " + id
		}
		out = append(out, id)
	}
	return out
}

func TestPeersDevices(t *testing.T) {
	s, c, path := tempPush(t)
	must(t, s.Subscribe("phone", browserSub(t, endpointBase+"phone")))
	must(t, s.Subscribe("revoked", browserSub(t, endpointBase+"revoked")))
	key, err := s.PublicKey()
	must(t, err)
	devices := subs(t, key, "phone", "b", "a") // each core may have a device with one ID
	must(t, s.SetPeer(devices))
	want := []string{"phone", "their a", "their b", "their phone"}
	wantIDs(t, deviceIDs(t, s, "phone"), want...)
	wantIDs(t, deviceIDs(t, OpenPushStore(path, c.now), "phone"), want...)

	// What this core does with its own leaves the other's.
	must(t, s.Forget("a"))
	must(t, s.Prune(func() ([]string, error) { return []string{"phone"}, nil }))
	must(t, s.Unsubscribe("b"))
	wantIDs(t, deviceIDs(t, s, "phone"), want...)
	if _, ok := s.data.Devices["revoked"]; ok {
		t.Error("the revoked device is held")
	}
	// Neither status nor the file's readers take them for this core's.
	if seen, err := s.Seen(); err != nil || len(seen) != 1 {
		t.Errorf("Seen = %d devices, %v, want 1", len(seen), err)
	}

	// One that is not there any more goes, and with no link all do.
	delete(devices, "a")
	must(t, s.SetPeer(devices))
	wantIDs(t, deviceIDs(t, s, "phone"), "phone", "their b", "their phone")
	must(t, s.SetPeer(nil))
	wantIDs(t, deviceIDs(t, s, "phone"), "phone")
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), "peer") {
		t.Errorf("the file still has a part for the other core: %v", err)
	}
}

// A subscription made for another key can't be pushed to with this core's.
func TestPeersDevicesOfAnotherKey(t *testing.T) {
	s, _, _ := tempPush(t)
	_, err := s.PublicKey()
	must(t, err)
	must(t, s.SetPeer(subs(t, "another", "a")))
	wantIDs(t, deviceIDs(t, s))
}

func TestOwnDevicesForThePeer(t *testing.T) {
	s, _, _ := tempPush(t)
	sub := browserSub(t, endpointBase+"phone")
	must(t, s.Subscribe("phone", sub))
	must(t, s.Subscribe("revoked", browserSub(t, endpointBase+"revoked")))
	must(t, s.SetSettings("phone", Settings{Off: []string{EventOpened}}))
	must(t, s.SetSettings("no pushes", Settings{}))
	must(t, s.Result("phone", endpointBase+"phone", "refused"))
	key, devices, gone, err := s.Own([]string{"phone", "no pushes"})
	must(t, err)
	public, _ := s.PublicKey()
	want := map[string]PushDevice{"phone": {Sub: &sub, Key: key, Settings: Settings{Off: []string{EventOpened}, Muted: []Mute{}}}}
	if key != public || !reflect.DeepEqual(devices, want) || len(gone) != 0 {
		t.Errorf("Own = %+v and %v, want the phone without how its pushes went", devices, gone)
	}
}

// A subscription of the other core's that ended is told until that core has
// it no more, and isn't taken back from what it said before it heard.
func TestPeersSubscriptionGone(t *testing.T) {
	s, c, path := tempPush(t)
	key, err := s.PublicKey()
	must(t, err)
	old := subs(t, key, "phone", "tablet")
	must(t, s.SetPeer(old))
	told := func(what string, want ...GoneSub) {
		t.Helper()
		if _, _, gone, err := s.Own(nil); err != nil || !slices.Equal(gone, want) {
			t.Errorf("%s: gone = %v, %v, want %v", what, gone, err, want)
		}
	}
	ended := GoneSub{Device: "phone", Endpoint: endpointBase + "phone"}
	must(t, s.peerGone("phone", "https://web.push.apple.com/another"))
	told("another endpoint")
	must(t, s.peerGone("phone", ended.Endpoint))
	told("ended", ended)
	s = OpenPushStore(path, c.now)
	must(t, s.SetPeer(old))
	told("not heard yet", ended)
	wantIDs(t, deviceIDs(t, s), "their tablet")

	renewed := maps.Clone(old)
	maps.Copy(renewed, subs(t, key, "phone"))
	renewed["phone"].Sub.Endpoint += "-new"
	must(t, s.SetPeer(renewed))
	told("subscribed anew")
	wantIDs(t, deviceIDs(t, s), "their phone", "their tablet")
}

func TestPeersTokens(t *testing.T) {
	s, c, path := tempTokens(t)
	elsewhere, _, _ := tempTokens(t)
	own, theirs := addToken(t, s, "ci"), addToken(t, elsewhere, "backup")
	hashes, err := elsewhere.Hashes()
	must(t, err)
	if len(hashes) != 1 || hashes[0].Name != "backup" || strings.Contains(fmt.Sprint(hashes), theirs) {
		t.Errorf("Hashes = %v", hashes)
	}
	must(t, s.SetPeer(hashes))
	for what, s := range map[string]*Tokens{"now": s, "after a restart": OpenTokens(path, c.now)} {
		for token, want := range map[string]string{own: "ci", theirs: "backup"} {
			if name, ok := s.Check(token); !ok || name != want {
				t.Errorf("%s Check = %q, %v, want %s", what, name, ok, want)
			}
		}
	}
	list, err := s.List()
	if err != nil || len(list) != 1 || list[0].Name != "ci" {
		t.Errorf("List = %v, %v, want this core's own", list, err)
	}
	if again, err := s.Hashes(); err != nil || len(again) != 1 || again[0].Name != "ci" {
		t.Errorf("Hashes = %v, %v, want this core's own", again, err)
	}
	err = s.Remove("backup")
	wantCode(t, "Remove of the other's", err, report.LinkOtherToken)
	if m, _ := report.As(err); len(m.Fix) != 1 || m.Fix[0].Command != "nearhost notify token remove backup" {
		t.Errorf("the steps are %+v", m.Fix)
	}
	wantCode(t, "Remove of nobody's", s.Remove("nobody"), report.NotifyTokenUnknown)

	// Adding and removing leave the other's, and one of the same name is this
	// core's to remove.
	addToken(t, s, "backup")
	must(t, s.Remove("backup"))
	must(t, s.Remove("ci"))
	if _, ok := s.Check(theirs); !ok {
		t.Error("the other core's token went too")
	}
	must(t, s.SetPeer(nil))
	if _, ok := s.Check(theirs); ok {
		t.Error("the other core's token passes with no link")
	}
}

// With nothing of another core's, nothing is written.
func TestNoPeerMakesNoFiles(t *testing.T) {
	tokens, _, tokensPath := tempTokens(t)
	push, _, pushPath := tempPush(t)
	store, _, storePath := tempStore(t)
	must(t, tokens.SetPeer(nil))
	must(t, push.SetPeer(nil))
	apply(t, store)
	for _, path := range []string{tokensPath, pushPath, storePath} {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s was made", path)
		}
	}
}

func TestCleanCopy(t *testing.T) {
	good := theirs("a", newClock().t)
	n := good
	n.Title, n.Link, n.Delivered = "Disk\x1b[2J full\n", "javascript:alert(1)", 2
	n, err := CleanCopy(n)
	if err != nil || strings.ContainsAny(n.Title, "\x1b\n") || n.Link != "" || n.Delivered != 2 {
		t.Errorf("CleanCopy = %+v, %v", n, err)
	}
	for what, spoil := range map[string]func(*Notification){
		"no ID":         func(n *Notification) { n.ID = "" },
		"a bad ID":      func(n *Notification) { n.ID = "a b" },
		"no title":      func(n *Notification) { n.Title = " " },
		"no time":       func(n *Notification) { n.Created = time.Time{} },
		"no priority":   func(n *Notification) { n.Priority = "" },
		"no sender":     func(n *Notification) { n.Source = Source{} },
		"less than one": func(n *Notification) { n.Delivered = -1 },
	} {
		bad := good
		spoil(&bad)
		if _, err := CleanCopy(bad); err == nil {
			t.Errorf("%s was taken", what)
		}
	}
}

// fromPeer has w take the other core's records, as a State brings them.
func (w *world) fromPeer(records ...Notification) {
	w.t.Helper()
	must(w.t, w.ApplyPeer(other, records))
}

func TestPushesGoToThePeersDevicesToo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		key, err := w.push.PublicKey()
		must(t, err)
		devices := subs(t, key, "tablet", "muted")
		muted := devices["muted"]
		muted.Settings.Muted = []Mute{{Source: leto, All: true}}
		devices["muted"] = muted
		must(t, w.push.SetPeer(devices))
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 2})
		w.wantPushes("phone a", "tablet a")
		// The other core tests its own devices, and is not told of the results.
		if r, err := w.SendTest(t.Context(), "tablet"); err != nil || r.Reason != ReasonNoDevices {
			t.Errorf("SendTest = %+v, %v", r, err)
		}

		w.pusher.mu.Lock()
		w.pusher.answer = func(_ context.Context, device string, _ int) (Outcome, error) {
			if device == "tablet" {
				return Gone, errors.New("gone")
			}
			return Took, nil
		}
		w.pusher.mu.Unlock()
		w.wantResult(w.send(Input{ID: "b"}), Result{ID: "b", Delivered: 1})
		synctest.Wait()
		if _, _, gone, err := w.push.Own(nil); err != nil || len(gone) != 1 || gone[0].Device != "tablet" {
			t.Errorf("gone = %v, %v, want the tablet", gone, err)
		}
		w.wantResult(w.send(Input{ID: "c"}), Result{ID: "c", Delivered: 1})
	})
}

// A device of each core may have one ID, and only this core's can be showing
// its app.
func TestAPeersDeviceIsNotTakenForOnesOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		key, err := w.push.PublicKey()
		must(t, err)
		devices := subs(t, key, "phone")
		devices["phone"].Sub.Endpoint = endpointBase + "theirs"
		must(t, w.push.SetPeer(devices))
		w.SetVisible("phone", true)
		w.onPublish = func(n Notification) { w.Shown("phone", n.ID) }
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 2})
		w.wantPushes("theirs a")
	})
}

// A recovery is pushed when the failure was pushed by the other core.
func TestRecoveryAfterThePeersFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		down := theirs("down", time.Now())
		down.Key, down.Delivered = "disk", 1
		w.fromPeer(down)
		w.wantPublished("down 1 ")
		time.Sleep(time.Second)
		w.wantResult(w.send(Input{ID: "up", Key: "disk", Priority: Low}), Result{ID: "up", Delivered: 1})
		wantIDs(t, ids(w.store.List()), "up")
	})
}

// A newer record ends the pushes of an older one of its group, whichever core
// made it, and an older one doesn't.
func TestThePeersNewerRecordEndsPushes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = retrying(-1)
		before := theirs("before", time.Now())
		before.Key = "disk"
		time.Sleep(time.Second)
		w.send(Input{ID: "down", Key: "disk"})
		w.fromPeer(before)
		synctest.Wait()
		if w.underWay() != 1 {
			t.Fatal("an older record ended the pushes")
		}
		time.Sleep(time.Second)
		up := theirs("up", time.Now())
		up.Key, up.Priority, up.Delivered = "disk", Low, 1
		w.fromPeer(before, up)
		synctest.Wait()
		if w.underWay() != 0 {
			t.Error("the pushes go on")
		}
		// The older ones are hidden in every list, and so not published.
		w.wantPublished("down 0 pending", "up 1 ")
	})
}

// A repeat that reaches the core that has only a copy sends nothing.
func TestThePeersIDIsKnown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		n := theirs("a", time.Now())
		n.Delivered = 1
		w.fromPeer(n)
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Delivered: 1})
		// The same ID from another machine is another notification, and is
		// known when it comes again.
		first := w.sendFrom(mini, Input{ID: "a"})
		if first.ID == "a" || first.Duplicate || w.sendFrom(mini, Input{ID: "a"}) != (Result{ID: first.ID, Duplicate: true, Delivered: 1}) {
			t.Errorf("the other machine's = %+v", first)
		}
	})
}

// Each of two records with one ID is known to its own sender.
func TestOneIDOfTwoSourcesOnTwoCores(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		earlier := theirs("a", time.Now())
		time.Sleep(time.Second)
		w.sendFrom(mini, Input{ID: "a"}) // while the two can't speak
		w.fromPeer(earlier)
		for _, src := range []Source{leto, mini} {
			if r := w.sendFrom(src, Input{ID: "a"}); !r.Duplicate || r.ID != "a" {
				t.Errorf("a repeat from %s = %+v", src.Name, r)
			}
		}
		w.wantPushes("phone a")
	})
}

// The apps hear of what the other core says is read, in one message, and of
// what else has changed.
func TestPublishingWhatThePeerSays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.send(Input{ID: "own"})
		w.send(Input{ID: "own2"})
		a, b := theirs("a", time.Now()), theirs("b", time.Now().Add(-time.Second))
		w.fromPeer(a, b)
		w.mu.Lock()
		w.published = nil
		w.mu.Unlock()
		a.Read, b.Delivered = true, 1
		w.fromPeer(a, b)
		must(t, w.ApplyOwn([]string{"own", "a", "unknown"}, map[string]int{"own2": 3, "own": 1}))
		w.wantPublished("b 1 ", "own2 3 ")
		w.mu.Lock()
		read := slices.Clone(w.read)
		w.mu.Unlock()
		wantIDs(t, read, "a", "own")
		w.wantRecord("own2", 3, ReasonDelivered)
		// It never goes down.
		must(t, w.ApplyOwn(nil, map[string]int{"own2": 1}))
		w.wantRecord("own2", 3, ReasonDelivered)
	})
}

// A push here that fails doesn't undo one that the other core says it made.
func TestDeliveredByThePeerMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = retrying(-1)
		w.send(Input{ID: "a"})
		must(t, w.ApplyOwn(nil, map[string]int{"a": 2}))
		time.Sleep(retryFor + time.Minute)
		synctest.Wait()
		if w.underWay() != 0 {
			t.Fatal("the delivery goes on")
		}
		w.wantRecord("a", 2, ReasonDelivered)
	})
}

// A single record, as one core sends it to the other at once.
func TestApplyPeerRecord(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		a, b := theirs("a", time.Now()), theirs("b", time.Now().Add(-time.Second))
		w.fromPeer(a, b)
		must(t, second(w.store.MarkRead([]string{"b"})))
		b.Delivered = 2
		must(t, w.ApplyPeerRecord(other, b))
		must(t, w.ApplyPeerRecord(other, theirs("c", time.Now())))
		wantIDs(t, ids(w.store.List()), "c", "a", "b")
		if n, _ := w.store.Get("b"); !n.Read || n.Delivered != 2 {
			t.Errorf("b = %+v, want it read and delivered", n)
		}
		// One sent before what this core has by now.
		b.Delivered, b.Reason = 0, ReasonPending
		must(t, w.ApplyPeerRecord(other, b))
		w.wantRecord("b", 2, ReasonDelivered)
		own := Notification{ID: "forged", Title: "x", Core: "core-1", Created: time.Now()}
		if err := w.ApplyPeerRecord(other, own); err != nil {
			t.Fatal(err)
		}
		if _, ok := w.store.Get("forged"); ok {
			t.Error("the other core made a record of this one's")
		}
	})
}

// The parts of the other core are in files that other releases read too.
func TestPeerPartsAreApart(t *testing.T) {
	s, c, path := tempStore(t)
	add(t, s, c, Notification{ID: "own", Core: "core-1"})
	apply(t, s, theirs("a", c.t))
	data, err := os.ReadFile(path)
	must(t, err)
	var old struct {
		Notifications []Notification `json:"notifications"`
	}
	must(t, json.Unmarshal(data, &old))
	wantIDs(t, ids(old.Notifications), "own")
}
