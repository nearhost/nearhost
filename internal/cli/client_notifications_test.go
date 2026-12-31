package cli

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/tui"
)

// Notifications is the history the test sets, held back until the test lets
// it go.
func (f *mirrorCore) Notifications() []notify.Notification {
	f.mu.Lock()
	list, hold := slices.Clone(f.notes), f.holdNotes
	f.noteFetches++
	f.mu.Unlock()
	if hold != nil {
		<-hold
	}
	return list
}

func (f *mirrorCore) MarkNotificationsRead(ids []string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var changed []string
	for i, n := range f.notes {
		if !n.Read && (ids == nil || slices.Contains(ids, n.ID)) {
			f.notes[i].Read = true
			changed = append(changed, n.ID)
		}
	}
	return changed
}

func (f *mirrorCore) setNotes(ns ...notify.Notification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = ns
}

func (f *mirrorCore) fetches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.noteFetches
}

// sent is a notification made ago.
func sent(id string, ago time.Duration) notify.Notification {
	return notify.Notification{
		ID: id, Title: "title " + id, Priority: notify.High,
		Source: notify.Source{Kind: notify.FromMachine, Name: "laptop"}, Created: time.Now().Add(-ago),
	}
}

// publish puts n on the stream, as the core does once its history has it.
func (h *mirrorHarness) publish(n notify.Notification) {
	h.hub.Publish(control.Envelope{Kind: control.KindNotification, Notification: &n})
}

// listed is the inbox's notifications as "id" or "id*" when unread.
func listed(in tui.Inbox) string {
	var out []string
	for _, n := range in.Notifications {
		if n.Read {
			out = append(out, n.ID)
		} else {
			out = append(out, n.ID+"*")
		}
	}
	return strings.Join(out, " ")
}

