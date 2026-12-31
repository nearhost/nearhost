package agentapi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// MediaShower serves the media agents ask to show. The documents package
// answers it, adapted by the caller.
type MediaShower interface {
	// ResolveMedia finds each path on origin's machine, and gives a file for
	// each, in the order of paths and without a caption. When any can't be
	// shown its error is a *MediaProblems naming all of them, or wraps
	// ErrNotConnected when the server isn't connected.
	ResolveMedia(ctx context.Context, origin string, paths []MediaPath) ([]documents.MediaFile, error)
	// ServedMedia reports the collection of exactly the files at paths,
	// resolved, that requester shows from origin, in any order; none for
	// RequesterUnknown. It must not block.
	ServedMedia(origin, requester string, paths []string) (id string, ok bool)
	// ServingMedia reports whether the collection id is still served, for
	// any requester. It must not block.
	ServingMedia(id string) bool
	// ReshowMedia marks the collection id as opened now and tells the core's
	// clients, as its files may have been written again, and reports whether
	// it is still served. Soon after the last time it only reports. It opens
	// nothing, and must not block.
	ReshowMedia(id string) bool
	// ShowMedia serves c, opens it when the core opens links, and returns
	// its ID and address, and whether it tried to open it. A set of files
	// served already for its requester keeps its ID and takes c's text and
	// order, except that each of RequesterUnknown's gets a new ID, as any
	// tool can call itself that and would rewrite another's page. Its error
	// wraps ErrNoPage as Shower.Show's does.
	ShowMedia(ctx context.Context, c documents.Collection) (id, url string, opened bool, err error)
}

// MediaGrants keeps the media grants given with Always allow. A grant
// covers any media its requester lists on its server, and no document.
type MediaGrants interface {
	// Allow gives requester a grant on server, replacing any it had, and
	// returns its new token.
	Allow(server, requester string) (string, error)
	// Check reports whether token is requester's on server.
	Check(server, requester, token string) (bool, error)
}

// MediaPath is the path of a file an agent asks to show: Path in the form
// origin's machine is asked for it, and Given as the agent wrote it.
type MediaPath struct{ Path, Given string }

// MediaProblem is why the file an agent named by Path, as it wrote it, can't
// be shown. Why is a sentence that names the file, with its full stop.
type MediaProblem struct {
	Path string
	Code report.Code
	Why  string
}

// NotMedia is the problem of the file at p, called name in its sentence, when
// it is none of the kinds Nearhost shows.
func NotMedia(p, name string) MediaProblem {
	return MediaProblem{Path: p, Code: report.AgentNotMedia, Why: safetext.Line(name) + " isn't an image, video or audio file Nearhost shows. " +
		"Images can be PNG, JPEG, GIF, WebP, AVIF or SVG; video MP4 or WebM; audio MP3, M4A or WAV."}
}

// MediaProblems is the error for a request with files that can't be shown,
// which fails whole. It has every such file, in the request's order.
type MediaProblems struct{ Files []MediaProblem }

// Error is why each file can't be shown, on one line and safe to print,
// whatever the files are called.
func (e *MediaProblems) Error() string {
	whys := make([]string, len(e.Files))
	for i, f := range e.Files {
		whys[i] = f.Why
	}
	return safetext.Line(strings.Join(whys, " "))
}

// paths are the paths of the files, as the agent gave them.
func (e *MediaProblems) paths() []string {
	paths := make([]string, len(e.Files))
	for i, f := range e.Files {
		paths[i] = f.Path
	}
	return paths
}

// code is the code for all the problems together: that the files aren't
// there only when that is what is wrong with each.
func (e *MediaProblems) code() report.Code {
	if slices.ContainsFunc(e.Files, func(f MediaProblem) bool { return f.Code != report.AgentMediaNotThere }) {
		return report.AgentNotMedia
	}
	return report.AgentMediaNotThere
}

// MediaRequest is a set of media files waiting for the user's answer to
// show it. Title and the files' captions are the agent's own words.
type MediaRequest struct {
	ID        string
	Origin    string
	Requester string
	Session   string
	Title     string // empty when the agent gave none
	Files     []documents.MediaFile
	// CanAlways is set when Always allow may be offered, which it never is
	// to RequesterUnknown.
	CanAlways bool
	// Expires is when the request stops waiting for an answer.
	Expires time.Time
}

// name is what the files are called together, safe to print, with nothing in
// a file's name hidden.
func (r MediaRequest) name() string {
	if r.Title != "" {
		return safetext.Line(r.Title)
	}
	return safetext.Visible(r.collection().Name())
}

// collection is the files as a collection to serve.
func (r MediaRequest) collection() documents.Collection {
	return documents.Collection{Server: r.Origin, Requester: r.Requester, Title: r.Title, Files: r.Files}
}

// ShownMedia is a collection shown without asking. Name is what its files
// are called together: their title when Titled is set, and otherwise the
// first file's name with "and N more". URL is its address on Nearhost's page.
type ShownMedia struct {
	Origin    string
	Requester string
	ID        string
	Name      string
	Files     int
	Titled    bool
	URL       string
}

// mediaRecord is a media request and what became of it.
type mediaRecord struct {
	MediaRequest
	showing
	// served is the ID of the collection it opened as.
	served string
	// removed is set once the collection was found to be no longer served by
	// a repeat, which this record doesn't answer then.
	removed bool
}

// showingMedia reports whether this server shows media.
func (s *Server) showingMedia() bool {
	return s.opts.Media != nil && s.opts.MediaGrants != nil
}

