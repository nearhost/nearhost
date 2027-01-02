package notify

import (
	"maps"
	"slices"
	"time"
)

// This file is what the store keeps of the pushes that are yet to be made and
// those that were, so that they outlive the core that makes them: of this core's
// own records for the time that it is linked, and of those of the other core's.
//
// Both cores may push to one device, and may have other devices, so that so many
// were reached says nothing of which. What is kept and told is the devices, and
// the count is made from them.

// pushes is what is kept of the pushes of a record of this core's own.
type pushes struct {
	// Left is the devices it is still being pushed to, and nil while they
	// aren't known yet.
	Left    []string `json:"left,omitzero"`
	Reached []string `json:"reached,omitempty"` // from either core
	// Unsure is that the core stopped while it was being pushed and not known to
	// have reached anyone, so that it may have.
	Unsure bool `json:"unsure,omitempty"`

	kept bool // it is in the file, or goes there
}

// adoption is what a copy has for the other core's pushes to be taken over.
//
// Left, Named and Unsure are what that core last said: Left and Unsure as in
// Shared, and Named is its Reached. Reached is Named and those reached from here,
// of which that core is told until it names them too. Came is when the copy first
// came, by this core's clock: its pushes may be taken over and go on here for
// retryFor from then, whatever the other core's clock says.
type adoption struct {
	Left    []string  `json:"left,omitzero"`
	Named   []string  `json:"named,omitempty"`
	Unsure  bool      `json:"unsure,omitempty"`
	Reached []string  `json:"reached,omitempty"`
	Came    time.Time `json:"came,omitzero"`
	Adopted bool      `json:"adopted,omitempty"` // this core took over its pushes: see Service.Adopt
	Trying  []string  `json:"trying,omitzero"`   // the devices it then goes to; nil until they are known
	Ended   Reason    `json:"ended,omitempty"`   // once it is pushed no more here: what is said of it if it reached nobody
}

// both is the entries of a that b has too. It is never nil.
func both(a, b []string) []string {
	out := []string{}
	for _, v := range a {
		if slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

// without is a without what b has. It is nil only if a is.
func without(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(v string) bool { return slices.Contains(b, v) })
}

// with is a and those of b that it lacks.
func with(a, b []string) []string { return append(slices.Clone(a), without(b, a)...) }

// unfinished reports whether its own core, when it last said, still had devices
// to push c to that aren't known to have it.
func (c copied) unfinished() bool {
	if c.Left == nil {
		return c.Notification.Reason == ReasonPending
	}
	return len(without(c.Left, c.Reached)) > 0
}

// until is when c is pushed no more from here.
func (c copied) until() time.Time {
	if c.Came.IsZero() { // kept by an earlier release
		return c.seen().Created.Add(retryFor)
	}
	return c.Came.Add(retryFor)
}

// replaced reports whether a newer record ends the pushes of n. The caller holds
// s.mu.
func (s *Store) replaced(n Notification) bool {
	return n.Key != "" && slices.ContainsFunc(s.all(), func(newer Notification) bool { return before(n, newer) && ends(newer, n) })
}

// isReplaced is replaced for a caller that doesn't hold s.mu.
func (s *Store) isReplaced(n Notification) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replaced(n)
}

// unsure reports whether n, which is not known to have reached anyone, may have:
// its core stopped while it pushed it, or hasn't said how that went.
func (s *Store) unsure(n Notification) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.copies {
		if c.ID == n.ID && c.Core == n.Core {
			return c.Notification.Reason == ReasonPending || c.Unsure
		}
	}
	return s.pushes[n.ID].Unsure
}

// copyAt is where the copy with id is, or -1. The caller holds s.mu.
func (s *Store) copyAt(id string) int {
	s.retry()
	s.prune()
	return slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id })
}

// saveCopy makes c the copy at i. What can't be saved holds for this run. The
// caller holds s.mu.
func (s *Store) saveCopy(i int, c copied) {
	copies := slices.Clone(s.copies)
	copies[i] = c
	_ = s.commitAll(s.records, copies)
}

