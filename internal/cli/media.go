package cli

import (
	"context"
	"errors"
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
// takes two round trips to a server, so 50 files take eight.
const mediaLookups = 16

// ResolveMedia finds the media files at paths on origin's machine, with their
// symlinks resolved; see agentapi.MediaShower.
func (s *shower) ResolveMedia(ctx context.Context, origin string, paths []string) ([]documents.MediaFile, error) {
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
func findMedia(ctx context.Context, fsys documents.FS, local bool, paths []string) ([]documents.MediaFile, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	files := make([]documents.MediaFile, len(paths))
	problems := make([]*agentapi.MediaProblem, len(paths))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(paths), mediaLookups) {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(paths)) && ctx.Err() == nil; i = next.Add(1) - 1 {
				p := paths[i]
				// A path on this machine may arrive in its own form (C:\a.png
				// on Windows).
				if local {
					p = filepath.ToSlash(p)
				}
				f, problem, err := findMediaFile(ctx, fsys, local, p)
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

// findMediaFile finds the media file at p, in slash form, or says why it can't
// be shown. err is set when fsys could not be asked.
func findMediaFile(ctx context.Context, fsys documents.FS, local bool, p string) (f documents.MediaFile, problem *agentapi.MediaProblem, err error) {
	if why := badMediaName(path.Base(p)); why != "" {
		return f, badMedia(p, why), nil
	}
	real, err := fsys.RealPath(ctx, p)
	if err != nil {
		problem, err = unreadMedia(ctx, local, p, err)
		return f, problem, err
	}
	info, err := fsys.Stat(ctx, real)
	if err != nil {
		problem, err = unreadMedia(ctx, local, p, err)
		return f, problem, err
	}
	name := path.Base(real)
	switch {
	case info.IsDir():
		return f, badMedia(p, "is a folder, not a file."), nil
	case !info.Mode().IsRegular():
		return f, badMedia(p, "isn't a regular file, so Nearhost can't show it."), nil
	}
	if why := badMediaName(name); why != "" {
		return f, badMedia(p, "leads to "+safetext.Line(name)+", which "+why), nil
	}
	kind, ok := documents.MediaKindOf(name)
	if !ok {
		not := agentapi.NotMedia(p)
		return f, &not, nil
	}
	if local {
		// The served address opens the file this way too, and answers that it
		// is missing when the system gives the opened file another path.
		opened, err := fsys.OpenAt(ctx, real)
		if errors.Is(err, fs.ErrNotExist) {
			return f, badMedia(p, "is reached through a junction or a mounted folder, which Nearhost can't serve from. Give the path it leads to."), nil
		}
		if err != nil {
			problem, err = unreadMedia(ctx, local, p, err)
			return f, problem, err
		}
		opened.Close()
	}
	return documents.MediaFile{Name: name, Kind: kind, Path: real}, nil, nil
}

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

// badMedia is the problem of the file at p, whose name why follows.
func badMedia(p, why string) *agentapi.MediaProblem {
	return &agentapi.MediaProblem{Path: p, Code: report.AgentNotMedia, Why: safetext.Line(path.Base(p)) + " " + why}
}

// unreadMedia is the problem of the file at p that err, from looking for it,
// tells of, or err itself when it says nothing of the file: the request ended,
// or the server could not be asked.
func unreadMedia(ctx context.Context, local bool, p string, err error) (*agentapi.MediaProblem, error) {
	var onPath *fs.PathError
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return &agentapi.MediaProblem{Path: p, Code: report.AgentMediaNotThere, Why: safetext.Line(path.Base(p)) + " isn't there."}, nil
	case errors.Is(err, fs.ErrPermission):
		return unreadable(p, "Nearhost isn't allowed to read "), nil
	case local, documents.AboutFile(err), errors.As(err, &onPath):
		return unreadable(p, "Nearhost couldn't read "), nil
	}
	return nil, err
}

// unreadable is the problem of the file at p, whose name follows why.
func unreadable(p, why string) *agentapi.MediaProblem {
	return &agentapi.MediaProblem{Path: p, Code: report.AgentNotMedia, Why: why + safetext.Line(path.Base(p)) + "."}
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

// ShowMedia serves c, opens its page in the laptop's browser when the core
// opens links, and returns its ID and address, and whether it tried to open
// it. As for Show, a browser that fails to open fails nothing.
func (s *shower) ShowMedia(_ context.Context, c documents.Collection) (id, url string, opened bool, err error) {
	eng, base, err := s.page()
	if err != nil {
		return "", "", false, noPage{err}
	}
	id = s.media.Add(c).ID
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