func waitInbox(t *testing.T, b *clientBackend, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		in := b.Inbox()
		got := listed(in)
		if in.Listed && got == want && in.Unread == strings.Count(want, "*") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("inbox %q (listed %v, %d unread), want %q", got, in.Listed, in.Unread, want)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func arrived(props *tui.Proposals) string {
	var ids []string
	for _, n := range props.Arrived() {
		ids = append(ids, n.ID)
	}
	return strings.Join(ids, " ")
}

func notesBackend(t *testing.T, notes ...notify.Notification) (*mirrorHarness, *clientBackend, *tui.Proposals) {
	t.Helper()
	h := newMirrorHarness(t)
	h.core.setNotes(notes...)
	props := &tui.Proposals{}
	b := h.backend(t, h.state(t), nil, props)
	return h, b, props
}

// The list is fetched once the stream attaches, and what it holds is never
// an arrival; one on the stream is, once.
func TestInboxListsAndTellsOfArrivals(t *testing.T) {
	h, b, props := notesBackend(t, sent("b", time.Minute), sent("a", time.Hour))
	waitInbox(t, b, "b* a*")

	// An update of one the list brought in.
	a := sent("a", time.Hour)
	a.Delivered = 2
	h.publish(a)
	c := sent("c", 0)
	h.publish(c)
	waitInbox(t, b, "c* b* a*")
	c.Delivered = 1
	h.publish(c)
	h.publish(sent("d", 0))
	waitInbox(t, b, "d* c* b* a*")
	if got := arrived(props); got != "c d" {
		t.Errorf("arrived %q, want c d", got)
	}
	in := b.Inbox()
	if in.Notifications[3].Delivered != 2 || in.Notifications[1].Delivered != 1 {
		t.Errorf("updates not held: %+v", in.Notifications)
	}
}

// Until the list is here, the state says how many are unread.
func TestInboxCountsFromTheStateUntilListed(t *testing.T) {
	h := newMirrorHarness(t)
	h.core.set(func(st *control.State) { st.Unread = 4 })
	b := newClientBackend(h.c, h.state(t), &localOps{}, &tui.Proposals{}, false)
	t.Cleanup(b.Close)
	if in := b.Inbox(); in.Unread != 4 || in.Listed {
		t.Errorf("before the list: %+v", in)
	}
}

// A read is for good: one that comes before its notification, and a late
// envelope or answer that says unread.
func TestInboxOnceReadAlwaysRead(t *testing.T) {
	h, b, props := notesBackend(t, sent("a", time.Hour))
	waitInbox(t, b, "a*")
	h.hub.Publish(control.Envelope{Kind: control.KindRead, IDs: []string{"b", "a"}})
	h.publish(sent("b", 0))
	h.publish(sent("a", time.Hour))
	waitInbox(t, b, "b a")
	if got := arrived(props); got != "" {
		t.Errorf("a read one arrived: %q", got)
	}
}

// Of those with one source, app and key, the newest counts, in whatever
// order they come.
func TestInboxKeepsTheNewestOfAKey(t *testing.T) {
	apart := sent("other", 2*time.Hour)
	apart.Key, apart.Source.Name = "k", "server"
	h, b, props := notesBackend(t, apart)
	waitInbox(t, b, "other*")
	newer := sent("new", 0)
	newer.Key = "k"
	older := newer
	older.ID, older.Created = "old", newer.Created.Add(-time.Microsecond)
	h.publish(newer)
	h.publish(older)
	h.publish(sent("z", 0))
	waitInbox(t, b, "z* new* other*")
	if got := arrived(props); got != "new z" {
		t.Errorf("arrived %q", got)
	}
}

// An old notification updated as the interface starts is not an arrival,
// though the list has not come.
func TestInboxDoesNotReplayOldOnes(t *testing.T) {
	h := newMirrorHarness(t)
	old := sent("old", time.Minute)
	h.core.setNotes(old)
	release := make(chan struct{})
	h.core.holdNotes = release
	t.Cleanup(sync.OnceFunc(func() { close(release) }))
	props := &tui.Proposals{}
	b := h.backend(t, h.state(t), nil, props)
	h.publish(old)
	h.publish(sent("new", 0))
	deadline := time.Now().Add(5 * time.Second)
	for arrived(props) != "new" {
		if time.Now().After(deadline) {
			t.Fatalf("arrived %q, want new", arrived(props))
		}
		time.Sleep(2 * time.Millisecond)
	}
	if b.Inbox().Listed {
		t.Error("listed before the answer")
	}
}

// The answer of a fetch that a later one has overtaken is dropped, and what
// the stream said while a fetch waited is kept over its answer.
func TestInboxJoinsFetchesAndTheStream(t *testing.T) {
	in := newInbox()
	first := in.fetching()
	second := in.fetching()
	in.fetched(second, []notify.Notification{sent("b", time.Minute)})
	in.fetched(first, []notify.Notification{sent("stale", time.Hour)})
	if got := listed(in.view(0)); got != "b*" {
		t.Errorf("after a stale answer: %q", got)
	}
	third := in.fetching()
	came := sent("c", 0)
	in.came(came)
	in.readIDs([]string{"b"})
	in.fetched(third, []notify.Notification{sent("b", time.Minute)})
	if got := listed(in.view(0)); got != "c* b" {
		t.Errorf("after the stream spoke during a fetch: %q", got)
	}
	// An answer takes the place of the list: what it lacks has been dropped.
	in.fetched(in.fetching(), []notify.Notification{sent("d", 0)})
	if got := listed(in.view(0)); got != "d*" {
		t.Errorf("after a whole new list: %q", got)
	}
	// An older release answers with no such route.
	in.absent(in.fetching())
	if v := in.view(0); v.Listed || len(v.Notifications) != 0 || v.Unread != 0 {
		t.Errorf("without the route: %+v", v)
	}
}

// What a fetch brings in before its envelope is read is still announced by
// that envelope, once. What a connection's first fetch holds never is.
func TestInboxAnnouncesWhatAFetchBroughtFirst(t *testing.T) {
	in := newInbox()
	old, fresh := sent("old", 0), sent("fresh", 0)
	in.attached()
	in.fetched(in.fetching(), []notify.Notification{old})
	in.fetched(in.fetching(), []notify.Notification{fresh, old})
	if !in.came(fresh) {
		t.Error("the fetch took its alert")
	}
	if in.came(fresh) || in.came(old) {
		t.Error("announced again, or what was there at first")
	}
	// Attached again, one made meanwhile is in the first fetch.
	missed := sent("missed", 0)
	in.attached()
	in.fetched(in.fetching(), []notify.Notification{missed, fresh, old})
	if in.came(missed) || in.came(fresh) || in.came(old) {
		t.Error("reconnecting replayed one")
	}
}

// A fetch of the connection before, answered once the stream has attached
// again, isn't the first of the new one.
func TestInboxLateFetchOfTheOldConnection(t *testing.T) {
	in := newInbox()
	in.attached()
	late := in.fetching()
	in.attached()
	in.fetched(late, nil)
	missed := sent("missed", 0)
	in.fetched(in.fetching(), []notify.Notification{missed})
	if in.came(missed) {
		t.Error("reconnecting replayed one")
	}
	// Nor is one that the new connection's first has overtaken.
	in.attached()
	in.fetching()
	again := sent("again", 0)
	in.fetched(in.fetching(), []notify.Notification{again})
	if in.came(again) {
		t.Error("replayed after a second fetch")
	}
}

// What is known of an ID is kept while the core's history can hold it, and no
// longer: the interface can be open for months.
func TestInboxForgetsWhatTheCoreHasDropped(t *testing.T) {
	in := newInbox()
	in.since = time.Now().Add(-time.Hour)
	in.attached()
	in.fetched(in.fetching(), nil)
	at := func(i int) notify.Notification {
		n := sent(fmt.Sprint(i), 0)
		n.Key = "k" // so that the list holds one, and the core's history all
		n.Created = in.since.Add(time.Duration(i) * time.Millisecond)
		return n
	}
	const count = 5 * notify.MaxRecords
	for i := range count {
		in.readIDs([]string{fmt.Sprint("hidden", i)}) // never announced
		if !in.came(at(i)) {
			t.Fatalf("%d did not arrive", i)
		}
		in.readIDs([]string{fmt.Sprint(i)})
	}
	if limit := 4 * notify.MaxRecords; len(in.old) > limit || len(in.read) > 2*limit || len(in.early) > limit {
		t.Errorf("%d old, %d read and %d early IDs are held after %d", len(in.old), len(in.read), len(in.early), count)
	}
	// An update of any that the core can still hold, which came unread.
	for i := count - notify.MaxRecords; i < count; i++ {
		if in.came(at(i)) {
			t.Fatalf("%d arrived again", i)
		}
	}
}

// A read that came before its notification holds, though many came between,
// and those made at one time are dropped together or not at all.
func TestInboxForgetsNoneTooSoon(t *testing.T) {
	in := newInbox()
	in.since = time.Now().Add(-time.Hour)
	same := sent("", 0)
	for i := range 3*notify.MaxRecords - 1 {
		same.ID = fmt.Sprint(i)
		in.came(same)
	}
	for i := range 3*notify.MaxRecords - 1 {
		same.ID = fmt.Sprint(i)
		if in.came(same) {
			t.Fatalf("%d arrived again", i)
		}
	}
	in = newInbox()
	in.readIDs([]string{"ahead"})
	for i := range notify.MaxRecords - 1 {
		in.came(sent(fmt.Sprint(i), 0))
	}
	if in.came(sent("ahead", 0)) {
		t.Error("one that was read arrived")
	}
}

// The list is held to the core's own limits, as it tells of nothing it drops.
func TestInboxTrimsToTheCoresLimits(t *testing.T) {
	in := newInbox()
	in.fetched(in.fetching(), []notify.Notification{sent("kept", time.Minute), sent("aged", notify.MaxAge+time.Minute)})
	if got := listed(in.view(0)); got != "kept*" {
		t.Errorf("with one too old: %q", got)
	}
	for i := range notify.MaxRecords {
		in.came(sent(fmt.Sprint(i), 0))
	}
	v := in.view(0)
	if len(v.Notifications) != notify.MaxRecords || v.Unread != notify.MaxRecords || len(in.held) != notify.MaxRecords {
		t.Errorf("%d listed, %d unread, %d held", len(v.Notifications), v.Unread, len(in.held))
	}
	if slices.ContainsFunc(v.Notifications, func(n notify.Notification) bool { return n.ID == "kept" }) {
		t.Error("the oldest stayed")
	}
}

// The list is fetched again when the stream attaches again and after a
// reset, and what a fetch brings in is not an arrival. After a reset, the
// envelopes the state taken then already covers still count.
func TestInboxFetchesAgainAfterAReset(t *testing.T) {
	h := newMirrorHarness(t)
	for range 3 {
		h.hub.Publish(control.Envelope{Kind: control.KindEvent})
	}
	st := h.state(t)
	st.Seq = 100 // ahead of the hub: the stream answers with a reset
	h.core.set(func(st *control.State) { st.Seq = 100 })
	h.core.setNotes(sent("a", time.Hour))
	props := &tui.Proposals{}
	b := h.backend(t, st, nil, props)
	waitInbox(t, b, "a*")
	// One on the attach, and one after the reset.
	deadline := time.Now().Add(5 * time.Second)
	for h.core.fetches() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("fetched %d times", h.core.fetches())
		}
		time.Sleep(2 * time.Millisecond)
	}
	h.publish(sent("b", 0))
	waitInbox(t, b, "b* a*")
	if got := arrived(props); got != "b" {
		t.Errorf("arrived %q", got)
	}
}