// AnswerMedia answers the media request id with the user's answer as
// AnswerDocument does a document request, with the same errors, and returns
// the ID of the collection served, "" for a No. The ID comes with an error
// that wraps ErrAllowNotSaved too, as the collection is served then. Always
// allow on a request that came with a token that is still valid leaves the
// agent that token, and otherwise gives a new grant.
func (s *Server) AnswerMedia(ctx context.Context, id string, a Answer) (string, error) {
	if !s.showingMedia() {
		return "", errors.New("this nearhost shows no media")
	}
	s.mu.Lock()
	s.sweepShowsLocked()
	r := s.media[id]
	no := a == AnswerNo || a == AnswerClose
	switch {
	case no && (r == nil || !r.prompted):
		s.mu.Unlock()
		return "", nil
	case r == nil || !r.prompted:
		s.mu.Unlock()
		return "", passEnded{fmt.Errorf("no media request %s; it may have ended over 10 minutes ago", id)}
	case r.opening:
		s.mu.Unlock()
		return "", fmt.Errorf("the request for %s is %w", r.name(), ErrBeingAnswered)
	case r.state != StatePending:
		state := r.state
		s.mu.Unlock()
		return "", passEnded{fmt.Errorf("the request for %s has ended: %s", r.name(), state)}
	case a == AnswerAlways && !r.CanAlways:
		s.mu.Unlock()
		return "", cantAlways(r.Requester)
	case a == AnswerClose:
		s.endShowLocked(&r.showing, r.ID, StateDeclined, closedReason)
		s.mu.Unlock()
		return "", nil
	case a == AnswerNo:
		s.endShowLocked(&r.showing, r.ID, StateDeclined, "")
		s.refuseShowsLocked(r.Origin, kindMedia)
		s.mu.Unlock()
		return "", nil
	}
	r.opening = true
	granted := r.granted
	s.mu.Unlock()

	served, url, opened, err := s.opts.Media.ShowMedia(ctx, r.collection())
	netURL := networkURL(url, s.pageURL().network)
	if err != nil {
		s.mu.Lock()
		r.opening = false
		s.endShowLocked(&r.showing, r.ID, StateDeclined, err.Error())
		s.mu.Unlock()
		return "", passEnded{notOpened{err}}
	}

	var token string
	var allowErr error
	if a == AnswerAlways {
		token, allowErr = s.allowMedia(r, granted)
	}

	s.mu.Lock()
	r.opening = false
	s.openMediaLocked(r, served, url, netURL, token, opened)
	s.mu.Unlock()
	if allowErr != nil {
		return served, fmt.Errorf("%s is open, but %w", r.name(), allowNotSaved(allowErr))
	}
	return served, nil
}

// allowMedia saves Always allow for r. With granted, the valid token r came
// with, it returns no token while that one is still valid, as the agent
// keeps it. Otherwise it gives r's requester a new grant and returns its
// token.
func (s *Server) allowMedia(r *mediaRecord, granted string) (string, error) {
	if granted != "" {
		ok, err := s.opts.MediaGrants.Check(r.Origin, r.Requester, granted)
		if err != nil || ok {
			return "", err
		}
	}
	return s.opts.MediaGrants.Allow(r.Origin, r.Requester)
}

// openMediaLocked records a pending request as open, as the collection
// served; see openShowLocked.
func (s *Server) openMediaLocked(r *mediaRecord, served, url, netURL, token string, inBrowser bool) {
	r.served = served
	s.openShowLocked(&r.showing, r.ID, url, netURL, token, inBrowser)
}

// sweepMediaLocked expires requests and forgets those that ended long enough
// ago, except the latest open one of each collection, which GET /v1/media
// lists while it is served, as sweepDocsLocked does for trees; currentMedia
// forgets those of collections no longer served.
func (s *Server) sweepMediaLocked() {
	now := s.opts.Now()
	latest := s.latestMediaLocked()
	for id, r := range s.media {
		s.expireShowLocked(&r.showing, r.ID, r.Expires)
		if r.state != StatePending && now.Sub(r.ended) >= keep && latest[r.served] != r {
			delete(s.media, id)
		}
	}
}

// currentMedia is origin's pending media requests, and the latest request of
// each collection still served. A collection the user removed is left out,
// and its record forgotten once it would have been swept.
func (s *Server) currentMedia(origin string) []*mediaRecord {
	s.mu.Lock()
	s.sweepMediaLocked()
	var recs, open []*mediaRecord
	for _, r := range s.media {
		if r.Origin == origin && r.state == StatePending {
			recs = append(recs, r)
		}
	}
	for _, r := range s.latestMediaLocked() {
		if r.Origin == origin {
			open = append(open, r)
		}
	}
	s.mu.Unlock()

	// ServingMedia is asked without s.mu held.
	var gone []*mediaRecord
	for _, r := range open {
		if s.opts.Media.ServingMedia(r.served) {
			recs = append(recs, r)
		} else {
			gone = append(gone, r)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	for _, r := range gone {
		if now.Sub(r.ended) >= keep {
			delete(s.media, r.ID)
		}
	}
	return recs
}

// latestMediaLocked is the record of each collection that opened last, by
// the collection's ID.
func (s *Server) latestMediaLocked() map[string]*mediaRecord {
	latest := map[string]*mediaRecord{}
	for _, r := range s.media {
		if r.state != StateOpen {
			continue
		}
		if l := latest[r.served]; l == nil || l.opened < r.opened {
			latest[r.served] = r
		}
	}
	return latest
}

// filePaths are the paths of files, sorted, so that two requests for the
// same set have the same ones.
func filePaths(files []documents.MediaFile) []string {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	slices.Sort(paths)
	return paths
}
