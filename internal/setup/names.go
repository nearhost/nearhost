package setup

import (
	"errors"
	"fmt"
	"strings"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/report"
)

// ProjectNameTakenError is a project name another project has.
type ProjectNameTakenError struct{ Other config.Project }

func (e *ProjectNameTakenError) Error() string {
	return fmt.Sprintf("a project called %q already exists", e.Other.Name)
}

// AliasTakenError is an alias another project has.
type AliasTakenError struct {
	Alias string
	Other config.Project
}

func (e *AliasTakenError) Error() string {
	return fmt.Sprintf("alias %s is already used by project %q", e.Alias, e.Other.Name)
}

// ErrBadProjectName is a name no project can have.
var ErrBadProjectName = errors.New("a project name cannot be empty, ., ~ or contain a slash")

// ProjectNameProblem says why cfg cannot take a project called name, or
// returns nil.
func ProjectNameProblem(cfg *config.Config, name string) error {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == "~" {
		return ErrBadProjectName
	}
	if other, ok := cfg.Project(name); ok {
		return &ProjectNameTakenError{Other: *other}
	}
	return nil
}

// AliasProblem says why cfg cannot take a project at alias, or returns nil.
// alias is as it will be saved, without blanks around it.
func AliasProblem(cfg *config.Config, alias string) error {
	if err := config.ValidProjectAlias(alias); err != nil {
		return err
	}
	for _, other := range cfg.Projects {
		if strings.EqualFold(other.Alias, alias) {
			return &AliasTakenError{Alias: alias, Other: other}
		}
	}
	return nil
}

// FormNameProblem is ProjectNameProblem in the words of the add form.
func FormNameProblem(cfg *config.Config, name string) error {
	var taken *ProjectNameTakenError
	switch err := ProjectNameProblem(cfg, name); {
	case errors.As(err, &taken):
		return fmt.Errorf("a project called %q already exists, on %s", name, taken.Other.Server)
	default:
		return err
	}
}

// CheckNames says what is wrong with a project's name and alias, in the
// words of the add form, as setup.name-taken or setup.invalid. editing is
// the project being edited, or "": it keeps its own name and alias. Blanks
// around either are not part of it. A project being edited that cfg does
// not have is control.not-found.
func CheckNames(cfg *config.Config, name, alias, editing string) (control.NamesResult, error) {
	name, alias = strings.TrimSpace(name), strings.TrimSpace(alias)
	var edit config.Project
	if editing != "" {
		p, ok := cfg.Project(editing)
		if !ok {
			return control.NamesResult{}, report.Errorf(report.ControlNotFound, "there is no project called %q", editing)
		}
		edit = *p
	}
	var out control.NamesResult
	if edit.Name == "" || name != edit.Name {
		if err := FormNameProblem(cfg, name); err != nil {
			out.Name = namesProblem(err, !errors.Is(err, ErrBadProjectName))
		}
	}
	if edit.Name == "" || !strings.EqualFold(alias, edit.Alias) {
		if err := AliasProblem(cfg, alias); err != nil {
			var taken *AliasTakenError
			out.Alias = namesProblem(err, errors.As(err, &taken))
		}
	}
	return out, nil
}

// namesProblem is err as a problem: setup.name-taken when another project
// has the name, setup.invalid otherwise.
func namesProblem(err error, taken bool) *report.Message {
	if taken {
		return report.Errorf(report.SetupNameTaken, "%s", err).Wrap(err)
	}
	return report.Errorf(report.SetupInvalid, "%s", err).Wrap(err)
}
