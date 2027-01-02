package link

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// This file is what one core does for the other when that one can't: it pushes
// what the other can't push (/push), takes what a machine whose own core has
// stopped sends (/send), and pushes what a core that has died left behind.

// missedToAdopt is how many checks in a row the other core misses before what it
// left pending is pushed from here.
const missedToAdopt = 2

// sendTimeout is how long the other core has to answer a send. It may wait
// listWithin for its machines, and then answers within 10 seconds.
const sendTimeout = 15 * time.Second

// heard notes that the other core is there. The caller holds s.mu.
func (s *Service) heard() { s.seen, s.lost, s.missed = s.clock(), false, 0 }

// noteCall keeps whether p is there, by the outcome of a call to it. A call that
// its caller gave up says nothing, unlike one for which p took all the time that
// ctx gave it.
func (s *Service) noteCall(ctx context.Context, p Peer, err error) {
	defer s.tellOfLink() // once s.mu is free
	there := isThere(err)
	if !there && ctx.Err() != nil && !errors.Is(context.Cause(ctx), notify.ErrNoAnswer) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.still(p):
	case there:
		s.heard()
		s.disown(false)
		s.how.answers(s.clock())
	default:
		s.lost = true
		reason := reasonOf(err)
		if isRefusal(err) { // another's 401 says nothing of the link
			s.disown(reason == NotLinked)
		}
		s.how.fails(s.clock(), reason)
	}
}

// isThere reports whether a call that gave err was answered by a core that
// runs and knows the link: it did what it was asked, or said why not in
// Nearhost's own words. What stands before a dead one may answer too, but not
// with those. One that can't read its link, or refuses this core, can't say what
// it pushed and does nothing that is asked of it, so it is as good as none. If it
// was only unlinked it may push still, and a device then gets that twice.
func isThere(err error) bool {
	if err == nil {
		return true
	}
	m, ok := report.As(err)
	return ok && !isRefusal(err) &&
		!slices.Contains([]report.Code{report.LinkUnreachable, report.LinkCertificate, report.LinkRefused, report.LinkFile}, m.Code)
}

// isRefusal reports whether err is a 401 in Nearhost's own words: what answered
// doesn't know this core. Any other 401 is a report.LinkRefused.
func isRefusal(err error) bool {
	m, ok := report.As(err)
	if !ok {
		return false
	}
	e, _ := report.Lookup(m.Code)
	return e.Status == http.StatusUnauthorized
}

// isDisowned reports whether err is the other core saying that it isn't linked
// with this one. A core that refuses for any other reason hasn't said that: its
// API turns every caller away that it doesn't know, link or none.
func isDisowned(err error) bool {
	m, ok := report.As(err)
	return ok && m.Code == report.LinkNotLinked
}

// checked counts a check of the other core that has just been made, and returns
// how many that one has missed in a row.
func (s *Service) checked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lost {
		s.missed++
	}
	return s.missed
}

// ping asks p, by c, whether it is there, and notes it.
func (s *Service) ping(ctx context.Context, c *Client, p Peer) bool {
	_, err := s.hello(ctx, c, p, "")
	return isThere(err)
}

// hello tells p, by c, the digest of this core's State, and notes whether it
// answered.
func (s *Service) hello(ctx context.Context, c *Client, p Peer, digest string) (helloAnswer, error) {
	var out helloAnswer
	began := s.o.Now()
	err := c.Call(ctx, http.MethodPost, Prefix+"/hello", helloBody{Digest: digest, Time: began.UTC()}, &out)
	ahead := clockAhead(out.Time, began, s.o.Now())
	if err == nil && out.Core != p.Core {
		err = anotherCore(p)
	}
	s.noteCall(ctx, p, err)
	if err == nil {
		s.answered(p, out.Run, ahead)
	}
	return out, err
}

// anotherCore is the error when what answers at the address of p isn't p.
func anotherCore(p Peer) error {
	return report.Errorf(report.LinkRefused, "What answers at the address of %s is another core.", p.Machine)
}

// Answers asks the other core whether it is there, until ctx ends. Without a
// link there is none to speak for, so nothing is taken over from it.
func (s *Service) Answers(ctx context.Context) bool {
	p, linked, err := s.o.File.Peer()
	if err != nil || !linked {
		return true
	}
	c, err := s.client(p)
	return err == nil && s.ping(ctx, c, p)
}

// Linked reports whether there is another core to share with.
func (s *Service) Linked() bool {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	return s.stopLoop != nil
}

// Relay returns what has the other core push a notification to a device, or nil
// when there is no link, or that core didn't answer when it was last called.
func (s *Service) Relay() func(context.Context, notify.Subscription, notify.Notification) (notify.Outcome, error) {
	if !s.Linked() {
		return nil // and nothing need be read
	}
	s.mu.Lock()
	lost := s.lost
	s.mu.Unlock()
	if lost {
		return nil
	}
	p, linked, err := s.o.File.Peer()
	if err != nil || !linked {
		return nil
	}
	return func(ctx context.Context, sub notify.Subscription, n notify.Notification) (notify.Outcome, error) {
		return s.relay(ctx, p, sub, n)
	}
}