// notesProxy is a core between the backend and h's: answer may take a
// request, and the rest go through.
func notesProxy(t *testing.T, runDir string, answer func(w http.ResponseWriter, r *http.Request) bool) *control.Client {
	t.Helper()
	dir := testutil.TempDir(t, "nhn")
	l, err := net.Listen("unix", control.SocketPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	through := &httputil.ReverseProxy{
		FlushInterval: -1,
		Director:      func(r *http.Request) { r.URL.Scheme, r.URL.Host = "http", "core" },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", control.SocketPath(runDir))
		}},
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answer(w, r) {
			through.ServeHTTP(w, r)
		}
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	c, err := control.Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// proxied is a harness whose client goes through answer.
func proxied(t *testing.T, answer func(w http.ResponseWriter, r *http.Request) bool) (*mirrorHarness, *clientBackend) {
	t.Helper()
	runDir := testutil.TempDir(t, "nhn")
	core := &mirrorCore{}
	hub := control.NewHub()
	srv, err := control.Listen(control.SocketPath(runDir), core, hub)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	h := &mirrorHarness{core: core, hub: hub, srv: srv}
	h.c = notesProxy(t, runDir, answer)
	core.setNotes(sent("a", time.Hour))
	return h, h.backend(t, h.state(t), nil, nil)
}

// An older release has no route: the list is not offered, and it is not
// asked for again.
func TestInboxWithAnOlderCore(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	_, b := proxied(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/notifications" {
			return false
		}
		mu.Lock()
		asked++
		mu.Unlock()
		http.NotFound(w, r)
		return true
	})
	requests := func() int {
		mu.Lock()
		defer mu.Unlock()
		return asked
	}
	testutil.WaitUntil(t, 10*time.Second, func() bool { return requests() > 0 }, "the list to be asked for")
	time.Sleep(3 * refreshEvery / 2) // a refresh or two
	mu.Lock()
	defer mu.Unlock()
	if in := b.Inbox(); in.Listed || asked != 1 {
		t.Errorf("listed %v, asked %d times", in.Listed, asked)
	}
}

