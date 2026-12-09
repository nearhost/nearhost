package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/discovery"
	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/preset"
	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/transport"
)

// The stages of adding a project or a server. None of them asks or prints:
// `nearhost add` runs them in its order with its line questions, and the
// interface's forms run them as background steps.

// serverFiles is a handle on the files of a server, kept open while a
// project on it is being added.
type serverFiles interface {
	// resolve works out the directory p means and checks that it is one.
	resolve(p string) (string, error)
	// listDirs lists the names of the directories in dir, sorted.
	listDirs(dir string) ([]string, error)
	// reader reads the files of the project in dir.
	reader(dir string) discovery.FileReader
	// close ends the handle.
	close() error
}

// localFiles is the files of this machine.
type localFiles struct{}

func (localFiles) resolve(p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[1:])
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", p, err)
	}
	info, err := os.Stat(abs)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s on this machine: no such directory", abs)
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", abs)
	}
	return abs, nil
}

func (localFiles) listDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
			continue
		}
		// A link to a directory is one to complete into.
		if e.Type()&fs.ModeSymlink != 0 {
			if info, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && info.IsDir() {
				names = append(names, e.Name())
			}
		}
	}
	sort.Strings(names)
	return names, nil
}

func (localFiles) reader(dir string) discovery.FileReader { return discovery.DirReader{Root: dir} }

func (localFiles) close() error { return nil }

// sftpFiles is the files of a server, read over SFTP on a connection of its
// own.
type sftpFiles struct {
	client    *transport.SFTP
	end       func() error // ends the connection
	server    string
	localHome string // this machine's home, for the expanded-home rule
}

func (f *sftpFiles) resolve(p string) (string, error) {
	isDir := func(p string) bool {
		info, err := f.client.Client.Stat(p)
		return err == nil && info.IsDir()
	}
	resolved, err := projectPathOn(p, f.localHome, f.client.Client.Getwd, isDir)
	if errors.Is(err, errTildeBackslash) {
		return "", report.Errorf(report.AddRelativePath, "A project on a server needs its absolute path there, or one under ~/.").
			Because("Server %s is not a Windows server, so ~\\ does not start from its home folder.", f.server).
			Step("Add it with its path on the server:", "nearhost add /path/on/server --server "+shellQuote(f.server)).
			With("path", p)
	}
	if err == nil && !path.IsAbs(resolved) {
		// Relative to the home directory, where the SFTP server starts.
		// `nearhost add` refuses relative paths before they get here.
		var home string
		if home, err = f.client.Client.Getwd(); err == nil {
			resolved = path.Join(home, resolved)
		}
	}
	if err != nil {
		return "", fmt.Errorf("find the home directory on server %s: %w", f.server, err)
	}
	resolved = remotepath.Clean(resolved)
	if info, err := f.client.Client.Stat(resolved); err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("not a directory")
		}
		return "", fmt.Errorf("%s on server %s: %w", resolved, f.server, err)
	}
	return resolved, nil
}

