package notify

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
)

// Seen is a record as one of the two linked cores' devices or clients is shown
// it. It is made by SeenFrom, and never kept or given to the other core.
type Seen struct {
	Notification
	// From is the machine of the core that made it, when that is the other one.
	From string `json:"from,omitempty"`
}

// OtherCore is the core that this one is linked with, as far as showing a
// record takes it. Its functions may take a while, so they are never called with
// a lock held. A push waits for them, so they give up after 2 seconds or so.
type OtherCore struct {
	Core    string // its config.InstallID
	Machine string
	URL     string // where its app is
	// Self is the machine and the address of this core, as the other one has
	// them; the address is "" while there is none.
	Self func() (machine, url string)
	// ToTheirs is a source this core names, as the other one has it, or as it is
	// while that can't be known.
	ToTheirs func(Source) Source
}

// SeenFrom is n, a record as this core has it, as a device or client of the core
// viewer is to see it. One of the other core than the viewer's opens there: a
// path gets that core's address in front, and an approval, which only that core
// can take an answer to, is left out. So is a path whose core has no address
// that is known, as here it would open something else, and all else that isn't a
// whole address, as a client might take it for a path.
//
// For a viewer of the other core it may have to look up what that one calls the
// source, which takes a while, so don't call it for one with a lock held. For
// this core's own it only reads the link.
func (s *Service) SeenFrom(n Notification, viewer string) Seen {
	return s.seenFrom(n, viewer, s.other)
}

// List is the history as this core's own clients see it: see Store.List.
func (s *Service) List() []Seen {
	var out []Seen
	other := sync.OnceValues(s.other) // not once for each
	for _, n := range s.o.Store.List() {
		out = append(out, s.seenFrom(n, s.o.Core, other))
	}
	return out
}

// other is the core that this one is linked with, as Options.Other has it.
func (s *Service) other() (OtherCore, bool) {
	if s.o.Other == nil {
		return OtherCore{}, false
	}
	return s.o.Other()
}

func (s *Service) seenFrom(n Notification, viewer string, other func() (OtherCore, bool)) Seen {
	seen := Seen{Notification: n}
	here := viewer == s.o.Core
	if here && n.Core == viewer {
		return seen // and the link need not be read
	}
	o, linked := other()
	if linked && !here {
		seen.Source = o.ToTheirs(n.Source)
	}
	own := n.Core == s.o.Core || !(linked && n.Core == o.Core) && s.o.Store.madeHere(n.Core)
	if here && own || n.Core == viewer {
		return seen
	}
	var url string
	switch {
	case linked && own:
		seen.From, url = o.Self()
	case linked && n.Core == o.Core:
		seen.From, url = o.Machine, o.URL
	}
	seen.Approval = ""
	// Clients trim it, so it is judged as they have it.
	seen.Link = strings.TrimSpace(n.Link)
	if isPath(seen.Link) {
		seen.Link = strings.TrimSuffix(url, "/") + seen.Link
	}
	if !goodLink(seen.Link) || isPath(seen.Link) {
		seen.Link = ""
	}
	return seen
}

// madeHere reports whether core is an ID this core had before, as one of its own
// records says.
func (s *Store) madeHere(core string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(s.records, func(n Notification) bool { return n.Core == core })
}

// seenPusher makes this core's pushes to one device, each as that device is to
// see it.
type seenPusher struct {
	s    *Service
	peer bool        // the device is the other core's
	over func() bool // it is to be pushed no more
}

// errOver is for what is pushed no more by the time that it could be.
var errOver = errors.New("the notification is pushed no more")

func (p seenPusher) Push(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
	if !p.peer {
		return p.s.o.Pusher.Push(ctx, sub, p.s.SeenFrom(n, p.s.o.Core).Notification)
	}
	// Names may be waited for, in the time that the push has.
	ctx, cancel := context.WithTimeout(ctx, pushWithin)
	defer cancel()
	o, _ := p.s.other() // with none, no core that is known
	seen := p.s.SeenFrom(n, o.Core)
	if p.over() {
		return Retry, errOver
	}
	return p.s.o.Pusher.Push(ctx, sub, seen.Notification)
}
