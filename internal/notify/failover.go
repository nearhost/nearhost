package notify

import (
	"cmp"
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
	// Linked reports whether there is another core. It may be called with any
	// lock held.
	Linked() bool
	// Relay returns what has the other core push, or nil when there is none or
	// it is thought to be down. It gives Retry for all that isn't the push
	// service's word.
	Relay() func(context.Context, Subscription, Notification) (Outcome, error)
}

// SetLinked sets what calls the other core. Set it before the service is
// shared. Of its methods only Linked is called with a lock held.
func (s *Service) SetLinked(l Linked) {
	s.linked = l
	s.o.Store.linked = l.Linked
}

// isLinked reports whether there is another core.
func (s *Service) isLinked() bool { return s.linked != nil && s.linked.Linked() }

// Adopt pushes the copy with id, which its own core left pending, to the devices
// that core had left. It does nothing for one that has none left, that first came
// over 10 minutes ago, or that was adopted, unless an earlier run was pushing it.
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
	for _, id := range s.o.Store.unpushed(false) {
		s.Adopt(id)
	}
}

// TakeUp goes on with what this core was pushing when it last stopped, its own
// records and those it adopted, for the devices they had left. It is for a core
// that is linked, once it has heard what the other one pushed meanwhile, or that
// one didn't answer.
func (s *Service) TakeUp() {
	if s.begin() != nil {
		return
	}
	defer s.work.Done()
	for _, id := range s.o.Store.lost() {
		s.takeUp(id)
	}
	for _, id := range s.o.Store.unpushed(true) {
		s.Adopt(id)
	}
}

func (s *Service) takeUp(id string) {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	if s.isActive(keptAt{s.o.Core, id}) {
		return
	}
	was, _ := s.o.Store.own(id)
	n, until, ok := s.o.Store.takeUp(id)
	if !ok {
		if n.ID != "" {
			s.publishShown(n)
		}
		return
	}
	if was.Reason == ReasonPending && n.Reason != ReasonPending {
		s.publishShown(n) // it has reached somebody already, which nothing below tells
	}
	d := newDelivery(n, answerWithin)
	d.resumed, d.until = true, until
	s.start(d)
}

// Settle ends what TakeUp would go on with of this core's own, for one that is
// linked with no other.
func (s *Service) Settle() {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	for _, n := range s.o.Store.settle() {
		s.publishShown(n)
	}
}

// start has d go on. The caller holds s.accepting, and has called begin.
func (s *Service) start(d *delivery) {
	s.mu.Lock()
	s.active[d.at()] = d
	s.mu.Unlock()
	s.work.Go(func() { s.goOn(d) })
}

func (s *Service) isActive(at keptAt) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active[at] != nil
}

// adopt starts the delivery of the copy with id, whose senders are answered
// within so long, or returns nil if it isn't to be adopted. That it was is saved
// before any push, so that a restart can't make it two. The caller holds
// s.accepting, and has called begin.
func (s *Service) adopt(id string, within time.Duration) *delivery {
	held, ok := s.o.Store.copyWith(id)
	if !ok || s.isActive(keptAt{held.Core, id}) {
		return nil
	}
	n, until, gaveUp, ok := s.o.Store.adopt(id)
	if gaveUp && held.seen().Reason == ReasonPending {
		s.publishShown(n)
	}
	if !ok {
		return nil
	}
	d := newDelivery(n, within)
	d.adopted, d.until = true, until
	s.start(d)
	return d
}

// repeated is what answers a sender that repeated d, a copy that its own core
// had yet to push: that one's delivery if it answers, and otherwise this core's
// own, with adopted true when it was started for this sender. When that one
// doesn't answer and nothing is under way here, nobody pushes it any more, and
// the answer says so. An error means that ctx has ended or the service was
// closed.
func (s *Service) repeated(ctx context.Context, d *delivery) (now *delivery, adopted bool, err error) {
	if !s.isLinked() {
		return d, false, nil
	}
	asking, cancel := context.WithTimeoutCause(ctx, peerWithin, ErrNoAnswer)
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
	now = cmp.Or(s.known(d.n.ID, d.group.source), d)
	if !isClosed(now.answered) || now.n.Delivered > 0 {
		return now, false, nil
	}
	n := now.n
	c, _ := s.o.Store.copyWith(n.ID)
	switch under := s.isActive(now.at()); {
	case n.Core != s.o.Core && (under || answers && c.unfinished()):
		n.Reason = ReasonPending
	case n.Reason == ReasonPending && !under:
		n.Reason = ReasonPushFailed
	}
	return answeredWith(n), false, nil
}

// answeredWith is a delivery that has ended, with n as it then was.
func answeredWith(n Notification) *delivery {
	d := &delivery{n: n, kept: n, group: group{n.Source, n.App, n.Key}, answered: make(chan struct{})}
	d.answer(nil)
	return d
}

