package link

import (
	"errors"
	"net/http"
	"slices"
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

// Lag is why this core lacks some of what the other one shares, though that one
// answers.
type Lag string

// The lags.
const (
	CutOff     Lag = "cut-off"     // what it shares doesn't arrive whole, or in time
	TheirState Lag = "their-state" // it can't say what it shares
	Unusable   Lag = "unusable"    // what it shares can't be used here
	NotSaved   Lag = "not-saved"   // this core can't save it
	OwnState   Lag = "own-state"   // this core can't say what it shares itself, and so asks for nothing
	TooLong    Lag = "too-long"    // an answer came that is longer than any core of this release gives
	TheirSize  Lag = "their-size"  // what it shares is more than fits in an answer
	OwnSize    Lag = "own-size"    // what this core shares is, and so it asks for nothing
	Busy       Lag = "busy"        // more came each time it was taken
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
	// since when it hasn't though the other one answers, or zero, and Lag is why.
	InStep bool
	Behind time.Time
	Lag    Lag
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
	back             time.Time // when it was last called back for that; zero while it hasn't been since failing
	backFor          string    // the run that called then
	oneWay           bool      // and a call to it has failed after that
	inStep           bool      // as in How, when the other core was last asked what it has
	behind           time.Time // as in How; what is missing is missing too while it doesn't answer
	lag              Lag
	said             []Lag     // the reasons that the log has since it was last in step
	tried            time.Time // since when the other core is tried: this machine was off or asleep before
	ahead            time.Duration
}

// calls notes that the other core called.
func (h *health) calls(now time.Time) { h.called, h.heardSince = now, !h.failing.IsZero() }

// callBack reports whether the other core, which has just called in the run called
// run, is to be called at once, as it may be back: calls to it fail, and this is
// the first it makes since they do, or since it started again, or for a while. Not
// each time: two cores that hear each other, but not each other's answers, would
// call without end.
func (h *health) callBack(now time.Time, run string) bool {
	if !h.heardSince {
		return false
	}
	passed := now.Sub(h.back) // less than none when the clock was set back
	if !h.back.IsZero() && passed >= 0 && passed < syncEvery && !otherRun(run, h.backFor) {
		return false
	}
	h.back, h.backFor = now, run
	return true
}

// answers notes that it answered.
func (h *health) answers(now time.Time) {
	h.answered, h.failing, h.reason = now, time.Time{}, ""
	h.heardSince, h.oneWay = false, false
	h.back, h.backFor = time.Time{}, ""
}

// fails notes that a call to it failed.
func (h *health) fails(now time.Time, why Reason) {
	if h.failing.IsZero() {
		h.failing = now
	}
	h.reason, h.oneWay = why, h.oneWay || h.heardSince
	h.inStep = false // until it is asked again what it has
}

// awake notes that the other core is tried from now on, as this core has started or
// its machine has slept: nothing was tried before.
func (h *health) awake(now time.Time) {
	h.tried = now
	if !h.behind.IsZero() {
		h.behind = now
	}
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
	if s.disowned && reason != NotKnown {
		reason = NotLinked // until it says otherwise, or something else answers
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
		out.InStep, out.Behind, out.Lag, out.Ahead = h.inStep, h.behind, h.lag, h.ahead
		return out
	}
	out.State, out.Reason, out.Since = NotAnswering, reason, h.failing
	if !left.Left.Before(h.tried) && !left.Left.IsZero() && left.Left.Before(h.failing) {
		out.Since = left.Left
	}
	// One that called later than now did before the clock was set back.
	if passed := now.Sub(h.called); h.oneWay && passed >= 0 && passed <= sleptAfter {
		out.State, out.Ahead = OneWay, h.ahead
	}
	return out
}

// noteStep notes, after p answered a round that asked what it has, why this core
// doesn't hold all of it, or "" when it does. No other round says anything of that.
// err is what the round failed with, if it did. Each reason is logged once until
// this core has it all.
func (s *Service) noteStep(p Peer, why Lag, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running.Err() != nil || !s.still(p) {
		return
	}
	h := &s.how
	h.inStep, h.lag = why == "", why
	if h.inStep {
		h.behind, h.said = time.Time{}, nil
		return
	}
	if h.behind.IsZero() {
		h.behind = s.clock()
	}
	if !h.news(why) {
		return
	}
	switch {
	case why == CutOff:
		// The error isn't told: it may hold what a proxy said.
		m := report.Warnf(report.LinkBehind, "%s answers, but not all that it shares arrives, so this core may lack some of its notifications.", p.Machine)
		if status, ok := errors.AsType[answerStatus](err); ok {
			m = m.Because("%s", status)
		}
		s.log(m)
	case err != nil:
		s.failed(err)
	case why == Busy:
		s.log(report.Warnf(report.LinkBehind, "More came from %s each time Nearhost took what it shares, so this core may lack some of its notifications.", p.Machine))
	}
}

// noteOwn logs err, with which this core couldn't say what it shares, once as
// noteStep does. It is for a round that p didn't answer, or that only a change
// woke, which doesn't ask whether p is there.
func (s *Service) noteOwn(p Peer, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running.Err() == nil && s.still(p) && s.how.news(ownLag(err)) {
		s.failed(err)
	}
}

// news reports whether the log has yet to say why since this core last had it
// all, and takes it that it does now.
func (h *health) news(why Lag) bool {
	if slices.Contains(h.said, why) {
		return false
	}
	h.said = append(h.said, why)
	return true
}

// lagOf is why what the other core shares couldn't be had, by the error that it, or
// what stands before it, gave. Only Nearhost's own words are that core's.
func lagOf(err error) Lag {
	m, ok := report.As(err)
	if _, newer := errors.AsType[otherCode](err); newer {
		return TheirState
	}
	switch {
	case errors.Is(err, errTooLong):
		return TooLong
	case !ok, m.Code == report.LinkUnreachable, m.Code == report.LinkCertificate, m.Code == report.LinkRefused:
		return CutOff
	case m.Code == report.LinkTooMuch:
		return TheirSize
	}
	return TheirState
}

// ownLag is why this core couldn't say what it shares, by the error of state.
func ownLag(err error) Lag {
	if m, ok := report.As(err); ok && m.Code == report.LinkTooMuch {
		return OwnSize
	}
	return OwnState
}

// unusable reports whether err, which apply gave, is that the State itself is
// wrong, and not that it couldn't be kept.
func unusable(err error) bool {
	m, ok := report.As(err)
	return ok && m.Code == report.LinkRefused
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
