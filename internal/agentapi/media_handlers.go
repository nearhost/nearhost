package agentapi

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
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
	// maxMediaPaths is how many paths one request can name. Two can lead to
	// one file, so it is over maxMediaFiles, but each takes round trips to
	// find on a server.
	maxMediaPaths = 2 * maxMediaFiles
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
	given   string // Path as the agent wrote it
	problem string // why Path can't be looked for, once shownPath has judged it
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
		if f.problem != "" {
			return report.Errorf(report.AgentBadPath, "%s", f.problem)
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

// tooManyFiles is the error for a request that names n files, over what one
// can show.
func tooManyFiles(n int) *report.Message {
	return report.Errorf(report.AgentMediaTooMany, "a request can show at most %d files, not %d; show them in more than one", maxMediaFiles, n)
}

// mediaAccess is whether req, for files, is shown without asking: with a
// valid token, or when its requester shows exactly these files already. It
// never is for RequesterUnknown, which any process on the machine can claim
// to be.
func (s *Server) mediaAccess(origin string, req mediaReqBody, files []documents.MediaFile) (access, error) {
	known := req.Requester != RequesterUnknown
	if req.Token != "" {
		ok, err := s.opts.MediaGrants.Check(origin, req.Requester, req.Token)
		if err != nil {
			return access{}, err
		}
		return access{open: ok && known, revoked: !ok}, nil
	}
	if !known {
		return access{}, nil
	}
	_, served := s.opts.Media.ServedMedia(origin, req.Requester, filePaths(files))
	return access{open: served}, nil
}

// resolveMedia finds the files of req on origin's machine, each once: a file
// listed again, by the same path or another that leads to it, keeps its
// first place and caption. When they can't be shown it answers the request,
// and ok is false.
func (s *Server) resolveMedia(w http.ResponseWriter, r *http.Request, origin string, req mediaReqBody) (files []documents.MediaFile, ok bool) {
	var paths []MediaPath
	var captions []string
	seen := map[string]bool{}
	for _, f := range req.Files {
		if p := f.Path; !seen[p] {
			seen[p] = true
			paths, captions = append(paths, MediaPath{Path: p, Given: f.given}), append(captions, f.Caption)
		}
	}
	if n := len(paths); n > maxMediaPaths {
		fail(w, http.StatusBadRequest, tooManyFiles(n))
		return nil, false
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
	clear(seen)
	for i, f := range found {
		if !seen[f.Path] {
			seen[f.Path], f.Caption = true, captions[i]
			files = append(files, f)
		}
	}
	if n := len(files); n > maxMediaFiles {
		fail(w, http.StatusBadRequest, tooManyFiles(n))
		return nil, false
	}
	return files, true
}

// mediaRequest asks to show media: at once when mediaAccess says so, and
// prompted in the interface otherwise.
func (s *Server) mediaRequest(w http.ResponseWriter, r *http.Request) {
	if !s.mediaReady(w, r) {
		return
	}
	var req mediaReqBody
	if !readBodyWithin(w, r, &req, maxMediaBody, `{"files": [{"path": "/abs/a.png"}], "requester": "claude-code"}`) {
		return
	}
	o := origin(r)
	// Only spaces are trimmed: a line break stays, and is refused.
	req.Title = strings.Trim(req.Title, " ")
	for i, f := range req.Files {
		p, problem := s.shownPath(o, fmt.Sprintf("files[%d].path", i), f.Path)
		req.Files[i] = mediaFileBody{Path: p, Caption: strings.Trim(f.Caption, " "), given: f.Path, problem: problem}
	}
	if m := badMediaBody(req); m != nil {
		fail(w, http.StatusBadRequest, m)
		return
	}
	req.Title = unlessBlank(req.Title)
	for i := range req.Files {
		req.Files[i].Caption = unlessBlank(req.Files[i].Caption)
	}
	files, ok := s.resolveMedia(w, r, o, req)
	if !ok {
		return
	}

	may, err := s.mediaAccess(o, req, files)
	switch {
	case err != nil:
		fail(w, http.StatusInternalServerError, failed(report.AgentGrantsFailed, err))
		return
	case may.revoked:
		fail(w, http.StatusUnauthorized, revokedToken(req.Requester, o))
		return
	}
	ask := MediaRequest{Origin: o, Requester: req.Requester, Session: req.Session, Title: req.Title, Files: files, CanAlways: req.Requester != RequesterUnknown}

	page := s.pageURL()
	s.currentMedia(o) // forgets what is no longer served
	s.mu.Lock()
	s.sweepShowsLocked()
	for again := false; may.open; {
		rec := s.reopenMediaLocked(ask)
		if rec == nil && !again {
			break
		}
		if rec == nil {
			// The one it waited for failed, or what it was to reopen is no
			// longer served, so this one shows the files itself, if it
			// still may.
			s.mu.Unlock()
			if may, err = s.mediaAccess(o, req, files); err != nil {
				fail(w, http.StatusInternalServerError, failed(report.AgentGrantsFailed, err))
				return
			}
			s.mu.Lock()
			s.sweepShowsLocked()
			again = false
			continue
		}
		if !rec.opening {
			// The files may have been written again, so they are shown anew
			// where they are open. ReshowMedia is asked without s.mu held.
			s.mu.Unlock()
			serving := s.opts.Media.ReshowMedia(rec.served)
			s.mu.Lock()
			// Another repeat may have found it removed meanwhile.
			if !serving || rec.removed {
				rec.removed, again = true, true
				continue
			}
			out := s.viewMediaLocked(rec, false)
			s.mu.Unlock()
			reply(w, http.StatusCreated, out)
			return
		}
		// It is being shown: its answer is this one's too, unless ShowMedia
		// fails.
		if !s.awaitShowLocked(r.Context(), &rec.showing) {
			s.mu.Unlock()
			return
		}
		again = true
	}
	// Past maxFreeOpens the user is asked, as for documents.
	if !may.open || s.freeOpensLocked(o) >= maxFreeOpens {
		granted := req.Token
		if may.revoked {
			granted = ""
		}
		s.promptMediaLocked(w, ask, granted, page)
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
		s.reviewer.ShownMedia(ShownMedia{Origin: o, Requester: req.Requester, ID: served, Name: ask.name(), Files: len(files), Titled: ask.Title != "", URL: url})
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
// another order is shown again, as that changes the collection's page. So is
// one whose collection was removed, or was shown since by another request,
// which may have changed its page.
func (s *Server) reopenMediaLocked(ask MediaRequest) *mediaRecord {
	latest := s.latestMediaLocked()
	for _, r := range s.media {
		if r.Origin == ask.Origin && r.Requester == ask.Requester && r.Title == ask.Title && slices.Equal(r.Files, ask.Files) && !r.removed && s.reopenableLocked(&r.showing) && (r.opening || latest[r.served] == r) {
			return r
		}
	}
	return nil
}

// repeatMediaLocked is the pending prompt for the same set of files,
// requester and session as ask, as agents may ask again while it waits, or
// nil. The title, captions and order don't count, except for
// RequesterUnknown: there, other text may be another tool's request.
func (s *Server) repeatMediaLocked(ask MediaRequest) *mediaRecord {
	want := filePaths(ask.Files)
	for _, r := range s.media {
		if r.Origin != ask.Origin || !r.waiting() || r.Requester != ask.Requester || r.Session != ask.Session {
			continue
		}
		same := slices.Equal(filePaths(r.Files), want)
		if ask.Requester == RequesterUnknown {
			same = r.Title == ask.Title && slices.Equal(r.Files, ask.Files)
		}
		if same {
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
	recs := s.currentMedia(origin(r))
	s.mu.Lock()
	slices.SortFunc(recs, func(a, b *mediaRecord) int { return cmp.Compare(a.seq, b.seq) })
	out := []map[string]any{}
	for _, rec := range recs {
		out = append(out, s.viewMediaLocked(rec, true))
	}
	s.mu.Unlock()
	reply(w, http.StatusOK, map[string]any{"media": out})
}