// A fetch that fails is made again, as the list would else be missing until
// the stream broke.
func TestInboxRetriesAFailedFetch(t *testing.T) {
	var mu sync.Mutex
	failed := false
	_, b := proxied(t, func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/v1/notifications" || failed {
			return false
		}
		failed = true
		http.Error(w, "no", http.StatusInternalServerError)
		return true
	})
	waitInbox(t, b, "a*")
}

// The list is fetched again when the stream, broken, attaches again, and
// what that brings in is not an arrival.
func TestInboxFetchesAgainOnEveryAttach(t *testing.T) {
	var mu sync.Mutex
	var cut context.CancelFunc
	h, b := proxied(t, func(_ http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/events" {
			ctx, cancel := context.WithCancel(r.Context())
			*r, cut = *r.WithContext(ctx), cancel
		}
		return false
	})
	waitInbox(t, b, "a*")
	h.core.setNotes(sent("b", 0), sent("a", time.Hour))
	mu.Lock()
	cut()
	mu.Unlock()
	waitInbox(t, b, "b* a*")
	// Its envelope, after the fetch that brought it: no replay either.
	h.publish(sent("b", 0))
	h.publish(sent("c", 0))
	waitInbox(t, b, "c* b* a*")
	if got := arrived(b.props); got != "c" {
		t.Errorf("arrived %q, want c", got)
	}
}

