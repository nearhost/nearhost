package link

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// This file is how a core tells its user that the other one can't be reached,
// and that it can again. It goes by the checks that the loop makes, and by what
// the other core says as it stops (/leaving).
//
// Only a check that is answered as it should be ends an alert. A call from the
// other core shows that it is alive, so there is no alert while it calls, even
// if this core can't call it.

const (
	// goneAfter is how long the other core is tried without an answer before the
	// user is told.
	goneAfter = 3 * time.Minute
	// restartWithin is how long a core that stops, but not for good, has to come
	// back before that. A reboot that fails looks the same.
	restartWithin = 10 * time.Minute
	// sleptAfter is the time between two looks at the clock from which this
	// machine is taken to have slept: nothing then says how long the other core
	// was really tried. It is three times syncEvery.
	sleptAfter = 90 * time.Second
	// leaveWithin bounds all that telling the other core of a stop takes.
	leaveWithin = time.Second
)

// runHeader names the run of the core that calls, in each call. A call from the
// run that has said that it leaves, which came in late, is no return.
const runHeader = "Nearhost-Run"

// maxRun is the longest name of a run that is taken for one.
const maxRun = 64

// holds reports whether what the other core said as it left keeps the user from
// being told that it is gone.
func (w Watch) holds(now time.Time) bool {
	if w.Left.IsZero() {
		return false
	}
	passed := now.Sub(w.Left)
	return w.ForGood || passed >= 0 && passed < restartWithin
}

// back is w once the other core was heard from, in the run called run, if it
// said which.
func (w Watch) back(run string) Watch {
	if run != "" && run == w.Run {
		return w
	}
	return Watch{Told: w.Told}
}

// clock is the time without the monotonic clock, which stops on some systems
// while the machine sleeps, so a sleep shows on each.
func (s *Service) clock() time.Time { return s.o.Now().Round(0) }

// watchOf is what is kept of how p went: what this run has, which may not have
// been saved, or else what p's file says. The caller holds s.mu.
func (s *Service) watchOf(p Peer) Watch {
	if s.watchFor != p.Token {
		s.watch, s.watchFor, s.unsaved = p.Watch, p.Token, false
	}
	return s.watch
}

// keepWatch keeps w for p, which was read since s.mu was taken, as the caller
// holds it. What can't be saved is kept for this run, and tried again at the next
// check.
func (s *Service) keepWatch(p Peer, w Watch) {
	s.watch, s.watchFor = w, p.Token
	p.Watch = w
	err := s.o.File.Save(p)
	s.unsaved = err != nil
	if err != nil {
		s.log(report.Warnf(report.LinkFile, "Nearhost could not save what it knows of %s, so it may tell you twice that it can't be reached.", p.Machine).Because("%s", err).Wrap(err))
	}
}

// startWatch has the other core be tried from now on. The caller holds s.mu.
func (s *Service) startWatch() {
	now := s.clock()
	s.since, s.looked = now, now
}

// look takes the time. When this machine has slept since the last look, the other
// core is tried from now on. The caller holds s.mu.
func (s *Service) look() time.Time {
	now := s.clock()
	if passed := now.Sub(s.looked); passed < 0 || passed > sleptAfter {
		s.since = now
	}
	s.looked = now
	return now
}

// alive notes that the other core p called, in the run called run. The caller
// holds s.mu.
func (s *Service) alive(p Peer, run string) {
	s.since, s.disowned = s.clock(), false
	w := s.watchOf(p)
	if back := w.back(run); back != w {
		s.keepWatch(p, back)
	}
}

// answered notes that p answered a check as it should, in the run called run, and
// tells the user if they were told that it can't be reached.
func (s *Service) answered(p Peer, run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running.Err() != nil || !s.still(p) {
		return
	}
	p, _, err := s.o.File.Peer() // it may have changed since the check began
	if err != nil {
		return
	}
	s.since, s.disowned = s.clock(), false
	w := s.watchOf(p)
	now := w.back(run)
	if w.Told {
		own, from := s.ownNames()
		s.o.Notes.SendOwn(notify.Notification{
			Event: notify.EventProblems, Title: fmt.Sprintf("%s can reach %s again", own, p.Machine), Priority: notify.Low,
			Link: "/", Key: watchKey(p), Source: notify.Source{Name: from},
		})
		now.Told = false
	}
	if now != w {
		s.keepWatch(p, now)
	}
}

