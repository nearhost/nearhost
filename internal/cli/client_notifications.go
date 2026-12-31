package cli

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/tui"
)

// inbox holds the notifications for the interface: the core's list, fetched
// each time the stream attaches and after a reset, with what the stream says
// since, by the rules of GET /v1/events and of Envelope in openapi.yaml.
type inbox struct {
	mu sync.Mutex
	// since is when the interface began: one made before it is not news,
	// though an update of it comes before the list does.
	since time.Time
	held  map[string]notify.Notification // by ID
	// old are the IDs that are no news, with when each was made: those the
	// stream has announced, and those a connection's first fetch held. first
	// is the number of that fetch until it, or a later one, is answered; 0
	// then. An answer to an earlier fetch is the connection before's.
	old   map[string]time.Time
	first uint64
	// read are the IDs known to be read, held or not yet. None is ever
	// unread again.
	read map[string]bool
	// early are the IDs in read that are not in old, so when they were made
	// isn't known, with what announced was as each was read. announced counts
	// the IDs the stream has announced.
	early     map[string]int
	announced int
	// marking are the IDs marked read here that the core has not answered
	// for yet.
	marking map[string]bool
	// listed is set while the core's list is held.
	listed bool
	// latest numbers the fetches: only the latest one's answer is taken.
	// waiting is set until it is answered, and meanwhile is what the stream
	// brought while it waited, which the answer may be older than. failed is
	// set when it got no answer.
	latest    uint64
	waiting   bool
	meanwhile []notify.Notification
	failed    bool
	// shown is what view last made, nil once something has changed.
	shown *tui.Inbox
}

func newInbox() *inbox {
	return &inbox{
		since: time.Now(), held: map[string]notify.Notification{},
		old: map[string]time.Time{}, read: map[string]bool{}, early: map[string]int{}, marking: map[string]bool{},
	}
}

// attached notes that the stream has attached: the next fetch is the first of
// this connection.
func (in *inbox) attached() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.first = in.latest + 1
}

// fetching starts a fetch of the list, and returns its number.
func (in *inbox) fetching() uint64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.latest++
	in.waiting, in.meanwhile, in.failed = true, nil, false
	return in.latest
}

// fetched takes list, the answer of the fetch n, as the new list.
func (in *inbox) fetched(n uint64, list []notify.Notification) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if n != in.latest {
		return
	}
	defer in.trimLocked()
	if in.first != 0 && n >= in.first {
		for _, note := range list {
			in.oldLocked(note)
		}
		in.first = 0
	}
	clear(in.held)
	for _, note := range append(list, in.meanwhile...) {
		in.putLocked(note)
	}
	in.listed, in.waiting, in.meanwhile, in.shown = true, false, nil, nil
}

// absent notes that the fetch n found no list: the core is an older release.
func (in *inbox) absent(n uint64) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if n != in.latest {
		return
	}
	clear(in.held)
	in.listed, in.waiting, in.meanwhile, in.shown = false, false, nil, nil
}

// fetchFailed notes that the fetch n got no answer, so it is made again.
func (in *inbox) fetchFailed(n uint64) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if n == in.latest {
		in.waiting, in.meanwhile, in.failed = false, nil, true
	}
}

// wantsFetch reports whether the latest fetch got no answer.
func (in *inbox) wantsFetch() bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.failed
}

// came takes a notification from the stream, and reports whether it has just
// arrived: the stream has not announced it, no connection began with it, it is
// unread, and it is not from before the interface began.
func (in *inbox) came(note notify.Notification) bool {
	in.mu.Lock()
	defer in.mu.Unlock()
	defer in.trimLocked()
	_, old := in.old[note.ID]
	if !old {
		in.announced++
	}
	in.oldLocked(note)
	if in.waiting {
		in.meanwhile = append(in.meanwhile, note)
	}
	if !in.putLocked(note) {
		return false
	}
	in.shown = nil
	return !old && !in.isReadLocked(note) && !note.Created.Before(in.since)
}

// oldLocked notes that note is no news from now on.
func (in *inbox) oldLocked(note notify.Notification) {
	in.old[note.ID] = note.Created
	delete(in.early, note.ID)
}

// readLocked notes that id is read.
func (in *inbox) readLocked(id string) {
	in.read[id] = true
	if _, ok := in.old[id]; !ok {
		in.early[id] = in.announced
	}
}

// trimLocked forgets the IDs that the core's history can't hold any more, and
// so are in no envelope or list to come. The history has the MaxRecords made
// last, so one that so many were made after has gone from it. Those made at the
// same time stay, as which of them the core drops isn't known here. When a
// notification was made is by the core's clock, so its age by the clock here
// isn't looked at. An ID that was read before it was announced goes once so
// many have been announced since, which were made after it.
func (in *inbox) trimLocked() {
	forget := func(id string) {
		delete(in.old, id)
		delete(in.early, id)
		delete(in.read, id)
		if _, ok := in.held[id]; ok {
			delete(in.held, id) // or it could show as unread again
			in.shown = nil
		}
	}
	// Not at each one that comes, as it goes through them all.
	if len(in.old) > 2*notify.MaxRecords {
		made := slices.SortedFunc(maps.Values(in.old), func(a, b time.Time) int { return b.Compare(a) })
		oldest := made[notify.MaxRecords-1]
		for id, at := range in.old {
			if at.Before(oldest) {
				forget(id)
			}
		}
	}
	if len(in.early) > 2*notify.MaxRecords {
		for id, at := range in.early {
			if in.announced-at >= notify.MaxRecords {
				forget(id)
			}
		}
	}
}

