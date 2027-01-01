package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/doctor"
	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1", s.hello)
	mux.HandleFunc("GET /v1/projects", s.projects)
	mux.HandleFunc("POST /v1/proposals", s.propose)
	mux.HandleFunc("GET /v1/proposals/{id}", s.proposal)
	mux.HandleFunc("GET /v1/doctor", s.doctor)
	mux.HandleFunc("POST /v1/projects/reload", s.reload)
	mux.HandleFunc("POST /v1/passthroughs", s.passRequest)
	mux.HandleFunc("GET /v1/passthroughs", s.passList)
	mux.HandleFunc("GET /v1/passthroughs/{id}", s.passGet)
	mux.HandleFunc("DELETE /v1/passthroughs", s.passDeleteSession)
	mux.HandleFunc("DELETE /v1/passthroughs/{id}", s.passDelete)
	mux.HandleFunc("POST /v1/documents", s.docRequest)
	mux.HandleFunc("GET /v1/documents", s.docList)
	mux.HandleFunc("GET /v1/documents/{id}", s.docGet)
	mux.HandleFunc("POST /v1/media", s.mediaRequest)
	mux.HandleFunc("GET /v1/media", s.mediaList)
	mux.HandleFunc("GET /v1/media/{id}", s.mediaGet)
	mux.HandleFunc("POST /v1/notifications", s.notify)
	mux.HandleFunc("/", noSuchCall)
	return collecting(mux)
}

// noSuchCall answers a call this server doesn't have.
func noSuchCall(w http.ResponseWriter, _ *http.Request) {
	fail(w, http.StatusNotFound, report.Errorf(report.AgentNoSuchCall, "no such call; GET /v1 says which API this is"))
}

func origin(r *http.Request) string {
	o, _ := r.Context().Value(originKey{}).(string)
	return o
}

func (s *Server) hello(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	review := s.reviewer != nil
	s.mu.Unlock()
	out := map[string]any{
		"api": Version, "origin": origin(r), "laptop": s.opts.Laptop, "interface": review,
		"capabilities": s.capabilities(), "machine": s.hostName(),
		"attached":  s.opts.Attached != nil && s.opts.Attached(),
		"networked": s.opts.Networked != nil && s.opts.Networked(),
	}
	if s.passing() || s.documenting() || s.showingMedia() {
		out["id"] = s.opts.ID
	}
	if s.opts.Notifier != nil {
		out["push"] = s.opts.Notifier.CanPush()
	}
	reply(w, http.StatusOK, out)
}

// capabilities lists, sorted, the calls beyond API 1's first ones that this
// server has. The API version stays 1 as calls are added, so a skill asks
// for the calls it needs here, and on an older nearhost finds them missing.
func (s *Server) capabilities() []string {
	caps := []string{}
	if s.opts.Doctor != nil {
		caps = append(caps, "doctor")
	}
	if s.opts.Reload != nil {
		caps = append(caps, "reload")
	}
	if s.passing() {
		caps = append(caps, "passthrough")
	}
	if s.documenting() {
		caps = append(caps, "documents")
	}
	if s.showingMedia() {
		caps = append(caps, "media")
	}
	if s.opts.Notifier != nil {
		caps = append(caps, "notifications")
	}
	slices.Sort(caps)
	return caps
}

func (s *Server) projects(w http.ResponseWriter, r *http.Request) {
	all := s.opts.Source.Projects(origin(r))
	if !r.URL.Query().Has("path") {
		if all == nil {
			all = []Project{}
		}
		reply(w, http.StatusOK, map[string]any{"projects": all})
		return
	}
	p, real, valid := pathQuery(w, r)
	if !valid {
		return
	}
	found, ok := holdingEither(all, p, real)
	if !ok {
		fail(w, http.StatusNotFound, report.Errorf(report.AgentNoProject, "no project holds %s", remotepath.Display(cleanPath(p))).With("path", cleanPath(p)))
		return
	}
	reply(w, http.StatusOK, found)
}

// pathQuery reads the path and real parameters, which must be absolute when
// given. ok is false when they are not, and the request has been answered.
func pathQuery(w http.ResponseWriter, r *http.Request) (p, real string, ok bool) {
	o := origin(r)
	p, real = serverPath(o, r.URL.Query().Get("path")), serverPath(o, r.URL.Query().Get("real"))
	return p, real, absolutePaths(w, o, p, real)
}

