package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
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

// History that can't be saved must not stop alerts: the change holds for
// this run, and the error says it was not kept.
func TestStoreHoldsWhatItCannotSave(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := newClock()
	s := OpenStore(filepath.Join(blocker, "notifications.json"), c.now)
	if err := s.Add(Notification{ID: "a", Source: leto, Key: "k", Created: c.t}); err == nil {
		t.Fatal("Add under a file succeeded")
	}
	wantIDs(t, ids(s.List()), "a")
	if _, ok := s.Get("a"); !ok {
		t.Error("Get does not see the unsaved record")
	}
	if n, ok := s.Latest(leto, "", "k"); !ok || n.ID != "a" {
		t.Errorf("Latest = %q, %v; want a", n.ID, ok)
	}
	if err := s.Update("a", func(n *Notification) { n.Delivered = 1 }); err == nil {
		t.Error("Update under a file succeeded")
	}
	if n, _ := s.Get("a"); n.Delivered != 1 {
		t.Errorf("Delivered = %d, want 1", n.Delivered)
	}
	changed, err := s.MarkRead(nil)
	if err == nil {
		t.Error("MarkRead under a file succeeded")
	}
	wantIDs(t, changed, "a")
	if got := s.Unread(); got != 0 {
		t.Errorf("Unread = %d, want 0", got)
	}
}

// badFile writes a file that is no history at a new path.
func badFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notifications.json")
	writeFile(t, path, content)
	return path
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func wantFile(t *testing.T, path, content string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != content {
		t.Errorf("%s = %q, %v; want %q", filepath.Base(path), got, err, content)
	}
}

func TestStoreSetsAsideABadFile(t *testing.T) {
	c := newClock()
	path := badFile(t, "not json")
	s := OpenStore(path, c.now)
	if got := s.List(); len(got) != 0 {
		t.Errorf("List = %v, want nothing", ids(got))
	}
	wantFile(t, path+".bad", "not json")
	if err := s.Problem(); err == nil || !strings.Contains(err.Error(), path+".bad") {
		t.Errorf("Problem = %v, want it to name %s.bad", err, path)
	}
	add(t, s, c, Notification{ID: "a", Source: leto})
	again := OpenStore(path, c.now)
	wantIDs(t, ids(again.List()), "a")
	if err := again.Problem(); err != nil {
		t.Errorf("Problem of a good file = %v", err)
	}
}

func TestStoreKeepsEarlierBadFiles(t *testing.T) {
	c := newClock()
	path := badFile(t, "first")
	OpenStore(path, c.now)
	writeFile(t, path, "second")
	OpenStore(path, c.now)
	writeFile(t, path, "third")
	s := OpenStore(path, c.now)
	wantFile(t, path+".bad", "first")
	wantFile(t, path+".bad.2", "second")
	wantFile(t, path+".bad.3", "third")
	if err := s.Problem(); err == nil || !strings.Contains(err.Error(), path+".bad.3") {
		t.Errorf("Problem = %v, want it to name the third file", err)
	}
}

func TestStoreDoesNotOverwriteWhatItCannotSetAside(t *testing.T) {
	rename = func(string, string) error { return errors.New("held") }
	t.Cleanup(func() { rename = os.Rename })
	c := newClock()
	path := badFile(t, "not json")
	s := OpenStore(path, c.now)
	if err := s.Problem(); err == nil || !strings.Contains(err.Error(), "held") {
		t.Errorf("Problem = %v, want the rename's error", err)
	}
	if err := s.Add(Notification{ID: "a", Created: c.t}); err == nil {
		t.Error("Add succeeded over a file that could not be set aside")
	}
	wantFile(t, path, "not json")
	wantIDs(t, ids(s.List()), "a")

	rename = os.Rename
	add(t, s, c, Notification{ID: "b"})
	wantFile(t, path+".bad", "not json")
	wantIDs(t, ids(OpenStore(path, c.now).List()), "b", "a")
}

func TestStoreLeavesAnUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file mode that stops this user reading")
	}
	s, c, path := tempStore(t)
	add(t, s, c, Notification{ID: "old", Source: leto})
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}

	s = OpenStore(path, c.now)
	if err := s.Problem(); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Problem = %v, want permission denied", err)
	}
	if err := s.Add(Notification{ID: "a", Created: c.t}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("Add = %v, want permission denied", err)
	}
	wantIDs(t, ids(s.List()), "a")
	if _, err := os.Stat(path + ".bad"); !os.IsNotExist(err) {
		t.Errorf("the unreadable file was set aside: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	wantFile(t, path, string(before))

	c.t = c.t.Add(time.Second)
	add(t, s, c, Notification{ID: "b"})
	if err := s.Problem(); err != nil {
		t.Errorf("Problem after a good read = %v", err)
	}
	wantIDs(t, ids(OpenStore(path, c.now).List()), "b", "a", "old")
}

// A file left readable by others is made private again by the next save.
func TestStoreMakesItsFilePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes mean nothing on Windows")
	}
	c := newClock()
	path := filepath.Join(t.TempDir(), "notifications.json")
	writeFile(t, path, `{"notifications":[]}`)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	add(t, OpenStore(path, c.now), c, Notification{ID: "a"})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("mode = %o, want 600", mode)
	}
}

func TestStoreUpdateOfCreatedReorders(t *testing.T) {
	s, c, path := tempStore(t)
	for _, id := range []string{"a", "b", "c"} {
		add(t, s, c, Notification{ID: id})
	}
	if err := s.Update("a", func(n *Notification) { n.Created = c.t }); err != nil {
		t.Fatal(err)
	}
	wantIDs(t, ids(s.List()), "a", "c", "b")
	if err := s.Update("c", func(n *Notification) { n.Created = c.t.Add(-31 * 24 * time.Hour) }); err != nil {
		t.Fatal(err)
	}
	wantIDs(t, ids(s.List()), "a", "b")
	wantIDs(t, ids(OpenStore(path, c.now).List()), "a", "b")
}

// unreadable returns a store opened while its file can't be read, which a
// folder in its place brings about on every system, and a func that puts a
// history holding records there.
func unreadable(t *testing.T, c *clock, records ...string) (*Store, string, func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notifications.json")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	s := OpenStore(path, c.now)
	if s.Problem() == nil {
		t.Fatal("a folder was read as a history")
	}
	return s, path, func() {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		var d fileData
		for _, id := range records {
			d.Notifications = append(d.Notifications, Notification{ID: id, Title: "from the file", Created: c.t.Add(-time.Minute)})
		}
		data, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, string(data))
	}
}

func TestStoreNeverSavesAnIDTwice(t *testing.T) {
	c := newClock()
	s, path, restore := unreadable(t, c, "a", "b")
	restore()
	add(t, s, c, Notification{ID: "a", Title: "sent again"})
	// The file itself is checked, as reading it would hide a repeated ID.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved fileData
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	wantIDs(t, ids(saved.Notifications), "a", "b")
	if got := saved.Notifications[0].Title; got != "sent again" {
		t.Errorf("Title = %q, want the record just added", got)
	}
}

