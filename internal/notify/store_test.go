package notify

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"
)

// clock is a time a test moves by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newClock() *clock { return &clock{time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)} }

var leto = Source{Kind: FromMachine, Name: "leto"}

// add stores a record made at the clock's time, then moves the clock on a
// second so the order is plain.
func add(t *testing.T, s *Store, c *clock, n Notification) {
	t.Helper()
	n.Created = c.t
	if err := s.Add(n); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(time.Second)
}

func ids(list []Notification) []string {
	var out []string
	for _, n := range list {
		out = append(out, n.ID)
	}
	return out
}

func wantIDs(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("IDs = %v, want %v", got, want)
	}
}

func tempStore(t *testing.T) (*Store, *clock, string) {
	t.Helper()
	c := newClock()
	path := filepath.Join(t.TempDir(), "data", "notifications.json")
	return OpenStore(path, c.now), c, path
}

func TestStoreKeepsFiveHundred(t *testing.T) {
	s, c, _ := tempStore(t)
	for i := range 501 {
		add(t, s, c, Notification{ID: strconv.Itoa(i), Source: leto})
	}
	if _, ok := s.Get("0"); ok {
		t.Error("the first of 501 is still there")
	}
	if _, ok := s.Get("1"); !ok {
		t.Error("the second of 501 was dropped")
	}
	if got := len(s.List()); got != 500 {
		t.Errorf("List has %d records, want 500", got)
	}
}

func TestStoreDropsAfterThirtyDays(t *testing.T) {
	s, c, path := tempStore(t)
	add(t, s, c, Notification{ID: "old", Source: leto})
	c.t = c.t.Add(29 * 24 * time.Hour)
	add(t, s, c, Notification{ID: "new", Source: leto})
	wantIDs(t, ids(s.List()), "new", "old")

	c.t = c.t.Add(24 * time.Hour)
	if _, ok := s.Get("old"); ok {
		t.Error("a record over 30 days old is still there")
	}
	wantIDs(t, ids(s.List()), "new")
	if got := s.Unread(); got != 1 {
		t.Errorf("Unread = %d, want 1", got)
	}
	wantIDs(t, ids(OpenStore(path, c.now).List()), "new")
}

func TestListShowsNewestForAKey(t *testing.T) {
	s, c, _ := tempStore(t)
	apollo := Source{Kind: FromMachine, Name: "apollo"}
	token := Source{Kind: FromToken, Name: "leto"}
	add(t, s, c, Notification{ID: "down", Source: leto, App: "web", Key: "up"})
	add(t, s, c, Notification{ID: "other-machine", Source: apollo, App: "web", Key: "up"})
	add(t, s, c, Notification{ID: "other-kind", Source: token, App: "web", Key: "up"})
	add(t, s, c, Notification{ID: "other-app", Source: leto, App: "db", Key: "up"})
	add(t, s, c, Notification{ID: "no-key-1", Source: leto, App: "web"})
	add(t, s, c, Notification{ID: "no-key-2", Source: leto, App: "web"})
	add(t, s, c, Notification{ID: "recovered", Source: leto, App: "web", Key: "up"})

	wantIDs(t, ids(s.List()), "recovered", "no-key-2", "no-key-1", "other-app", "other-kind", "other-machine")
	if got := s.Unread(); got != 6 {
		t.Errorf("Unread = %d, want 6: a replaced record doesn't count", got)
	}
	if n, ok := s.Latest(leto, "web", "up"); !ok || n.ID != "recovered" {
		t.Errorf("Latest = %q, %v; want recovered", n.ID, ok)
	}
	if n, ok := s.Latest(apollo, "web", "up"); !ok || n.ID != "other-machine" {
		t.Errorf("Latest = %q, %v; want other-machine", n.ID, ok)
	}
	if _, ok := s.Latest(leto, "web", "nothing"); ok {
		t.Error("Latest found a key never used")
	}
	if _, ok := s.Latest(leto, "web", ""); ok {
		t.Error("Latest grouped records with no key")
	}
}

