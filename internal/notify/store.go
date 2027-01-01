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
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/config"
)

// The history holds MaxRecords records, none older than MaxAge. A client that
// keeps the list trims it by the same.
const (
	MaxRecords = 500
	MaxAge     = 30 * 24 * time.Hour
)

type fileData struct {
	Notifications []Notification `json:"notifications"`
	// Copies are the records of the core this one is linked with. They are
	// apart, so that an earlier release leaves them out.
	Copies []copied `json:"copies,omitempty"`
	// Pushes is how the pushes of this core's own records stand, by the ID of
	// each record. Only a core that is linked keeps them, for itself and the
	// other one to go by when this one stops.
	Pushes map[string]pushes `json:"pushes,omitempty"`
	// Early is what was pushed for the other core before its record came.
	Early []early `json:"early,omitempty"`
	// Applied is the digest of the other core's State that the copies are from.
	Applied string `json:"applied,omitempty"`
}

// Store is the history file at one path. Only the running core writes it, so
// it is read when opened, and again only if that failed. It is safe for
// concurrent use.
type Store struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	records []Notification    // this core's own, newest first
	copies  []copied          // the other core's, newest first; see ApplyPeer
	pushes  map[string]pushes // as in the file, and those under way without a link
	early   []early           // as in the file
	linked  func() bool       // see isLinked; nil without a link
	// stranded are those in pushes that an earlier run was pushing, until
	// Service.TakeUp or Settle has dealt with them.
	stranded map[string]bool
	settled  bool   // nothing takes them up: see settle
	applied  string // the digest of the State they are from; see PeerDigest
	blocked  error  // why the file must not be written, for now
	unsaved  bool   // records holds changes the file does not
	aside    error  // where a file that was no history went

	// unread is when each unread record that List shows was made, newest
	// first, for Unread to count without mu. It changes with records, but for
	// what time alone drops from them.
	unread atomic.Pointer[[]time.Time]

	onChange func(own []string) // see OnChange
}

// writePrivate is config.WritePrivate, replaced in the one test that saves too
// often to wait for the disk each time.
var writePrivate = config.WritePrivate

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
// would lose. The file's own records are from a core that has stopped, as this
// one writes only what it has read, so a delivery pending there has ended: one
// that reached no device failed. But one in pushes may be taken up yet, if it is
// no older than retryFor, and stays as it is for that. The copies are as the
// other core said, which may still be running. The caller holds s.mu, or has the
// only reference to s.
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
		if slices.ContainsFunc(s.records, func(held Notification) bool { return held.ID == n.ID }) {
			continue
		}
		p, ok := d.Pushes[n.ID]
		under := ok && (p.Left == nil || len(p.Left) > 0)
		p.kept, p.Unsure = true, p.Unsure || under && n.Delivered == 0
		if under && !s.settled && s.now().Sub(n.Created) < retryFor {
			if s.stranded == nil {
				s.stranded = map[string]bool{}
			}
			s.stranded[n.ID] = true
		} else {
			p.Left, under = []string{}, false
		}
		if ok {
			s.putPushes(n.ID, p)
		}
		if n.Reason == ReasonPending && !under {
			n.Reason = ReasonPushFailed
			if n.Delivered > 0 {
				n.Reason = ReasonDelivered
			}
		}
		s.records = append(s.records, n)
	}
	// Read late, the file's copies may be older than those there are, so the
	// two together are from no State.
	if s.applied == "" && len(s.copies) == 0 {
		s.applied = d.Applied
	} else {
		s.applied = ""
	}
	for _, c := range d.Copies {
		if !slices.ContainsFunc(s.copies, func(held copied) bool { return held.ID == c.ID }) {
			s.copies = append(s.copies, c)
		}
	}
	s.early = append(s.early, d.Early...)
	sortNewestFirst(s.records)
	sortCopies(s.copies)
	s.count()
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
	return records[:s.keep(len(records), func(i int) time.Time { return records[i].Created })]
}

// keep is how many of n records, newest first and made when created says, are
// within the history's age and number. Each core's are counted apart, so that
// one that sends many pushes out none of the other's.
func (s *Store) keep(n int, created func(i int) time.Time) int {
	oldest := s.now().Add(-MaxAge)
	// Those to drop are at the end.
	n = min(n, MaxRecords)
	for n > 0 && created(n-1).Before(oldest) {
		n--
	}
	return n
}

// count sets unread by records. The caller holds s.mu, or has the only
// reference to s.
func (s *Store) count() {
	var unread []time.Time
	for _, n := range s.shown() {
		if !n.Read {
			unread = append(unread, n.Created)
		}
	}
	s.unread.Store(&unread)
}

// prune drops what the history no longer keeps. It counts again when it does,
// or a clock that jumped ahead and was put right would leave unread what has
// gone. The caller holds s.mu, or has the only reference to s.
func (s *Store) prune() {
	kept, copies := s.kept(s.records), s.keptCopies(s.copies)
	if len(kept) == len(s.records) && len(copies) == len(s.copies) {
		return
	}
	s.records, s.copies = kept, copies
	s.count()
}

// commit makes records, in any order, this core's own in the history, and
// saves it. They are the history for this run even when the save fails, so that
// alerts go on; the error says they were not kept. The caller holds s.mu.
func (s *Store) commit(records []Notification) error { return s.commitAll(records, s.copies) }