// Marking all read shows before the core answers; a refusal puts back what
// the core says.
func TestInboxMarkAllRead(t *testing.T) {
	h, b, _ := notesBackend(t, sent("b", time.Minute), sent("a", time.Hour))
	waitInbox(t, b, "b* a*")
	tell := b.MarkNotificationsRead()
	if got := listed(b.Inbox()); got != "b a" || b.Inbox().Unread != 0 {
		t.Errorf("before the core answers: %q", got)
	}
	if err := tell(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitInbox(t, b, "b a")
	if n := h.core.Notifications(); !n[0].Read || !n[1].Read {
		t.Errorf("the core has %+v", n)
	}
}

// One that arrives after the list was marked was not seen, so the core is told
// of those marked alone; with none it is told nothing.
func TestInboxMarksOnlyWhatWasThere(t *testing.T) {
	var mu sync.Mutex
	told := 0
	h, b := proxied(t, func(_ http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1/notifications/read" {
			told++
		}
		return false
	})
	waitInbox(t, b, "a*")
	tell := b.MarkNotificationsRead()
	h.core.setNotes(sent("late", 0), sent("a", time.Hour))
	if err := tell(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.core.Notifications(); n[0].Read || !n[1].Read {
		t.Errorf("the core has %+v, want the late one unread", n)
	}
	if err := b.MarkNotificationsRead()(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := h.core.Notifications(); n[0].Read {
		t.Error("with none to mark, the late one was read")
	}
	mu.Lock()
	defer mu.Unlock()
	if told != 1 {
		t.Errorf("the core was told %d times, want once", told)
	}
}

// The core takes the IDs of a whole history at once, however long they are.
func TestInboxMarksAFullHistory(t *testing.T) {
	var notes []notify.Notification
	for i := range notify.MaxRecords {
		notes = append(notes, sent(fmt.Sprintf("%064d", i), time.Minute))
	}
	h, b, _ := notesBackend(t, notes...)
	testutil.WaitUntil(t, 10*time.Second, func() bool { return b.Inbox().Unread == notify.MaxRecords }, "the list")
	if err := b.MarkNotificationsRead()(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, n := range h.core.Notifications() {
		if !n.Read {
			t.Fatalf("%s is unread", n.ID)
		}
	}
}

func TestInboxMarkAllReadRefused(t *testing.T) {
	_, b := proxied(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/v1/notifications/read" {
			return false
		}
		http.Error(w, "no", http.StatusInternalServerError)
		return true
	})
	waitInbox(t, b, "a*")
	tell := b.MarkNotificationsRead()
	if got := listed(b.Inbox()); got != "a" {
		t.Errorf("before the core answers: %q", got)
	}
	if err := tell(context.Background()); err == nil {
		t.Error("no error")
	}
	if got := listed(b.Inbox()); got != "a*" || b.Inbox().Unread != 1 {
		t.Errorf("after the refusal: %q", got)
	}
}
