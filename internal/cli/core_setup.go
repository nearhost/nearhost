package cli

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/pkg/sftp"
)

// lookupTimeout bounds the DNS lookups of one draft's approvals, within the
// request's own context.
const lookupTimeout = 5 * time.Second

// serverFilesCache is o.files, made on first use.
func (o *coreOps) serverFilesCache() *setup.Files[serverFiles] {
	o.filesOnce.Do(func() {
		if o.files == nil {
			o.files = newServerFilesCache(0)
		}
	})
	return o.files
}

// newServerFilesCache keeps servers' files open between requests, each
// request bounded by timeout; 0 is setup.FilesCallTimeout.
func newServerFilesCache(timeout time.Duration) *setup.Files[serverFiles] {
	return setup.NewFiles(setup.FilesOptions[serverFiles]{
		Close:   func(f serverFiles) error { return f.close() },
		Broken:  connectionLost,
		Timeout: timeout,
	})
}

// closeFiles closes the servers' files the form's requests left open.
func (o *coreOps) closeFiles() { o.serverFilesCache().Close() }

// connectionLost reports whether err means a server's SFTP connection
// ended, so the next request connects again.
func connectionLost(err error) bool {
	return errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}

// withFiles runs fn with the files of the server called server in cfg: this
// machine's for the local server, and for another the connection the core
// keeps open to it, opened when there is none. A connection found dropped is
// replaced and fn run once more on the new one, so fn must only read; a
// server that drops that one too, or stops answering, is ssh.unreachable.
func (o *coreOps) withFiles(ctx context.Context, cfg *config.Config, server string, fn func(srv config.Server, files serverFiles) error) error {
	srv, ok := cfg.Server(server)
	if !ok {
		return report.Errorf(report.ControlNotFound, "there is no server called %q", server)
	}
	if srv.Name == config.LocalServer {
		return fn(srv, localFiles{})
	}
	open := func(ctx context.Context) (serverFiles, error) {
		if o.openFiles != nil {
			return o.openFiles(ctx, srv)
		}
		f, err := o.ssh.openServer(ctx, srv, tryAgain)
		if err != nil {
			if _, ok := report.As(err); !ok && !errors.Is(err, context.Canceled) {
				err = report.Errorf(report.SSHUnreachable, "Nearhost could not reach server %s.", srv.Name).Quote(err.Error()).Wrap(err)
			}
			return nil, err
		}
		return f, nil
	}
	// A server whose SSH host changed is reached afresh.
	key := srv.Name + "\x00" + srv.SSHHost
	use := func() error {
		return o.serverFilesCache().Use(ctx, key, open, func(f serverFiles) error { return fn(srv, f) })
	}
	err := use()
	if connectionLost(err) && ctx.Err() == nil {
		// The connection had dropped while it sat unused; Use let it go.
		err = use()
	}
	switch {
	case ctx.Err() != nil:
		return err
	case errors.Is(err, setup.ErrStalled):
		return report.Errorf(report.SSHUnreachable, "Server %s stopped answering.", srv.Name).
			Because("Nearhost gave up waiting and closed its connection; the next request connects again.").Wrap(err)
	case connectionLost(err):
		return report.Errorf(report.SSHUnreachable, "Nearhost lost its connection to server %s.", srv.Name).Quote(err.Error()).Wrap(err)
	}
	return err
}

// folderOf is the directory path means on srv, and the one above it: on this
// machine only under the home folder, links followed; on a server as the
// form resolves it, with "" its home.
func folderOf(ctx context.Context, srv config.Server, files serverFiles, p string) (dir, parent string, err error) {
	if srv.Name == config.LocalServer {
		home, _ := os.UserHomeDir()
		return setup.LocalFolder(home, p)
	}
	home, err := files.resolve("~")
	if err != nil {
		return "", "", err
	}
	dir = home
	if p != "" {
		if dir, err = files.resolve(p); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", "", ctxErr
			}
			return "", "", setup.FolderProblem(p, err)
		}
	}
	return dir, setup.RemoteParent(home, dir), ctx.Err()
}

// projectFolder is the folder path means on srv for a project whose saved
// folder there is saved ("" for a new project): saved itself when path is
// it, though it be outside home on this machine, since an edit keeps it;
// otherwise as folderOf has it, so a new folder outside home is refused.
func projectFolder(ctx context.Context, srv config.Server, files serverFiles, path, saved string) (string, error) {
	if srv.Name == config.LocalServer && saved != "" && path == saved {
		return setup.SavedLocalFolder(saved)
	}
	dir, _, err := folderOf(ctx, srv, files, path)
	return dir, err
}

