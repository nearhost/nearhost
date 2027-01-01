package link

import (
	"errors"
	"net/http"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// This file is how the link to the other core is, for this core's user: whether
// each of the two can call the other, and if not why, and whether they have shared
// all there is.

// Standing is how the link is in one word.
type Standing string

// The standings. Restarting and Stopped are no faults: the other core said so first.
const (
	Unchecked    Standing = "unchecked"     // it hasn't been called yet since this core started
	Answering    Standing = "answering"     // it answered when it was last called
	NotAnswering Standing = "not-answering" // it didn't, and hasn't called either
	OneWay       Standing = "one-way"       // it didn't, though its own calls reach this core
	Restarting   Standing = "restarting"    // it said that it would be back
	Stopped      Standing = "stopped"       // its user stopped it
)

// Reason is why calls to the other core fail. The error itself isn't kept, as it
// may hold an address or what another server said.
type Reason string

// The reasons.
const (
	Unreachable Reason = "unreachable" // nothing answers
	Certificate Reason = "certificate" // what answers has another certificate
	Refused     Reason = "refused"     // what answers isn't that core, or can't do what it is asked
	NotLinked   Reason = "not-linked"  // it says that it isn't linked with this one
	NotKnown    Reason = "not-known"   // what answers doesn't know this core, and may not be that one
	TheirFile   Reason = "link-file"   // it can't read its own half of the link
)

// How is how the link to the other core is.
type How struct {
	State  Standing
	Reason Reason // why calls to it fail, with NotAnswering and OneWay
	// Answered is when it last answered this core, and Called when it last called.
	// Each is zero when it hasn't since this core started.
	Answered, Called time.Time
	// Since is when the state began, for all but Unchecked and Answering. For
	// NotAnswering and OneWay that is the first call in a row that failed.
	Since time.Time
	// InStep is whether this core has all that the other one shares. Behind is
	// since when it hasn't though the other one answers, or zero.
	InStep bool
	Behind time.Time
	// Ahead is how far the other core's clock is ahead of this one's, or behind if
	// it is negative; 0 when that is within maxApart or isn't known.
	Ahead time.Duration
}

// maxApart is how far the two cores' clocks may be apart before it is said. What
// each makes is put in order by its own.
const maxApart = time.Minute

// health is what How tells from. Service.mu covers it.
type health struct {
	answered, called time.Time // as in How
	failing          time.Time // when the first call in a row failed; zero once one was answered
	reason           Reason    // why the last one did
	heardSince       bool      // the other core has called since failing
	oneWay           bool      // and a call to it has failed after that
	says             string    // the digest that the other core last gave, or that of the State applied since
	inStep           bool
	behind           time.Time
	ahead            time.Duration
}

// calls notes that the other core called.
func (h *health) calls(now time.Time) { h.called, h.heardSince = now, !h.failing.IsZero() }

// answers notes that it answered.
func (h *health) answers(now time.Time) {
	h.answered, h.failing, h.reason = now, time.Time{}, ""
	h.heardSince, h.oneWay = false, false
}

// fails notes that a call to it failed.
func (h *health) fails(now time.Time, why Reason) {
	if h.failing.IsZero() {
		h.failing = now
	}
	h.reason, h.oneWay = why, h.oneWay || h.heardSince
}

// slept notes that this machine slept until now: nothing was tried meanwhile.
func (h *health) slept(now time.Time) {
	if !h.failing.IsZero() {
		h.failing = now
	}
}

// reasonOf is why a call failed with err, which isThere takes for no answer.
func reasonOf(err error) Reason {
	status, _ := errors.AsType[answerStatus](err)
	m, _ := report.As(err)
	switch {
	case isDisowned(err):
		return NotLinked
	case isRefusal(err), status == http.StatusUnauthorized:
		return NotKnown
	case m == nil, m.Code == report.LinkUnreachable: // nil when the call was given too little time
		return Unreachable
	case m.Code == report.LinkCertificate:
		return Certificate
	case m.Code == report.LinkFile:
		return TheirFile
	}
	return Refused
}

// How is how the link to p is, the core that Other returned. It asks nobody.
func (s *Service) How(p Peer) How {
	s.mu.Lock()
	defer s.mu.Unlock()
	now, h := s.clock(), s.how
	if !s.still(p) {
		return How{State: Unchecked}
	}
	out := How{State: Answering, Answered: h.answered, Called: h.called}
	reason := h.reason
	if s.disowned {
		reason = NotLinked // until it says otherwise
	}
	left := s.watchOf(p)
	switch silent := reason == "" || reason == Unreachable || reason == Refused; {
	// What turns this core away, or has another certificate, has started again.
	case !left.Left.IsZero() && silent && left.holds(now):
		out.State, out.Since = Restarting, left.Left
		if left.ForGood {
			out.State = Stopped
		}
		return out
	case h.failing.IsZero() && h.answered.IsZero():
		out.State = Unchecked
		return out
	case h.failing.IsZero():
		out.InStep, out.Behind, out.Ahead = h.inStep, h.behind, h.ahead
		return out
	}
	out.State, out.Reason, out.Since = NotAnswering, reason, h.failing
	if !left.Left.IsZero() && left.Left.Before(h.failing) {
		out.Since = left.Left
	}
	if h.oneWay && now.Sub(h.called) <= sleptAfter {
		out.State, out.Ahead = OneWay, h.ahead
	}
	return out
}

// noteStep notes, after a round that ended with err, whether this core has all
// that the other one shares.
func (s *Service) noteStep(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, linked, fileErr := s.o.File.Peer()
	h := &s.how
	switch {
	case fileErr != nil || !linked || !h.failing.IsZero() || h.answered.IsZero():
		h.inStep, h.behind = false, time.Time{}
	case err == nil && h.says != "" && h.says == p.Digest:
		h.inStep, h.behind = true, time.Time{}
	default:
		h.inStep = false
		if h.behind.IsZero() {
			h.behind = s.o.Now()
		}
	}
}

// heardTime notes what p, which calls, has its clock at. This core's own calls
// say it better, so it counts only while they fail.
func (s *Service) heardTime(p Peer, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.how.failing.IsZero() || !s.still(p) {
		return
	}
	now := s.o.Now()
	s.how.ahead = clockAhead(at, now.Add(-callTimeout), now)
}

// clockAhead is how far the clock that read at, at some time between from and to
// by this one, is ahead of this one at the least, or behind it if that is
// negative. It is 0 when they may be no more than maxApart apart, and for no time,
// as an older core gives none.
func clockAhead(at, from, to time.Time) time.Duration {
	if at.IsZero() {
		return 0
	}
	at, from, to = at.Round(0), from.Round(0), to.Round(0) // the monotonic clock stops in a sleep
	if least := at.Sub(to); least > maxApart {
		return least
	}
	if least := at.Sub(from); least < -maxApart {
		return least
	}
	return 0
}
