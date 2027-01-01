package notify

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// This file is how an alert outlives either of two linked cores. One that can't
// reach the push service asks the other to push, and one that dies with an alert
// has it pushed by the other, which adopts its copy. An adopted record stays its
// own core's: this one keeps that it was pushed, as of any copy, and tells that
// core when it is back.

// peerWithin is how long the other core has to say that it is there when a
// sender repeats what that core has yet to push. A sender hears within
// answerWithin all the same.
const peerWithin = 2 * time.Second

// Linked is the other core, as far as pushes need it.
type Linked interface {
	// Answers asks the other core whether it is there, until ctx ends.
	Answers(ctx context.Context) bool
	// Relay returns what has the other core push, or nil when there is none or
	// it is thought to be down. It gives Retry for all that isn't the push
	// service's word.
	Relay() func(context.Context, Subscription, Notification) (Outcome, error)
}

// SetLinked sets what calls the other core. Set it before the service is
// shared. Neither of its methods is called with a lock held.
func (s *Service) SetLinked(l Linked) { s.linked = l }

// Adopt pushes the copy with id, which its own core left pending. It does
// nothing for one that is not pending, is over 10 minutes old, or was adopted.
// Nor does it for one that a newer record has replaced, or that is the same
// alert as one of this core's own. It doesn't wait for the pushes.
func (s *Service) Adopt(id string) {
	if s.begin() != nil {
		return
	}
	defer s.work.Done()
	s.accepting.Lock()
	defer s.accepting.Unlock()
	s.adopt(id, answerWithin)
}

// AdoptPending is Adopt for every copy there is, for when the other core has
// died.
func (s *Service) AdoptPending() {
	for _, id := range s.o.Store.pendingCopies() {
		s.Adopt(id)
	}
}

// adopt starts the delivery of the copy with id, whose senders are answered
// within so long, or returns nil if it isn't to be adopted. That it was is saved
// before any push, so that a restart can't make it two. The caller holds
// s.accepting, and has called begin.
func (s *Service) adopt(id string, within time.Duration) *delivery {
	n, ok := s.o.Store.adopt(id)
	if !ok {
		return nil
	}
	d := newDelivery(n, within)
	d.adopted = true
	s.mu.Lock()
	s.active[d.at()] = d
	s.mu.Unlock()
	s.work.Go(func() {
		// Open apps were told of it as a copy, and show no banner for one, so
		// none is given time to.
		var targets []target
		devices, reason := s.devicesFor(d.n)
		for _, device := range devices {
			targets = append(targets, target{device: device})
		}
		s.record(d, 0, reason)
		s.deliver(d, targets)
	})
	return d
}

// repeated is what answers a sender that repeated d, a copy that its own core
// had yet to push: that one's delivery if it answers, and otherwise this core's
// own, with adopted true when it was started for this sender. An error means
// that ctx has ended or the service was closed.
func (s *Service) repeated(ctx context.Context, d *delivery) (now *delivery, adopted bool, err error) {
	if s.linked == nil {
		return d, false, nil
	}
	asking, cancel := context.WithTimeout(ctx, peerWithin)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	answers := s.linked.Answers(asking)
	switch {
	case ctx.Err() != nil:
		return nil, false, ctx.Err()
	case s.ctx.Err() != nil:
		return nil, false, errStopping()
	}
	s.accepting.Lock()
	defer s.accepting.Unlock()
	if !answers {
		if a := s.adopt(d.n.ID, answerWithin-peerWithin); a != nil {
			return a, true, nil
		}
	}
	// It may have been pushed meanwhile, or adopted for another sender.
	if now := s.known(d.n.ID, d.group.source); now != nil {
		return now, false, nil
	}
	return d, false, nil
}

// unpushed reports whether d, which is known, is a copy that waits for its own
// core to push it.
func (s *Service) unpushed(d *delivery) bool {
	return !d.adopted && d.kept.Core != s.o.Core && d.kept.Reason == ReasonPending
}

// endReached ends the pushes of those in changed that have reached as many
// devices as they go to here: the other core has pushed them meanwhile. The
// caller holds s.mu.
func (s *Service) endReached(changed []Notification) {
	for _, n := range changed {
		if d := s.active[keptAt{n.Core, n.ID}]; d != nil && d.devices > 0 && n.Delivered >= d.devices {
			d.reached = true
			d.endPushes()
		}
	}
}

// reachedThere reports whether the other core has pushed d to all its devices.
func (s *Service) reachedThere(d *delivery) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return d.reached
}

// pusherFor is what makes the pushes of d, asking the other core when this one
// can't, unless over says that d is pushed no more by then.
func (s *Service) pusherFor(d *delivery, over func() bool) pusher {
	p := RelayPusher{Direct: s.o.Pusher}
	if d.adopted {
		p.Direct = &s.once // the other core may have had some of them made here
	}
	if s.linked == nil {
		return p
	}
	if relay := s.linked.Relay(); relay != nil {
		p.Peer = func(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
			if over() {
				return Retry, errors.New("the notification is pushed no more")
			}
			return relay(ctx, sub, n)
		}
	}
	return p
}

// ErrNotHeld is PushFor's for an address that isn't to be called.
var ErrNotHeld = report.Errorf(report.LinkNoDevice, "No device here takes pushes at that address.")

