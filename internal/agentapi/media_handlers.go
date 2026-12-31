package agentapi

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"time"

	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/report"
)

const (
	// maxMediaBody bounds the body of a media request, which has up to
	// maxMediaFiles paths and captions.
	maxMediaBody = 64 << 10
	// maxMediaFiles is how many files one request can show.
	maxMediaFiles = 50
	// maxMediaTitle and maxMediaCaption bound the text shown with the files,
	// in characters.
	maxMediaTitle   = 80
	maxMediaCaption = 120
)

// mediaReady answers the request as a call this server doesn't have when it
// shows no media.
func (s *Server) mediaReady(w http.ResponseWriter, r *http.Request) bool {
	if !s.showingMedia() {
		noSuchCall(w, r)
		return false
	}
	return true
}

type mediaReqBody struct {
	Title     string          `json:"title"`
	Files     []mediaFileBody `json:"files"`
	Requester string          `json:"requester"`
	Session   string          `json:"session"`
	Token     string          `json:"token"`
}

type mediaFileBody struct {
	Path    string `json:"path"`
	Caption string `json:"caption"`
}

// badMediaBody is why req, whose paths are as origin's machine names them,
// can't be a media request, or nil when it can. ResolveMedia checks the
// files themselves.
func badMediaBody(req mediaReqBody) *report.Message {
	switch {
	case len(req.Files) == 0:
		return report.Errorf(report.AgentBadRequest, "files must name at least one file")
	case !validRequester(req.Requester):
		return badRequester(req.Requester)
	case !validSession(req.Session):
		return badSession()
	case !plainText(req.Title, maxMediaTitle):
		return badMediaText("title", maxMediaTitle)
	}
	for i, f := range req.Files {
		if msg := badDocPath(fmt.Sprintf("files[%d].path", i), f.Path); msg != "" {
			return report.Errorf(report.AgentBadPath, "%s", msg)
		}
		if !plainText(f.Caption, maxMediaCaption) {
			return badMediaText(fmt.Sprintf("files[%d].caption", i), maxMediaCaption)
		}
	}
	return nil
}

// badMediaText is the error for the field called name, whose text is over
// limit characters or could not be shown on one line.
func badMediaText(name string, limit int) *report.Message {
	return report.Errorf(report.AgentBadRequest, "%s must be at most %d printable characters on one line", name, limit)
}

// resolveMedia finds the files of req on origin's machine, each once: a file
// listed again, by the same path or another that leads to it, keeps its
// first place and caption. When they can't be shown it answers the request,
// and ok is false.
func (s *Server) resolveMedia(w http.ResponseWriter, r *http.Request, origin string, req mediaReqBody) (files []documents.MediaFile, ok bool) {
	var paths, captions []string
	for _, f := range req.Files {
		if p := path.Clean(f.Path); !slices.Contains(paths, p) {
			paths, captions = append(paths, p), append(captions, f.Caption)
		}
	}
	ctx, cancel := detached(r.Context(), OpenTimeout)
	found, err := s.opts.Media.ResolveMedia(ctx, origin, paths)
	cancel()
	var bad *MediaProblems
	switch {
	case errors.As(err, &bad):
		status := http.StatusBadRequest
		if bad.code() == report.AgentMediaNotThere {
			status = http.StatusNotFound
		}
		fail(w, status, report.Errorf(bad.code(), "%s", bad).With("paths", bad.paths()).Wrap(err))
		return nil, false
	case errors.Is(err, ErrNotConnected):
		s.notConnected(w, origin)
		return nil, false
	case err != nil:
		fail(w, http.StatusBadGateway, failed(report.AgentDocumentFailed, err))
		return nil, false
	}
	seen := map[string]bool{}
	for i, f := range found {
		if !seen[f.Path] {
			seen[f.Path], f.Caption = true, captions[i]
			files = append(files, f)
		}
	}
	if n := len(files); n > maxMediaFiles {
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentMediaTooMany, "a request can show at most %d files, not %d; show them in more than one", maxMediaFiles, n))
		return nil, false
	}
	return files, true
}

