package notify

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/config"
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
// it is read once, when opened. It is safe for concurrent use.
type Store struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	records []Notification // newest first
}

// OpenStore returns the store whose file is at path; now is the clock records
// age by. A file that can't be read as a history is renamed with ".bad" on the
// end and the store starts empty, because history must never stop alerts. The
// file and its directory are made by the first Add.
func OpenStore(path string, now func() time.Time) *Store {
	s := &Store{path: path, now: now}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s
	}
	var d fileData
	if err == nil {
		err = json.Unmarshal(data, &d)
	}
	if err != nil {
		// Should this fail too, the next save replaces the file.
		_ = os.Rename(path, path+".bad")
		return s
	}
	s.records = d.Notifications
	sortNewestFirst(s.records)
	return s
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

// commit saves records and only then makes them the history, so a change
// that can't be saved is not half made. The caller holds s.mu.
func (s *Store) commit(records []Notification) error {
	records = s.kept(records)
	data, err := json.Marshal(fileData{Notifications: records})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if err := config.WriteFileAtomic(s.path, append(data, '\n'), 0o600); err != nil {
		return err
	}
	s.records = records
	return nil
}

// Add puts n in the history.
func (s *Store) Add(n Notification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	records := append([]Notification{n}, s.records...)
	sortNewestFirst(records)
	return s.commit(records)
}

// index is where the record with id is, or -1. The caller holds s.mu.
func (s *Store) index(id string) int {
	s.prune()
	return slices.IndexFunc(s.records, func(n Notification) bool { return n.ID == id })
}

// Update changes the record with id by calling f on it. A record that has
// gone from the history is left gone: f is not called and there is no error.
func (s *Store) Update(id string, f func(*Notification)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 {
		return nil
	}
	records := slices.Clone(s.records)
	f(&records[i])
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
// nil, and returns the IDs of those that were unread.
func (s *Store) MarkRead(ids []string) (changed []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	records := slices.Clone(s.records)
	for i, n := range records {
		if !n.Read && (ids == nil || slices.Contains(ids, n.ID)) {
			records[i].Read = true
			changed = append(changed, n.ID)
		}
	}
	if changed == nil {
		return nil, nil
	}
	if err := s.commit(records); err != nil {
		return nil, err
	}
	return changed, nil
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