// PushFor pushes n to the device that takes pushes at endpoint, one of this
// core's or of the other's, for that other core, which can't. It never asks that
// one in turn. What was taken within the last 10 minutes isn't pushed again. An
// address that no such device has is ErrNotHeld, whatever the reason, and is not
// called. Otherwise the outcome and error are the pusher's, or Retry with an
// error when ctx ends first: the push then goes on, for the next try to find.
//
// The limits are those of a send, counted apart from the sends here. One record
// counts once, whatever number of devices and tries it takes.
func (s *Service) PushFor(ctx context.Context, endpoint string, n Notification) (Outcome, error) {
	if err := s.begin(); err != nil {
		return Retry, err
	}
	defer s.work.Done()
	device, ok := s.holding(endpoint)
	if !ok {
		return Refused, ErrNotHeld
	}
	if err := s.once.allow(n); err != nil {
		return Retry, err
	}
	return s.pushOnce(ctx, &s.once, device, n)
}

// holding is the device that takes pushes at endpoint, if one does now.
func (s *Service) holding(endpoint string) (PushDevice, bool) {
	if !s.o.Networked() {
		return PushDevice{}, false
	}
	devices, err := s.subscribed()
	i := slices.IndexFunc(devices, func(d PushDevice) bool { return d.Sub.Endpoint == endpoint })
	if err != nil || i < 0 {
		return PushDevice{}, false
	}
	return devices[i], true
}

// oncePusher makes the pushes that both cores may ask for: those of records the
// other core made or asks this one to push. Each record goes to each address
// once within retryFor, if it is taken. A push goes on when its caller's context
// ends, since whether it was taken would otherwise never be known.
type oncePusher struct {
	s *Service

	mu      sync.Mutex
	pushes  map[pushedTo]*onePush
	limits  *limiter
	counted map[keptAt]time.Time // when each record was counted for limits
}

type pushedTo struct {
	record   keptAt
	endpoint string
}

// onePush is a push that was made or is under way. The rest is set before done
// is closed.
type onePush struct {
	done    chan struct{}
	outcome Outcome
	err     error
	ended   time.Time
}

// allow counts n, unless it was counted before, or says that there are too
// many. Nearhost's own have no limit, as where they are made.
func (o *oncePusher) allow(n Notification) error {
	if n.Source.Kind == FromNearhost {
		return nil
	}
	now, at := o.s.o.Now(), keptAt{n.Core, n.ID}
	o.mu.Lock()
	defer o.mu.Unlock()
	// A record is tried for no longer than this.
	maps.DeleteFunc(o.counted, func(_ keptAt, when time.Time) bool { return now.Sub(when) > retryFor })
	if _, ok := o.counted[at]; ok {
		return nil
	}
	if left := o.limits.allow(n.Source, n.App, now); left > 0 {
		return overLimit(left)
	}
	o.counted[at] = now
	return nil
}

func (o *oncePusher) Push(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
	to := pushedTo{keptAt{n.Core, n.ID}, sub.Endpoint}
	now := o.s.o.Now()
	o.mu.Lock()
	maps.DeleteFunc(o.pushes, func(_ pushedTo, p *onePush) bool {
		return isClosed(p.done) && (p.outcome != Took || now.Sub(p.ended) >= retryFor)
	})
	p := o.pushes[to]
	if p == nil {
		p = &onePush{done: make(chan struct{})}
		o.pushes[to] = p
		o.s.work.Go(func() { // the caller is counted there, so Close waits yet
			defer close(p.done)
			p.outcome, p.err = o.s.o.Pusher.Push(o.s.ctx, sub, n)
			p.ended = o.s.o.Now()
		})
	}
	o.mu.Unlock()
	select {
	case <-p.done:
		return p.outcome, p.err
	case <-ctx.Done():
		return Retry, errors.New("the push service didn't answer in time")
	}
}

// pendingCopies is the IDs of the copies that wait for a push and were not
// adopted, oldest first.
func (s *Store) pendingCopies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range slices.Backward(s.copies) {
		if !c.Adopted && c.seen().Reason == ReasonPending {
			out = append(out, c.ID)
		}
	}
	return out
}

// adopt marks the copy with id as adopted and returns it as it is here, or false
// when it isn't to be: see Service.Adopt. That it could not be saved is no
// reason not to push it: an alert outlives a disk fault.
func (s *Store) adopt(id string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	i := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id })
	if i < 0 {
		return Notification{}, false
	}
	n := s.copies[i].seen()
	if s.copies[i].Adopted || n.Reason != ReasonPending || s.now().Sub(n.Created) > retryFor {
		return Notification{}, false
	}
	if own := s.index(id); own >= 0 && s.records[own].Source == n.Source {
		return Notification{}, false
	}
	if n.Key != "" && slices.ContainsFunc(s.all(), func(newer Notification) bool { return before(n, newer) && ends(newer, n) }) {
		return Notification{}, false
	}
	copies := slices.Clone(s.copies)
	copies[i].Adopted = true
	_ = s.commitAll(s.records, copies)
	return n, true
}

// pushedCopy notes that the copy with id went from here to so many devices, for
// the other core to hear. An error is as Update's.
func (s *Store) pushedCopy(id string, devices int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retry()
	s.prune()
	i := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id })
	if i < 0 || s.copies[i].seen().Delivered >= devices {
		return s.flush()
	}
	defer s.tell()
	copies := slices.Clone(s.copies)
	copies[i].PushedHere = devices
	return s.commitAll(s.records, copies)
}

// copyWith is the copy with id, as it is here.
func (s *Store) copyWith(id string) (Notification, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.copies, func(c copied) bool { return c.ID == id })
	if i < 0 {
		return Notification{}, false
	}
	return s.copies[i].seen(), true
}
