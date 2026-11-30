package setup

import (
	"errors"
	"testing"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

func TestNameAndAliasProblems(t *testing.T) {
	// Hostnames ignore case, so an alias typed in capitals by hand still
	// takes the lower-case one.
	cfg := &config.Config{Projects: []config.Project{{Name: "blog", Alias: "BLOG.test"}}}
	for _, name := range []string{"", ".", "~", "a/b", `a\b`} {
		if err := ProjectNameProblem(cfg, name); !errors.Is(err, ErrBadProjectName) {
			t.Errorf("ProjectNameProblem(%q) = %v", name, err)
		}
	}
	var taken *ProjectNameTakenError
	if err := ProjectNameProblem(cfg, "blog"); !errors.As(err, &taken) || taken.Other.Name != "blog" {
		t.Errorf("ProjectNameProblem(blog) = %v", err)
	}
	if err := ProjectNameProblem(cfg, "shop"); err != nil {
		t.Errorf("ProjectNameProblem(shop) = %v", err)
	}
	var aliasTaken *AliasTakenError
	if err := AliasProblem(cfg, "blog.test"); !errors.As(err, &aliasTaken) || aliasTaken.Other.Name != "blog" {
		t.Errorf("AliasProblem(blog.test) = %v", err)
	}
	if err := AliasProblem(cfg, "bad alias"); err == nil {
		t.Error("an alias with a space was accepted")
	}
	if err := AliasProblem(cfg, "shop.test"); err != nil {
		t.Errorf("AliasProblem(shop.test) = %v", err)
	}
}

func TestCheckNames(t *testing.T) {
	cfg := &config.Config{Projects: []config.Project{
		{Name: "blog", Server: "mini", Alias: "blog.test"},
		{Name: "shop", Server: config.LocalServer, Alias: "shop.test"},
	}}
	got, err := CheckNames(cfg, "blog", "shop.test", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name == nil || got.Name.Code != report.SetupNameTaken || got.Name.Title != `a project called "blog" already exists, on mini` {
		t.Errorf("a taken name: %+v", got.Name)
	}
	if got.Alias == nil || got.Alias.Code != report.SetupNameTaken {
		t.Errorf("a taken alias: %+v", got.Alias)
	}
	got, _ = CheckNames(cfg, "a/b", "bad alias", "")
	if got.Name == nil || got.Name.Code != report.SetupInvalid || got.Alias == nil || got.Alias.Code != report.SetupInvalid {
		t.Errorf("a bad name and alias: %+v %+v", got.Name, got.Alias)
	}
	// The project being edited may keep its own name and alias.
	got, _ = CheckNames(cfg, "blog", "BLOG.test", "blog")
	if got.Name != nil || got.Alias != nil {
		t.Errorf("editing blog, its own names: %+v %+v", got.Name, got.Alias)
	}
	// But not take another's.
	got, _ = CheckNames(cfg, "shop", "shop.test", "blog")
	if got.Name == nil || got.Alias == nil {
		t.Errorf("editing blog, shop's names: %+v %+v", got.Name, got.Alias)
	}
	// Blanks around them are not part of them, as the form trims them.
	got, _ = CheckNames(cfg, " new ", " new.test ", "")
	if got.Name != nil || got.Alias != nil {
		t.Errorf("a free name with blanks: %+v %+v", got.Name, got.Alias)
	}
	// A project to edit that is not there is not found, as Detect says.
	if _, err := CheckNames(cfg, "x", "x.test", "gone"); codeOf(err) != report.ControlNotFound {
		t.Errorf("editing a project not there: %v", err)
	}
}