// mediaRequest asks to show media: at once with a valid token, or when its
// requester shows exactly these files already, and prompted in the
// interface otherwise. RequesterUnknown, which any process on the machine
// can claim to be, is always prompted.
func (s *Server) mediaRequest(w http.ResponseWriter, r *http.Request) {
	if !s.mediaReady(w, r) {
		return
	}
	var req mediaReqBody
	if !readBodyWithin(w, r, &req, maxMediaBody, `{"files": [{"path": "/abs/a.png"}], "requester": "claude-code"}`) {
		return
	}
	o := origin(r)
	for i, f := range req.Files {
		req.Files[i].Path = serverPath(o, plainDrivePath(f.Path))
	}
	if m := badMediaBody(req); m != nil {
		fail(w, http.StatusBadRequest, m)
		return
	}
	files, ok := s.resolveMedia(w, r, o, req)
	if !ok {
		return
	}

	known := req.Requester != RequesterUnknown
	allowed := false
	if req.Token != "" {
		ok, err := s.opts.MediaGrants.Check(o, req.Requester, req.Token)
		if err != nil {
			fail(w, http.StatusInternalServerError, failed(report.AgentGrantsFailed, err))
			return
		}
		if !ok {
			fail(w, http.StatusUnauthorized, revokedToken(req.Requester, o))
			return
		}
		allowed = known
	}
	if known && !allowed {
		_, allowed = s.opts.Media.ServedMedia(o, req.Requester, filePaths(files))
	}
	ask := MediaRequest{Origin: o, Requester: req.Requester, Session: req.Session, Title: req.Title, Files: files, CanAlways: known}

	page := s.pageURL()
	s.mu.Lock()
	s.sweepShowsLocked()
	for allowed {
		rec := s.reopenMediaLocked(ask)
		if rec == nil {
			break
		}
		if !rec.opening {
			out := s.viewMediaLocked(rec, false)
			s.mu.Unlock()
			reply(w, http.StatusCreated, out)
			return
		}
		// It is being shown: its answer is this one's too, unless ShowMedia
		// fails, when this one shows it again.
		if !s.awaitShowLocked(r.Context(), &rec.showing) {
			s.mu.Unlock()
			return
		}
	}
	// Past maxFreeOpens the user is asked, as for documents.
	if allowed && s.freeOpensLocked(o) >= maxFreeOpens {
		allowed = false
	}
	if !allowed {
		s.promptMediaLocked(w, ask, req.Token, page)
		return
	}
	s.freeOpens[o] = append(s.freeOpens[o], s.opts.Now())
	rec := s.addMediaLocked(ask, false, "")
	s.mu.Unlock()

	ctx, cancel := detached(r.Context(), OpenTimeout)
	served, url, opened, err := s.opts.Media.ShowMedia(ctx, ask.collection())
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
	s.openMediaLocked(rec, served, url, netURL, "", opened)
	out := s.viewMediaLocked(rec, false)
	if s.reviewer != nil {
		s.reviewer.ShownMedia(ShownMedia{Origin: o, Requester: req.Requester, ID: served, Name: ask.name(), Files: len(files), URL: url})
	}
	s.mu.Unlock()
	reply(w, http.StatusCreated, out)
}

// promptMediaLocked asks the user about ask, which came with the valid token
// granted when it is not "", unless a prompt for the same files waits
// already, and answers the request. It gives up s.mu.
func (s *Server) promptMediaLocked(w http.ResponseWriter, ask MediaRequest, granted string, page pages) {
	rec := s.repeatMediaLocked(ask)
	switch {
	case rec == nil:
		if s.backingOffLocked(w, ask.Origin, kindDocument) {
			s.mu.Unlock()
			return
		}
		if status, m := s.cannotAskLocked(ask.Origin); m != nil {
			s.mu.Unlock()
			fail(w, status, m)
			return
		}
		rec = s.addMediaLocked(ask, true, granted)
		s.reviewer.ReviewMedia(rec.MediaRequest)
	case rec.granted == "":
		// A repeat that brings a valid token lends it to the prompt, so
		// Always allow doesn't replace the grant.
		rec.granted = granted
	}
	s.mu.Unlock()
	reply(w, http.StatusAccepted, describeMedia(pendingReply(rec.ID, rec.Expires, page), rec))
}

// addMediaLocked records ask as a new request, given its ID and when it
// expires; see newShowingLocked.
func (s *Server) addMediaLocked(ask MediaRequest, prompted bool, granted string) *mediaRecord {
	ask.ID, ask.Expires = newID(), s.opts.Now().Add(expiry)
	rec := &mediaRecord{MediaRequest: ask, showing: s.newShowingLocked(prompted, granted)}
	s.media[rec.ID] = rec
	return rec
}

