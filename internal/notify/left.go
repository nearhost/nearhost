package notify

import (
	"maps"
	"slices"
	"time"
)

// This file is what the store keeps of the pushes that are yet to be made, so
// that they outlive the core that makes them: of this core's own records for the
// time that it is linked, and of those of the other core's that it adopted.

// adoption is what a copy has for the other core's pushes to be taken over.
//
// Left is as in Shared. Came is when the copy first came, by this core's clock:
// its pushes may be taken over and go on here for retryFor from then, whatever
// the other core's clock says. Reached is the devices that it was pushed to from
// here.
type adoption struct {
	Left    []string  `json:"left,omitempty"`
	Came    time.Time `json:"came,omitzero"`
	Adopted bool      `json:"adopted,omitempty"` // this core took over its pushes: see Service.Adopt
	Trying  []string  `json:"trying,omitempty"`  // the devices it then goes to; none until they are known
	Reached []string  `json:"reached,omitempty"`
	Ended   Reason    `json:"ended,omitempty"` // once it is pushed no more here: what is said of it if it reached nobody
}

// both is the entries of a that b has too.
func both(a, b []string) []string {
	var out []string
	for _, v := range a {
		if slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

// without is a without what b has.
func without(a, b []string) []string {
	return slices.DeleteFunc(slices.Clone(a), func(v string) bool { return slices.Contains(b, v) })
}

// unfinished reports whether its own core, when it last said, still had devices
// to push c to that haven't had it from here.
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
// them: those that are left. linked says whether to keep them for a record of
// this core's own. The caller holds Service.accepting.
func (s *Store) try(d *delivery, devices []string, linked bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := d.kept.ID
	if !d.adopted {
		left, tracked := s.left[id]
		delete(s.stranded, id)
		switch {
		case !tracked && d.resumed:
			return nil // the other core has pushed it meanwhile
		case left != nil:
			devices = both(devices, left)
		}
		if !linked && !tracked || s.index(id) < 0 {
			return devices
		}
		if len(devices) > 0 { // or it ends in a moment, and is kept then
			s.setLeft(id, devices)
			defer s.tell(id)
			_ = s.commit(s.records)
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

func (s *Store) setLeft(id string, devices []string) {
	if s.left == nil {
		s.left = map[string][]string{}
	}
	s.left[id] = devices
}

// trimLeft drops what left has of records that have gone. The caller holds s.mu.
func (s *Store) trimLeft() {
	if len(s.left) == 0 {
		return
	}
	maps.DeleteFunc(s.left, func(id string, _ []string) bool {
		return !slices.ContainsFunc(s.records, func(n Notification) bool { return n.ID == id })
	})
}

// took notes that device has the record that d is of, which was known to have
// reached so many before, and returns the record as it is then. It is false when
// the history has dropped it.
func (s *Store) took(d *delivery, device string, before int) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := d.kept.ID
	if d.adopted {
		i := s.copyAt(id)
		if i < 0 {
			return Notification{}, false
		}
		defer s.tell()
		c := s.copies[i]
		had := c.seen().Delivered
		if !slices.Contains(c.Reached, device) {
			c.Reached = append(slices.Clone(c.Reached), device)
		}
		c.Trying = without(c.Trying, []string{device})
		if c.Left == nil || slices.Contains(c.Left, device) {
			had++
		}
		// One that its own core has dealt with may have had it from there.
		c.PushedHere = max(had, before+1)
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
	n := &records[i]
	n.Delivered = max(n.Delivered, before+1)
	if left := s.left[id]; slices.Contains(left, device) {
		// The other core may have reached others meanwhile.
		n.Delivered = max(n.Delivered, s.records[i].Delivered+1)
		s.dropLeft(id, device)
	}
	n.Reason = ReasonDelivered
	out := *n
	_ = s.commit(records)
	return out, true
}

// copyNow is the copy with id as it is here. The caller holds s.mu.
func (s *Store) copyNow(id string) (Notification, bool) {
	i := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id })
	if i < 0 {
		return Notification{}, false
	}
	return s.copies[i].seen(), true
}

// dropLeft takes devices from those left of this core's own record with id. The
// caller holds s.mu, and saves it.
func (s *Store) dropLeft(id string, devices ...string) {
	if left := without(s.left[id], devices); len(left) > 0 {
		s.left[id] = left
		return
	}
	delete(s.left, id)
	delete(s.stranded, id)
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
	if slices.Contains(s.left[id], device) {
		s.dropLeft(id, device)
		defer s.tell(id)
		_ = s.commit(s.records)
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
	_, tracked := s.left[id]
	delete(s.left, id)
	n := s.records[i]
	if n.Reason == ReasonPending {
		n.Reason = reason
	} else if !tracked {
		_ = s.flush()
		return n, true
	}
	defer s.tell(id)
	records := slices.Clone(s.records)
	records[i] = n
	_ = s.commit(records)
	return n, true
}

// reachedThere has n, a record of this core's own, count those that the other
// core says it pushed it to: pushed devices, with those of devices still left
// here. It reports whether that is news. The caller holds s.mu, and saves n.
func (s *Store) reachedThere(n *Notification, pushed int, devices []string) bool {
	was := n.Delivered
	left, tracked := s.left[n.ID]
	if here := both(devices, left); len(here) > 0 {
		n.Delivered += len(here)
		s.dropLeft(n.ID, here...)
		left = s.left[n.ID]
	}
	gained := pushed - n.Delivered
	n.Delivered = max(n.Delivered, pushed)
	if tracked && (left == nil || gained >= len(left)) && n.Delivered > was {
		// When they weren't known yet, the other core took over all there are.
		delete(s.left, n.ID)
		delete(s.stranded, n.ID)
	}
	if n.Delivered == was {
		return false
	}
	n.Reason = ReasonDelivered
	return true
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
// one replaces it, or the other core has pushed the same alert. What an approval
// asks for went with the core that asked.
func (s *Store) takeUp(id string) (n Notification, until time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 || !s.stranded[id] {
		return n, until, false
	}
	n = s.records[i]
	until = n.Created.Add(retryFor)
	twin := slices.IndexFunc(s.copies, func(c copied) bool {
		return c.ID == id && c.Source == n.Source && c.seen().Delivered > 0
	})
	if twin < 0 && n.Approval == "" && s.now().Before(until) && !s.replaced(n) {
		return n, until, true
	}
	if twin >= 0 && n.Delivered == 0 { // the one alert was delivered
		n.Delivered, n.Reason = s.copies[twin].seen().Delivered, ReasonDelivered
		s.records = slices.Clone(s.records)
		s.records[i] = n
	}
	n, _ = s.endOwn(id, ReasonPushFailed)
	return n, until, false
}

// settle ends all that takeUp would go on with, now and when a file that
// couldn't be read is, and returns those that reached nobody.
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
	return out
}
