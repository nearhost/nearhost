package setup

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
)

// Saving and removing projects, the one way `nearhost add`, the interface's
// forms and the core's API all do it, so they cannot drift. Each runs on the
// config under its lock (config.Update), so two saves made at once are
// applied one after the other, each to the file as the other left it.

// LoopbackClashError is a loopback port another enabled project forwards.
// Its text is the one `nearhost add` prints.
type LoopbackClashError struct {
	Port  int
	Other string
}

func (e *LoopbackClashError) Error() string {
	return fmt.Sprintf("loopback port %d is already forwarded for project %q, and only one project can bind it; nothing was saved. Give this project its own port (see the advisory above) or add it with --disabled", e.Port, e.Other)
}

// LoopbackClash refuses an enabled project that forwards a loopback port an
// enabled project of cfg already forwards: only one of them could bind it.
func LoopbackClash(cfg *config.Config, p config.Project) error {
	if !p.Enabled {
		return nil
	}
	for _, r := range p.Routes {
		if r.Role != config.RoleLoopback {
			continue
		}
		for _, other := range cfg.Projects {
			if !other.Enabled {
				continue
			}
			for _, o := range other.Routes {
				if o.Role == config.RoleLoopback && o.Port == r.Port {
					return &LoopbackClashError{Port: r.Port, Other: other.Name}
				}
			}
		}
	}
	return nil
}

// HostClash refuses p, as it is in cfg, when it is enabled and serves a host
// another enabled project serves, other than a pair before, the projects
// before the change, already had. A disabled project serves nothing, as
// `nearhost add` has it.
func HostClash(cfg *config.Config, p config.Project, before ...config.Project) error {
	if hc, clash := cfg.HostConflictSince(before, p); clash && p.Enabled {
		return hc
	}
	return nil
}

// AddProject adds p to cfg, or says why it cannot be added, in the words of
// `nearhost add`: a loopback port or a host another enabled project has, or
// what the config does not take. Names are not checked here.
func AddProject(cfg *config.Config, p config.Project) error {
	if err := LoopbackClash(cfg, p); err != nil {
		return err
	}
	// A disabled project serves nothing, so it cannot take a host from
	// another one; enabling it checks again.
	if err := HostClash(cfg, p); err != nil {
		return err
	}
	cfg.Projects = append(cfg.Projects, p)
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("%w; nothing was saved", err)
	}
	return nil
}

// EditedProject is the project called name in cfg, or control.not-found
// when it has gone from the config, as another window may have removed or
// renamed it.
func EditedProject(cfg *config.Config, name string) (config.Project, error) {
	p, ok := cfg.Project(name)
	if !ok {
		return config.Project{}, noLongerConfigured(name)
	}
	return *p, nil
}

// SaveProject saves p in cfg: a new project when editing is "", or in place
// of the project called editing, which p may rename. Its name and alias must
// be free, but for the project's own; an enabled project must not forward a
// loopback port or serve a host another enabled project has. A new project
// is saved enabled or not as p says; an edit keeps the project's Enabled as
// it is in cfg, since starting and stopping it are what change that, and a
// form open meanwhile must not undo them. An edit keeps the project on its
// server: it cannot move to another. A project being edited that is no
// longer in cfg is control.not-found, and is not added again. Each refusal
// is a problem with its code, in the words of the add form:
// setup.name-taken, setup.invalid, setup.port-clash or setup.host-clash.
func SaveProject(cfg *config.Config, p config.Project, editing string) error {
	var old config.Project
	at := -1
	if editing != "" {
		var err error
		if old, err = EditedProject(cfg, editing); err != nil {
			return err
		}
		at = slices.IndexFunc(cfg.Projects, func(q config.Project) bool { return q.Name == editing })
		if err := ServerProblem(old, p.Server); err != nil {
			return err
		}
		p.Enabled = old.Enabled
	}
	var nameErr, aliasErr error
	if at < 0 || p.Name != old.Name {
		if err := FormNameProblem(cfg, p.Name); err != nil {
			nameErr = namesProblem(err, !errors.Is(err, ErrBadProjectName))
		}
	}
	if at < 0 || !strings.EqualFold(p.Alias, old.Alias) {
		if err := AliasProblem(cfg, p.Alias); err != nil {
			var taken *AliasTakenError
			aliasErr = namesProblem(err, errors.As(err, &taken))
		}
	}
	if err := errors.Join(nameErr, aliasErr); err != nil {
		return err
	}
	if at < 0 {
		return saveProblem(AddProject(cfg, p))
	}
	before := slices.Clone(cfg.Projects)
	others := slices.Delete(slices.Clone(cfg.Projects), at, at+1)
	if err := LoopbackClash(&config.Config{Projects: others}, p); err != nil {
		return saveProblem(err)
	}
	cfg.Projects[at] = p
	if err := HostClash(cfg, p, before...); err != nil {
		return saveProblem(err)
	}
	if err := cfg.Validate(); err != nil {
		return invalid(fmt.Errorf("%w; nothing was saved", err))
	}
	return nil
}

// ServerProblem refuses an edit of old that moves it to server: a project
// stays on its server, as the edit form has it.
func ServerProblem(old config.Project, server string) error {
	if server != old.Server {
		return report.Errorf(report.SetupInvalid, "a project can't move to another server; remove it and add it there")
	}
	return nil
}

// saveProblem is err, a refusal of AddProject or the checks it makes, as a
// problem with its code, in the words of the add form.
func saveProblem(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := report.As(err); ok {
		return err
	}
	var loop *LoopbackClashError
	if errors.As(err, &loop) {
		return report.Errorf(report.SetupPortClash, "loopback port %d is already forwarded for project %q, and only one project can bind it; set this route to ignore, or give the project another port", loop.Port, loop.Other).Wrap(err)
	}
	var hc config.HostConflict
	if errors.As(err, &hc) {
		return report.Errorf(report.SetupHostClash, "%s", err).Wrap(err)
	}
	return invalid(err)
}

// RemoveProject removes the project called name from cfg; one no longer
// there is control.not-found.
func RemoveProject(cfg *config.Config, name string) error {
	at := slices.IndexFunc(cfg.Projects, func(p config.Project) bool { return p.Name == name })
	if at < 0 {
		return noLongerConfigured(name)
	}
	cfg.Projects = slices.Delete(cfg.Projects, at, at+1)
	return nil
}

// Unapproved is the items whose ApprovalKey approve does not hold, in their
// order.
func Unapproved(items []nearhostrc.Item, approve []string) []nearhostrc.Item {
	var out []nearhostrc.Item
	for _, it := range items {
		if !slices.Contains(approve, ApprovalKey(it)) {
			out = append(out, it)
		}
	}
	return out
}

// ConfigRoutes is routes from the project form as the config holds them: a
// route without hosts has none, not an empty list.
func ConfigRoutes(routes []control.SetupRoute) []config.Route {
	out := make([]config.Route, 0, len(routes))
	for _, r := range routes {
		c := config.Route{Port: r.Port, Role: r.Role, Label: r.Label}
		if len(r.Hosts) > 0 {
			c.Hosts = append([]string(nil), r.Hosts...)
		}
		out = append(out, c)
	}
	return out
}