// unpushed is the IDs of the copies that still have devices to go to, oldest
// first, but for those that were given up here: those this core has adopted,
// or all.
func (s *Store) unpushed(adopted bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range slices.Backward(s.copies) {
		if c.Ended == "" && (c.Adopted || !adopted && c.unfinished()) {
			out = append(out, c.ID)
		}
	}
	return out
}

// copyWith is the copy with id.
func (s *Store) copyWith(id string) (c copied, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id })
	if i < 0 {
		return copied{}, false
	}
	return s.copies[i], true
}

// adopt marks the copy with id as adopted and returns it as it is here, and when
// its pushes end. ok is false when it isn't to be: see Service.Adopt. One that
// it is too late for has ended then, and gaveUp is true. That it could not be
// saved is no reason not to push it: an alert outlives a disk fault.
func (s *Store) adopt(id string) (n Notification, until time.Time, gaveUp, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.copyAt(id)
	if i < 0 || s.copies[i].Ended != "" {
		return n, until, false, false
	}
	c := s.copies[i]
	n, until = c.seen(), c.until()
	if own := s.index(id); !c.Adopted && (!c.unfinished() || own >= 0 && s.records[own].Source == n.Source) || s.replaced(n) {
		return n, until, false, false
	}
	if !c.unfinished() || s.now().After(until) {
		c.Ended, c.Trying = ReasonPushFailed, nil
		s.saveCopy(i, c)
		return c.seen(), until, true, false
	}
	if !c.Adopted {
		c.Adopted = true
		s.saveCopy(i, c)
	}
	return n, until, false, true
}

// try keeps which of devices the record that d is of now goes to, and returns
// them: those that are left. The caller holds Service.accepting.
func (s *Store) try(d *delivery, devices []string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := d.kept.ID
	if !d.adopted {
		delete(s.stranded, id)
		p, ok := s.pushes[id]
		if !ok {
			return devices // the history has dropped it
		}
		if p.Left != nil {
			devices = both(devices, p.Left)
		}
		devices = without(devices, p.Reached)
		if len(devices) > 0 { // or it ends in a moment, and is kept then
			p.Left = devices
			s.setPushes(id, p)
		}
		return devices
	}
	i := s.copyAt(id)
	if i < 0 {
		return devices
	}
	c := s.copies[i]
	if c.Left != nil {
		devices = both(devices, c.Left)
	}
	if c.Trying != nil {
		devices = both(devices, c.Trying)
	}
	devices = without(devices, c.Reached)
	if c.Trying = devices; len(devices) > 0 {
		s.saveCopy(i, c)
	}
	return devices
}

// isLinked reports whether there is another core.
func (s *Store) isLinked() bool { return s.linked != nil && s.linked() }

// setPushes keeps p for the record with id, and saves and tells it if that is
// for more than this run. The caller holds s.mu.
func (s *Store) setPushes(id string, p pushes) {
	s.putPushes(id, p)
	if s.isLinked() || p.kept {
		defer s.tell(id)
		_ = s.commit(s.records)
	}
}

func (s *Store) putPushes(id string, p pushes) {
	if s.pushes == nil {
		s.pushes = map[string]pushes{}
	}
	s.pushes[id] = p
}

// keptPushes is the pushes that go to the file: all of the records there are,
// once there is another core. The caller holds s.mu.
func (s *Store) keptPushes() map[string]pushes {
	if len(s.pushes) == 0 {
		return nil
	}
	has := make(map[string]bool, len(s.records))
	for _, n := range s.records {
		has[n.ID] = true
	}
	var out map[string]pushes
	linked := s.isLinked()
	for id, p := range s.pushes {
		switch {
		case !has[id]:
			delete(s.pushes, id)
		case linked || p.kept:
			if out == nil {
				out = map[string]pushes{}
			}
			p.kept = true
			s.pushes[id], out[id] = p, p
		}
	}
	return out
}

