package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
)

// Saving, editing and removing projects through the core's API, as the
// add and edit forms do: the checks are setup.SaveProject's, under the
// config's lock, and the core applies what it saved at once.

// ProjectSetup is the project called name as its edit form shows it.
func (o *coreOps) ProjectSetup(name string) (control.ProjectSetup, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return control.ProjectSetup{}, err
	}
	p, ok := cfg.Project(name)
	if !ok {
		return control.ProjectSetup{}, report.Errorf(report.ControlNotFound, "there is no project called %q", name)
	}
	return projectSetupOf(*p), nil
}

// projectSetupOf is p as its edit form shows it.
func projectSetupOf(p config.Project) control.ProjectSetup {
	return control.ProjectSetup{
		Name: p.Name, Server: p.Server, Path: p.Path, Alias: p.Alias, Enabled: p.Enabled,
		Routes: setup.SetupRoutes(p.Routes),
	}
}

// AddProject saves a new project, and applies it.
func (o *coreOps) AddProject(ctx context.Context, in control.ProjectBody) (control.ProjectSetup, error) {
	return o.saveProject(ctx, in, "")
}

// EditProject saves the project called name as in, which may rename it,
// and applies it. A project no longer there is control.not-found.
func (o *coreOps) EditProject(ctx context.Context, name string, in control.ProjectBody) (control.ProjectSetup, error) {
	return o.saveProject(ctx, in, name)
}

// RemoveProject removes the project called name, and applies that.
func (o *coreOps) RemoveProject(name string) error {
	return o.saveConfig(func(cfg *config.Config) error { return setup.RemoveProject(cfg, name) })
}

// errNeedsApproval stops a save under the lock when the folder's
// .nearhostrc asks for what was not approved; saveProject says what.
var errNeedsApproval = errors.New("not approved")

// saveProject saves in, as a new project when editing is "" or in place of
// the project called editing. The client's word is not taken for what the
// folder's .nearhostrc says: the core reads the file again, and every item
// that saving approves, over the project being edited, must be in
// in.Approve, or nothing is saved. The snapshot saved is the one the core
// read. A new project is enabled as in says; an edit keeps the project's
// own Enabled (see setup.SaveProject), and its server, and keeps its saved
// folder even outside home. With in.Proposal, the agent's proposal is
// accepted under the saved name once the save stands; one no longer
// waiting is a warning, and the save still stands.
func (o *coreOps) saveProject(ctx context.Context, in control.ProjectBody, editing string) (control.ProjectSetup, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return control.ProjectSetup{}, err
	}
	saved := ""
	if editing != "" {
		old, err := setup.EditedProject(cfg, editing)
		if err != nil {
			return control.ProjectSetup{}, err
		}
		if err := setup.ServerProblem(old, in.Server); err != nil {
			return control.ProjectSetup{}, err
		}
		saved = old.Path
	}
	name, alias := strings.TrimSpace(in.Name), strings.TrimSpace(in.Alias)
	p := config.Project{
		Name: name, Server: in.Server, Alias: alias, Enabled: in.Enabled,
		// The alias is served on the primary route only, as the form has it.
		Routes: config.WithoutAliasHosts(setup.ConfigRoutes(in.Routes), alias),
	}
	err = o.withFiles(ctx, cfg, in.Server, func(srv config.Server, files serverFiles) error {
		dir, err := projectFolder(ctx, srv, files, in.Path, saved)
		if err != nil {
			return err
		}
		p.Path = dir
		// A file that cannot be read or merged now has no snapshot, as in
		// the form: the routes saved are the client's, and the next read
		// that works is reviewed in full.
		def := defaultName(srv, dir)
		merged, found, err := mergeNearhostrc(files.reader(dir), srv, def, config.AliasFor(def), nil)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err == nil && found {
			p.Nearhostrc = merged.Nearhostrc
		}
		return nil
	})
	if err != nil {
		return control.ProjectSetup{}, err
	}

	// The user knows of the project they save, however it is applied.
	o.saving.add(p.Name)
	var missing []nearhostrc.Item
	var stored config.Project
	err = o.saveConfig(func(cfg *config.Config) error {
		// What needs approval is worked out against the project as it is
		// now, under the lock, not as it was when the form opened.
		var old config.Project
		if editing != "" {
			var err error
			if old, err = setup.EditedProject(cfg, editing); err != nil {
				return err
			}
		}
		if missing = setup.Unapproved(nearhostrc.NeedsApproval(old, p), in.Approve); len(missing) > 0 {
			return errNeedsApproval
		}
		if err := setup.SaveProject(cfg, p, editing); err != nil {
			return err
		}
		q, _ := cfg.Project(p.Name)
		stored = *q
		return nil
	})
	if err != nil {
		o.saving.remove(p.Name)
	}
	if errors.Is(err, errNeedsApproval) {
		lookupCtx, cancel := context.WithTimeout(ctx, lookupTimeout)
		defer cancel()
		items := setup.Approvals(lookupCtx, missing, func(ctx context.Context, host string) (string, bool) {
			return firstPublic(ctx, o.lookup, host)
		})
		return control.ProjectSetup{}, report.Errorf(report.SetupNeedsApproval, "%s", notApproved(missing)).
			Because("Saving the project serves it, which needs the user's approval, and the save did not approve it, so nothing was saved.").
			With("approvals", items)
	}
	if err != nil {
		return control.ProjectSetup{}, err
	}

	// The answer is the project as this save left it: another save may
	// have changed it since, and this one stood all the same.
	out := projectSetupOf(stored)
	if in.Proposal != "" && !o.acceptProposal(in.Proposal, name) {
		out.Warnings = append(out.Warnings, report.Warnf(report.SetupProposalEnded,
			"%s was saved, but the agent's proposal was no longer waiting, so the agent was not told.", name).
			Because("Another window may have answered it, or it expired."))
	}
	return out, nil
}

// notApproved is the title of a save refused for items not approved.
func notApproved(items []nearhostrc.Item) string {
	if len(items) == 1 {
		return fmt.Sprintf("%s needs approval.", items[0].Name())
	}
	return fmt.Sprintf("%d things the project would serve need approval.", len(items))
}
