package agentapi

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// maxDocPath bounds the path and root of a document request.
const maxDocPath = 1024

// docReady answers the request as a call this server doesn't have when it
// has no documents.
func (s *Server) docReady(w http.ResponseWriter, r *http.Request) bool {
	if !s.documenting() {
		noSuchCall(w, r)
		return false
	}
	return true
}

type docReqBody struct {
	Path      string `json:"path"`
	Root      string `json:"root"`
	Requester string `json:"requester"`
	Session   string `json:"session"`
	Label     string `json:"label"`
	Token     string `json:"token"`
}

// plainDrivePath turns a Windows extended-length drive path into its plain
// form: \\?\C:\x becomes C:\x. Only the backslash form is touched, since
// //?/C:/x is a legal Unix path. It strips the prefix only when a drive
// letter, a colon and a slash or backslash follow; anything else, such as \\?\UNC\s\sh, is returned unchanged.
func plainDrivePath(v string) string {
	rest, ok := strings.CutPrefix(v, `\\?\`)
	if !ok || len(rest) < 3 || rest[1] != ':' || (rest[2] != '\\' && rest[2] != '/') {
		return v
	}
	if c := rest[0] | 0x20; c >= 'a' && c <= 'z' {
		return rest
	}
	return v
}

// badDocPath is why v can't be the field called name of a document
// request, or "" when it can: it must be absolute, without NUL, not a
// network path, and at most maxDocPath bytes. The Shower checks the rest.
func badDocPath(name, v string) string {
	if msg := badDocText(name, v); msg != "" {
		return msg
	}
	if msg := windowsPathProblem(name, v); msg != "" {
		return msg
	}
	if !path.IsAbs(v) && !drivePath(v) {
		return notAbsolute(name, v)
	}
	return ""
}

// badDocText is why v can't be a path at all, or "" when it can.
func badDocText(name, v string) string {
	switch {
	case strings.ContainsRune(v, 0):
		return name + " must not contain NUL"
	case len(v) > maxDocPath:
		return fmt.Sprintf("%s must be at most %d bytes", name, maxDocPath)
	}
	return ""
}

// notAbsolute is why the relative path v can't be the field called name.
func notAbsolute(name, v string) string {
	return fmt.Sprintf("%s must be absolute, not %q", name, v)
}

// hasPrefixFold reports whether v starts with prefix, ignoring case.
func hasPrefixFold(v, prefix string) bool {
	return len(v) >= len(prefix) && strings.EqualFold(v[:len(prefix)], prefix)
}

// machine names origin's machine for a message.
func (s *Server) machine(origin string) string {
	if origin == config.LocalServer {
		return s.laptop()
	}
	return origin
}

// notConnected is the reply for a server Nearhost isn't connected to.
func (s *Server) notConnected(w http.ResponseWriter, origin string) {
	fail(w, http.StatusConflict, report.Errorf(report.AgentNotConnected,
		"Nearhost isn't connected to %s. On %s, select %s in Nearhost and press c, then ask again", origin, s.laptop(), origin).With("server", origin))
}

// docAccess is whether req, for a document in the tree at root, is shown
// without asking. A valid token has it so only in a root its grant covers;
// in another the user is asked, and Always allow adds the root to that
// grant. A tree already served has it so only for the requester it was
// approved for, and never for RequesterUnknown, which any process on the
// machine can claim to be.
func (s *Server) docAccess(origin string, req docReqBody, root string) (access, error) {
	var a access
	if req.Token != "" {
		ok, covered, err := s.opts.DocGrants.Check(origin, req.Requester, req.Token, root)
		if err != nil {
			return access{}, err
		}
		if !ok {
			return access{revoked: true}, nil
		}
		a.open, a.newRoot = covered, !covered
	}
	if by, ok := s.opts.Shower.Served(origin, root); ok && by == req.Requester && req.Requester != RequesterUnknown {
		a.open = true
	}
	return a, nil
}

// docRequest asks to show a document: at once when docAccess says so, or
// prompted in the interface otherwise.
func (s *Server) docRequest(w http.ResponseWriter, r *http.Request) {
	if !s.docReady(w, r) {
		return
	}
	var req docReqBody
	if !readBody(w, r, &req) {
		return
	}
	o := origin(r)
	doc, badPath := s.shownPath(o, "path", req.Path)
	root, badRoot := s.shownPath(o, "root", req.Root)
	if msg := cmp.Or(badPath, badRoot); msg != "" {
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadPath, "%s", msg))
		return
	}
	switch {
	case !validRequester(req.Requester):
		fail(w, http.StatusBadRequest, badRequester(req.Requester))
		return
	case !validSession(req.Session):
		fail(w, http.StatusBadRequest, badSession())
		return
	case !plainLabel(req.Label):
		fail(w, http.StatusBadRequest, badLabel())
		return
	}
	req.Label = unlessBlank(req.Label)
	ctx, cancel := detached(r.Context(), OpenTimeout)
	res, err := s.opts.Shower.Resolve(ctx, o, doc, root)
	cancel()
	switch {
	case errors.Is(err, ErrNotConnected):
		s.notConnected(w, o)
		return
	case errors.Is(err, fs.ErrNotExist):
		fail(w, http.StatusNotFound, report.Errorf(report.AgentDocumentNotThere, "%s isn't there on %s", safetext.Visible(remotepath.Display(doc)), s.machine(o)).With("path", doc).Wrap(err))
		return
	case errors.Is(err, ErrBadDocument):
		fail(w, http.StatusBadRequest, failed(report.AgentNotADocument, err))
		return
	case errors.Is(err, ErrUnconfirmed):
		fail(w, http.StatusBadRequest, failed(report.AgentPathUnconfirmed, err).With("path", doc))
		return
	case err != nil:
		fail(w, http.StatusBadGateway, failed(report.AgentDocumentFailed, err))
		return
	}

	may, err := s.docAccess(o, req, res.Root)
	switch {
	case err != nil:
		fail(w, http.StatusInternalServerError, failed(report.AgentGrantsFailed, err))
		return
	case may.revoked:
		fail(w, http.StatusUnauthorized, revokedToken(req.Requester, o))
		return
	}

	page := s.pageURL()
	s.mu.Lock()
	s.sweepShowsLocked()
	for waited := false; may.open; {
		rec := s.reopenLocked(o, req.Requester, res)
		if rec == nil && !waited {
			break
		}
		if rec == nil {
			// The one it waited for failed, so this one shows the document
			// itself, if it still may.
			s.mu.Unlock()
			if may, err = s.docAccess(o, req, res.Root); err != nil {
				fail(w, http.StatusInternalServerError, failed(report.AgentGrantsFailed, err))
				return
			}
			s.mu.Lock()
			s.sweepShowsLocked()
			waited = false
			continue
		}
		if !rec.opening {
			out := s.viewDocLocked(rec, false)
			s.mu.Unlock()
			reply(w, http.StatusCreated, out)
			return
		}
		// It is being shown: its answer is this one's too, unless Show
		// fails.
		if !s.awaitShowLocked(r.Context(), &rec.showing) {
			s.mu.Unlock()
			return
		}
		waited = true
	}
	allowed, granted := may.open, req.Token
	if may.revoked {
		granted = ""
	}
	// Past maxFreeOpens the user is asked, as a loop with a token or in a
	// served tree could otherwise open tab after tab.
	if allowed && s.freeOpensLocked(o) >= maxFreeOpens {
		allowed = false
	}
	if allowed {
		s.freeOpens[o] = append(s.freeOpens[o], s.opts.Now())
	}
	reviewer := s.reviewer
	if !allowed {
		if rec := s.repeatLocked(o, res, req); rec != nil {
			// A repeat that brings a valid token lends it to the prompt,
			// so Always allow adds the root to that token's grant rather
			// than replacing the grant.
			if rec.granted == "" {
				rec.granted = granted
			}
			s.mu.Unlock()
			reply(w, http.StatusAccepted, pendingReply(rec.ID, rec.Expires, page))
			return
		}
		if s.backingOffLocked(w, o, kindDocument) {
			s.mu.Unlock()
			return
		}
		if status, m := s.cannotAskLocked(o); m != nil {
			s.mu.Unlock()
			fail(w, status, m)
			return
		}
	}
	if allowed {
		granted = "" // only a prompt's answer needs it
	}
	rec := &docRecord{
		DocRequest: DocRequest{
			ID: newID(), Origin: o, Requester: req.Requester, Session: req.Session, Label: req.Label,
			Root: res.Root, Doc: res.Doc, CanAlways: req.Requester != RequesterUnknown,
			NewRoot: may.newRoot && !allowed, Expires: s.opts.Now().Add(expiry),
		},
		showing: s.newShowingLocked(!allowed, granted),
	}
	s.docs[rec.ID] = rec
	if !allowed {
		reviewer.ReviewDocument(rec.DocRequest)
		s.mu.Unlock()
		reply(w, http.StatusAccepted, pendingReply(rec.ID, rec.Expires, page))
		return
	}
	s.mu.Unlock()

	ctx, cancel = detached(r.Context(), OpenTimeout)
	url, opened, err := s.opts.Shower.Show(ctx, o, res.Root, res.Doc, req.Requester)
	cancel()
	netURL := networkURL(url, page.network)
	s.mu.Lock()
	rec.opening = false
	if err != nil {
		s.endShowLocked(&rec.showing, rec.ID, StateDeclined, err.Error())
		s.mu.Unlock()
		s.showFailed(w, o, err)
		return
	}
	s.openShowLocked(&rec.showing, rec.ID, url, netURL, "", opened)
	out := s.viewDocLocked(rec, false)
	if s.reviewer != nil {
		s.reviewer.Shown(o, req.Requester, res.Doc, url)
	}
	s.mu.Unlock()
	reply(w, http.StatusCreated, out)
}

// reopenLocked is origin's request by requester for res that opened
// without a prompt under reopenWindow ago, or is being shown so, or nil.
// One that was prompted is left out, as its reply may hold a token.
func (s *Server) reopenLocked(origin, requester string, res Resolved) *docRecord {
	for _, r := range s.docs {
		if r.Origin == origin && r.Requester == requester && r.Root == res.Root && r.Doc == res.Doc && s.reopenableLocked(&r.showing) {
			return r
		}
	}
	return nil
}

// repeatLocked is origin's pending prompt for the same document, requester
// and session as req, as agents may ask again while it waits, or nil.
func (s *Server) repeatLocked(origin string, res Resolved, req docReqBody) *docRecord {
	for _, r := range s.docs {
		if r.Origin == origin && r.waiting() && r.Root == res.Root && r.Doc == res.Doc &&
			r.Requester == req.Requester && r.Session == req.Session {
			return r
		}
	}
	return nil
}

// viewDocLocked is a record as an agent sees it. full adds what the request
// asked for, for lists; see viewShowLocked.
func (s *Server) viewDocLocked(r *docRecord, full bool) map[string]any {
	out := s.viewShowLocked(&r.showing, r.ID, r.Origin, full)
	if full {
		out["requester"], out["session"], out["label"], out["root"], out["path"] = r.Requester, r.Session, r.Label, r.Root, r.Doc
		if r.state == StatePending {
			out["expires_at"] = r.Expires.UTC().Format(time.RFC3339)
		}
	}
	return out
}

// docGet reads one document request, long-polling while it waits for the
// user.
func (s *Server) docGet(w http.ResponseWriter, r *http.Request) {
	if !s.docReady(w, r) {
		return
	}
	wait, ok := waitQuery(w, r)
	if !ok {
		return
	}
	o := origin(r)
	s.mu.Lock()
	s.sweepDocsLocked()
	rec := s.docs[r.PathValue("id")]
	if rec == nil || rec.Origin != o {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, report.Errorf(report.AgentRequestGone, "no such document request; it may have ended over 10 minutes ago"))
		return
	}
	pending, done, left := rec.state == StatePending, rec.done, rec.Expires.Sub(s.opts.Now())
	s.mu.Unlock()

	if wait > 0 && pending && !waitDone(r.Context(), done, min(wait, max(left, 0))) {
		return
	}

	s.mu.Lock()
	s.expireShowLocked(&rec.showing, rec.ID, rec.Expires)
	out := s.viewDocLocked(rec, false)
	delete(out, "id")
	s.mu.Unlock()
	reply(w, http.StatusOK, out)
}

// docList lists origin's pending document requests and its served trees,
// each by the latest document opened in it.
func (s *Server) docList(w http.ResponseWriter, r *http.Request) {
	if !s.docReady(w, r) {
		return
	}
	o := origin(r)
	s.mu.Lock()
	s.sweepDocsLocked()
	var recs, open []*docRecord
	for _, rec := range s.docs {
		if rec.Origin == o && rec.state == StatePending {
			recs = append(recs, rec)
		}
	}
	for t, rec := range s.latestDocsLocked() {
		if t.origin == o {
			open = append(open, rec)
		}
	}
	s.mu.Unlock()

	// Served is asked without s.mu held. A tree the user removed is left
	// out, and its record forgotten once it would have been swept.
	var gone []*docRecord
	for _, rec := range open {
		if _, ok := s.opts.Shower.Served(o, rec.Root); ok {
			recs = append(recs, rec)
		} else {
			gone = append(gone, rec)
		}
	}

	s.mu.Lock()
	now := s.opts.Now()
	for _, rec := range gone {
		if now.Sub(rec.ended) >= keep {
			delete(s.docs, rec.ID)
		}
	}
	slices.SortFunc(recs, func(a, b *docRecord) int { return cmp.Compare(a.seq, b.seq) })
	out := []map[string]any{}
	for _, rec := range recs {
		out = append(out, s.viewDocLocked(rec, true))
	}
	s.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{"documents": out})
}
