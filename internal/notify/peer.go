package notify

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/safetext"
)

// This file is what a core holds of the one other core it is linked with, and
// what it tells that one of its own. A record, a device or a token belongs to
// the core it was made on, and only that core changes it, so what is here is
// replaced as a whole by what the other core says. Two things go the other
// way: that a record was read or delivered, which only goes up, and that a
// device's subscription has ended.

// copied is a record of the other core's. The Notification is as that core
// last gave it, but for its source, which has this core's name.
//
// ReadHere, PushedHere and the adoption are what is known here beyond that: that
// it was read, to how many devices it went, if that core once said more than it
// does now, and to which. The other core is told of them until its own record
// says as much, and they go with the copy when that core has the record no more.
// So there are never more of them than copies.
//
// Counts is when it counts as made here, if not at Created: see maxAhead.
type copied struct {
	Notification
	Counts     time.Time `json:"counts,omitzero"`
	ReadHere   bool      `json:"read_here,omitempty"`
	PushedHere int       `json:"pushed_here,omitempty"`
	adoption
}

// Shared is a record as its core tells the other one of it, with more than
// clients are told. Left is the IDs of the devices it is still being pushed to:
// those of either core that don't have it yet. It is nil when they aren't known
// yet, or from an older core, which doesn't say. Reached is those known to have
// it, and Unsure as in pushes.
type Shared struct {
	Notification
	Left    []string `json:"left,omitzero"`
	Reached []string `json:"reached,omitempty"`
	Unsure  bool     `json:"unsure,omitempty"`
}

// maxAhead is how far ahead of this core's clock a copy can count as made, when
// it first comes. A newer record of its group hides an older one, and so does
// one from a core whose clock is wrong: what is sent here would stay hidden for
// as long as that is ahead. It goes by the time the copy came, as one that was
// always so far ahead would hide it for good.
const maxAhead = 10 * time.Minute

// seen is c as this core has it.
func (c copied) seen() Notification {
	n := c.Notification
	if !c.Counts.IsZero() {
		n.Created = c.Counts
	}
	n.Read = n.Read || c.ReadHere
	// What its own core counts without naming them may be any of these.
	if delivered := max(c.PushedHere, len(c.Reached)); delivered > n.Delivered {
		n.Delivered, n.Reason = delivered, ReasonDelivered
	}
	if n.Reason == ReasonPending && c.Ended != "" {
		n.Reason = c.Ended
	}
	return n
}

// copyOf is n as the other core gives it at now, keeping what was known here of
// the copy there was, if any.
func copyOf(n Shared, held []copied, now time.Time) copied {
	now = now.Round(0)
	c := copied{Notification: n.Notification, adoption: adoption{Reached: n.Reached, Came: now}}
	if latest := now.Add(maxAhead); n.Created.After(latest) {
		c.Counts = latest
	}
	if i := slices.IndexFunc(held, func(h copied) bool { return h.ID == n.ID }); i >= 0 {
		if held[i].Created.Equal(n.Created) {
			c.Counts, c.adoption = held[i].Counts, held[i].adoption
			c.Reached = with(c.Reached, n.Reached)
		}
		c.ReadHere = held[i].seen().Read && !n.Read
		if had := max(held[i].PushedHere, held[i].Delivered); had > n.Delivered {
			c.PushedHere = had
		}
	}
	c.Left, c.Named, c.Unsure = n.Left, n.Reached, n.Unsure
	return c
}

// same reports whether a and b say the same, whatever zone their times are in.
func same(a, b Notification) bool {
	if !a.Created.Equal(b.Created) || !a.Expires.Equal(b.Expires) {
		return false
	}
	b.Created, b.Expires = a.Created, a.Expires
	return a == b
}

// before reports whether a was made before b. Of two made at once on two cores
// it is the lower core's, so that both cores order them alike.
func before(a, b Notification) bool {
	return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.Core, b.Core)) < 0
}

// sortCopies is sortNewestFirst for copies.
func sortCopies(list []copied) {
	slices.SortStableFunc(list, func(a, b copied) int { return b.seen().Created.Compare(a.seen().Created) })
}

// keptCopies is kept for copies.
func (s *Store) keptCopies(copies []copied) []copied {
	return copies[:s.keep(len(copies), func(i int) time.Time { return copies[i].seen().Created })]
}