// unpushed reports whether d, which is known, is a copy that its own core has
// yet to push to some device, and that wasn't pushed from here instead.
func (s *Service) unpushed(d *delivery) bool {
	if d.adopted || d.kept.Core == s.o.Core {
		return false
	}
	c, _ := s.o.Store.copyWith(d.kept.ID)
	return c.unfinished() && (c.Ended == "" || c.seen().Delivered == 0)
}

// stop ends the pushes of d to devices, which the other core has reached. The
// caller holds Service.mu.
func (d *delivery) stop(devices ...string) {
	for _, id := range devices {
		if c := d.stops[id]; c != nil && !isClosed(c) {
			close(c)
		}
	}
}

// pusherFor is what makes the pushes of d to device, asking the other core when
// this one can't, unless over says that d is pushed no more by then.
func (s *Service) pusherFor(d *delivery, device PushDevice, over func() bool) pusher {
	direct := seenPusher{s, device.Peer, over}
	p := RelayPusher{Direct: direct}
	linked := s.isLinked()
	if d.adopted || linked {
		// The other core may ask for it too, or have asked. The delivery keeps
		// what was taken.
		p.Direct = notingPusher{&s.once, direct, func() {}}
	}
	if !linked {
		return p
	}
	if relay := s.linked.Relay(); relay != nil {
		p.Peer = func(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
			if over() {
				return Retry, errOver
			}
			// That core may yet wait for names, and then pushes nothing that
			// was given up.
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				select {
				case <-d.over:
					cancel()
				case <-ctx.Done():
				}
			}()
			return relay(ctx, sub, n)
		}
	}
	return p
}

// ErrNotHeld is PushFor's for an address that isn't to be called.
var ErrNotHeld = report.Errorf(report.LinkNoDevice, "No device here takes pushes at that address.")

// PushFor pushes n to the device that takes pushes at endpoint, one of this
// core's or of the other's, for that other core, which can't. It never asks that
// one in turn. What is known to have reached the device isn't pushed again. An
// address that no such device has is ErrNotHeld, whatever the reason, and is not
// called. Otherwise the outcome and error are the pusher's, or Retry with an
// error when ctx ends first: the push then goes on, for the next try to find.
//
// Of a record of this core's own it pushes what is kept here, whatever n says of
// it. Once that has gone from the history n is pushed without its link and
// approval, which only this core can vouch for.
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
	if n.Core == s.o.Core {
		if held, ok := s.o.Store.own(n.ID); ok {
			n = held
		} else {
			n.Link, n.Approval = "", ""
		}
	}
	if err := s.once.allow(n); err != nil {
		return Retry, err
	}
	if s.o.Store.hasReached(n, device.name) {
		return Took, nil
	}
	// Whoever asked may not hear of it, as it stops or the push takes too long.
	over := func() bool {
		return ctx.Err() != nil || n.expiredAt(s.o.Now()) || s.o.Store.isReplaced(n) || s.o.Store.hasReached(n, device.name)
	}
	return s.pushOnce(ctx, notingPusher{&s.once, seenPusher{s, device.Peer, over}, func() { s.reachedFor(n, device.name) }}, device, n)
}

// reachedFor notes that device has n, which was pushed for the other core.
func (s *Service) reachedFor(n Notification, device string) {
	if n.Core == s.o.Core {
		_ = s.ApplyOwn(nil, nil, map[string][]string{n.ID: {device}})
		return
	}
	s.accepting.Lock()
	defer s.accepting.Unlock()
	now, first := s.o.Store.reachedCopy(n, device)
	s.mu.Lock()
	if d := s.active[keptAt{n.Core, n.ID}]; d != nil {
		d.stop(device)
	}
	s.mu.Unlock()
	if first {
		s.publishShown(now)
	}
}

// notingPusher is oncePusher for one device, with what makes the push, and took
// for one whose outcome is to be kept even when nobody waits for it any more.
type notingPusher struct {
	*oncePusher
	direct seenPusher
	took   func()
}

func (p notingPusher) Push(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
	return p.push(ctx, p.direct, sub, n, p.took)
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

// oncePusher makes the pushes that both cores may ask for, which while there are
// two is all of them. Each record goes to each address once within retryFor, if
// it is taken. A push goes on when its caller's context ends, since whether it
// was taken would otherwise never be known.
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

// push has direct push n to sub, unless that was done or is under way. It calls
// took, if it starts the push and that is taken, before anyone hears of it.
func (o *oncePusher) push(ctx context.Context, direct pusher, sub Subscription, n Notification, took func()) (Outcome, error) {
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
			p.outcome, p.err = direct.Push(o.s.ctx, sub, n)
			p.ended = o.s.o.Now()
			if p.outcome == Took {
				took()
			}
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
