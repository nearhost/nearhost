package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// mediaLookups is how many of a request's files are looked for at once. Each
// takes several round trips to a server, most of them to open the file, and 50
// files take four times those of one.
const mediaLookups = 16

// ResolveMedia finds the media files at paths on origin's machine, with their
// symlinks resolved; see agentapi.MediaShower.
func (s *shower) ResolveMedia(ctx context.Context, origin string, paths []agentapi.MediaPath) ([]documents.MediaFile, error) {
	fsys, err := s.pool.Open(ctx, origin)
	if err != nil {
		return nil, notConnected(err)
	}
	return findMedia(ctx, fsys, origin == documents.LocalServer, paths)
}

// findMedia finds each of paths on fsys, up to mediaLookups at once, and gives
// their files in the order of paths. Its error is a *agentapi.MediaProblems
// with every file that can't be shown, unless the server could not be asked.
// local is set for this machine's own files.
func findMedia(ctx context.Context, fsys documents.FS, local bool, paths []agentapi.MediaPath) ([]documents.MediaFile, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	files := make([]documents.MediaFile, len(paths))
	problems := make([]*agentapi.MediaProblem, len(paths))
	asked := askedMedia(paths, local)
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(paths), mediaLookups) {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(paths)) && ctx.Err() == nil; i = next.Add(1) - 1 {
				f, problem, err := findMediaFile(ctx, fsys, local, asked[i])
				if err != nil {
					cancel(err) // the first counts: the others only follow from it
					return
				}
				files[i], problems[i] = f, problem
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, notConnected(context.Cause(ctx))
	}
	var bad []agentapi.MediaProblem
	for _, p := range problems {
		if p != nil {
			bad = append(bad, *p)
		}
	}
	if len(bad) > 0 {
		return nil, &agentapi.MediaProblems{Files: bad}
	}
	return files, nil
}

// mediaAsk is a file asked for: its path in slash form, the path as the agent
// gave it, and what the reasons it can't be shown call it.
type mediaAsk struct{ path, given, name string }

// askedMedia are the files at paths. Each is called by its name alone, unless
// another has the same one: then by its whole path, as the agent gave it.
func askedMedia(paths []agentapi.MediaPath, local bool) []mediaAsk {
	asked := make([]mediaAsk, len(paths))
	called := map[string]int{}
	for i, p := range paths {
		// A path on this machine may arrive in its own form (C:\a.png on
		// Windows).
		if local {
			p.Path = filepath.ToSlash(p.Path)
		}
		asked[i] = mediaAsk{path: p.Path, given: p.Given, name: safetext.Visible(path.Base(p.Path))}
		called[asked[i].name]++
	}
	for i, a := range asked {
		if called[a.name] > 1 {
			asked[i].name = safetext.Visible(a.given)
		}
	}
	return asked
}

// findMediaFile finds the media file a, or says why it can't be shown. err is
// set when fsys could not be asked.
func findMediaFile(ctx context.Context, fsys documents.FS, local bool, a mediaAsk) (f documents.MediaFile, problem *agentapi.MediaProblem, err error) {
	p := a.path
	if why := badMediaName(path.Base(p)); why != "" {
		return f, badMedia(a, why), nil
	}
	real, err := fsys.RealPath(ctx, p)
	if err != nil {
		// On Windows, RealPath stops at a junction or a volume mounted in a
		// folder with ENOTDIR, as if it were a file, and Stat goes through it.
		if local && errors.Is(err, syscall.ENOTDIR) {
			if _, err := fsys.Stat(ctx, p); err == nil {
				return f, badMedia(a, linkedFolder), nil
			}
		}
		problem, err = unreadMedia(ctx, local, a, err)
		return f, problem, err
	}
	info, err := fsys.Stat(ctx, real)
	if err != nil {
		problem, err = unreadMedia(ctx, local, a, err)
		return f, problem, err
	}
	name := path.Base(real)
	switch {
	case info.IsDir():
		return f, badMedia(a, "is a folder, not a file."), nil
	case !info.Mode().IsRegular():
		return f, badMedia(a, "isn't a regular file, so Nearhost can't show it."), nil
	}
	if why := badMediaName(name); why != "" {
		return f, badMedia(a, "leads to "+safetext.Visible(name)+", which "+why), nil
	}
	kind, ok := documents.MediaKindOf(name)
	if !ok {
		not := agentapi.NotMedia(a.given, a.name)
		return f, &not, nil
	}
	// Opened as the served address opens it, so a file that can't be read, or
	// that the address would answer is missing, is refused before the user is
	// asked.
	opened, err := fsys.OpenAt(ctx, real)
	switch {
	case err == nil:
		opened.Close()
	case errors.Is(err, documents.ErrChanging):
		// It was opened, and is still being written.
	case errors.Is(err, fs.ErrNotExist):
		// Gone since, or the system gives the opened file another path.
		if _, err := fsys.Stat(ctx, real); err != nil {
			problem, err = unreadMedia(ctx, local, a, err)
			return f, problem, err
		}
		if local {
			return f, badMedia(a, linkedFolder), nil
		}
		return f, unreadable(a, "Nearhost couldn't read "), nil
	default:
		problem, err = unreadMedia(ctx, local, a, err)
		return f, problem, err
	}
	return documents.MediaFile{Name: name, Kind: kind, Path: real}, nil, nil
}