// all is every record of both cores, newest first. The caller holds s.mu, or
// has the only reference to s, and doesn't change what it returns.
func (s *Store) all() []Notification {
	if len(s.copies) == 0 {
		return s.records
	}
	out := slices.Clone(s.records)
	for _, c := range s.copies {
		out = append(out, c.seen())
	}
	slices.SortStableFunc(out, func(a, b Notification) int {
		return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(a.Core, b.Core))
	})
	return out
}

// keptAt is where a record is kept: on both cores by its own core and the ID it
// has there.
type keptAt struct{ core, id string }

// listed is a record as the list has it, with the ID that it has there.
type listed struct {
	Notification
	kept keptAt
}

// twins are the IDs that each core has a record with, and for each the later
// of the two. Two machines may run one script that makes the same ID, so the
// two are one alert only when they are from one source. Then the later is left
// out of the list. Otherwise it is listed by an ID made from its own and its
// core. Which is the later goes by what the cores themselves say, so both give
// each record the same ID.
type twins map[string]twin

type twin struct {
	later string // the core whose record is the later
	same  bool   // the two are one alert
}

// twins finds them. The caller holds s.mu, or has the only reference to s.
func (s *Store) twins() twins {
	if len(s.copies) == 0 {
		return nil
	}
	own := make(map[string]Notification, len(s.records))
	for _, n := range s.records {
		own[n.ID] = n
	}
	out := twins{}
	for _, c := range s.copies {
		if n, ok := own[c.ID]; ok {
			t := twin{later: c.Core, same: n.Source == c.Source}
			if before(c.Notification, n) {
				t.later = n.Core
			}
			out[c.ID] = t
		}
	}
	return out
}

// listedAs is the ID that n, which has the one it is kept by, has in the list.
// It is false when n is left out for its twin.
func (t twins) listedAs(n Notification) (id string, ok bool) {
	twin, found := t[n.ID]
	switch {
	case !found || twin.later != n.Core:
		return n.ID, true
	case twin.same:
		return "", false
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q", n.ID, n.Core))
	return hex.EncodeToString(sum[:16]), true
}

// listedAs is the ID that n, a record of this core's, has in the list, and
// false when it is left out of it for one of the other core's.
func (s *Store) listedAs(n Notification) (id string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.twins().listedAs(n)
}

// own returns this core's own record that is kept by id.
func (s *Store) own(id string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.index(id); i >= 0 {
		return s.records[i], true
	}
	return Notification{}, false
}

// Saved reports whether this core's own record with id is on disk. It first
// tries again to save what an earlier save could not.
func (s *Store) Saved(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	return s.index(id) >= 0 && s.flush() == nil && !s.unsaved
}

// withID returns the record of each core that is kept by id, this one's first.
func (s *Store) withID(id string) []Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Notification
	if i := s.index(id); i >= 0 {
		out = append(out, s.records[i])
	}
	if i := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id }); i >= 0 {
		out = append(out, s.copies[i].seen())
	}
	return out
}

// OnChange sets what is told of each change to the history: with the IDs of
// this core's own records that are new or changed, or with none when what
// changed is what the other core is told of its own. It is called with the
// store locked, so it must not use the store, nor block. Set it before the
// store is shared.
func (s *Store) OnChange(f func(own []string)) { s.onChange = f }

// tell calls what OnChange set. The caller holds s.mu.
func (s *Store) tell(own ...string) {
	if s.onChange != nil {
		s.onChange(own)
	}
}

// Owned returns the records made on core, which is this one, newest first.
// Those from before it had its present ID are not among them.
func (s *Store) Owned(core string) []Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	return slices.DeleteFunc(slices.Clone(s.records), func(n Notification) bool { return n.Core != core })
}

// Shared is Owned as the other core is told of it.
func (s *Store) Shared(core string) []Shared {
	var out []Shared
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	for _, n := range s.records {
		if n.Core == core {
			p, ok := s.pushes[n.ID]
			if !ok && n.Reason != ReasonPending {
				p.Left = []string{}
			}
			out = append(out, Shared{Notification: n, Left: slices.Clone(p.Left), Reached: slices.Clone(p.Reached), Unsure: p.Unsure})
		}
	}
	return out
}

// Reached is the devices that are known here to have each of the other core's
// records and that this core doesn't name. Each is told until it does.
func (s *Store) Reached() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	return reached(s.copies)
}