// reopenMediaLocked is the request like ask, with the same text and order,
// that reopenableLocked says answers it, or nil. One with other text or
// another order is shown again, as that changes the collection's page.
func (s *Server) reopenMediaLocked(ask MediaRequest) *mediaRecord {
	for _, r := range s.media {
		if r.Origin == ask.Origin && r.Requester == ask.Requester && r.Title == ask.Title && slices.Equal(r.Files, ask.Files) && s.reopenableLocked(&r.showing) {
			return r
		}
	}
	return nil
}

// repeatMediaLocked is the pending prompt for the same set of files,
// requester and session as ask, as agents may ask again while it waits, or
// nil. The title, captions and order don't count.
func (s *Server) repeatMediaLocked(ask MediaRequest) *mediaRecord {
	want := filePaths(ask.Files)
	for _, r := range s.media {
		if r.Origin == ask.Origin && r.waiting() && r.Requester == ask.Requester && r.Session == ask.Session && slices.Equal(filePaths(r.Files), want) {
			return r
		}
	}
	return nil
}

// describeMedia adds to out, a reply about r, what r shows: its title and
// how many files it has. It never adds the files, as the skill reads a reply
// by the last matching name in it.
func describeMedia(out map[string]any, r *mediaRecord) map[string]any {
	out["title"], out["count"] = r.Title, len(r.Files)
	return out
}

// viewMediaLocked is a record as an agent sees it. full adds who asked, for
// lists; see viewShowLocked.
func (s *Server) viewMediaLocked(r *mediaRecord, full bool) map[string]any {
	out := describeMedia(s.viewShowLocked(&r.showing, r.ID, r.Origin, full), r)
	if full {
		out["requester"], out["session"] = r.Requester, r.Session
		if r.state == StatePending {
			out["expires_at"] = r.Expires.UTC().Format(time.RFC3339)
		}
	}
	return out
}

// mediaGet reads one media request, long-polling while it waits for the
// user.
func (s *Server) mediaGet(w http.ResponseWriter, r *http.Request) {
	if !s.mediaReady(w, r) {
		return
	}
	wait, ok := waitQuery(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	s.sweepMediaLocked()
	rec := s.media[r.PathValue("id")]
	if rec == nil || rec.Origin != origin(r) {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, report.Errorf(report.AgentRequestGone, "no such media request; it may have ended over 10 minutes ago"))
		return
	}
	pending, left := rec.state == StatePending, rec.Expires.Sub(s.opts.Now())
	s.mu.Unlock()

	if wait > 0 && pending && !waitDone(r.Context(), rec.done, min(wait, max(left, 0))) {
		return
	}

	s.mu.Lock()
	s.expireShowLocked(&rec.showing, rec.ID, rec.Expires)
	out := s.viewMediaLocked(rec, false)
	delete(out, "id")
	s.mu.Unlock()
	reply(w, http.StatusOK, out)
}

// mediaList lists origin's pending media requests and its served
// collections, each by the request that showed it last.
func (s *Server) mediaList(w http.ResponseWriter, r *http.Request) {
	if !s.mediaReady(w, r) {
		return
	}
	o := origin(r)
	s.mu.Lock()
	s.sweepMediaLocked()
	var recs, open []*mediaRecord
	for _, rec := range s.media {
		if rec.Origin == o && rec.state == StatePending {
			recs = append(recs, rec)
		}
	}
	for _, rec := range s.latestMediaLocked() {
		if rec.Origin == o {
			open = append(open, rec)
		}
	}
	s.mu.Unlock()

	// ServedMedia is asked without s.mu held. A collection the user removed
	// is left out, and its record forgotten once it would have been swept.
	var gone []*mediaRecord
	for _, rec := range open {
		if id, ok := s.opts.Media.ServedMedia(o, rec.Requester, filePaths(rec.Files)); ok && id == rec.served {
			recs = append(recs, rec)
		} else {
			gone = append(gone, rec)
		}
	}

	s.mu.Lock()
	now := s.opts.Now()
	for _, rec := range gone {
		if now.Sub(rec.ended) >= keep {
			delete(s.media, rec.ID)
		}
	}
	slices.SortFunc(recs, func(a, b *mediaRecord) int { return cmp.Compare(a.seq, b.seq) })
	out := []map[string]any{}
	for _, rec := range recs {
		out = append(out, s.viewMediaLocked(rec, true))
	}
	s.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{"media": out})
}