// serverPath is v as a request from origin names it on origin's machine. A
// server reached over SFTP may be a Windows one, where an agent writes
// C:\Users\x; that is /C:/Users/x there, the form the server's projects are
// stored in, so it is turned into that before any check. A request from
// the laptop keeps its own form, as the laptop reads it with its own
// system.
//
// Any server's drive path is turned, not only a Windows server's: the
// listener does not know what the server runs, and need not. A POSIX
// server has no /C:/… project, so on one such a path finds nothing, and a
// proposal of it names a folder that is not there. A drive-relative C:rel
// is no drive path, and stays refused as relative.
func serverPath(origin, v string) string {
	if origin == config.LocalServer {
		return v
	}
	return remotepath.ToSFTP(v)
}

// absolutePaths answers the request with an error unless p is absolute, and
// real too when given, on origin's machine.
func absolutePaths(w http.ResponseWriter, origin, p, real string) bool {
	if msg := badPath(origin, "path", p); msg != "" {
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadPath, "%s", msg))
		return false
	}
	if real == "" {
		return true
	}
	if msg := badPath(origin, "real", real); msg != "" {
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadPath, "%s", msg))
		return false
	}
	return true
}

// badPath is why v can't be the field called name of a request from
// origin, or "" when it can: it must be absolute on origin's machine. A
// network or device path is named as one, as documents name it, rather than
// called relative. On a server //srv/app is a slash path, so there only a
// path that is not absolute is checked for those forms.
func badPath(origin, name, v string) string {
	if origin == config.LocalServer || !absolutePath(origin, v) {
		if msg := windowsPathProblem(name, v); msg != "" {
			return msg
		}
	}
	if !absolutePath(origin, v) {
		return fmt.Sprintf("%s must be absolute, not %q", name, v)
	}
	return ""
}

