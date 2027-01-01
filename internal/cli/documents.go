package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/desktop"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/oserr"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
	"github.com/nearhost/nearhost/internal/transport"
)

// documentsIdle is how long a server's SFTP client for documents is kept
// unused before it is closed.
const documentsIdle = 2 * time.Minute

// shower serves the documents and media agents ask to show: it keeps the
// table of served trees, that of the served media and the pool of file systems
// they are read through, and is the agent API's Shower and MediaShower.
type shower struct {
	table *documents.Table
	media *documents.Collections
	pool  *documents.Pool
	eng   *atomic.Pointer[engine.Engine]
	// open opens a URL in the laptop's browser; tests replace it.
	open func(url string) error
	// systemDrive is the top of the drive that holds Windows, or "".
	systemDrive string
	// changed, when set, has the core's clients fetch the state again.
	changed func()
	// stop ends the watch on the engine's events, once attach has started
	// it; nil until then.
	stop atomic.Pointer[func()]
}

// newShower returns a shower with no trees or media, reading servers' files through
// eng once it is attached.
func newShower(eng *atomic.Pointer[engine.Engine]) *shower {
	s := &shower{table: documents.NewTable(time.Now), media: documents.NewCollections(time.Now), eng: eng, open: desktop.OpenURL, systemDrive: documents.SystemDrive()}
	s.pool = documents.NewPool(s.dial, documentsIdle)
	return s
}

// dial opens server's files over its session. A server that isn't connected
// fails with documents.ErrNotConnected, which the served pages answer with
// the page that says so.
func (s *shower) dial(ctx context.Context, server string) (documents.FS, io.Closer, error) {
	eng := s.eng.Load()
	if eng == nil {
		return nil, nil, fmt.Errorf("%w: Nearhost is still starting", documents.ErrNotConnected)
	}
	f, err := eng.OpenFiles(ctx, server)
	if errors.Is(err, engine.ErrNotConnected) {
		return nil, nil, fmt.Errorf("%w: %w", documents.ErrNotConnected, err)
	}
	if err != nil {
		return nil, nil, err
	}
	return documents.SFTPFS(f.Client), f, nil
}

// badDocument is a document that can't be shown; it reads as why, and
// wraps agentapi.ErrBadDocument.
type badDocument string

func (e badDocument) Error() string { return string(e) }

// Unwrap is agentapi.ErrBadDocument.
func (e badDocument) Unwrap() error { return agentapi.ErrBadDocument }

// unconfirmed is a document that is there by a path that Nearhost can't serve
// it from; it reads as what to tell the agent.
type unconfirmed struct{ error }

// Error is what to tell the agent.
func (unconfirmed) Error() string {
	return "Nearhost can't confirm where this file is. Give its real path."
}

// Unwrap is the cause and agentapi.ErrUnconfirmed.
func (e unconfirmed) Unwrap() []error { return []error{e.error, agentapi.ErrUnconfirmed} }

// unservable gives err, from looking for the document the agent named p on this
// machine, as the agent is told of it.
func unservable(p string, err error) error {
	switch {
	case errors.Is(err, documents.ErrUnconfirmed):
		return unconfirmed{err}
	case errors.Is(err, fs.ErrPermission):
		return badDocument("Nearhost isn't allowed to read " + safetext.Visible(p))
	case oserr.InUse(err):
		return badDocument(safetext.Visible(p) + " is in use by another program. Close it there, or ask again later")
	}
	return err
}

// noPage is an error of the engine's PageURL, marked as agentapi.ErrNoPage;
// it reads as the engine's error.
type noPage struct{ error }

// Unwrap is the engine's error and agentapi.ErrNoPage.
func (e noPage) Unwrap() []error { return []error{e.error, agentapi.ErrNoPage} }

// notConnected marks err as agentapi.ErrNotConnected when it says the server
// isn't connected, as the documents package or the engine says it.
func notConnected(err error) error {
	if err != nil && !errors.Is(err, agentapi.ErrNotConnected) &&
		(errors.Is(err, documents.ErrNotConnected) || errors.Is(err, engine.ErrNotConnected)) {
		return fmt.Errorf("%w: %w", agentapi.ErrNotConnected, err)
	}
	return err
}