// Folders lists the folders in path on the server: directories only,
// hidden ones left out, sorted, at most setup.FolderLimit.
func (o *coreOps) Folders(ctx context.Context, server, path string) (control.Folders, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return control.Folders{}, err
	}
	var out control.Folders
	err = o.withFiles(ctx, cfg, server, func(srv config.Server, files serverFiles) error {
		dir, parent, err := folderOf(ctx, srv, files, path)
		if err != nil {
			return err
		}
		out = control.Folders{Path: dir, Parent: parent}
		if fl, ok := files.(folderLister); ok {
			out.Folders, out.Truncated, err = fl.listFolders(dir)
		} else {
			var names []string
			names, err = files.listDirs(dir)
			out.Folders, out.Truncated = setup.VisibleFolders(names)
		}
		if err != nil {
			return setup.FolderProblem(dir, err)
		}
		return ctx.Err()
	})
	return out, err
}

// Detect works out a project from its folder, as the add form does, with
// what needs approval compared against the project being edited.
func (o *coreOps) Detect(ctx context.Context, in control.DetectBody) (control.Draft, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return control.Draft{}, err
	}
	var old config.Project
	saved := ""
	if in.Project != "" {
		p, ok := cfg.Project(in.Project)
		if !ok {
			return control.Draft{}, report.Errorf(report.ControlNotFound, "there is no project called %q", in.Project)
		}
		old = *p
		if in.Server == old.Server {
			saved = old.Path
		}
	}
	var d projectDraft
	err = o.withFiles(ctx, cfg, in.Server, func(srv config.Server, files serverFiles) error {
		dir, err := projectFolder(ctx, srv, files, in.Path, saved)
		if err != nil {
			return err
		}
		d, err = discoverDraft(ctx, cfg, o.path, o.presets, srv, files, dir, in.Project)
		if err != nil {
			return setup.FolderProblem(dir, err)
		}
		return nil
	})
	if err != nil {
		return control.Draft{}, err
	}
	return o.apiDraft(ctx, cfg, d, old), nil
}

// apiDraft is d as the API answers it. What needs approval is what saving
// the draft as it is would approve, over old, the project being edited.
func (o *coreOps) apiDraft(ctx context.Context, cfg *config.Config, d projectDraft, old config.Project) control.Draft {
	out := control.Draft{
		Name: d.Name, Alias: d.Alias, Path: d.Path,
		Routes:           setup.SetupRoutes(d.Routes),
		SuggestedPresets: []control.SuggestedPreset{},
		Nearhostrc:       setup.NearhostrcState(d.rcFound, d.rcErr),
		Advice:           []control.Advisory{},
		Notes:            append([]string{}, d.Notes...),
		RegistryQuestion: setup.RegistryQuestion(cfg),
	}
	if len(d.applied) > 0 {
		name := d.applied[0]
		from := "local"
		if alias, _ := config.SplitPreset(name); alias != "" {
			if reg, ok := cfg.Trusted(alias); ok {
				from = reg.Repo
			}
		}
		out.Preset = &control.PresetMatch{Name: name, From: from}
	}
	for _, p := range d.Presets {
		out.SuggestedPresets = append(out.SuggestedPresets, control.SuggestedPreset{Name: p.Name, Registry: p.Repo, Description: p.Title})
	}
	for _, a := range d.Advisories {
		out.Advice = append(out.Advice, control.Advisory{Code: a.Code, Message: a.Message, Snippet: a.Snippet})
	}
	next := config.Project{
		Name: d.Name, Server: d.Server.Name, Path: d.Path, Alias: d.Alias,
		Routes: d.Routes, Nearhostrc: d.Nearhostrc,
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	out.NeedsApproval = setup.Approvals(ctx, nearhostrc.NeedsApproval(old, next), func(ctx context.Context, host string) (string, bool) {
		return firstPublic(ctx, o.lookup, host)
	})
	return out
}

// CheckNames says what is wrong with a project's name and alias, as the add
// form does.
func (o *coreOps) CheckNames(n control.NamesBody) (control.NamesResult, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return control.NamesResult{}, err
	}
	return setup.CheckNames(cfg, n.Name, n.Alias, n.Project)
}

// AnswerRegistry does what the answer to the registry question says, as
// the add form's answer does.
func (o *coreOps) AnswerRegistry(ctx context.Context, answer string) (string, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return "", err
	}
	a := registryNo
	switch answer {
	case control.RegistryTrust:
		a = registryYes
	case control.RegistryNever:
		a = registryNever
	}
	return answerRegistry(ctx, io.Discard, o.presets, cfg, o.path, o.edit, a)
}

// EnablePresets enables presets a registry suggested, and returns a note for
// each one that could not be, as the add form does.
func (o *coreOps) EnablePresets(ctx context.Context, names []string) ([]string, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return nil, err
	}
	notes := []string{}
	for _, name := range names {
		if note := enableOffered(ctx, o.presets, cfg, o.path, o.edit, name); note != "" {
			notes = append(notes, note)
		}
	}
	return notes, nil
}
