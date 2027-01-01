package notify

import (
	"cmp"
	"errors"
	"maps"
	"reflect"
	"slices"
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
// ReadHere and PushedHere are what is known here beyond that: that it was
// read, and to how many devices it went. The other core is told of them until
// its own record says as much, and they go with the copy when that core has
// the record no more. So there are never more of them than copies.
type copied struct {
	Notification
	ReadHere   bool `json:"read_here,omitempty"`
	PushedHere int  `json:"pushed_here,omitempty"`
}

// seen is c as this core has it.
func (c copied) seen() Notification {
	n := c.Notification
	n.Read = n.Read || c.ReadHere
	if c.PushedHere > n.Delivered {
		n.Delivered, n.Reason = c.PushedHere, ReasonDelivered
	}
	return n
}

// copyOf is n as the other core gives it now, keeping what was known here of
// the copy there was, if any.
func copyOf(n Notification, held []copied) copied {
	c := copied{Notification: n}
	if i := slices.IndexFunc(held, func(h copied) bool { return h.ID == n.ID }); i >= 0 {
		was := held[i].seen()
		c.ReadHere = was.Read && !n.Read
		if was.Delivered > n.Delivered {
			c.PushedHere = was.Delivered
		}
	}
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
	slices.SortStableFunc(list, func(a, b copied) int { return b.Created.Compare(a.Created) })
}

// keptCopies is kept for copies.
func (s *Store) keptCopies(copies []copied) []copied {
	return copies[:s.keep(len(copies), func(i int) time.Time { return copies[i].Created })]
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

// hidden is, for each ID that both cores have a record with, the core whose is
// not listed: the later one. The caller holds s.mu, or has the only reference
// to s.
func (s *Store) hidden() map[string]string {
	if len(s.copies) == 0 {
		return nil
	}
	own := make(map[string]Notification, len(s.records))
	for _, n := range s.records {
		own[n.ID] = n
	}
	out := map[string]string{}
	for _, c := range s.copies {
		if n, ok := own[c.ID]; ok {
			out[c.ID] = c.Core
			if before(c.Notification, n) {
				out[c.ID] = n.Core
			}
		}
	}
	return out
}

// withID returns the record with id of each core that has one, the one that is
// listed first.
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
	if len(out) == 2 && before(out[1], out[0]) {
		slices.Reverse(out)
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

// ReadAndPushed is what the other core is told of its own records: the IDs of
// those read here, and to how many devices those went that it takes to have
// reached fewer. Each is told until that core's record says the same, or that
// core has it no more.
func (s *Store) ReadAndPushed() (read []string, pushed map[string]int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	for _, c := range s.copies {
		if c.ReadHere {
			read = append(read, c.ID)
		}
		if c.PushedHere > 0 {
			if pushed == nil {
				pushed = map[string]int{}
			}
			pushed[c.ID] = c.PushedHere
		}
	}
	slices.Sort(read)
	return read, pushed
}

// ApplyPeer makes records, those of the other core as it gives them, newest
// first, the only copies, and returns those that are new or not as they were.
// Any that isn't of core is left out. With none it drops all copies, as when
// the link ends. A copy that is missing from records goes.
//
// An error means that the copies hold for this run and were not saved.
func (s *Store) ApplyPeer(core string, records []Notification) (changed []Notification, err error) {
	return s.applyCopies(func(held []copied) []copied {
		var copies []copied
		had := map[string]bool{}
		for _, n := range records {
			if n.Core == core && !had[n.ID] {
				had[n.ID] = true
				copies = append(copies, copyOf(n, held))
			}
		}
		return copies
	})
}

// applyRecord is ApplyPeer for one record, new or changed, beside the copies
// there are.
func (s *Store) applyRecord(core string, n Notification) (changed []Notification, err error) {
	return s.applyCopies(func(held []copied) []copied {
		if n.Core != core {
			return held
		}
		c, copies := copyOf(n, held), slices.Clone(held)
		if i := slices.IndexFunc(held, func(h copied) bool { return h.ID == n.ID }); i >= 0 {
			copies[i] = c
			return copies
		}
		return slices.Insert(copies, 0, c)
	})
}

// applyCopies makes what next returns the copies, given those held, and
// returns those that are new or not as they were.
func (s *Store) applyCopies(next func(held []copied) []copied) (changed []Notification, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	held := make(map[string]copied, len(s.copies))
	for _, c := range s.copies {
		held[c.ID] = c
	}
	copies := next(s.copies)
	differ := len(copies) != len(s.copies)
	for _, c := range copies {
		was, ok := held[c.ID]
		if !ok || !same(was.seen(), c.seen()) {
			changed = append(changed, c.seen())
		}
		differ = differ || !ok || !same(was.Notification, c.Notification) || was.ReadHere != c.ReadHere || was.PushedHere != c.PushedHere
	}
	if !differ {
		if s.blocked != nil {
			return nil, s.blocked // the file may hold copies, which would come back
		}
		return nil, s.flush()
	}
	defer s.tell()
	return changed, s.commitAll(s.records, copies)
}

// applyOwn takes what the other core says of this one's own records: those in
// read were read there, and those in pushed went from there to so many
// devices. Neither goes down. It returns the records that changed. An error is
// as MarkRead's.
func (s *Store) applyOwn(read []string, pushed map[string]int) (changed []Notification, err error) {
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
		more := pushed[n.ID] > n.Delivered
		if !more && (n.Read || !isRead[n.ID]) {
			continue
		}
		n.Read = n.Read || isRead[n.ID]
		if more {
			n.Delivered, n.Reason = pushed[n.ID], ReasonDelivered
		}
		changed, ids = append(changed, *n), append(ids, n.ID)
	}
	if changed == nil {
		return nil, s.flush()
	}
	defer s.tell(ids...)
	return changed, s.commit(records)
}

// CleanCopy is n, a record the other core gives, fit to keep: its text safe to
// print and within a sender's limits, and without a link that isn't safe to
// open. One that lacks what every record has is an error, which quotes nothing
// of it.
func CleanCopy(n Notification) (Notification, error) {
	switch {
	case !idPattern.MatchString(n.ID):
		return n, errors.New("a notification has no ID that can be used")
	case Blank(n.Title):
		return n, errors.New("a notification has no title")
	case n.Created.IsZero():
		return n, errors.New("a notification doesn't say when it was made")
	case n.Priority != Low && n.Priority != Normal && n.Priority != High:
		return n, errors.New("a notification has a priority that isn't known")
	case n.Source.Kind != FromNearhost && n.Source.Kind != FromMachine && n.Source.Kind != FromToken:
		return n, errors.New("a notification has a sender that isn't known")
	case n.Delivered < 0:
		return n, errors.New("a notification was delivered to fewer than no devices")
	}
	n.Title, n.Body = cut(safetext.Line(n.Title), maxTitle), cut(safetext.Lines(n.Body), maxBody)
	n.App, n.Key = shorten(safetext.Line(n.App), maxName), shorten(safetext.Line(n.Key), maxName)
	n.Source.Name = shorten(safetext.Line(n.Source.Name), maxSource)
	n.Event, n.Approval = shorten(safetext.Line(n.Event), maxName), shorten(safetext.Line(n.Approval), maxName)
	if !TakesLink(n.Link) {
		n.Link = ""
	}
	return n, nil
}

// ApplyPeer is the store's, and lets the open apps and the pushes under way
// know: a new record ends those of an older one with its key, as one of this
// core's own does.
func (s *Service) ApplyPeer(core string, records []Notification) error {
	return s.applyPeer(func() ([]Notification, error) { return s.o.Store.ApplyPeer(core, records) })
}

// ApplyPeerRecord is ApplyPeer for one record that is new or has changed,
// which leaves the other copies.
func (s *Service) ApplyPeerRecord(core string, n Notification) error {
	return s.applyPeer(func() ([]Notification, error) { return s.o.Store.applyRecord(core, n) })
}

func (s *Service) applyPeer(apply func() ([]Notification, error)) error {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	held := s.o.Store.copiesByID()
	changed, err := apply()
	s.mu.Lock()
	for _, n := range changed {
		// One that was held has ended what was older when it came.
		if _, known := held[n.ID]; known || n.Key == "" {
			continue
		}
		for _, d := range s.active {
			if before(d.kept, n) && d.endedBy(n) {
				d.replaced = true
				d.endPushes()
			}
		}
	}
	s.mu.Unlock()
	s.publishChanges(changed, held)
	return err
}

// ApplyOwn takes what the other core says of this one's own records: the IDs
// of those read there, and to how many devices those went that it pushed.
func (s *Service) ApplyOwn(read []string, pushed map[string]int) error {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	was := map[string]Notification{}
	for _, n := range s.o.Store.Owned(s.o.Core) {
		was[n.ID] = n
	}
	changed, err := s.o.Store.applyOwn(read, pushed)
	s.publishChanges(changed, was)
	return err
}

// publishChanges tells the open apps of the records that changed from what was
// had, oldest first: of those that were only read all at once. Those that the
// list doesn't show are left out. The caller holds s.accepting.
func (s *Service) publishChanges(changed []Notification, was map[string]Notification) {
	if len(changed) == 0 {
		return
	}
	listed := map[string]string{} // the core of each, by ID
	for _, n := range s.o.Store.List() {
		listed[n.ID] = n.Core
	}
	var read []string
	for _, n := range slices.Backward(changed) {
		if core, ok := listed[n.ID]; !ok || core != n.Core {
			continue
		}
		earlier, known := was[n.ID]
		if earlier.Read = true; known && n.Read && same(earlier, n) {
			read = append(read, n.ID)
			continue
		}
		s.o.Publish(n)
	}
	if len(read) > 0 {
		slices.Reverse(read)
		s.o.Read(read)
	}
}

// copiesByID is the copies as this core has them.
func (s *Store) copiesByID() map[string]Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]Notification, len(s.copies))
	for _, c := range s.copies {
		out[c.ID] = c.seen()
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
}