// windowsPathProblem is why v, the field called name, is a Windows network
// or device path Nearhost does not take, or "" when it is neither.
func windowsPathProblem(name, v string) string {
	switch {
	// \\?\UNC\server\share is a network path in extended-length form.
	case hasPrefixFold(v, `\\?\UNC\`):
		return name + ` is a network path: network paths (\\server\share) aren't supported yet`
	// Device paths and extended-length forms plainDrivePath left alone.
	case strings.HasPrefix(v, `\\.\`) || strings.HasPrefix(v, `\\?\`):
		return name + ` is a Windows device path (\\.\ or \\?\); send the plain C:\… form`
	// A network path resolves as neither a slash path nor a drive path.
	// filepath.VolumeName is "" everywhere but Windows, where it is
	// \\server\share for //server/share too.
	case strings.HasPrefix(v, `\\`) || len(filepath.VolumeName(v)) > 2:
		return name + ` is a network path: network paths (\\server\share) aren't supported yet`
	}
	return ""
}

// absolutePath reports whether v is an absolute path on origin's machine: a
// slash path, or on a Windows laptop a drive path such as C:\proj. A
// Windows server's drive path is a slash path by now (serverPath).
func absolutePath(origin, v string) bool {
	return path.IsAbs(v) || (origin == config.LocalServer && drivePath(v))
}

// drivePath reports whether v is a Windows drive path such as C:\proj. It
// is false everywhere but Windows, where filepath.IsAbs takes it.
func drivePath(v string) bool {
	return !path.IsAbs(v) && filepath.IsAbs(v) && len(filepath.VolumeName(v)) == 2
}

// cleanPath is filepath.Clean for a Windows laptop's drive path, and
// otherwise remotepath.Clean, which keeps a Windows server's /C:/x on its
// drive.
func cleanPath(v string) string {
	if drivePath(v) {
		return filepath.Clean(v)
	}
	return remotepath.Clean(v)
}

// within reports whether p is dir or inside it. Windows drive paths compare
// without regard to case, as Windows names do, a Windows laptop's in its
// own form and a Windows server's in the /C:/x form.
func within(p, dir string) bool {
	if drivePath(dir) {
		return strings.EqualFold(p, dir) || hasPrefixFold(p, strings.TrimSuffix(dir, `\`)+`\`)
	}
	return remotepath.Within(p, dir)
}

// doctor checks the project holding the path, or the directory at it as it
// would be added when no project does. The project is null then, so an
// agent can tell a directory with nothing wrong from a failure. An origin
// gets one run at a time, and doctorGap between starts, as each starts an
// ssh login from the laptop.
func (s *Server) doctor(w http.ResponseWriter, r *http.Request) {
	if s.opts.Doctor == nil {
		noSuchCall(w, r)
		return
	}
	p, real, ok := pathQuery(w, r)
	if !ok {
		return
	}
	o := origin(r)
	var project *Project
	name, dir := "", cleanPath(p)
	if found, ok := holdingEither(s.opts.Source.Projects(o), p, real); ok {
		project, name, dir = &found, found.Name, found.Path
	}
	s.mu.Lock()
	if s.doctoring[o] {
		s.mu.Unlock()
		fail(w, http.StatusTooManyRequests, report.Errorf(report.AgentDoctorBusy, "%s", doctorBusy))
		return
	}
	now := s.opts.Now()
	if at, ok := s.doctored[o]; ok && now.Sub(at) < doctorGap {
		secs := int((at.Add(doctorGap).Sub(now) + time.Second - 1) / time.Second)
		s.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		fail(w, http.StatusTooManyRequests, report.Errorf(report.AgentDoctorBusy, "a doctor run for this server started moments ago; ask again in %d s", secs).
			With("seconds", secs))
		return
	}
	s.doctoring[o], s.doctored[o] = true, now
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.doctoring, o)
		s.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(r.Context(), doctorTimeout)
	defer cancel()
	findings, err := s.opts.Doctor.Doctor(ctx, o, name, dir)
	if errors.Is(err, fs.ErrNotExist) {
		fail(w, http.StatusNotFound, report.Errorf(report.AgentNotADirectory, "%s is not a directory on %s", remotepath.Display(dir), s.machine(o)).With("path", dir).Wrap(err))
		return
	}
	if err != nil {
		fail(w, http.StatusBadGateway, failed(report.AgentDoctorFailed, err))
		return
	}
	if findings == nil {
		findings = []doctor.Finding{}
	}
	reply(w, http.StatusOK, map[string]any{"project": project, "findings": findings})
}

// holdingEither finds the project holding p, the path as the agent sees
// it, or else real, the same path with its symlinks resolved, when given.
// A project may be configured under either.
func holdingEither(projects []Project, p, real string) (Project, bool) {
	if found, ok := holding(projects, p); ok || real == "" {
		return found, ok
	}
	return holding(projects, real)
}

// holding finds the project whose path is p or the nearest parent of it.
func holding(projects []Project, p string) (Project, bool) {
	p = cleanPath(p)
	best, longest := -1, -1
	for i, pr := range projects {
		dir := cleanPath(pr.Path)
		if within(p, dir) && len(dir) > longest {
			best, longest = i, len(dir)
		}
	}
	if best < 0 {
		return Project{}, false
	}
	return projects[best], true
}

type proposeRequest struct {
	Path string `json:"path"`
	// Real is Path with its symlinks resolved, when the agent can tell.
	Real string `json:"real"`
	Name string `json:"name"`
	Web  int    `json:"web"`
}

// readBody decodes the JSON body of r into v. ok is false when it can't,
// and the request has been answered.
func readBody(w http.ResponseWriter, r *http.Request, v any) (ok bool) {
	return readBodyWithin(w, r, v, maxBody, `{"path": "/abs/dir"}`)
}

// readBodyWithin is readBody for a body of at most limit bytes, naming
// example to a sender whose body isn't JSON.
func readBodyWithin(w http.ResponseWriter, r *http.Request, v any, limit int64, example string) (ok bool) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadRequest, "the request is over %d KiB", limit>>10).Wrap(err))
			return false
		}
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadRequest, "the body must be JSON like %s: %s", example, err).Wrap(err))
		return false
	}
	return true
}

func (s *Server) propose(w http.ResponseWriter, r *http.Request) {
	var req proposeRequest
	if !readBody(w, r, &req) {
		return
	}
	req.Path, req.Real = serverPath(origin(r), req.Path), serverPath(origin(r), req.Real)
	if !absolutePaths(w, origin(r), req.Path, req.Real) {
		return
	}
	switch {
	case req.Web < 0 || req.Web > 65535:
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadRequest, "web must be a port between 1 and 65535, not %d", req.Web))
		return
	case !plainName(req.Name):
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadRequest, "name must be at most 64 printable characters on one line"))
		return
	}
	o := origin(r)
	if found, ok := holdingEither(s.opts.Source.Projects(o), req.Path, req.Real); ok {
		reply(w, http.StatusOK, map[string]any{"state": StateExists, "project": found})
		return
	}

	page := s.pageURL()
	s.mu.Lock()
	s.sweepLocked()
	reviewer := s.reviewer
	pending := 0
	for _, p := range s.proposals {
		if p.Origin == o && p.state == StatePending && !p.reload {
			pending++
		}
	}
	if reviewer == nil {
		s.mu.Unlock()
		fail(w, http.StatusConflict, s.noReviewer())
		return
	}
	if pending >= maxPending {
		s.mu.Unlock()
		fail(w, http.StatusTooManyRequests, report.Errorf(report.AgentTooManyWaiting, "%d proposals are already waiting for review; wait for them first", pending))
		return
	}
	p := &proposal{
		Proposal: Proposal{
			ID: newID(), Origin: o, Path: cleanPath(req.Path), Name: req.Name, Web: req.Web,
			Expires: s.opts.Now().Add(expiry),
		},
		state: StatePending,
		done:  make(chan struct{}),
		shown: true,
	}
	s.proposals[p.ID] = p
	reviewer.Review(p.Proposal)
	s.mu.Unlock()
	out := withLink(map[string]any{"id": p.ID, "expires_at": p.Expires.UTC().Format(time.RFC3339)}, page, "/approve/"+p.ID)
	if page.local != "" {
		out["advice"] = "Run nearhost on " + s.laptop() + " to review it."
	}
	reply(w, http.StatusAccepted, out)
}

type reloadRequest struct {
	Path string `json:"path"`
	// Real is Path with its symlinks resolved, when the agent can tell.
	Real string `json:"real"`
}

// reload re-reads the .nearhostrc of the project holding the path. A change
// that needs approval waits for the user in the interface, and the agent
// polls it as a proposal; one the user declined stays declined until the
// file changes, so an agent that reloads again is told, not left waiting.
func (s *Server) reload(w http.ResponseWriter, r *http.Request) {
	if s.opts.Reload == nil {
		noSuchCall(w, r)
		return
	}
	var req reloadRequest
	if !readBody(w, r, &req) {
		return
	}
	req.Path, req.Real = serverPath(origin(r), req.Path), serverPath(origin(r), req.Real)
	if !absolutePaths(w, origin(r), req.Path, req.Real) {
		return
	}
	o := origin(r)
	found, ok := holdingEither(s.opts.Source.Projects(o), req.Path, req.Real)
	if !ok {
		fail(w, http.StatusNotFound, report.Errorf(report.AgentNoProject, "no project holds %s; add it first", remotepath.Display(cleanPath(req.Path))).With("path", cleanPath(req.Path)))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), reloadTimeout)
	defer cancel()
	got, err := s.opts.Reload.Reload(ctx, found.Name)
	switch {
	case err != nil:
		fail(w, http.StatusBadGateway, failed(report.AgentReloadFailed, err))
		return
	case got.Problem != "":
		fail(w, http.StatusUnprocessableEntity, report.Errorf(report.AgentNearhostrcUnread, "%s", got.Problem))
		return
	case got.Declined:
		reply(w, http.StatusOK, map[string]any{"state": StateDeclined, "reason": declinedReason})
		return
	case len(got.Items) == 0:
		// The reload may have started or restarted the project.
		for _, p := range s.opts.Source.Projects(o) {
			if p.Name == found.Name {
				found = p
			}
		}
		reply(w, http.StatusOK, map[string]any{"state": "applied", "project": found})
		return
	}

	page := s.pageURL()
	s.mu.Lock()
	s.sweepLocked()
	if s.reviewer == nil {
		s.mu.Unlock()
		failWith(w, http.StatusConflict, s.noReviewer(), map[string]any{"items": got.Items})
		return
	}
	// Agents reload in a loop: the same change waits on one record, and a
	// newer one ends the record of the change it replaces, unless the user's
	// approval of that change is being saved (see Accepting).
	var rec *proposal
	for _, p := range s.proposals {
		if !p.reload || p.Name != found.Name || p.state != StatePending {
			continue
		}
		if p.sha == got.SHA256 && p.Origin == o {
			rec = p
		} else if s.accepting[change{p.Name, p.sha}] == 0 {
			s.endLocked(p, StateSuperseded, "", "")
		}
	}
	if rec == nil {
		rec = &proposal{
			Proposal: Proposal{
				ID: newID(), Origin: o, Path: cleanPath(found.Path), Name: found.Name,
				Expires: s.opts.Now().Add(expiry),
			},
			state:  StatePending,
			done:   make(chan struct{}),
			reload: true,
			sha:    got.SHA256,
		}
		s.proposals[rec.ID] = rec
	}
	id, expires := rec.ID, rec.Expires
	s.mu.Unlock()
	reply(w, http.StatusAccepted, withLink(map[string]any{
		"id": id, "state": StatePending, "items": got.Items, "expires_at": expires.UTC().Format(time.RFC3339),
	}, page, "/change/"+url.PathEscape(found.Name)))
}

func (s *Server) laptop() string {
	if s.opts.Laptop == "" {
		return "your laptop"
	}
	return s.opts.Laptop
}

// hostName names the machine the core runs on.
func (s *Server) hostName() string {
	if s.opts.Machine == "" {
		return "this machine"
	}
	return s.opts.Machine
}

// plainName reports whether a proposed name could be shown in the form: at
// most 64 printable characters on one line, with none of the format characters
// plainText takes. The form checks the rest.
func plainName(name string) bool {
	return plainText(name, 64) && !strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) })
}

// plainLabel reports whether an agent's label could be shown.
func plainLabel(label string) bool { return plainText(label, 64) }

// plainText reports whether v, an agent's own words, is at most limit
// printable characters on one line. Format characters that make an emoji or
// join letters count as printable, and no others do.
func plainText(v string, limit int) bool {
	return len([]rune(v)) <= limit && safetext.DropFormat(v) == v &&
		!strings.ContainsFunc(v, func(r rune) bool { return !unicode.IsPrint(r) && !unicode.Is(unicode.Cf, r) })
}

// unlessBlank is v, an agent's title, caption or label, or "" when it has
// nothing in it to see, as one left out is.
func unlessBlank(v string) string {
	if safetext.Blank(v) {
		return ""
	}
	return v
}

// waitQuery reads the wait parameter, a number of seconds capped at
// maxWait. ok is false when it is not one, and the request has been answered.
func waitQuery(w http.ResponseWriter, r *http.Request) (wait time.Duration, ok bool) {
	v := r.URL.Query().Get("wait")
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(strings.TrimSuffix(v, "s"))
	if err != nil || n < 0 {
		fail(w, http.StatusBadRequest, report.Errorf(report.AgentBadRequest, "wait must be a number of seconds, not %q", v))
		return 0, false
	}
	// The cap comes before the multiply, which a huge n would overflow.
	return time.Duration(min(n, int(maxWait/time.Second))) * time.Second, true
}

func (s *Server) proposal(w http.ResponseWriter, r *http.Request) {
	wait, ok := waitQuery(w, r)
	if !ok {
		return
	}
	o := origin(r)
	s.mu.Lock()
	s.sweepLocked()
	p := s.proposals[r.PathValue("id")]
	if p == nil || p.Origin != o {
		s.mu.Unlock()
		fail(w, http.StatusNotFound, report.Errorf(report.AgentRequestGone, "no such proposal; it may have ended over 10 minutes ago"))
		return
	}
	s.expireLocked(p)
	s.mu.Unlock()
	s.supersedeStale(p)
	s.mu.Lock()
	done, left := p.done, p.Expires.Sub(s.opts.Now())
	s.mu.Unlock()

	if wait > 0 {
		t := time.NewTimer(min(wait, max(left, 0)))
		select {
		case <-done:
		case <-t.C:
			s.supersedeStale(p)
		case <-r.Context().Done():
			t.Stop()
			return
		}
		t.Stop()
	}

	s.mu.Lock()
	s.expireLocked(p)
	state, reason, name := p.state, p.reason, p.project
	s.mu.Unlock()
	out := map[string]any{"state": state}
	if reason != "" {
		out["reason"] = reason
	}
	if state == StateAccepted {
		project := Project{Name: name}
		for _, pr := range s.opts.Source.Projects(o) {
			if pr.Name == name {
				project = pr
			}
		}
		out["project"] = project
	}
	reply(w, http.StatusOK, out)
}
