package agentapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nearhost/nearhost/internal/safetext"
)

// Resolved is a document an agent asked to show, as the Shower found it.
type Resolved struct {
	Root string // the tree's root, after the root rules, absolute
	Doc  string // the document's path relative to Root
}

// Shower serves the documents agents ask to show. The documents package
// answers it, adapted by the caller, so agentapi needs no engine.
type Shower interface {
	// Resolve finds the document at path on origin's machine and the tree
	// it is shown from, applying the root rules to root. Its error wraps
	// ErrNotConnected when the server isn't connected, fs.ErrNotExist when
	// the document isn't there, ErrBadDocument when it can't be shown, or
	// ErrUnconfirmed when Nearhost can't tell where it is. On this machine
	// what it returns is in the system's own names, which may differ from
	// what the agent sent.
	Resolve(ctx context.Context, origin, path, root string) (Resolved, error)
	// Served reports whether the tree at root on origin is served already,
	// and the requester it was approved for. It must not block.
	Served(origin, root string) (requester string, ok bool)
	// Show serves the tree at root on origin, when it isn't already,
	// opens doc in the laptop's browser and returns its URL, and whether it
	// tried to open it there: a core that opens nothing on its machine
	// says false. Its error wraps ErrNoPage when Nearhost's page has no
	// URL to give out.
	Show(ctx context.Context, origin, root, doc, requester string) (url string, opened bool, err error)
}

// ErrBadDocument is wrapped by Shower.Resolve's error for a document that
// can't be shown: not a regular file, not markdown or HTML, or below a
// dot segment.
var ErrBadDocument = errors.New("not a document nearhost can show")

// ErrUnconfirmed is wrapped by Shower.Resolve's error for a document that is
// there, but whose place the system doesn't confirm, so its page would say that
// it isn't.
var ErrUnconfirmed = errors.New("nearhost can't confirm where the document is")

// ErrNoPage is wrapped by Shower.Show's error when Nearhost's page isn't
// served anywhere a URL can point to.
var ErrNoPage = errors.New("nearhost's page isn't served")

// DocGrants keeps the documents grants given with Always allow. A grant
// covers the roots the user approved for it, each a tree's root as
// Resolved gives it, and opens a document without a prompt only in those.
type DocGrants interface {
	// Allow gives requester a grant on server that covers root alone,
	// replacing any it had, and returns its new token.
	Allow(server, requester, root string) (string, error)
	// Cover adds root to requester's grant on server when token is its
	// token, which it keeps, and reports whether it was.
	Cover(server, requester, token, root string) (bool, error)
	// Check reports whether token is requester's on server, and whether
	// its grant covers root.
	Check(server, requester, token, root string) (valid, covered bool, err error)
}

// DocRequest is a document waiting for the user's answer to show it.
type DocRequest struct {
	ID        string
	Origin    string
	Requester string
	Session   string
	Label     string
	Root      string // the tree's root, absolute
	Doc       string // the document, relative to Root
	// CanAlways is set when Always allow may be offered, which it never is
	// to RequesterUnknown.
	CanAlways bool
	// NewRoot is set when the request came with a valid token whose grant
	// does not cover Root, so Always allow adds Root to that grant.
	NewRoot bool
	// Expires is when the request stops waiting for an answer.
	Expires time.Time
}

// docRecord is a document request and what became of it. Its granted is the
// valid token it came with, to whose grant Always allow adds Root.
type docRecord struct {
	DocRequest
	showing
}

// documenting reports whether this server has documents.
func (s *Server) documenting() bool {
	return s.opts.Shower != nil && s.opts.DocGrants != nil
}