func reached(copies []copied) map[string][]string {
	var out map[string][]string
	for _, c := range copies {
		if devices := without(c.Reached, c.Named); len(devices) > 0 {
			if out == nil {
				out = map[string][]string{}
			}
			out[c.ID] = slices.Sorted(slices.Values(devices))
		}
	}
	return out
}

// ReadAndPushed is what the other core is told of its own records: the IDs of
// those read here, and to how many devices those went that it takes to have
// reached fewer. An older core goes by the count, and this one by Reached. Each
// is told until that core's record says the same, or that core has it no more.
func (s *Store) ReadAndPushed() (read []string, pushed map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	return readAndPushed(s.copies)
}

func readAndPushed(copies []copied) (read []string, pushed map[string]int) {
	for _, c := range copies {
		if c.ReadHere {
			read = append(read, c.ID)
		}
		if n := c.seen().Delivered; n > c.Delivered {
			if pushed == nil {
				pushed = map[string]int{}
			}
			pushed[c.ID] = n
		}
	}
	slices.Sort(read)
	return read, pushed
}

// PeerDigest is the digest that ApplyPeer was last given: that of the other
// core's State that the copies are from. It is kept with them, so it is "" when
// they are lost.
func (s *Store) PeerDigest() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applied
}

// ApplyPeer makes records, those of the other core as it gives them, newest
// first, the only copies, and returns those that are new or not as they were.
// digest is that of the State they are from. Any that isn't of core is left
// out. With no digest and none it drops all copies, as when the link ends. A
// copy that is missing from records goes.
//
// An error means that the copies hold for this run and were not saved.
func (s *Store) ApplyPeer(core string, records []Shared, digest string) (changed []Notification, err error) {
	return s.applyCopies(&digest, func(held []copied) []copied {
		var copies []copied
		had := map[string]bool{}
		for _, n := range records {
			if n.Core == core && !had[n.ID] {
				had[n.ID] = true
				copies = append(copies, copyOf(n, held, s.now()))
			}
		}
		return copies
	})
}

// applyRecord is ApplyPeer for one record, new or changed, beside the copies
// there are.
func (s *Store) applyRecord(core string, n Shared) (changed []Notification, err error) {
	return s.applyCopies(nil, func(held []copied) []copied {
		if n.Core != core {
			return held
		}
		c, copies := copyOf(n, held, s.now()), slices.Clone(held)
		if i := slices.IndexFunc(held, func(h copied) bool { return h.ID == n.ID }); i >= 0 {
			copies[i] = c
			return copies
		}
		return slices.Insert(copies, 0, c)
	})
}

// applyCopies makes what next returns the copies, given those held, and
// returns those that are new or not as they were. digest is the State's that
// they are from, or nil when that stays.
func (s *Store) applyCopies(digest *string, next func(held []copied) []copied) (changed []Notification, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	held := make(map[string]copied, len(s.copies))
	for _, c := range s.copies {
		held[c.ID] = c
	}
	hadEarly := len(s.early)
	copies := next(s.copies)
	for i := range copies {
		if _, ok := held[copies[i].ID]; !ok && len(s.early) > 0 {
			s.takeEarly(&copies[i])
		}
	}
	if digest != nil && *digest == "" {
		s.early = nil // the link has ended
	}
	if digest == nil {
		digest = &s.applied
	}
	differ := len(copies) != len(s.copies) || *digest != s.applied || len(s.early) != hadEarly
	for _, c := range copies {
		was, ok := held[c.ID]
		if !ok || !same(was.seen(), c.seen()) {
			changed = append(changed, c.seen())
		}
		differ = differ || !ok || !same(was.Notification, c.Notification) || !was.Counts.Equal(c.Counts) ||
			was.ReadHere != c.ReadHere || was.PushedHere != c.PushedHere || !reflect.DeepEqual(was.adoption, c.adoption)
	}
	if !differ {
		if s.blocked != nil {
			return nil, s.blocked // the file may hold copies, which would come back
		}
		return nil, s.flush()
	}
	wasRead, wasPushed := readAndPushed(s.copies)
	wasReached := reached(s.copies)
	s.applied = *digest
	err = s.commitAll(s.records, copies)
	if read, pushed := readAndPushed(s.copies); !slices.Equal(read, wasRead) || !maps.Equal(pushed, wasPushed) ||
		!maps.EqualFunc(reached(s.copies), wasReached, slices.Equal) {
		s.tell()
	}
	return changed, err
}