// Resolve finds the document at p on origin's machine, with its symlinks
// resolved, and the tree it is shown from: root when the root rules accept
// it, and otherwise the document's folder.
//
// On this machine both are in the system's own names before the rules judge
// them, and everything after goes by those: what the user is asked, the grant,
// the tree and each request. So a drive letter that is pointed elsewhere
// changes nothing, and the home folder is known by every path to it. The
// document is then opened as a request would, so that the user isn't asked
// about one whose page would say it isn't there.
func (s *shower) Resolve(ctx context.Context, origin, p, root string) (agentapi.Resolved, error) {
	// The documents package works in slash form; a path on the laptop may
	// arrive in the laptop's own form (C:\proj on Windows).
	local := origin == documents.LocalServer
	if local {
		p, root = filepath.ToSlash(p), filepath.ToSlash(root)
	}
	fsys, err := s.pool.Open(ctx, origin)
	if err != nil {
		return agentapi.Resolved{}, notConnected(err)
	}
	return s.resolve(ctx, fsys, local, p, root)
}

// resolve is Resolve on fsys, whose paths are in slash form. local is whether
// it is this machine.
func (s *shower) resolve(ctx context.Context, fsys documents.FS, local bool, p, root string) (agentapi.Resolved, error) {
	doc, err := fsys.SystemPath(ctx, p)
	if err != nil {
		if local {
			return agentapi.Resolved{}, unservable(p, err)
		}
		return agentapi.Resolved{}, notConnected(err)
	}
	info, err := fsys.Stat(ctx, doc)
	if err != nil {
		return agentapi.Resolved{}, notConnected(err)
	}
	shown := safetext.Visible(p)
	if !info.Mode().IsRegular() {
		return agentapi.Resolved{}, badDocument(shown + " isn't a file")
	}
	if !documents.IsDocument(doc) {
		return agentapi.Resolved{}, badDocument(fmt.Sprintf("%s isn't markdown or HTML: Nearhost shows .md, .markdown, .html and .htm files", shown))
	}
	home, err := fsys.Home(ctx)
	if err != nil {
		return agentapi.Resolved{}, notConnected(err)
	}
	if real, err := fsys.SystemPath(ctx, home); err == nil {
		home = real
	}
	// Windows' own drive is never served whole either, as / isn't elsewhere.
	onSystemDrive := false
	var alsoBarred func(dir string) bool
	if local {
		alsoBarred = func(dir string) bool {
			onSystemDrive = s.systemDrive != "" && documents.SameFolder(dir, s.systemDrive)
			return onSystemDrive || documents.HoldsFolder(dir, home)
		}
	}
	// A root that can't be resolved is set aside for the document's folder,
	// unless the server went away meanwhile.
	sent, err := fsys.SystemPath(ctx, root)
	if err != nil {
		if err := notConnected(err); errors.Is(err, agentapi.ErrNotConnected) {
			return agentapi.Resolved{}, err
		}
		sent = ""
	}
	hasGit := func(dir string) bool {
		_, err := fsys.Stat(ctx, documents.JoinPath(dir, ".git"))
		return err == nil
	}
	// A root in a hidden folder is served too: its tree, made with
	// Hidden set, serves only documents and web assets. Table.Add sets
	// Hidden from chosen, the same resolved string ChooseRoot judged, so
	// its hidden result is not needed here.
	chosen, _, ok := documents.ChooseRoot(sent, doc, home, hasGit, alsoBarred)
	if !ok && onSystemDrive {
		return agentapi.Resolved{}, badDocument("Nearhost won't serve the whole of the drive that holds Windows; save the document in a project or a folder of its own")
	}
	if !ok {
		return agentapi.Resolved{}, badDocument("Nearhost won't serve your whole home folder; save the document in a project or a folder of its own")
	}
	rel, ok := documents.Below(chosen, doc)
	if !ok {
		return agentapi.Resolved{}, badDocument(shown + " is a dotfile, which Nearhost doesn't serve")
	}
	// The served pages refuse a backslash in a name, so its URL would only 404.
	if strings.Contains(rel, "\\") {
		return agentapi.Resolved{}, badDocument(shown + ": Nearhost can't serve a file whose name contains a backslash")
	}
	if local {
		if err := documents.ConfirmDocument(ctx, fsys, chosen, rel); err != nil {
			return agentapi.Resolved{}, unservable(p, err)
		}
	}
	return agentapi.Resolved{Root: chosen, Doc: rel}, nil
}