// commitAll is commit, with the copies there are of the other core's records.
func (s *Store) commitAll(records []Notification, copies []copied) error {
	// What is pruned goes by the order, and a change may have moved a record.
	sortNewestFirst(records)
	sortCopies(copies)
	s.records, s.copies = s.kept(records), s.keptCopies(copies)
	s.count()
	pushing := s.keptPushes()
	s.unsaved = true
	if s.blocked != nil {
		return s.blocked
	}
	data, err := json.Marshal(fileData{Notifications: s.records, Copies: s.copies, Pushes: pushing, Early: s.early, Applied: s.applied})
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
func (s *Store) Add(n Notification) error { return s.add(n, false) }

// add is Add. pushing says that n is about to be pushed and that it is to be
// known where: see left.go.
func (s *Store) add(n Notification, pushing bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	delete(s.pushes, n.ID)
	delete(s.stranded, n.ID)
	if pushing {
		s.putPushes(n.ID, pushes{})
	}
	defer s.tell(n.ID)
	others := slices.DeleteFunc(slices.Clone(s.records), func(held Notification) bool { return held.ID == n.ID })
	return s.commit(append([]Notification{n}, others...))
}

// index is where the record with id is, or -1. The caller holds s.mu.
func (s *Store) index(id string) int {
	s.prune()
	return slices.IndexFunc(s.records, func(n Notification) bool { return n.ID == id })
}

// Update changes this core's own record with id by calling f on it. A record
// that has gone from the history is left gone: f is not called and the call
// itself is no error. An error means the change holds for this run but was not
// saved, or that records held from earlier in this run still could not be,
// even when there was nothing to change.
func (s *Store) Update(id string, f func(*Notification)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	i := s.index(id)
	if i < 0 {
		return s.flush()
	}
	defer s.tell(id)
	records := slices.Clone(s.records)
	f(&records[i])
	return s.commit(records)
}

// Get returns the record that List gives id, even one a newer record with its
// key has replaced in the list.
func (s *Store) Get(id string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	twins := s.twins()
	for _, n := range s.all() {
		if as, ok := twins.listedAs(n); ok && as == id {
			n.ID = as
			return n, true
		}
	}
	return Notification{}, false
}

// group is what makes a later record replace an earlier one in the list.
type group struct {
	source   Source
	app, key string
}

// shown is the list: newest first, with only the newest of each source, app
// and key. A record with no key is never grouped. Of two cores' records with
// one ID, one may be left out or have another ID: see twins. The caller holds
// s.mu, or has the only reference to s.
func (s *Store) shown() []Notification {
	list := s.listed()
	out := make([]Notification, len(list))
	for i, l := range list {
		out[i] = l.Notification
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// listed is shown, with where each is kept.
func (s *Store) listed() []listed {
	s.prune()
	all := s.all()
	twins := s.twins()
	seen := map[group]bool{}
	var out []listed
	for _, n := range all {
		if len(out) == MaxRecords {
			break
		}
		as, ok := twins.listedAs(n)
		if !ok {
			continue
		}
		if n.Key != "" {
			g := group{n.Source, n.App, n.Key}
			if seen[g] {
				continue
			}
			seen[g] = true
		}
		l := listed{Notification: n, kept: keptAt{n.Core, n.ID}}
		l.ID = as
		out = append(out, l)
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
	list := s.sharing(group{src, app, key})
	if len(list) == 0 {
		return Notification{}, false
	}
	return list[0], true
}

// sharing returns the records that share the key of g and its source and app,
// newest first. With no key there are none, as such records don't replace each
// other.
func (s *Store) sharing(g group) []Notification {
	if g.key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	var out []Notification
	for _, n := range s.all() {
		if (group{n.Source, n.App, n.Key}) == g {
			out = append(out, n)
		}
	}
	return out
}

// MarkRead marks the records that List gives ids as read, or every record when ids is
// nil, and returns the IDs of those that were unread. The other core hears of
// those of its own (see ReadAndPushed). An error means they are read for this
// run but that was not saved, or that records held from earlier in this run
// still could not be, even when changed is empty.
func (s *Store) MarkRead(ids []string) (changed []string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	records, copies := slices.Clone(s.records), slices.Clone(s.copies)
	twins := s.twins()
	// One that is left out of the list is read with the one that is in it.
	named := func(n Notification) (string, bool) {
		as, ok := twins.listedAs(n)
		if !ok {
			as = n.ID
		}
		return as, ids == nil || slices.Contains(ids, as)
	}
	var own []string // by the IDs they are kept by
	for i, n := range records {
		if as, ok := named(n); ok && !n.Read {
			records[i].Read = true
			own, changed = append(own, n.ID), append(changed, as)
		}
	}
	theirs := false
	for i, c := range copies {
		if as, ok := named(c.Notification); ok && !c.seen().Read {
			copies[i].ReadHere, theirs = true, true
			if len(twins) == 0 || !slices.Contains(changed, as) {
				changed = append(changed, as)
			}
		}
	}
	if changed == nil {
		return nil, s.flush()
	}
	err = s.commitAll(records, copies)
	if len(own) > 0 {
		s.tell(own...)
	}
	if theirs {
		s.tell()
	}
	return changed, err
}

// Unread counts the unread records List shows. It is asked for every second, so
// it waits for no lock: a change holds that until it is saved.
func (s *Store) Unread() int {
	made := s.unread.Load()
	if made == nil {
		return 0
	}
	oldest, unread := s.now().Add(-MaxAge), 0
	for _, created := range *made {
		if !created.Before(oldest) {
			unread++
		}
	}
	return unread
}