func (f *sftpFiles) listDirs(dir string) ([]string, error) {
	entries, err := f.client.Client.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		isDir := e.IsDir()
		if !isDir && e.Mode()&fs.ModeSymlink != 0 {
			info, err := f.client.Client.Stat(path.Join(dir, e.Name()))
			isDir = err == nil && info.IsDir()
		}
		if isDir {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// listFolders is the folders in dir as the app's folder listing gives
// them: see visibleDirs.
func (f *sftpFiles) listFolders(dir string) ([]string, bool, error) {
	entries, err := f.client.Client.ReadDir(dir)
	if err != nil {
		return nil, false, err
	}
	list := make([]dirEntry, len(entries))
	for i, e := range entries {
		list[i] = dirEntry{name: e.Name(), dir: e.IsDir(), link: e.Mode()&fs.ModeSymlink != 0}
	}
	folders, truncated := visibleDirs(list, func(name string) bool {
		info, err := f.client.Client.Stat(path.Join(dir, name))
		return err == nil && info.IsDir()
	})
	return folders, truncated, nil
}

func (f *sftpFiles) reader(dir string) discovery.FileReader { return f.client.Reader(dir) }

func (f *sftpFiles) close() error { return errors.Join(f.client.Close(), f.end()) }

// folderLister is serverFiles that list the app's folders themselves,
// where finding out what a link leads to is a round trip each.
type folderLister interface {
	// listFolders lists the folders in dir as setup.VisibleFolders gives
	// them, and whether more were left out.
	listFolders(dir string) (folders []string, truncated bool, err error)
}

// dirEntry is one entry of a folder: its name, whether it is a directory,
// and whether it is a link, which may lead to one.
type dirEntry struct {
	name      string
	dir, link bool
}

// visibleDirs is the folders among entries as setup.VisibleFolders gives
// them: hidden ones left out, sorted, at most setup.FolderLimit, and
// whether more were left out. linkIsDir says whether a link leads to a
// folder; it is asked only of links that are not hidden, in order of name,
// until the listing is full, and past that only until one folder more is
// found, which is all truncated needs.
func visibleDirs(entries []dirEntry, linkIsDir func(name string) bool) (folders []string, truncated bool) {
	visible := make([]dirEntry, 0, len(entries))
	for _, e := range entries {
		if !strings.HasPrefix(e.name, ".") && (e.dir || e.link) {
			visible = append(visible, e)
		}
	}
	slices.SortFunc(visible, func(a, b dirEntry) int { return strings.Compare(a.name, b.name) })
	folders = []string{}
	for i, e := range visible {
		if len(folders) == setup.FolderLimit {
			// Full: a plain folder left out says so without a look up.
			rest := visible[i:]
			if slices.ContainsFunc(rest, func(e dirEntry) bool { return e.dir }) {
				return folders, true
			}
			return folders, slices.ContainsFunc(rest, func(e dirEntry) bool { return linkIsDir(e.name) })
		}
		if e.dir || linkIsDir(e.name) {
			folders = append(folders, e.name)
		}
	}
	return folders, false
}

// openFiles opens the files of srv: this machine's for the local server, a
// connection of its own for any other.
// then is what to do once access is fixed, for the error of a server that
// refuses the connection.
func openFiles(ctx context.Context, ssh sshClient, srv config.Server, then string) (serverFiles, error) {
	if srv.Name == config.LocalServer {
		return localFiles{}, nil
	}
	return ssh.openServer(ctx, srv, then)
}

// defaultName is the name a project in dir gets unless one is given. A
// directory's name can hold escape sequences, and the project's name is
// printed and saved, so it is made printable; one with nothing printable in
// it gives "", which setup.ProjectNameProblem refuses.
func defaultName(srv config.Server, dir string) string {
	if srv.Name == config.LocalServer {
		return printable(filepath.Base(dir))
	}
	return printable(path.Base(dir))
}

// discoverOnce runs discovery with the enabled presets, offering the presets
// of the trusted registries in sources that are neither enabled nor in
// passed. It returns the result and the warnings of loading the presets and
// of discovery.
func discoverOnce(cfg *config.Config, cfgPath string, reader discovery.FileReader, sources []source, passed map[string]bool) (*discovery.Result, []string, error) {
	// Every registry's presets are offered, so two registries that offer
	// the same name are both offered.
	var offers []discovery.Offer
	for _, s := range sources {
		if s.idx == nil {
			continue
		}
		for _, e := range s.idx.Presets {
			name := s.reg.Alias + "/" + e.Name
			_, enabled := cfg.Preset(name)
			if !enabled && !passed[name] && e.PresetSchema <= preset.SchemaVersion {
				offers = append(offers, discovery.Offer{Name: name, Title: e.Title, Detect: e.Detect})
			}
		}
	}
	presets, found := loadEnabled(cfg, cfgPath)
	res, err := discovery.Discover(reader, discovery.Options{Presets: presets, Offers: offers})
	if err != nil {
		return nil, nil, err
	}
	return res, append(found, res.Warnings...), nil
}

// registryNotes says which trusted registries could not be read.
func registryNotes(sources []source) []string {
	var notes []string
	for _, s := range sources {
		if s.err != nil {
			notes = append(notes, registryProblem(s.reg, s.err)+".")
		}
	}
	return notes
}

// discoveredRoutes is the routes of a discovery result as they are saved,
// with labels made printable.
func discoveredRoutes(res *discovery.Result) []config.Route {
	routes := res.ConfigRoutes()
	// Labels come from presets and the project's own files, and are both
	// printed and saved.
	for i := range routes {
		routes[i].Label = printable(routes[i].Label)
	}
	return routes
}

// rcBase is routes as they go into a merge with f: without their hosts when
// f lists routes, whose hosts win over inferred ones, and as they are when
// it lists none and leaves the routes alone.
func rcBase(routes []config.Route, f *nearhostrc.File) []config.Route {
	if len(f.Routes) == 0 {
		return routes
	}
	return withoutHosts(routes)
}

// withoutHosts is a copy of routes with every Hosts nil. A .nearhostrc is
// merged over routes stripped this way, so that hosts inferred from presets
// and project files do not ride along on the ports the file lists.
func withoutHosts(routes []config.Route) []config.Route {
	out := make([]config.Route, len(routes))
	for i, r := range routes {
		r.Hosts = nil
		out[i] = r
	}
	return out
}

// withoutTakenHosts is a copy of p's routes without the inferred hosts that
// another enabled project of cfg serves, as HostClash finds them, and a note
// for each host left out. Two checkouts of one app infer the same host from
// the same settings, and the second can still be added without it. inferred
// holds the hosts discovery gave, lower-cased; a host typed or from the
// .nearhostrc is not in it, so a clash there stays an error on save. A route
// other than the primary left without hosts is ignored.
func withoutTakenHosts(cfg *config.Config, p config.Project, inferred map[string]bool) ([]config.Route, []*report.Message) {
	var notes []*report.Message
	out := make([]config.Route, len(p.Routes))
	primary := true
	for i, r := range p.Routes {
		out[i] = r
		if r.Role != config.RoleWeb {
			continue
		}
		isPrimary := primary
		primary = false
		var kept []string
		for _, h := range r.Hosts {
			if !inferred[strings.ToLower(h)] {
				kept = append(kept, h)
				continue
			}
			if other, otherHost, ok := cfg.ClaimedBy(p.Name, h); ok {
				switch {
				case strings.EqualFold(h, otherHost):
					notes = append(notes, report.Notef(report.AddHostTaken, "Not serving %s: project %q already serves it.", h, other))
				case hostname.IsPattern(h):
					notes = append(notes, report.Notef(report.AddHostTaken, "Not serving %s: it covers %s, which project %q serves.", h, otherHost, other))
				default:
					notes = append(notes, report.Notef(report.AddHostTaken, "Not serving %s: it falls under %s, which project %q serves.", h, otherHost, other))
				}
				continue
			}
			kept = append(kept, h)
		}
		if len(kept) == len(r.Hosts) {
			continue
		}
		out[i].Hosts = kept
		if len(kept) == 0 && !isPrimary {
			out[i].Role = config.RoleIgnore
		}
	}
	return out, notes
}

// saveProject adds project to the config at cfgPath, under the config's
// lock. Nothing is saved when the project cannot be added.
func saveProject(cfgPath string, project config.Project) error {
	return config.Update(cfgPath, func(cfg *config.Config) error { return setup.AddProject(cfg, project) })
}

// addServer adds srv to the config at cfgPath, under the config's lock.
func addServer(cfgPath string, srv config.Server) error {
	return config.Update(cfgPath, func(cfg *config.Config) error { return setup.AddServer(cfg, srv) })
}

// registryAnswer is an answer to whether to trust the official registry.
type registryAnswer int

const (
	registryYes registryAnswer = iota
	registryNo
	registryNever // don't ask again
)

// configEdit saves a change to the config: fn runs on the file as it is
// now, under the config's lock, and nothing is saved when it fails.
type configEdit func(fn func(cfg *config.Config) error) error

// updateAt is the configEdit of the config file at path that the commands
// and the interface's forms save with: config.Update.
func updateAt(path string) configEdit {
	return func(fn func(cfg *config.Config) error) error { return config.Update(path, fn) }
}

// answerRegistry does what an answer to the registry question says: trust
// the official registry, saying so on out; nothing; or never ask again. The
// config at cfgPath is saved with edit. It returns a note when the registry
// could not be trusted, and an error only when "don't ask again" could not
// be saved.
func answerRegistry(ctx context.Context, out io.Writer, b presetBackend, cfg *config.Config, cfgPath string, edit configEdit, answer registryAnswer) (string, error) {
	switch answer {
	case registryYes:
		if _, err := b.trust(ctx, out, cfg, cfgPath, edit, officialRepo, ""); err != nil {
			var unread *unreadableRegistryError
			if errors.As(err, &unread) {
				return unread.problem + ", so it was not trusted.", nil
			}
			return strings.TrimRight(err.Error(), ".") + ".", nil
		}
	case registryNever:
		off := false
		cfg.RegistryPrompt = &off
		return "", edit(func(cfg *config.Config) error {
			cfg.RegistryPrompt = &off
			return nil
		})
	}
	return "", nil
}

// enableOffered enables a preset a registry suggested and saves the config
// with edit. On an error it returns the note to show; a preset that cannot
// be enabled must not stop the add.
func enableOffered(ctx context.Context, b presetBackend, cfg *config.Config, cfgPath string, edit configEdit, name string) string {
	_, _, err := b.enable(ctx, cfg, cfgPath, name, false)
	if err == nil {
		err = savePresets(edit, cfg, name)
	}
	if err != nil {
		return fmt.Sprintf("the %s preset was not enabled: %v", name, err)
	}
	return ""
}
