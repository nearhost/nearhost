package agentapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// Requests to show a document and requests to show media end, open, expire
// and wait alike, and share an origin's limits: to the user both are an
// agent asking to show something. What they share is here.

// showing is what became of a request to show something. done is closed
// when it leaves StatePending.
type showing struct {
	// prompted is set for a request shown to the reviewer; one that opens
	// without asking does not count against maxPending.
	prompted bool
	// shown is set while the reviewer has been shown it and not yet told
	// it ended.
	shown bool
	// opening is set while the Shower or MediaShower shows it. It does not
	// expire meanwhile, and can't be answered again.
	opening bool
	state   State
	reason  string
	url     string
	// inBrowser is whether the core opened it in a browser on its machine,
	// as the Shower or MediaShower said when it showed it.
	inBrowser bool
	// netURL is url at the page's network address, "" when the core is
	// not networked.
	netURL string
	// token is the Always allow token, until the agent has read it.
	token string
	// granted is the valid token a prompted request came with, kept while
	// it waits so that Always allow leaves the agent that token, rather
	// than giving it a new one.
	granted string
	// held is set when a No to another of its origin's requests ended it.
	held bool
	seq  uint64 // creation order, for lists
	// opened is the order the request opened in, among document and media
	// requests together, so of two that are open the higher was shown last.
	opened uint64
	ended  time.Time
	done   chan struct{}
}

// access is whether a request can be shown without asking, by what the
// grants and what is served say now.
type access struct {
	open bool
	// revoked is set when the request came with a token the grants don't
	// hold; open is not set then.
	revoked bool
	// newRoot is set for a document whose token is valid but whose grant
	// doesn't cover its root.
	newRoot bool
}

// newShowingLocked is a new pending request: one the reviewer is about to
// be shown (prompted), which came with the valid token granted when it is
// not "", or else one about to be shown without asking.
func (s *Server) newShowingLocked(prompted bool, granted string) showing {
	s.showSeq++
	return showing{
		prompted: prompted, shown: prompted, opening: !prompted, granted: granted,
		state: StatePending, seq: s.showSeq, done: make(chan struct{}),
	}
}

// waiting reports whether r is a prompt that has not ended: it waits for
// the user's answer, or is being shown after it.
func (r *showing) waiting() bool { return r.prompted && r.state == StatePending }

// endShowLocked ends the pending request id, unless it has already ended.
func (s *Server) endShowLocked(r *showing, id string, state State, reason string) {
	if r.state != StatePending {
		return
	}
	r.state, r.reason, r.ended, r.granted = state, reason, s.opts.Now(), ""
	close(r.done)
	s.endedLocked(&r.shown, id)
}

// openShowLocked records the pending request id as open at url, and at
// netURL on the network, and whether the core opened it in a browser
// (inBrowser). An open record counts as ended when it opened, for sweeping.
func (s *Server) openShowLocked(r *showing, id, url, netURL, token string, inBrowser bool) {
	if r.state != StatePending {
		return
	}
	s.showOpens++
	r.state, r.url, r.netURL, r.token, r.ended, r.opened = StateOpen, url, netURL, token, s.opts.Now(), s.showOpens
	r.inBrowser, r.granted = inBrowser, ""
	close(r.done)
	s.endedLocked(&r.shown, id)
}

// expireShowLocked ends the pending request id once its time, expires, has
// passed, unless it is being shown.
func (s *Server) expireShowLocked(r *showing, id string, expires time.Time) {
	if r.state == StatePending && !r.opening && !s.opts.Now().Before(expires) {
		r.state, r.ended, r.granted = StateExpired, expires, ""
		close(r.done)
		s.endedLocked(&r.shown, id)
	}
}

// sweepShowsLocked sweeps the requests for documents and for media, as
// their limits count both.
func (s *Server) sweepShowsLocked() {
	s.sweepDocsLocked()
	s.sweepMediaLocked()
}

// refuseShowsLocked records the user's No to origin's request of kind,
// kindDocument or kindMedia: it refuses the origin's next requests to show
// something for backoff, and ends its prompts of both kinds that still wait.
// One being shown is left alone.
func (s *Server) refuseShowsLocked(origin, kind string) {
	s.refuseLocked(origin, kindDocument)
	hold := func(r *showing, id string) {
		if r.waiting() && !r.opening {
			r.held = true
			s.endShowLocked(r, id, StateDeclined, heldReason(kind))
		}
	}
	for _, r := range s.docs {
		if r.Origin == origin {
			hold(&r.showing, r.ID)
		}
	}
	for _, r := range s.media {
		if r.Origin == origin {
			hold(&r.showing, r.ID)
		}
	}
}