// Records can arrive out of order, so newest goes by Created.
func TestStoreOrdersByCreated(t *testing.T) {
	s, c, _ := tempStore(t)
	for _, n := range []Notification{
		{ID: "newer", Source: leto, Key: "k", Created: c.t},
		{ID: "older", Source: leto, Key: "k", Created: c.t.Add(-time.Minute)},
		{ID: "oldest", Source: leto, Created: c.t.Add(-time.Hour)},
	} {
		if err := s.Add(n); err != nil {
			t.Fatal(err)
		}
	}
	wantIDs(t, ids(s.List()), "newer", "oldest")
	if n, _ := s.Latest(leto, "", "k"); n.ID != "newer" {
		t.Errorf("Latest = %q, want newer", n.ID)
	}
}

func TestStoreMarkRead(t *testing.T) {
	s, c, _ := tempStore(t)
	for _, id := range []string{"a", "b", "c"} {
		add(t, s, c, Notification{ID: id, Source: leto})
	}
	changed, err := s.MarkRead([]string{"b", "unknown"})
	if err != nil {
		t.Fatal(err)
	}
	wantIDs(t, changed, "b")
	if got := s.Unread(); got != 2 {
		t.Errorf("Unread = %d, want 2", got)
	}
	changed, err = s.MarkRead([]string{})
	if err != nil || len(changed) != 0 {
		t.Fatalf("MarkRead of no IDs = %v, %v; want nothing", changed, err)
	}
	changed, err = s.MarkRead(nil)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(changed)
	wantIDs(t, changed, "a", "c")
	if got := s.Unread(); got != 0 {
		t.Errorf("Unread = %d, want 0", got)
	}
}

func TestStoreSurvivesAReopen(t *testing.T) {
	s, c, path := tempStore(t)
	want := Notification{
		ID: "a", Title: "Backup failed", Body: "exit 1\nsee log", Link: "/projects/shop",
		Priority: High, App: "backup", Key: "nightly", Source: leto, Core: "core",
		Event: "event", Approval: "approval", Expires: c.t.Add(time.Hour), Created: c.t,
		Reason: ReasonPending,
	}
	add(t, s, c, want)
	add(t, s, c, Notification{ID: "b", Source: leto})
	if err := s.Update("a", func(n *Notification) { n.Delivered, n.Reason = 2, ReasonDelivered }); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MarkRead([]string{"a"}); err != nil {
		t.Fatal(err)
	}
	want.Delivered, want.Reason, want.Read = 2, ReasonDelivered, true

	again := OpenStore(path, c.now)
	got, ok := again.Get("a")
	if !ok || got != want {
		t.Errorf("after a reopen Get = %+v, %v; want %+v", got, ok, want)
	}
	wantIDs(t, ids(again.List()), "b", "a")
	if n := again.Unread(); n != 1 {
		t.Errorf("Unread = %d, want 1", n)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("mode = %o, want 600", mode)
		}
	}
}

func TestStoreUpdateOfAGoneRecord(t *testing.T) {
	s, _, path := tempStore(t)
	called := false
	if err := s.Update("gone", func(*Notification) { called = true }); err != nil || called {
		t.Errorf("Update = %v, called %v; want nothing to happen", err, called)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("an update of nothing wrote the file: %v", err)
	}
}

// A change that can't be saved is not kept in memory, so a sender's retry is
// not taken for a duplicate.
func TestStoreKeepsNothingItCannotSave(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := newClock()
	s := OpenStore(filepath.Join(blocker, "notifications.json"), c.now)
	if err := s.Add(Notification{ID: "a", Created: c.t}); err == nil {
		t.Fatal("Add under a file succeeded")
	}
	if _, ok := s.Get("a"); ok {
		t.Error("the unsaved record was kept")
	}
}

func TestStoreSetsAsideABadFile(t *testing.T) {
	c := newClock()
	path := filepath.Join(t.TempDir(), "notifications.json")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := OpenStore(path, c.now)
	if got := s.List(); len(got) != 0 {
		t.Errorf("List = %v, want nothing", ids(got))
	}
	bad, err := os.ReadFile(path + ".bad")
	if err != nil || string(bad) != "not json" {
		t.Errorf("notifications.json.bad = %q, %v; want the old file", bad, err)
	}
	add(t, s, c, Notification{ID: "a", Source: leto})
	wantIDs(t, ids(OpenStore(path, c.now).List()), "a")
}