// applyOwn takes what the other core says of this one's own records: those in
// read were read there, and those in pushed went from there to so many
// devices, those named in reached. Neither goes down, and a device that was
// reached is no longer among those left. An older core names none: then it isn't
// known which are left, and all stay. It returns the records that changed. An
// error is as MarkRead's.
func (s *Store) applyOwn(read []string, pushed map[string]int, reached map[string][]string) (changed []Notification, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	isRead := make(map[string]bool, len(read))
	for _, id := range read {
		isRead[id] = true
	}
	records := slices.Clone(s.records)
	var ids []string
	for i := range records {
		n := &records[i]
		was := *n
		devices := cleanDevices(reached[n.ID])
		named := len(without(devices, s.pushes[n.ID].Reached)) > 0
		if named {
			s.reachedBy(n, devices)
		}
		if pushed[n.ID] > n.Delivered {
			n.Delivered, n.Reason = pushed[n.ID], ReasonDelivered
		}
		n.Read = n.Read || isRead[n.ID]
		if *n != was {
			changed = append(changed, *n)
		}
		if named || *n != was {
			ids = append(ids, n.ID) // which they were is for the other core to hear back
		}
	}
	if ids == nil {
		return nil, s.flush()
	}
	defer s.tell(ids...)
	return changed, s.commit(records)
}

// ErrUnknown is what is wrong with something of the other core's that has a value
// that this release doesn't know, and is sound otherwise. A later release may have
// it, so it alone is left out.
var ErrUnknown = errors.New("it has a value that this release doesn't know")

// CleanCopy is n, a record the other core gives, fit to keep: its text safe to
// print and within a sender's limits, and without a link that isn't safe to
// open. A priority that this release doesn't know counts as normal. One that lacks
// what every record has is an error, which quotes nothing of it, and so is
// ErrUnknown for a sender of a kind that isn't known.
func CleanCopy(n Notification) (Notification, error) {
	switch {
	case !idPattern.MatchString(n.ID):
		return n, errors.New("a notification has no ID that can be used")
	case Blank(n.Title):
		return n, errors.New("a notification has no title")
	case n.Created.IsZero():
		return n, errors.New("a notification doesn't say when it was made")
	case n.Priority == "":
		return n, errors.New("a notification has no priority")
	case n.Source.Kind == "":
		return n, errors.New("a notification has no sender")
	case n.Delivered < 0:
		return n, errors.New("a notification was delivered to fewer than no devices")
	case !n.Source.Kind.known(): // the last, as the rest is sound then
		return n, ErrUnknown
	}
	if n.Priority != Low && n.Priority != High {
		n.Priority = Normal
	}
	n.Title, n.Body = cut(safetext.Line(n.Title), maxTitle), cut(safetext.Lines(n.Body), maxBody)
	n.App, n.Key = shorten(safetext.Line(n.App), maxName), shorten(safetext.Line(n.Key), maxName)
	n.Source.Name = shorten(safetext.Line(n.Source.Name), maxSource)
	n.Approval = shorten(safetext.Line(n.Approval), maxName)
	// A later release may have more of these, and clients know only those there
	// are in this one.
	if !slices.Contains(EventRows(), n.Event) {
		n.Event = ""
	}
	if !slices.Contains(reasons, n.Reason) {
		n.Reason = ReasonPushFailed
	}
	if n.Delivered > 0 {
		n.Reason = ReasonDelivered
	}
	if n.Link = strings.TrimSpace(n.Link); !TakesLink(n.Link) {
		n.Link = ""
	}
	return n, nil
}

// The most devices that are read of a record's Left or Reached, and the longest
// ID of one, far beyond what any core has.
const (
	maxLeft     = 2000
	maxDeviceID = 255 * 4
)

// CleanShared is CleanCopy, with the devices that are named.
func CleanShared(n Shared) (Shared, error) {
	var err error
	n.Notification, err = CleanCopy(n.Notification)
	n.Left, n.Reached = cleanDevices(n.Left), cleanDevices(n.Reached)
	return n, err
}

