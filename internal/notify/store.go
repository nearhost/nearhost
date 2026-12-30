package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// The history holds this many records, none older than maxAge.
const (
	maxRecords = 500
	maxAge     = 30 * 24 * time.Hour
)

type fileData struct {
	Notifications []Notification `json:"notifications"`
}

// Store is the history file at one path. Only the running core writes it, so
// it is read when opened, and again only if that failed. It is safe for
// concurrent use.
type Store struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	records []Notification // newest first
	blocked error          // why the file must not be written, for now
	unsaved bool           // records holds changes the file does not
	aside   error          // where a file that was no history went
}

// rename is os.Rename, replaced in tests to act as a file that can't be moved.
var rename = os.Rename

// OpenStore returns the store whose file is at path; now is the clock records
// age by. It never fails, because history must never stop alerts: Problem
// says when the file couldn't be used. A file that isn't JSON is renamed with
// ".bad" on the end and the store starts empty. A file that can't be read, or
// set aside, is left alone and not written over: saves fail until a later one
// can read it. The file and its directory are made by the first Add.
func OpenStore(path string, now func() time.Time) *Store {
	s := &Store{path: path, now: now}
	s.load()
	return s
}

// load reads the file into the history, beside any records made since it was
// last tried, and sets blocked while the file holds something that writing
// would lose. The caller holds s.mu, or has the only reference to s.
func (s *Store) load() {
	s.blocked = nil
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		s.blocked = fmt.Errorf("read %s: %w", s.path, err)
		return
	}
	var d fileData
	if err := json.Unmarshal(data, &d); err != nil {
		bad, err := setAside(s.path)
		if err != nil {
			s.blocked = fmt.Errorf("%s is not a notification history and could not be renamed: %w", s.path, err)
			return
		}
		s.aside = fmt.Errorf("%s was not a notification history, so it was renamed %s", s.path, bad)
		return
	}
	for _, n := range d.Notifications {
		if !slices.ContainsFunc(s.records, func(held Notification) bool { return held.ID == n.ID }) {
			s.records = append(s.records, n)
		}
	}
	sortNewestFirst(s.records)
}

// setAside renames the file at path to the first of path.bad, path.bad.2 and
// so on that is free, so an earlier one is kept, and returns that name.
func setAside(path string) (string, error) {
	bad := path + ".bad"
	for i := 2; ; i++ {
		_, err := os.Lstat(bad)
		if errors.Is(err, fs.ErrNotExist) {
			return bad, rename(path, bad)
		}
		if err != nil {
			return "", err
		}
		bad = fmt.Sprintf("%s.bad.%d", path, i)
	}
}

// Problem is why the history on disk couldn't be used: it can't be read or set
// aside now, or it was set aside when read. It is nil otherwise.
func (s *Store) Problem() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocked != nil {
		return s.blocked
	}
	return s.aside
}

// retry reads the file again if it couldn't be used before. The caller holds
// s.mu, and calls it before working out a change.
func (s *Store) retry() {
	if s.blocked != nil {
		s.load()
	}
}

// sortNewestFirst orders list by Created, keeping the order of records made at
// the same time.
func sortNewestFirst(list []Notification) {
	slices.SortStableFunc(list, func(a, b Notification) int { return b.Created.Compare(a.Created) })
}

// kept is records, newest first, without those over the history's age or
// number.
func (s *Store) kept(records []Notification) []Notification {
	oldest := s.now().Add(-maxAge)
	// Those to drop are at the end.
	n := min(len(records), maxRecords)
	for n > 0 && records[n-1].Created.Before(oldest) {
		n--
	}
	return records[:n]
}

// prune drops what the history no longer keeps. The caller holds s.mu.
func (s *Store) prune() { s.records = s.kept(s.records) }

// commit makes records, in any order, the history and saves them. They are the history for
// this run even when the save fails, so that alerts go on; the error says they
// were not kept. The caller holds s.mu.
func (s *Store) commit(records []Notification) error {
	// What is pruned goes by the order, and a change may have moved a record.
	sortNewestFirst(records)
	s.records = s.kept(records)
	s.unsaved = true
	if s.blocked != nil {
		return s.blocked
	}
	data, err := json.Marshal(fileData{Notifications: s.records})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if err := writePrivate(s.path, append(data, '\n')); err != nil {
		return err
	}
	s.unsaved = false
	return nil
}