// putLocked holds note, in place of any held with its ID, and of an older
// one with its source, app and key. It reports whether it is held: not when
// a newer one with those is.
func (in *inbox) putLocked(note notify.Notification) bool {
	if note.Read {
		in.readLocked(note.ID)
	}
	if note.Key != "" {
		for id, h := range in.held {
			if id == note.ID || h.Source != note.Source || h.App != note.App || h.Key != note.Key {
				continue
			}
			if h.Created.After(note.Created) {
				return false
			}
			delete(in.held, id)
		}
	}
	in.held[note.ID] = note
	return true
}

func (in *inbox) isReadLocked(note notify.Notification) bool {
	return note.Read || in.read[note.ID] || in.marking[note.ID]
}

// readIDs takes the IDs the stream says are read.
func (in *inbox) readIDs(ids []string) {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, id := range ids {
		in.readLocked(id)
	}
	in.trimLocked()
	in.shown = nil
}

// mark shows every unread one held as read, while the core is told, and
// returns their IDs.
func (in *inbox) mark() []string {
	in.mu.Lock()
	defer in.mu.Unlock()
	var ids []string
	for id, note := range in.held {
		if !in.isReadLocked(note) {
			ids = append(ids, id)
			in.marking[id] = true
		}
	}
	in.shown = nil
	return ids
}

// marked takes the core's answer for the ids mark returned: read for good
// when done, and else as the core has them.
func (in *inbox) marked(ids []string, done bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	for _, id := range ids {
		delete(in.marking, id)
		if done {
			in.readLocked(id)
		}
	}
	in.shown = nil
}

// view is the inbox as the interface shows it. unread is the state's count,
// which stands until the list is held.
func (in *inbox) view(unread int) tui.Inbox {
	in.mu.Lock()
	defer in.mu.Unlock()
	if !in.listed {
		return tui.Inbox{Unread: unread}
	}
	if in.shown == nil {
		v := tui.Inbox{Listed: true, Notifications: make([]notify.Notification, 0, len(in.held))}
		for _, note := range in.held {
			if note.Read = in.isReadLocked(note); !note.Read {
				v.Unread++
			}
			v.Notifications = append(v.Notifications, note)
		}
		slices.SortFunc(v.Notifications, func(a, b notify.Notification) int {
			return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(b.ID, a.ID))
		})
		// The core drops those over its limits without a word, so they are
		// dropped here as it would.
		keep, oldest := min(len(v.Notifications), notify.MaxRecords), time.Now().Add(-notify.MaxAge)
		for keep > 0 && v.Notifications[keep-1].Created.Before(oldest) {
			keep--
		}
		for _, note := range v.Notifications[keep:] {
			delete(in.held, note.ID)
			if !note.Read {
				v.Unread--
			}
		}
		v.Notifications = v.Notifications[:keep]
		in.shown = &v
	}
	return *in.shown
}

// Inbox is the notifications as the interface shows them.
func (b *clientBackend) Inbox() tui.Inbox { return b.notes.view(b.mirror.unread()) }

// fetchNotifications fetches the list again, beside what calls it: the
// stream's goroutine goes on reading meanwhile.
func (b *clientBackend) fetchNotifications() {
	n := b.notes.fetching()
	b.work.Add(1)
	report.Go(b.guarded, func() { defer b.work.Done(); b.loadNotifications(b.guarded, n) })
}

// loadNotifications makes the fetch n of the list.
func (b *clientBackend) loadNotifications(ctx context.Context, n uint64) {
	list, err := b.c.Notifications(ctx)
	switch {
	case errors.Is(err, control.ErrNotFound), errors.Is(err, control.ErrUnimplemented):
		b.notes.absent(n)
	case err != nil:
		b.notes.fetchFailed(n)
	default:
		b.notes.fetched(n, list.Notifications)
	}
}

// MarkNotificationsRead marks every notification held read, here at once, and
// returns what tells the core. The core is told which, not to mark all: one
// that arrived after this is one the user hasn't seen. When the core refuses,
// the list is fetched again, so that it says what the core does.
func (b *clientBackend) MarkNotificationsRead() func(context.Context) error {
	ids := b.notes.mark()
	if len(ids) == 0 {
		return func(context.Context) error { return nil }
	}
	return func(ctx context.Context) error {
		err := b.c.MarkNotificationsRead(ctx, ids)
		b.notes.marked(ids, err == nil)
		if err != nil {
			b.loadNotifications(ctx, b.notes.fetching())
		}
		return b.acted(ctx, err)
	}
}