// cleanDevices is ids without those that can be no device's, and each once. It
// is nil only if ids is.
func cleanDevices(ids []string) []string {
	if ids == nil {
		return nil
	}
	out, had := []string{}, map[string]bool{}
	for _, id := range ids {
		if id != "" && len(id) <= maxDeviceID && !had[id] && len(out) < maxLeft {
			had[id] = true
			out = append(out, id)
		}
	}
	return out
}

// ApplyPeer is the store's, and lets the open apps and the pushes under way
// know: a new record ends those of an older one with its key, as one of this
// core's own does.
func (s *Service) ApplyPeer(core string, records []Shared, digest string) error {
	return s.applyPeer(func() ([]Notification, error) { return s.o.Store.ApplyPeer(core, records, digest) })
}

// ApplyPeerRecord is ApplyPeer for one record that is new or has changed,
// which leaves the other copies.
func (s *Service) ApplyPeerRecord(core string, n Shared) error {
	return s.applyPeer(func() ([]Notification, error) { return s.o.Store.applyRecord(core, n) })
}

func (s *Service) applyPeer(apply func() ([]Notification, error)) error {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	held := s.o.Store.copyIDs()
	was := s.o.Store.asListed()
	changed, err := apply()
	copies := s.o.Store.copiesByID()
	s.mu.Lock()
	for _, n := range changed {
		// One that was held has ended what was older when it came.
		if held[n.ID] || n.Key == "" {
			continue
		}
		for _, d := range s.active {
			if before(d.kept, n) && d.endedBy(n) {
				d.replaced = true
				d.endPushes()
			}
		}
	}
	for at, d := range s.active {
		// Its own core says what has become of each device.
		if c, ok := copies[at.id]; ok && d.adopted {
			for id := range d.stops {
				if slices.Contains(c.Named, id) || c.Left != nil && !slices.Contains(c.Left, id) {
					d.stop(id)
				}
			}
		}
	}
	s.mu.Unlock()
	s.publishChanges(was, changed)
	return err
}

// ApplyOwn takes what the other core says of this one's own records: the IDs
// of those read there, and to how many devices those went that it pushed, and
// which. The pushes here to those devices end, and to no others.
func (s *Service) ApplyOwn(read []string, pushed map[string]int, reached map[string][]string) error {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	was := s.o.Store.asListed()
	changed, err := s.o.Store.applyOwn(read, pushed, reached)
	s.mu.Lock()
	for id, devices := range reached {
		if d := s.active[keptAt{s.o.Core, id}]; d != nil {
			d.stop(devices...)
		}
	}
	s.mu.Unlock()
	s.publishChanges(was, changed)
	return err
}

// publishChanges tells the open apps of changed, records that are new or not as
// they were when the list was was, oldest first: of those that were only read
// all at once. Those that the list doesn't show are left out. A record that has
// another ID in the list than before is told of by the new one, as when its twin
// has gone, which is no change to any that is left. One that is
// only shown again, as what hid it has gone, is no news. The caller holds
// s.accepting.
func (s *Service) publishChanges(was []listed, changed []Notification) {
	news := map[keptAt]bool{}
	for _, n := range changed {
		news[keptAt{n.Core, n.ID}] = true
	}
	earlier := map[keptAt]listed{}
	for _, l := range was {
		earlier[l.kept] = l
	}
	var read []string
	other := sync.OnceValues(s.other) // not once for each
	for _, l := range slices.Backward(s.o.Store.asListed()) {
		old, known := earlier[l.kept]
		renamed := known && old.ID != l.ID
		if !renamed && !news[l.kept] {
			continue
		}
		if old.Read = true; known && l.Read && same(old.Notification, l.Notification) {
			read = append(read, l.ID)
			continue
		}
		s.o.Publish(s.seenFrom(l.Notification, s.o.Core, other))
	}
	if len(read) > 0 {
		slices.Reverse(read)
		s.o.Read(read)
	}
}

// asListed is the list, with where each record is kept.
func (s *Store) asListed() []listed {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listed()
}

// copyIDs is the IDs of the copies there are.
func (s *Store) copyIDs() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]bool, len(s.copies))
	for _, c := range s.copies {
		out[c.ID] = true
	}
	return out
}

// copiesByID is the copies there are.
func (s *Store) copiesByID() map[string]copied {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]copied, len(s.copies))
	for _, c := range s.copies {
		out[c.ID] = c
	}
	return out
}