// took notes that device has the record that d is of, and returns the record as
// it is then. It is false when the history has dropped it.
func (s *Store) took(d *delivery, device string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, devices := d.kept.ID, []string{device}
	if d.adopted {
		i := s.copyAt(id)
		if i < 0 {
			return Notification{}, false
		}
		defer s.tell()
		c := s.copies[i]
		c.Reached, c.Trying = with(c.Reached, devices), without(c.Trying, devices)
		s.saveCopy(i, c)
		return s.copyNow(id)
	}
	s.retry()
	i := s.index(id)
	if i < 0 {
		_ = s.flush()
		return Notification{}, false
	}
	defer s.tell(id)
	records := slices.Clone(s.records)
	s.reachedBy(&records[i], devices)
	out := records[i]
	_ = s.commit(records)
	return out, true
}

// early is a push of a record of the other core's that hadn't come here yet. It is
// kept for as long as that core may ask for it again.
type early struct {
	Core    string    `json:"core"`
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
	Device  string    `json:"device"`
	At      time.Time `json:"at"`
}

func (e early) of(n Notification) bool {
	return e.Core == n.Core && e.ID == n.ID && e.Created.Equal(n.Created)
}

// keptEarly is those that are kept yet. The caller holds s.mu.
func (s *Store) keptEarly() []early {
	return slices.DeleteFunc(slices.Clone(s.early), func(e early) bool { return s.now().Sub(e.At) >= retryFor })
}

// takeEarly adds to c, a copy that has just come, the devices that had it
// before. The caller holds s.mu, and saves c.
func (s *Store) takeEarly(c *copied) {
	s.early = slices.DeleteFunc(slices.Clone(s.early), func(e early) bool {
		if e.of(c.Notification) {
			c.Reached = with(c.Reached, []string{e.Device})
			return true
		}
		return false
	})
}

// reachedCopy notes that device has of, a record of the other core's, and returns
// it as it is here then. first is true if it is known to have reached nobody
// before.
func (s *Store) reachedCopy(of Notification, device string) (n Notification, first bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.copyAt(of.ID)
	if i < 0 {
		s.early = append(s.keptEarly(), early{of.Core, of.ID, of.Created, device, s.now().Round(0)})
		_ = s.commit(s.records)
		return Notification{}, false
	}
	if slices.Contains(s.copies[i].Reached, device) {
		return Notification{}, false
	}
	defer s.tell()
	c := s.copies[i]
	first = c.seen().Delivered == 0
	c.Reached = with(c.Reached, []string{device})
	s.saveCopy(i, c)
	n, ok := s.copyNow(of.ID)
	return n, first && ok
}

// hasReached reports whether device is known to have n, a record of either core.
func (s *Store) hasReached(n Notification, device string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.copies {
		if c.ID == n.ID && c.Core == n.Core {
			return c.Created.Equal(n.Created) && slices.Contains(c.Reached, device)
		}
	}
	if slices.ContainsFunc(s.keptEarly(), func(e early) bool { return e.of(n) && e.Device == device }) {
		return true
	}
	i := s.index(n.ID)
	return i >= 0 && s.records[i].Core == n.Core && s.records[i].Created.Equal(n.Created) && slices.Contains(s.pushes[n.ID].Reached, device)
}

// reachedBy notes that devices have n, a record of this core's own. The caller
// holds s.mu, and saves n.
func (s *Store) reachedBy(n *Notification, devices []string) {
	p, ok := s.pushes[n.ID]
	if !ok {
		p.Left = []string{}
	}
	p.Reached, p.Left = with(p.Reached, devices), without(p.Left, devices)
	s.putPushes(n.ID, p)
	if p.Left != nil && len(p.Left) == 0 {
		delete(s.stranded, n.ID)
	}
	// What was counted before they were named may have been any of them.
	if n.Delivered = max(n.Delivered, len(p.Reached)); n.Delivered > 0 {
		n.Reason = ReasonDelivered
	}
}

// copyNow is the copy with id as it is here. The caller holds s.mu.
func (s *Store) copyNow(id string) (Notification, bool) {
	i := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id })
	if i < 0 {
		return Notification{}, false
	}
	return s.copies[i].seen(), true
}