// OnChange sets what is told of each change to the file. It is called with the
// store locked, so it must not use the store, nor block. Set it before the
// store is shared.
func (s *PushStore) OnChange(f func()) { s.onChange = f }

// Own returns what the other core needs to push to this one's devices: the
// public key they subscribed with and, of those in paired, each that takes
// pushes, with its settings. How pushes to it went is this core's alone. gone
// is what the other core is told of its own devices.
func (s *PushStore) Own(paired []string) (key string, devices map[string]PushDevice, gone []GoneSub, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key, _, err = s.keys(); err != nil {
		return "", nil, nil, err
	}
	devices = map[string]PushDevice{}
	for _, id := range paired {
		if d := s.device(id); d.Sub != nil {
			devices[id] = PushDevice{Sub: d.Sub, Key: d.Key, Settings: d.Settings}
		}
	}
	if s.data.Peer != nil {
		gone = slices.Clone(s.data.Peer.Gone)
	}
	return key, devices, gone, nil
}

// SetPeer makes devices, by ID, all those of the other core that are pushed to
// from here; with none, it has none. A subscription found to have ended, which
// that core has yet to hear of, is left out.
func (s *PushStore) SetPeer(devices map[string]PushDevice) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.load(); err != nil {
		return err
	}
	next := peerData{Devices: map[string]PushDevice{}}
	for id, d := range devices {
		if d.Sub != nil {
			next.Devices[id] = PushDevice{Sub: d.Sub, Key: d.Key, Settings: d.Settings.clone()}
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
	if d.Peer = nil; len(p.Devices)+len(p.Gone) > 0 {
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
	next := peerData{Devices: maps.Clone(s.data.Peer.Devices), Gone: append(slices.Clone(s.data.Peer.Gone), GoneSub{deviceID, endpoint})}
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

// CheckPeerDevice says what keeps d, a device of the other core's, from being
// pushed to, or nil. It quotes nothing of its subscription.
func CheckPeerDevice(d PushDevice) error {
	if d.Sub == nil {
		return errors.New("a device has no push subscription")
	}
	return checkSubscription(*d.Sub)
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

// SetPeer makes tokens all those of the other core that pass here too; with
// none, none does.
func (t *Tokens) SetPeer(tokens []TokenHash) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	if err != nil {
		return err
	}
	if slices.Equal(d.Peer, tokens) {
		return nil
	}
	d.Peer = tokens
	return t.save(d)
}