// GoneSub is a subscription that its push service ended. The endpoint is
// named too, so that one the device has made since is not taken for it.
type GoneSub struct {
	Device   string `json:"device"`
	Endpoint string `json:"endpoint"`
}

// peerData is what push.json holds of the other core.
type peerData struct {
	Devices map[string]PushDevice `json:"devices,omitempty"`
	// Gone are the subscriptions of that core's devices that were found here
	// to have ended. Each is told until that core says what its devices have
	// and the subscription is not among it, so there are never more of them
	// than it has devices.
	Gone []GoneSub `json:"gone,omitempty"`
	// Applied is the digest of that core's State that they are from.
	Applied string `json:"applied,omitempty"`
}

// shared is what Own may tell the other core of d, for comparing.
func (d *pushData) shared() (key string, devices map[string]PushDevice, gone []GoneSub) {
	devices = map[string]PushDevice{}
	for id, device := range d.Devices {
		if device.Sub != nil {
			devices[id] = device.told()
		}
	}
	if d.Peer != nil {
		gone = d.Peer.Gone
	}
	return d.Public, devices, gone
}

// differs reports whether o has another thing to tell the other core than d.
func (d *pushData) differs(o *pushData) bool {
	key, devices, gone := d.shared()
	oKey, oDevices, oGone := o.shared()
	return key != oKey || !slices.Equal(gone, oGone) || !reflect.DeepEqual(devices, oDevices)
}

// told is what the core that d isn't of is told of it: what pushing to it
// takes. How its pushes went is its own core's alone.
func (d PushDevice) told() PushDevice {
	return PushDevice{Sub: d.Sub, Key: d.Key, Settings: d.Settings.clone()}
}

// OnChange sets what is told of each change to what Own returns, but for which
// devices are paired. It is called with the store locked, so it must not use
// the store, nor block. Set it before the store is shared.
func (s *PushStore) OnChange(f func()) { s.onChange = f }

// Own returns what the other core needs to push to this one's devices: the
// public key they subscribed with and, of those in paired, each that takes
// pushes, with its settings. gone is what the other core is told of its
// own devices.
func (s *PushStore) Own(paired []string) (key string, devices map[string]PushDevice, gone []GoneSub, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key, _, err = s.keys(); err != nil {
		return "", nil, nil, err
	}
	devices = map[string]PushDevice{}
	for _, id := range paired {
		if d := s.device(id); d.Sub != nil {
			devices[id] = d.told()
		}
	}
	if s.data.Peer != nil {
		gone = slices.Clone(s.data.Peer.Gone)
	}
	return key, devices, gone, nil
}

// PeerDigest is the digest that SetPeer was last given, kept with the devices:
// it is "" when those are lost.
func (s *PushStore) PeerDigest() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil || s.data.Peer == nil {
		return "", err
	}
	return s.data.Peer.Applied, nil
}

// SetPeer makes devices, by ID, all those of the other core that are pushed to
// from here; with none, it has none. digest is that of the State they are from,
// and "" when the link ends. A subscription found to have ended, which
// that core has yet to hear of, is left out.
func (s *PushStore) SetPeer(devices map[string]PushDevice, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return err
	}
	next := peerData{Devices: map[string]PushDevice{}, Applied: digest}
	for id, d := range devices {
		if d.Sub != nil {
			next.Devices[id] = d.told()
		}
	}
	if s.data.Peer != nil {
		for _, g := range s.data.Peer.Gone {
			if d, ok := next.Devices[g.Device]; ok && d.Sub.Endpoint == g.Endpoint {
				delete(next.Devices, g.Device)
				next.Gone = append(next.Gone, g)
			}
		}
	}
	return s.savePeer(next)
}

// savePeer saves p as what is held of the other core, if that is a change. The
// caller holds s.mu and has loaded the file.
func (s *PushStore) savePeer(p peerData) error {
	d := *s.data
	if d.Peer = nil; p.Applied != "" || len(p.Devices)+len(p.Gone) > 0 {
		d.Peer = &p
	}
	if reflect.DeepEqual(d.Peer, s.data.Peer) {
		return nil
	}
	return s.save(d)
}