// tellIfGone tells the user, once a check has been made, that the other core
// can't be reached, if it has been tried for long enough. They are told before
// that is saved: a second alert beats none.
func (s *Service) tellIfGone() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.look()
	p, linked, err := s.o.File.Peer()
	if s.running.Err() != nil || err != nil || !linked {
		s.since = now // no check can be made
		return
	}
	w := s.watchOf(p)
	if !p.Unwatched && !w.Told && now.Sub(s.since) >= goneAfter && !w.holds(now) {
		own, from := s.ownNames()
		s.o.Notes.SendOwn(notify.Notification{
			Event: notify.EventProblems, Title: fmt.Sprintf("%s can't reach %s", own, p.Machine), Priority: notify.High,
			Body: fmt.Sprintf("It hasn't answered since %s. Alerts sent to %s may not arrive until it is back.", s.since.Local().Format("15:04 MST"), p.Machine),
			Link: "/", Key: watchKey(p), Source: notify.Source{Name: from},
		})
		w.Told = true
		s.keepWatch(p, w)
	} else if s.unsaved {
		s.keepWatch(p, w)
	}
}

// watchKey groups what is told of the core p. A restarted core finds the alert by
// it, so it must not change.
func watchKey(p Peer) string { return "link:" + p.Core }

// ownNames is this core's machine as the other core calls it, and as this one's
// own notifications do, which the loop has listed by now.
func (s *Service) ownNames() (machine, source string) {
	source = "this machine"
	var own []Machine
	if list := s.own.Load(); list != nil && len(*list) > 0 {
		own, source = *list, (*list)[0].Name
	}
	if machine = s.host(own); machine == "" {
		machine = source
	}
	return machine, source
}

// SetWatch sets whether this core's user is told when the other can't be reached.
// Turned off, nothing more is told of what was told. Turned on, the other core is
// tried from now on.
func (s *Service) SetWatch(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.stopping(); err != nil {
		return err
	}
	p, linked, err := s.o.File.Peer()
	switch {
	case err != nil:
		return err
	case !linked:
		return report.Errorf(report.LinkNone, "This Nearhost is not linked with another.")
	case p.Unwatched == !on:
		return nil
	}
	w := s.watchOf(p)
	w.Told = false
	p.Unwatched, p.Watch = !on, w
	if err := s.o.File.Save(p); err != nil {
		return report.Errorf(report.LinkFile, "Nearhost could not save that, so the other core is watched as before.").Because("%s", err).Wrap(err)
	}
	s.watch, s.unsaved = w, false
	s.since = s.clock()
	return nil
}

// Disowned reports whether the other core said, when it last spoke, that it isn't
// linked with this one: it was reset, or the link was ended there.
func (s *Service) Disowned() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.disowned
}

type leavingBody struct {
	ForGood bool `json:"forGood"`
}

// Leave tells the other core that this one stops: for good, or to come back, as
// far as this one knows. It is called once this service and the notifications'
// have been closed, so that it is the last that the other core hears. It takes
// leaveWithin at most, and whether it was heard makes no difference here. Without
// a link it does nothing.
func (s *Service) Leave(forGood bool) {
	if !s.Linked() {
		return
	}
	p, linked, err := s.o.File.Peer()
	if err != nil || !linked {
		return
	}
	c, err := s.client(p)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), leaveWithin)
	defer cancel()
	_ = c.Call(ctx, http.MethodPost, Prefix+"/leaving", leavingBody{ForGood: forGood}, nil)
}

// serveLeaving keeps that the other core p stops.
func (s *Service) serveLeaving(w http.ResponseWriter, r *http.Request, p Peer) {
	var in leavingBody
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the body is not the JSON this route takes"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.stopping(); err != nil {
		s.refuse(w, err)
		return
	}
	if !s.still(p) {
		s.refuse(w, notLinked())
		return
	}
	p, _, err := s.o.File.Peer()
	if err != nil {
		s.refuse(w, err)
		return
	}
	s.keepWatch(p, Watch{Told: s.watchOf(p).Told, Left: s.clock().UTC(), ForGood: in.ForGood, Run: runOf(r)})
	w.WriteHeader(http.StatusNoContent)
}

// runOf is the run of the core that made r, or "" when it doesn't say.
func runOf(r *http.Request) string {
	if run := r.Header.Get(runHeader); len(run) <= maxRun {
		return run
	}
	return ""
}

// client is NewClient for p, with which this run calls.
func (s *Service) client(p Peer) (*Client, error) {
	c, err := NewClient(p)
	if err == nil {
		c.run = s.runName
	}
	return c, err
}