// Served reports whether the tree at root on origin is served, and the
// requester it was approved for.
func (s *shower) Served(origin, root string) (string, bool) {
	tr, ok := s.table.Find(origin, root)
	return tr.Requester, ok
}

// Show serves the tree at root on origin, when it isn't already, opens doc
// in the laptop's browser and returns its URL, and whether it tried to open it
// there: a core that opens nothing on its machine says false. A browser that
// fails to open fails nothing, as the agent still gives the user the URL; the
// log says so.
func (s *shower) Show(ctx context.Context, origin, root, doc, requester string) (string, bool, error) {
	eng, base, err := s.page()
	if err != nil {
		return "", false, noPage{err}
	}
	tr := s.table.Add(origin, root, requester, doc)
	url := documents.URLFor(base, tr, doc)
	return url, s.openShown(eng, url), nil
}

// page is the attached engine and the address of its page, or the error that
// says why there is none.
func (s *shower) page() (*engine.Engine, string, error) {
	eng := s.eng.Load()
	if eng == nil {
		return nil, "", errors.New("Nearhost is still starting; try again")
	}
	base, err := eng.PageURL()
	return eng, base, err
}

// openShown opens url, which an agent was just allowed to show, in the
// laptop's browser when the core opens links, and reports whether it tried.
// The log says when the browser fails.
func (s *shower) openShown(eng *engine.Engine, url string) bool {
	if !eng.OpensLinks() {
		return false
	}
	if err := s.open(url); err != nil {
		eng.Events().Publish(browserFailed(url, err))
	}
	return true
}

// browserFailed is the documents.open-failed warning of a document or media
// at url that the browser could not be made to open, with err.
func browserFailed(url string, err error) engine.Event {
	return reportEvent(report.Warnf(report.DocumentsOpenFailed, "Could not open %s in the browser: %v", url, err).Wrap(err))
}

// openNewest opens the newest document of the tree id in the laptop's
// browser. A tree no longer served, or one with no documents, has nothing
// to open.
func (s *shower) openNewest(id string) error {
	tr, ok := s.table.Get(id)
	if !ok || len(tr.Docs) == 0 {
		return errors.New("that folder isn't served any more")
	}
	eng, base, err := s.page()
	if err != nil {
		return err
	}
	return s.openAsked(eng, documents.URLFor(base, tr, tr.Docs[0].Path))
}

// openAsked opens url in the laptop's browser because the user asked to. On a
// core that opens no links it opens nothing, and the error says to use the
// app.
func (s *shower) openAsked(eng *engine.Engine, url string) error {
	if !eng.OpensLinks() {
		machine := eng.MachineName()
		if machine == "" {
			machine = "this machine"
		}
		m := report.Errorf(report.DocumentsOpenInApp, "Nearhost on %s doesn't open a browser.", machine).
			Because("It is networked, so what it would open is in the app instead.")
		if u := eng.NetworkState().URL; u != "" {
			m.Then("Open " + u + " on a paired device.")
		}
		return m
	}
	if err := s.open(url); err != nil {
		return fmt.Errorf("could not open %s in the browser: %w", url, err)
	}
	return nil
}

// serve has Nearhost's page serve the trees and the media.
func (s *shower) serve() {
	proxy.SetDocuments(documents.NewHandler(s.table, s.media, s.pool.Open))
}

// watch drops a server's client from the pool whenever the engine says
// something of the server while it isn't connected, so a client whose
// session went away is not kept until it idles out. It runs until close.
func (s *shower) watch(eng *engine.Engine) {
	events, unsubscribe := eng.Events().Subscribe(64)
	if !s.stop.CompareAndSwap(nil, &unsubscribe) {
		unsubscribe() // watching already
		return
	}
	go func() {
		for ev := range events {
			if ev.Server == "" || ev.Project != "" {
				continue
			}
			if st, _ := eng.ServerStatus(ev.Server); st != transport.StatusConnected {
				s.pool.Drop(ev.Server)
			}
		}
	}()
}

// close stops serving the trees and closes the pool.
func (s *shower) close() {
	if stop := s.stop.Load(); stop != nil {
		(*stop)()
	}
	proxy.SetDocuments(nil)
	s.pool.Close()
}

// Compile-time check that the shower is the agent API's Shower.
var _ agentapi.Shower = (*shower)(nil)