// linkedFolder is why a file on this machine that is there isn't served, as
// the end of a sentence.
const linkedFolder = "is reached through a junction or a mounted folder, which Nearhost can't serve from. Give the path it leads to."

// badMediaName is why no file called name is served, as the end of a sentence,
// or "" when one can be: its address would only answer 404.
func badMediaName(name string) string {
	switch {
	case strings.HasPrefix(name, "."):
		return "is a dotfile, which Nearhost doesn't show."
	case strings.Contains(name, `\`):
		return "has a backslash in its name, which Nearhost can't serve."
	}
	return ""
}

// badMedia is the problem of the file a, whose name why follows.
func badMedia(a mediaAsk, why string) *agentapi.MediaProblem {
	return &agentapi.MediaProblem{Path: a.given, Code: report.AgentNotMedia, Why: a.name + " " + why}
}

// unreadMedia is the problem of the file a that err, from looking for it,
// tells of, or err itself when it says nothing of the file: the request ended,
// or the server could not be asked.
func unreadMedia(ctx context.Context, local bool, a mediaAsk, err error) (*agentapi.MediaProblem, error) {
	var onPath *fs.PathError
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return &agentapi.MediaProblem{Path: a.given, Code: report.AgentMediaNotThere, Why: a.name + " isn't there."}, nil
	case errors.Is(err, fs.ErrPermission):
		return unreadable(a, "Nearhost isn't allowed to read "), nil
	case local, documents.AboutFile(err), errors.As(err, &onPath):
		return unreadable(a, "Nearhost couldn't read "), nil
	}
	return nil, err
}

// unreadable is the problem of the file a, whose name follows why.
func unreadable(a mediaAsk, why string) *agentapi.MediaProblem {
	return &agentapi.MediaProblem{Path: a.given, Code: report.AgentNotMedia, Why: why + a.name + "."}
}

// ServedMedia is the ID of the collection of exactly the files at paths that
// requester shows from origin.
func (s *shower) ServedMedia(origin, requester string, paths []string) (string, bool) {
	c, ok := s.media.Find(origin, requester, paths)
	return c.ID, ok
}

// ServingMedia reports whether the collection id is still served.
func (s *shower) ServingMedia(id string) bool {
	_, ok := s.media.Get(id)
	return ok
}

// ReshowMedia marks the collection id as opened now and has the core's clients
// fetch the state again, once a second at most, and reports whether it is still
// served.
func (s *shower) ReshowMedia(id string) bool {
	served, moved := s.media.Touch(id)
	if moved && s.changed != nil {
		s.changed()
	}
	return served
}

// ShowMedia serves c, opens its page in the laptop's browser when the core
// opens links, and returns its ID and address, and whether it tried to open
// it. As for Show, a browser that fails to open fails nothing. A server may
// have been removed since the agent asked, and then nothing is served.
func (s *shower) ShowMedia(_ context.Context, c documents.Collection) (id, url string, opened bool, err error) {
	eng, base, err := s.page()
	if err != nil {
		return "", "", false, noPage{err}
	}
	id = s.media.Add(c).ID
	// Looked up after the Add: the prune that follows a removal ends what was
	// added before it, and a removal before the Add is seen here.
	if _, ok := eng.Config().Server(c.Server); !ok {
		s.media.Remove(id)
		return "", "", false, fmt.Errorf("%s was removed from Nearhost", c.Server)
	}
	url = documents.MediaURL(base, id)
	return id, url, s.openShown(eng, url), nil
}

// openCollection opens the page of the collection id in the laptop's browser.
func (s *shower) openCollection(id string) error {
	if !s.ServingMedia(id) {
		return errors.New("those files aren't served any more")
	}
	eng, base, err := s.page()
	if err != nil {
		return err
	}
	return s.openAsked(eng, documents.MediaURL(base, id))
}

// Compile-time checks that the shower and the grants are the agent API's.
var (
	_ agentapi.MediaShower = (*shower)(nil)
	_ agentapi.MediaGrants = mediaGrants{}
)