// AnswerDocument answers the document request id with the user's answer,
// as AnswerPassthrough answers a passthrough request. On Yes and Always
// allow it shows the document, blocking while it does, and returns Show's
// error, which also ends the request declined with it as the reason. It
// errors for Yes or Always allow on an id that is unknown or has ended, and
// for Always allow on a request that may not have it. No on an unknown id
// does nothing and returns nil; No on a request that has ended returns the
// same error Yes would. Always allow on a request that came with a valid
// token adds its root to that token's grant, and otherwise gives a new
// grant for its root. When the grant for Always allow fails to save, the
// error wraps ErrAllowNotSaved. Every error for a request that is no longer
// waiting wraps ErrPassEnded, and one for a request this answer ended
// because it could not show it wraps ErrNotOpened too. An answer while
// another still opens the request wraps ErrBeingAnswered. A No to a
// waiting request refuses its origin's next document and media requests for
// backoff, and ends its other prompts for either as held back; AnswerClose
// does neither.
func (s *Server) AnswerDocument(ctx context.Context, id string, a Answer) error {
	if !s.documenting() {
		return errors.New("this nearhost has no documents")
	}
	s.mu.Lock()
	s.sweepShowsLocked()
	r := s.docs[id]
	no := a == AnswerNo || a == AnswerClose
	switch {
	case no && (r == nil || !r.prompted):
		s.mu.Unlock()
		return nil
	case r == nil || !r.prompted:
		s.mu.Unlock()
		return passEnded{fmt.Errorf("no document request %s; it may have ended over 10 minutes ago", id)}
	case r.opening:
		s.mu.Unlock()
		return fmt.Errorf("the request for %s is %w", safetext.Visible(r.Doc), ErrBeingAnswered)
	case r.state != StatePending:
		state := r.state
		s.mu.Unlock()
		return passEnded{fmt.Errorf("the request for %s has ended: %s", safetext.Visible(r.Doc), state)}
	case a == AnswerAlways && !r.CanAlways:
		s.mu.Unlock()
		return cantAlways(r.Requester)
	case a == AnswerClose:
		s.endShowLocked(&r.showing, r.ID, StateDeclined, closedReason)
		s.mu.Unlock()
		return nil
	case a == AnswerNo:
		s.endShowLocked(&r.showing, r.ID, StateDeclined, "")
		s.refuseShowsLocked(r.Origin, kindDocument)
		s.mu.Unlock()
		return nil
	}
	r.opening = true
	granted := r.granted
	s.mu.Unlock()

	url, opened, err := s.opts.Shower.Show(ctx, r.Origin, r.Root, r.Doc, r.Requester)
	netURL := networkURL(url, s.pageURL().network)
	if err != nil {
		s.mu.Lock()
		r.opening = false
		s.endShowLocked(&r.showing, r.ID, StateDeclined, err.Error())
		s.mu.Unlock()
		return passEnded{notOpened{err}}
	}

	var token string
	var allowErr error
	if a == AnswerAlways {
		token, allowErr = s.allowDoc(r, granted)
	}

	s.mu.Lock()
	r.opening = false
	s.openShowLocked(&r.showing, r.ID, url, netURL, token, opened)
	s.mu.Unlock()
	if allowErr != nil {
		return fmt.Errorf("%s is open, but %w", safetext.Visible(r.Doc), allowNotSaved(allowErr))
	}
	return nil
}

// allowDoc saves Always allow for r. With granted, the valid token r came
// with, it adds r's root to that token's grant and returns no token, as the
// agent keeps the one it has. Otherwise, or once that token has been
// revoked or replaced, it gives r's requester a new grant for r's root and
// returns its token.
func (s *Server) allowDoc(r *docRecord, granted string) (string, error) {
	if granted != "" {
		ok, err := s.opts.DocGrants.Cover(r.Origin, r.Requester, granted, r.Root)
		if err != nil || ok {
			return "", err
		}
	}
	return s.opts.DocGrants.Allow(r.Origin, r.Requester, r.Root)
}

// sweepDocsLocked expires requests and forgets those that ended long enough
// ago, except the latest open one of each tree, which GET /v1/documents
// lists while its tree is served. It keeps that one whether or not the tree
// is still served; GET /v1/documents forgets those of trees no longer
// served.
func (s *Server) sweepDocsLocked() {
	now := s.opts.Now()
	latest := s.latestDocsLocked()
	for id, r := range s.docs {
		s.expireShowLocked(&r.showing, r.ID, r.Expires)
		if r.state != StatePending && now.Sub(r.ended) >= keep && latest[treeOf(r)] != r {
			delete(s.docs, id)
		}
	}
}

// tree is a served tree: its origin and root.
type tree struct{ origin, root string }

// treeOf is the tree r's document is shown from.
func treeOf(r *docRecord) tree { return tree{r.Origin, r.Root} }

// latestDocsLocked is the record of each tree that opened last.
func (s *Server) latestDocsLocked() map[tree]*docRecord {
	latest := map[tree]*docRecord{}
	for _, r := range s.docs {
		if r.state != StateOpen {
			continue
		}
		if l := latest[treeOf(r)]; l == nil || l.opened < r.opened {
			latest[treeOf(r)] = r
		}
	}
	return latest
}