// flush saves what an earlier save could not, once the file can be written.
// It is for a call that changes nothing itself. The caller holds s.mu.
func (s *Store) flush() error {
	if !s.unsaved || s.blocked != nil {
		return nil
	}
	return s.commit(s.records)
}

// Add puts n in the history, in place of any record with its ID, such as one
// read from a file that couldn't be read before. An error means n was not saved: List, Get and
// Latest still have it for this run, and the caller should still send it.
func (s *Store) Add(n Notification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	others := slices.DeleteFunc(slices.Clone(s.records), func(held Notification) bool { return held.ID == n.ID })
	return s.commit(append([]Notification{n}, others...))
}

// index is where the record with id is, or -1. The caller holds s.mu.
func (s *Store) index(id string) int {
	s.prune()
	return slices.IndexFunc(s.records, func(n Notification) bool { return n.ID == id })
}

// Update changes the record with id by calling f on it. A record that has
// gone from the history is left gone: f is not called and the call itself is
// no error. An error means the change holds for this run but was not saved, or
// that records held from earlier in this run still could not be, even when
// there was nothing to change.
func (s *Store) Update(id string, f func(*Notification)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	i := s.index(id)
	if i < 0 {
		return s.flush()
	}
	records := slices.Clone(s.records)
	f(&records[i])
	return s.commit(records)
}

// settlePending ends the records whose delivery a core that stopped left
// pending: one that reached no device failed. An error means this holds for
// this run but was not saved.
func (s *Store) settlePending() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	records, changed := slices.Clone(s.records), false
	for i, n := range records {
		if n.Reason != ReasonPending {
			continue
		}
		records[i].Reason, changed = ReasonPushFailed, true
		if n.Delivered > 0 {
			records[i].Reason = ReasonDelivered
		}
	}
	if !changed {
		return s.flush()
	}
	return s.commit(records)
}

// Get returns the record with id, even one a newer record with its key has
// replaced in the list.
func (s *Store) Get(id string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.index(id); i >= 0 {
		return s.records[i], true
	}
	return Notification{}, false
}

// group is what makes a later record replace an earlier one in the list.
type group struct {
	source   Source
	app, key string
}

// shown is the list: newest first, with only the newest of each source, app
// and key. A record with no key is never grouped. The caller holds s.mu.
func (s *Store) shown() []Notification {
	s.prune()
	seen := map[group]bool{}
	var out []Notification
	for _, n := range s.records {
		if n.Key != "" {
			g := group{n.Source, n.App, n.Key}
			if seen[g] {
				continue
			}
			seen[g] = true
		}
		out = append(out, n)
	}
	return out
}

// List returns the history, newest first, with one record for each source,
// app and key: the newest.
func (s *Store) List() []Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shown()
}

// Latest returns the newest record from src with app and key. With no key
// there is none, as such records don't replace each other.
func (s *Store) Latest(src Source, app, key string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == "" {
		return Notification{}, false
	}
	s.prune()
	for _, n := range s.records {
		if n.Source == src && n.App == app && n.Key == key {
			return n, true
		}
	}
	return Notification{}, false
}

// MarkRead marks the records with ids as read, or every record when ids is
// nil, and returns the IDs of those that were unread. An error means they are
// read for this run but that was not saved, or that records held from earlier
// in this run still could not be, even when changed is empty.
func (s *Store) MarkRead(ids []string) (changed []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	records := slices.Clone(s.records)
	for i, n := range records {
		if !n.Read && (ids == nil || slices.Contains(ids, n.ID)) {
			records[i].Read = true
			changed = append(changed, n.ID)
		}
	}
	if changed == nil {
		return nil, s.flush()
	}
	return changed, s.commit(records)
}

// Unread counts the unread records List shows.
func (s *Store) Unread() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	unread := 0
	for _, n := range s.shown() {
		if !n.Read {
			unread++
		}
	}
	return unread
}