func TestStoreSavesHeldRecordsOnRecovery(t *testing.T) {
	for name, change := range map[string]func(*Store) error{
		"Update of a gone record": func(s *Store) error { return s.Update("gone", func(*Notification) {}) },
		"MarkRead of nothing": func(s *Store) error {
			_, err := s.MarkRead([]string{"unknown"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClock()
			s, path, restore := unreadable(t, c, "old")
			if err := s.Add(Notification{ID: "held", Created: c.t}); err == nil {
				t.Fatal("Add succeeded with the file unreadable")
			}
			if err := change(s); err != nil {
				t.Errorf("a change of nothing, still unreadable = %v", err)
			}
			restore()
			if err := change(s); err != nil {
				t.Fatal(err)
			}
			wantIDs(t, ids(OpenStore(path, c.now).List()), "held", "old")
		})
	}
}

// With nothing held, reading the file again is no reason to write it.
func TestStoreRecoveryAloneDoesNotWrite(t *testing.T) {
	c := newClock()
	s, path, restore := unreadable(t, c, "old")
	restore()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	was := openedInfo(t, path)
	if _, err := s.MarkRead([]string{"unknown"}); err != nil {
		t.Fatal(err)
	}
	wantFile(t, path, string(before))
	// A save renames a new file into place, even with the same contents.
	if !os.SameFile(was, openedInfo(t, path)) {
		t.Error("the file was replaced")
	}
}

// openedInfo describes the file at path through an open handle. On Windows,
// what os.Stat returns looks the file's identity up by path only when it is
// compared, by when another file may be there.
func openedInfo(t *testing.T, path string) os.FileInfo {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// TestStoreSettlesPendingItReadsLate is a history from a core that stopped
// during its retries, readable only after this one has a delivery under way.
func TestStoreSettlesPendingItReadsLate(t *testing.T) {
	c := newClock()
	s, path, restore := unreadable(t, c)
	if err := s.Add(Notification{ID: "ours", Created: c.t, Reason: ReasonPending}); err == nil {
		t.Fatal("Add succeeded with the file unreadable")
	}
	restore()
	data, err := json.Marshal(fileData{Notifications: []Notification{
		{ID: "failed", Created: c.t, Reason: ReasonPending},
		{ID: "arrived", Created: c.t, Reason: ReasonPending, Delivered: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data))
	if _, err := s.MarkRead(nil); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]Reason{"ours": ReasonPending, "failed": ReasonPushFailed, "arrived": ReasonDelivered} {
		if n, ok := s.Get(id); !ok || n.Reason != want {
			t.Errorf("%s = %+v (there: %t), want reason %q", id, n, ok, want)
		}
	}
}

// addMany adds count records made at created, in one save.
func addMany(t *testing.T, s *Store, count int, created time.Time) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	records := slices.Clone(s.records)
	for i := range count {
		records = append(records, Notification{ID: fmt.Sprint("many", i), Source: leto, Created: created})
	}
	must(t, s.commit(records))
}

// The state is asked for every second, so its count waits for no save.
func TestUnreadWaitsForNothing(t *testing.T) {
	s, c, _ := tempStore(t)
	add(t, s, c, Notification{ID: "a", Source: leto})
	s.mu.Lock()
	defer s.mu.Unlock()
	got := make(chan int, 1)
	go func() { got <- s.Unread() }()
	select {
	case n := <-got:
		if n != 1 {
			t.Errorf("Unread = %d, want 1", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Unread waits for the lock held during a save")
	}
}

// Unread is what List shows as unread after every change, and as time alone
// drops records.
func TestUnreadIsRightAfterEveryChange(t *testing.T) {
	s, c, path := tempStore(t)
	check := func(when string, want int) {
		t.Helper()
		// Before List, which drops what has aged.
		got, unread := s.Unread(), 0
		for _, n := range s.List() {
			if !n.Read {
				unread++
			}
		}
		if got != want || unread != want {
			t.Errorf("%s: Unread = %d and List has %d, want %d", when, got, unread, want)
		}
	}
	check("empty", 0)
	add(t, s, c, Notification{ID: "old", Source: leto})
	c.t = c.t.Add(time.Hour)
	add(t, s, c, Notification{ID: "down", Source: leto, Key: "k"})
	add(t, s, c, Notification{ID: "up", Source: leto, Key: "k"})
	add(t, s, c, Notification{ID: "new", Source: leto})
	check("with one replaced", 3)
	must(t, second(s.MarkRead([]string{"up"})))
	check("one read, whose key an unread one has", 2)
	must(t, s.Update("new", func(n *Notification) { n.Read = true }))
	check("one updated", 1)
	s = OpenStore(path, c.now)
	check("read again", 1)
	c.t = c.t.Add(MaxAge - 30*time.Minute)
	check("aged", 0)
	addMany(t, s, MaxRecords+1, c.t)
	check("over the limit", MaxRecords)
	// Any call drops what is too old by a clock that jumped ahead.
	c.t = c.t.Add(MaxAge + time.Hour)
	s.List()
	c.t = c.t.Add(-MaxAge - time.Hour)
	check("the clock ahead and put right", 0)
	addMany(t, s, MaxRecords, c.t)
	must(t, second(s.MarkRead(nil)))
	check("all read", 0)
	// A save that fails is a change all the same.
	must(t, os.Remove(path))
	must(t, os.Mkdir(path, 0o700))
	if err := s.Add(Notification{ID: "unsaved", Source: leto, Created: c.t}); err == nil {
		t.Error("no error from a save that can't be made")
	}
	check("not saved", 1)
}
