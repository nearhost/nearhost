package cli

import (
	"context"
	"io"
	"sync"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/discovery"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/tui"
)

// What the interface's add forms ask of nearhost. Each call reads the config
// file afresh, so a form never saves over a change made while it was open,
// and each one that saves it does so through EditConfig or another
// config.Update, which reapplies its change under the config's lock, so a
// save made meanwhile, such as a .nearhostrc change or a `nearhost add` in
// a terminal, is not lost either.

// current reads and checks the config file.
func (u *localOps) current() (*config.Config, error) {
	cfg, err := config.Load(u.path)
	if err != nil {
		return nil, err
	}
	if err := u.check(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// check validates cfg as read from the config file, naming the file in what
// it finds.
func (u *localOps) check(cfg *config.Config) error {
	return validateConfig(u.path, cfg)
}

// What to do after fixing access, in the words of the forms: the add-server
// form checks again, the add-project form connects again.
const (
	checkAgain   = "press r to check again"
	connectAgain = "press r to connect again"
	// tryAgain is what the core's API says, which has no keys to press.
	tryAgain = "try again"
)

// SSHHosts lists the hosts of the user's ssh config and the files it includes.
func (u *localOps) SSHHosts() []string {
	if u.b.sshHosts == nil {
		return nil
	}
	hosts, err := u.b.sshHosts()
	if err != nil {
		return nil
	}
	return hosts
}

func (u *localOps) CheckServer(ctx context.Context, srv config.Server) error {
	files, err := u.b.up.ssh.openServer(ctx, srv, checkAgain)
	if err != nil {
		return err
	}
	return files.close()
}

func (u *localOps) AddServer(srv config.Server) error {
	return u.EditConfig(func(cfg *config.Config) error { return setup.AddServer(cfg, srv) })
}

func (u *localOps) OpenServer(ctx context.Context, srv config.Server) (tui.ServerFiles, error) {
	files, err := openFiles(ctx, u.b.up.ssh, srv, connectAgain)
	if err != nil {
		return nil, err
	}
	return &uiFiles{u: u, srv: srv, files: files}, nil
}

func (u *localOps) RegistryQuestion() bool {
	cfg, err := u.current()
	return err == nil && setup.RegistryQuestion(cfg)
}

func (u *localOps) AnswerRegistry(ctx context.Context, answer tui.RegistryAnswer) (string, error) {
	cfg, err := u.current()
	if err != nil {
		return "", err
	}
	a := registryNo
	switch answer {
	case tui.RegistryYes:
		a = registryYes
	case tui.RegistryNever:
		a = registryNever
	}
	return answerRegistry(ctx, io.Discard, u.b.presets, cfg, u.path, updateAt(u.path), a)
}

func (u *localOps) EnablePresets(ctx context.Context, names []string) []string {
	cfg, err := u.current()
	if err != nil {
		return []string{err.Error()}
	}
	var notes []string
	for _, name := range names {
		if note := enableOffered(ctx, u.b.presets, cfg, u.path, updateAt(u.path), name); note != "" {
			notes = append(notes, note)
		}
	}
	return notes
}

func (u *localOps) CheckNames(name, alias string) (error, error) {
	cfg, err := u.current()
	if err != nil {
		return err, nil
	}
	return setup.FormNameProblem(cfg, name), setup.AliasProblem(cfg, alias)
}

func (u *localOps) SaveProject(p config.Project) error {
	return u.EditConfig(func(cfg *config.Config) error { return setup.SaveProject(cfg, p, "") })
}

// PublicAddress looks host up with the lookup the engine and the hosts
// state share, so an answer is cached for all of them.
func (u *localOps) PublicAddress(ctx context.Context, host string) (string, bool) {
	return firstPublic(ctx, u.b.lookup, host)
}

// uiFiles is a server's files for the add form. Its calls take a context
// that the files underneath do not: each call checks it between the steps
// it takes, and a read stuck on a server that stopped answering ends when
// Close, which quitting calls even while a step runs, cuts the connection.
type uiFiles struct {
	u     *localOps
	srv   config.Server
	files serverFiles

	closeOnce sync.Once
	closeErr  error
}

func (f *uiFiles) ListDirs(ctx context.Context, dir string) ([]string, error) {
	resolved, err := f.resolve(ctx, dir)
	if err != nil {
		return nil, err
	}
	dirs, err := f.files.listDirs(resolved)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return dirs, err
}

func (f *uiFiles) Resolve(ctx context.Context, path string) (string, error) {
	return f.resolve(ctx, path)
}

// resolve is the files' resolve, refused once ctx has ended, and its answer
// left out when ctx ends while it runs: nobody waits for it any more.
func (f *uiFiles) resolve(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dir, err := f.files.resolve(path)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return dir, err
}

// Discover runs discovery with the enabled presets and returns what the add
// form shows, as discoverDraft works it out.
func (f *uiFiles) Discover(ctx context.Context, path string) (tui.Draft, error) {
	cfg, err := f.u.current()
	if err != nil {
		return tui.Draft{}, err
	}
	dir, err := f.resolve(ctx, path)
	if err != nil {
		return tui.Draft{}, err
	}
	d, err := discoverDraft(ctx, cfg, f.u.path, f.u.b.presets, f.srv, f.files, dir, "")
	return d.Draft, err
}

// projectDraft is what discovery found for a project in a folder: the add
// form's draft, and what the core's API says besides.
type projectDraft struct {
	tui.Draft
	// rcFound is whether the folder has a .nearhostrc, and rcErr why it
	// cannot be used; nil when it can, or there is none.
	rcFound bool
	rcErr   error
	// applied are the enabled presets that ran, in order, each
	// <registry>/<name>, or <name> for a local preset.
	applied []string
}

// discoverDraft runs discovery with the enabled presets in dir, a resolved
// directory of srv's files, and returns what a new project there starts
// with: the routes, with the project's .nearhostrc applied, the presets the
// trusted registries suggest, advisories and notes. The add form and the
// core's API both call it, so they cannot drift. editing is the project
// being edited, or "": its own ports and hosts are no clash in the advice.
func discoverDraft(ctx context.Context, cfg *config.Config, cfgPath string, presets presetBackend, srv config.Server, files serverFiles, dir, editing string) (projectDraft, error) {
	sources := presets.indexes(ctx, cfg, cfgPath)
	reader := files.reader(dir)
	res, warnings, err := discoverOnce(cfg, cfgPath, reader, sources, nil)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return projectDraft{}, ctxErr
	}
	if err != nil {
		return projectDraft{}, err
	}
	name := defaultName(srv, dir)
	d := tui.Draft{
		Server: srv, Path: dir,
		Name: name, Alias: config.AliasFor(name),
		Routes: discoveredRoutes(res),
	}
	out := projectDraft{applied: res.Applied}
	// The project's .nearhostrc says what it serves. One that cannot be
	// read, or merged with what was found, is said on the routes step, and
	// the project can be added without it. The file's alias, when it has
	// one, is the main name the form proposes.
	merged, found, err := mergeNearhostrc(reader, srv, name, d.Alias, d.Routes)
	out.rcFound = found
	switch {
	case err != nil:
		d.RcError, out.rcErr = err.Error(), err
	case found:
		d.Routes, d.Nearhostrc, d.Alias = merged.Routes, merged.Nearhostrc, merged.Alias
	}
	// The alias the form proposes is served on the primary route only.
	d.Routes = config.WithoutAliasHosts(d.Routes, d.Alias)
	for _, o := range res.Suggested {
		alias, _ := config.SplitPreset(o.Name)
		reg, _ := cfg.Trusted(alias)
		d.Presets = append(d.Presets, tui.SuggestedPreset{Name: o.Name, Title: offerTitle(o), Repo: reg.Repo})
	}
	var others []config.Project
	for _, p := range cfg.Projects {
		if editing == "" || p.Name != editing {
			others = append(others, p)
		}
	}
	advisories, advisoryWarnings := discovery.Advise(res, d.Alias, config.Project{Alias: d.Alias, Routes: d.Routes}.AllHosts(), others)
	for _, a := range advisories {
		d.Advisories = append(d.Advisories, tui.Advisory{Code: a.Code, Message: printableLines(a.Message), Snippet: printableLines(a.Snippet)})
	}
	d.Notes = append(registryNotes(sources), warnings...)
	d.Notes = append(d.Notes, advisoryWarnings...)
	if len(d.Routes) == 0 && res.ComposeUnread() {
		d.Notes = append(d.Notes, "Its Compose file is read only when a preset asks for it with compose: ports.")
	}
	out.Draft = d
	return out, nil
}

// mergeNearhostrc reads the .nearhostrc that reader holds, if there is one,
// and merges it over routes, discovered for a new project called name, at
// alias, on srv: merged for that server, since docker_clients is allowed
// only on this machine. found is whether there is a file; err is why it
// cannot be used, when it cannot be read or merged.
func mergeNearhostrc(reader discovery.FileReader, srv config.Server, name, alias string, routes []config.Route) (merged config.Project, found bool, err error) {
	rc, found, err := nearhostrc.Read(reader)
	if err != nil || !found {
		return config.Project{}, found, err
	}
	base := rcBase(routes, rc)
	merged, err = nearhostrc.Merge(config.Project{Name: name, Server: srv.Name, Alias: alias, Routes: base}, rc, base)
	return merged, true, err
}

// Advise works out the advice for the project in path as it will be saved:
// discovery runs again with the enabled presets, each route found takes the
// role the form gave it, and the advice is for the alias chosen.
func (f *uiFiles) Advise(ctx context.Context, path string, routes []config.Route, alias string) ([]tui.Advisory, []string, error) {
	cfg, err := f.u.current()
	if err != nil {
		return nil, nil, err
	}
	a, err := f.advise(ctx, cfg, path, routes, alias, "")
	return a.Items, a.Notes, err
}

// advise is Advise for cfg, leaving out the project called skip when it
// looks for ports other projects use: a project already configured does not
// clash with itself.
func (f *uiFiles) advise(ctx context.Context, cfg *config.Config, path string, routes []config.Route, alias, skip string) (tui.ProjectAdvice, error) {
	dir, err := f.resolve(ctx, path)
	if err != nil {
		return tui.ProjectAdvice{}, err
	}
	res, _, err := discoverOnce(cfg, f.u.path, f.files.reader(dir), nil, nil)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return tui.ProjectAdvice{}, ctxErr
	}
	if err != nil {
		return tui.ProjectAdvice{}, err
	}
	roles := map[int]config.Role{}
	for _, r := range routes {
		roles[r.Port] = r.Role
	}
	for i := range res.Routes {
		if role, ok := roles[res.Routes[i].Port]; ok {
			res.Routes[i].Role = role
		}
	}
	var others []config.Project
	for _, p := range cfg.Projects {
		if p.Name != skip {
			others = append(others, p)
		}
	}
	advisories, notes := discovery.Advise(res, alias, config.Project{Alias: alias, Routes: routes}.AllHosts(), others)
	var out []tui.Advisory
	for _, a := range advisories {
		out = append(out, tui.Advisory{Code: a.Code, Message: printableLines(a.Message), Snippet: printableLines(a.Snippet)})
	}
	return tui.ProjectAdvice{Items: out, Notes: notes, Presets: res.Applied}, nil
}

// Close ends the files. Quitting may call it while a step runs, and the
// form again after, so only the first call closes them; the others return
// what it did.
func (f *uiFiles) Close() error {
	f.closeOnce.Do(func() { f.closeErr = f.files.close() })
	return f.closeErr
}