// cannotAskLocked is why the user can't be asked about another of origin's
// requests to show something, and the status that says so, or nil when they
// can: nothing can ask, or maxPending requests wait already.
func (s *Server) cannotAskLocked(origin string) (status int, m *report.Message) {
	if s.reviewer == nil {
		return http.StatusConflict, s.noReviewer()
	}
	docs, media := 0, 0
	for _, r := range s.docs {
		if r.Origin == origin && r.waiting() {
			docs++
		}
	}
	for _, r := range s.media {
		if r.Origin == origin && r.waiting() {
			media++
		}
	}
	if docs+media < maxPending {
		return 0, nil
	}
	what := "document and media"
	switch {
	case media == 0:
		what = kindDocument
	case docs == 0:
		what = kindMedia
	}
	return http.StatusTooManyRequests, report.Errorf(report.AgentTooManyWaiting, "%d %s requests are already waiting for approval; wait for them first", docs+media, what)
}

// freeOpensLocked counts origin's opens without a prompt under
// freeOpenWindow ago, forgetting those older.
func (s *Server) freeOpensLocked(origin string) int {
	now := s.opts.Now()
	recent := s.freeOpens[origin][:0]
	for _, at := range s.freeOpens[origin] {
		if now.Sub(at) < freeOpenWindow {
			recent = append(recent, at)
		}
	}
	if len(recent) == 0 {
		delete(s.freeOpens, origin)
	} else {
		s.freeOpens[origin] = recent
	}
	return len(recent)
}

// reopenableLocked reports whether r answers a repeat of its request: it
// opened without a prompt under reopenWindow ago, or is being shown so. One
// that was prompted never does, as its reply may hold a token.
func (s *Server) reopenableLocked(r *showing) bool {
	return !r.prompted && (r.opening || r.state == StateOpen && s.opts.Now().Sub(r.ended) < reopenWindow)
}

// awaitShowLocked waits, without s.mu held meanwhile, until r, which is
// being shown, has ended. It reports false when ctx ended first.
func (s *Server) awaitShowLocked(ctx context.Context, r *showing) bool {
	waiting := s.reopenWaiting
	s.mu.Unlock()
	defer s.mu.Lock()
	if waiting != nil {
		waiting()
	}
	select {
	case <-r.done:
		return true
	case <-ctx.Done():
		return false
	}
}

// showFailed answers origin's request with err, why what it asked for
// without a prompt could not be shown.
func (s *Server) showFailed(w http.ResponseWriter, origin string, err error) {
	switch {
	case errors.Is(err, ErrNoPage):
		fail(w, http.StatusConflict, failed(report.AgentNoPage, err))
	case errors.Is(err, ErrNotConnected):
		s.notConnected(w, origin)
	default:
		fail(w, http.StatusBadGateway, failed(report.AgentDocumentFailed, err))
	}
}

// viewShowLocked is origin's request id as an agent sees it, whatever it
// shows. A request held back by a No to another says so, as viewLocked
// does. A token is given once, and only outside lists (list).
func (s *Server) viewShowLocked(r *showing, id, origin string, list bool) map[string]any {
	out := map[string]any{"id": id, "state": r.state}
	if r.reason != "" {
		out["reason"] = r.reason
	}
	if r.held {
		out["held"], out["retry_after"] = true, s.holdLeftLocked(origin, kindDocument)
	}
	if r.state == StateOpen {
		out["url"], out["opened"] = r.url, r.inBrowser
		if r.netURL != "" {
			out["network_url"] = r.netURL
		}
		preferNetwork(out)
		if r.token != "" && !list {
			out["token"], r.token = r.token, ""
		}
	}
	return out
}

// waitDone waits for done to close, for up to wait. It reports false when
// ctx, the agent's request, ended first.
func waitDone(ctx context.Context, done <-chan struct{}, wait time.Duration) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	case <-ctx.Done():
		return false
	}
	return true
}

// cantAlways is the error for Always allow on a request from requester that
// may not have it.
func cantAlways(requester string) error {
	return fmt.Errorf("%s can't be always allowed, as it didn't say which tool it is", requester)
}