// peerGone is Gone for a device of the other core, which is told of it.
func (s *PushStore) peerGone(deviceID, endpoint string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil || s.data.Peer == nil {
		return err
	}
	d, ok := s.data.Peer.Devices[deviceID]
	if !ok || d.Sub.Endpoint != endpoint {
		return nil
	}
	next := *s.data.Peer
	next.Devices, next.Gone = maps.Clone(next.Devices), append(slices.Clone(next.Gone), GoneSub{deviceID, endpoint})
	delete(next.Devices, deviceID)
	slices.SortFunc(next.Gone, func(a, b GoneSub) int {
		return cmp.Or(cmp.Compare(a.Device, b.Device), cmp.Compare(a.Endpoint, b.Endpoint))
	})
	return s.savePeer(next)
}

// peerDevices is the other core's devices that take pushes signed with this
// core's key, by ID. Any other would be refused by its push service, as when
// the two cores no longer share a key. The caller holds s.mu and has loaded
// the file.
func (s *PushStore) peerDevices() []PushDevice {
	if s.data.Peer == nil {
		return nil
	}
	var out []PushDevice
	for _, id := range slices.Sorted(maps.Keys(s.data.Peer.Devices)) {
		d := s.data.Peer.Devices[id]
		if d.Sub == nil || d.Key != s.data.Public {
			continue
		}
		sub := *d.Sub
		d.DeviceID, d.Peer, d.Sub, d.Settings = id, true, &sub, d.Settings.clone()
		out = append(out, d)
	}
	return out
}

// CleanPeerDevice is d, a device as the other core gives it, without the mutes of
// senders of a kind that isn't known here, which match nothing. The error is
// CheckPeerDevice's, or ErrUnknown for a push service that isn't known.
func CleanPeerDevice(d PushDevice) (PushDevice, error) {
	if len(d.Settings.Muted) <= maxMutes {
		d.Settings.Muted = slices.DeleteFunc(slices.Clone(d.Settings.Muted), func(m Mute) bool {
			return m.Source.Kind != "" && !m.Source.Kind.known()
		})
	}
	err := CheckPeerDevice(d)
	if err != nil && d.Sub != nil && anotherPushService(d.Sub.Endpoint) {
		err = ErrUnknown
	}
	return d, err
}

// CheckPeerDevice says what keeps d, a device of the other core's, from being
// pushed to, or nil. It quotes nothing of its subscription.
func CheckPeerDevice(d PushDevice) error {
	if d.Sub == nil {
		return errors.New("a device has no push subscription")
	}
	if err := checkSubscription(*d.Sub); err != nil {
		return err
	}
	// Event rows that aren't known turn off nothing here, and a later release
	// may have more.
	if len(d.Settings.Off) > maxMutes {
		return errors.New("a device has too many events turned off")
	}
	return checkMutes(d.Settings.Muted)
}

// TokenHash is a sender's token as the other core is told of it: its name, and
// the hash that the token is checked against.
type TokenHash struct {
	Name string `json:"name"`
	Hash string `json:"hash"`
}

// Usable reports whether h is of a token that Add could have made.
func (h TokenHash) Usable() bool { return tokenRecord{Name: h.Name, Hash: h.Hash}.usable() }

// OnChange sets what is told of each change made here to the tokens. It is
// called with them locked, so it must not use them, nor block. Set it before
// they are shared.
func (t *Tokens) OnChange(f func()) { t.onChange = f }

// Hashes returns this core's own tokens as the other core is told of them, by
// name.
func (t *Tokens) Hashes() ([]TokenHash, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	if err != nil {
		return nil, err
	}
	out := make([]TokenHash, len(d.Tokens))
	for i, r := range d.Tokens {
		out[i] = TokenHash{r.Name, r.Hash}
	}
	slices.SortFunc(out, func(a, b TokenHash) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// PeerDigest is the digest that SetPeer was last given, kept with the tokens:
// it is "" when those are lost.
func (t *Tokens) PeerDigest() (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	return d.Applied, err
}

// SetPeer makes tokens all those of the other core that pass here too; with
// none, none does. digest is that of the State they are from, and "" when the
// link ends.
func (t *Tokens) SetPeer(tokens []TokenHash, digest string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	if err != nil {
		return err
	}
	if slices.Equal(d.Peer, tokens) && d.Applied == digest {
		return nil
	}
	d.Peer, d.Applied = tokens, digest
	return t.save(d)
}