// gaveUp notes that the record that d is of goes to device no more, though to
// others yet, and returns the record as it is.
func (s *Store) gaveUp(d *delivery, device string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := d.kept.ID
	if d.adopted {
		i := s.copyAt(id)
		if i < 0 {
			return Notification{}, false
		}
		if c := s.copies[i]; slices.Contains(c.Trying, device) {
			c.Trying = without(c.Trying, []string{device})
			s.saveCopy(i, c)
		}
		return s.copyNow(id)
	}
	i := s.index(id)
	if i < 0 {
		return Notification{}, false
	}
	n := s.records[i]
	if p := s.pushes[id]; slices.Contains(p.Left, device) {
		p.Left = without(p.Left, []string{device})
		s.setPushes(id, p)
	}
	return n, true
}

// end notes that the record that d is of is pushed no more: for reason, if it
// has reached nobody. It returns the record as it is then.
func (s *Store) end(d *delivery, reason Reason) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := d.kept.ID
	if d.adopted {
		i := s.copyAt(id)
		if i < 0 {
			return Notification{}, false
		}
		if c := s.copies[i]; c.Ended == "" {
			c.Ended, c.Trying = reason, nil
			s.saveCopy(i, c)
		}
		return s.copyNow(id)
	}
	s.retry()
	return s.endOwn(id, reason)
}

// endOwn is end for a record of this core's own. The caller holds s.mu.
func (s *Store) endOwn(id string, reason Reason) (Notification, bool) {
	delete(s.stranded, id)
	i := s.index(id)
	if i < 0 {
		_ = s.flush()
		return Notification{}, false
	}
	p, ok := s.pushes[id]
	news := ok && (p.Left == nil || len(p.Left) > 0) // for the other core
	if p.Left = []string{}; p.kept || s.isLinked() {
		if ok {
			s.pushes[id] = p
		}
	} else {
		delete(s.pushes, id)
		news = false
	}
	n := s.records[i]
	if n.Reason == ReasonPending {
		n.Reason = reason
	} else if !news {
		_ = s.flush()
		return n, true
	}
	defer s.tell(id)
	records := slices.Clone(s.records)
	records[i] = n
	_ = s.commit(records)
	return n, true
}

// endLost ends the record with id, if it is one of Nearhost's own among those of
// lost, and returns it as it is then.
func (s *Store) endLost(id string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.index(id); i < 0 || !s.stranded[id] || s.records[i].Source.Kind != FromNearhost {
		return Notification{}, false
	}
	return s.endOwn(id, ReasonPushFailed)
}

// lost is the IDs of this core's own records that an earlier run was pushing,
// oldest first.
func (s *Store) lost() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, n := range slices.Backward(s.records) {
		if s.stranded[n.ID] {
			out = append(out, n.ID)
		}
	}
	return out
}

// takeUp returns the record with id, one of lost, and when its pushes end. ok is
// false when it is pushed no more, and it has ended then: it is too old, a newer
// one replaces it, or the other core has pushed the same alert to all that were
// left. What an approval asks for went with the core that asked.
func (s *Store) takeUp(id string) (n Notification, until time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 || !s.stranded[id] {
		return n, until, false
	}
	pushed := false
	if at := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id && c.Source == s.records[i].Source }); at >= 0 {
		twin := s.copies[at]
		if count := twin.seen().Delivered; count > 0 {
			s.records = slices.Clone(s.records)
			s.reachedBy(&s.records[i], twin.Reached)
			s.records[i].Delivered, s.records[i].Reason = max(s.records[i].Delivered, count), ReasonDelivered
			// An older core doesn't say which they were, so none is left out.
			pushed = !s.stranded[id]
		}
	}
	n = s.records[i]
	until = n.Created.Add(retryFor)
	if !pushed && n.Approval == "" && s.now().Before(until) && !s.replaced(n) {
		return n, until, true
	}
	n, _ = s.endOwn(id, ReasonPushFailed)
	return n, until, false
}

// settle ends all that takeUp would go on with, now and when a file that
// couldn't be read is, and returns those that reached nobody. Which devices
// those that have ended reached is for no other core to know any more.
func (s *Store) settle() []Notification {
	lost := s.lost()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settled = true
	var out []Notification
	for _, id := range lost {
		if n, ok := s.endOwn(id, ReasonPushFailed); ok && n.Delivered == 0 {
			out = append(out, n)
		}
	}
	maps.DeleteFunc(s.pushes, func(_ string, p pushes) bool { return p.Left != nil && len(p.Left) == 0 })
	return out
}