// relay asks p to push n to sub. All that isn't the push service's word is
// Retry, a core too old for the route included.
func (s *Service) relay(ctx context.Context, p Peer, sub notify.Subscription, n notify.Notification) (notify.Outcome, error) {
	c, err := s.client(p)
	if err != nil {
		return notify.Retry, err
	}
	var out pushAnswer
	// It goes as it is kept here. That core makes of it what the device is to
	// see, as it may be of either.
	err = c.Call(ctx, http.MethodPost, Prefix+"/push", pushBody{Endpoint: sub.Endpoint, Record: n}, &out)
	s.noteCall(ctx, p, err)
	if err != nil {
		return notify.Retry, err
	}
	switch out.Outcome {
	case "took":
		return notify.Took, nil
	case "gone":
		return notify.Gone, errors.New("the push service ended the subscription")
	}
	return notify.Retry, errors.New("the other core couldn't push it either")
}

type pushBody struct {
	Endpoint string              `json:"endpoint"`
	Record   notify.Notification `json:"record"`
}

// pushAnswer has the outcome by its name. One that isn't known counts as retry.
type pushAnswer struct {
	Outcome string `json:"outcome"`
}

var outcomes = map[notify.Outcome]string{notify.Took: "took", notify.Gone: "gone", notify.Retry: "retry", notify.Refused: "refused"}

// pushAnswerWithin is how long /push waits for the push service. It is shorter
// than what the other core gives this one to answer, so that a slow push service
// isn't taken for a dead core. The push goes on, and the next call finds it.
const pushAnswerWithin = 3 * time.Second

// servePush pushes a notification for the other core p to one device, if this
// core holds it, and never asks p in turn. The record may be this core's own,
// when p had adopted it.
func (s *Service) servePush(w http.ResponseWriter, r *http.Request, p Peer) {
	var in pushBody
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Record.Core != p.Core && in.Record.Core != s.o.Core {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the body is not a record of either core, with the address to push it to"))
		return
	}
	n, err := notify.CleanCopy(in.Record)
	if err != nil {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the record can't be used: %s", err))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), pushAnswerWithin)
	defer cancel()
	if names, ok := s.namesSoon(ctx, p); ok {
		n.Source = names.ToOwn(n.Source)
	}
	outcome, err := s.o.Notes.PushFor(ctx, in.Endpoint, n)
	if m, ok := report.As(err); ok && (errors.Is(err, notify.ErrNotHeld) || m.Code == report.NotifyLimited || m.Code == report.CoreNotRunning) {
		s.refuseSend(w, err)
		return
	}
	// Why it failed stays here: the other core keeps its own reason.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(pushAnswer{Outcome: outcomes[outcome]})
}

type sendBody struct {
	Machine string       `json:"machine"` // as its own core calls it
	Input   notify.Input `json:"input"`
}

// Send has the other core send in, from the machine that this one's core calls
// machine.
func (c *Client) Send(ctx context.Context, machine string, in notify.Input) (notify.Result, error) {
	long := *c
	long.timeout = sendTimeout
	var out notify.Result
	if err := long.Call(ctx, http.MethodPost, Prefix+"/send", sendBody{Machine: machine, Input: in}, &out); err != nil {
		return notify.Result{}, err
	}
	if out.ID == "" {
		return notify.Result{}, report.Errorf(report.LinkRefused, "Nearhost did not understand the answer from %s.", c.machine)
	}
	return out, nil
}

// serveSend sends a notification from a machine of the other core p, as one on
// the agents' socket would.
func (s *Service) serveSend(w http.ResponseWriter, r *http.Request, p Peer) {
	var in sendBody
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the body is not the JSON this route takes"))
		return
	}
	result, err := s.o.Notes.Send(r.Context(), s.senderOf(r.Context(), p, in.Machine, in.Input.ID), in.Input)
	if err != nil {
		s.refuseSend(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

// senderOf is the source for what the machine called machine on p sends as id,
// as this core calls it. One that p doesn't list, as its name may have changed
// since, is taken for p's own machine, so that no name can be made up. While
// this core's machines aren't listed, it is as p calls it, and stays so for that
// id, or what is sent again would be a second alert.
func (s *Service) senderOf(ctx context.Context, p Peer, machine, id string) notify.Source {
	machine = listedName(machine)
	if !slices.ContainsFunc(p.Machines, func(m Machine) bool { return m.Name == machine }) {
		machine = p.Machine
		if len(p.Machines) > 0 {
			machine = p.Machines[0].Name
		}
	}
	src := notify.Source{Kind: notify.FromMachine, Name: machine}
	names, ok := s.namesSoon(ctx, p)
	if !ok {
		return src
	}
	own := names.ToOwn(src)
	// What a machine of this core's own with that name sent is another's: a second
	// alert is better than none.
	if _, namesake := named(names.own, src.Name); own != src && !namesake && !s.o.Notes.Knows(own, id) && s.o.Notes.Knows(src, id) {
		return src
	}
	return own
}

// refuseSend is refuse for what the notifications' service refused, which says
// when to try again after too many.
func (s *Service) refuseSend(w http.ResponseWriter, err error) {
	if seconds := notify.RetryAfter(err); seconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	s.refuse(w, err)
}
