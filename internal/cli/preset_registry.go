package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

// officialRepo is the registry `add` offers to trust while none is. It is
// only text and an argument to presetBackend.trust: nothing else treats it
// differently from any other registry.
const officialRepo = "nearhost/presets"

// noRegistriesHint is shown where registry presets would be while no
// registry is trusted. It is local text: nothing is sent anywhere.
const noRegistriesHint = "No preset registries are trusted. To use the official presets: nearhost preset registry add nearhost/presets"

func newPresetRegistryCmd(b presetBackend) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "registry",
		Short: "Manage the preset registries you trust",
		Long: "A preset registry is a public GitHub repository of presets. No registry is\n" +
			"trusted until you add it, and until then nearhost asks no registry for\n" +
			"anything. Presets from a registry are named <registry>/<name>.",

		RunE: groupRun,
	}
	cmd.AddCommand(newRegistryAddCmd(b), newRegistryListCmd(b), newRegistryRemoveCmd())
	return cmd
}

func newRegistryAddCmd(b presetBackend) *cobra.Command {
	var as string
	cmd := &cobra.Command{
		Use:   "add <owner/repo>",
		Short: "Trust the preset registry in a public GitHub repository",
		Long: "Fetches the repository's index once and, if it is valid, saves the registry.\n" +
			"Its presets are then named <alias>/<name>. The alias is the repository's\n" +
			"owner in lower case unless --as gives another.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cfgPath, err := loadConfig(cmd)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			reg, err := b.trust(cmd.Context(), out, cfg, cfgPath, updateAt(cfgPath), args[0], as)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(out, "Enable one with `nearhost preset enable %s/<name>`; `nearhost preset list` shows them.\n", reg.Alias)
			return err
		},
	}
	cmd.Flags().StringVar(&as, "as", "", "the alias its presets are named under (default: the owner in lower case)")
	return cmd
}

// unreadableRegistryError is a registry whose index could not be fetched or
// checked. Problem is the bare description, for callers that word the
// consequence themselves.
// It reads as its preset.registry-not-trusted message, which Unwrap gives.
type unreadableRegistryError struct {
	problem string
	m       *report.Message
}

// unreadableRegistry is the error of the registry reg, whose index could
// not be fetched or checked with err.
func unreadableRegistry(reg config.Registry, err error) *unreadableRegistryError {
	problem := registryProblem(reg, err)
	m := report.Errorf(report.PresetRegistryNotTrusted, "Registry %s (%s) was not trusted, so nothing was saved.", reg.Alias, reg.Repo).
		Because("%s.", upperFirst(problem)).With("repo", reg.Repo).Wrap(err)
	return &unreadableRegistryError{problem: problem, m: m}
}

func (e *unreadableRegistryError) Error() string { return e.m.Error() }
func (e *unreadableRegistryError) Unwrap() error { return e.m }

// trust is `registry add`: it fetches and checks the index of the registry
// in repo and, if it is valid, saves the registry in the config under alias,
// or under the owner in lower case when alias is empty, and says what was
// trusted. On an error nothing is saved.
func (b presetBackend) trust(ctx context.Context, out io.Writer, cfg *config.Config, cfgPath string, edit configEdit, repo, alias string) (config.Registry, error) {
	reg, err := newRegistry(cfg, repo, alias)
	if err != nil {
		return config.Registry{}, err
	}
	idx, err := b.client(cfgPath, reg).Refresh(ctx)
	if err != nil {
		return config.Registry{}, unreadableRegistry(reg, err)
	}
	// The fetch took a while, so the registry is checked again against the
	// file as it is now.
	err = edit(func(cfg *config.Config) error {
		if _, err := newRegistry(cfg, reg.Repo, reg.Alias); err != nil {
			return err
		}
		cfg.Registries = append(cfg.Registries, reg)
		return nil
	})
	if err != nil {
		return config.Registry{}, err
	}
	cfg.Registries = append(cfg.Registries, reg)
	_, err = fmt.Fprintf(out, "Trusted registry %s (%s). Its index at %s offers %s.\n",
		reg.Alias, reg.Repo, shortRef(idx.Ref), plural(len(idx.Presets), "preset"))
	return reg, err
}

// newRegistry checks a repo and alias given to `registry add` and returns the
// registry they make. Nothing is fetched.
func newRegistry(cfg *config.Config, repo, alias string) (config.Registry, error) {
	fail := func(format string, a ...any) (config.Registry, error) {
		return config.Registry{}, fmt.Errorf(format, a...)
	}
	if !config.ValidRepo(repo) {
		return fail("%q is not a GitHub repository; write it as owner/name", repo)
	}
	if alias == "" {
		owner, _, _ := strings.Cut(repo, "/")
		alias = strings.ToLower(owner)
		if !config.ValidAlias(alias) {
			return fail("the owner %q does not make an alias, which is lowercase letters and digits with single hyphens between words; pass one with --as", owner)
		}
	} else if !config.ValidAlias(alias) {
		return fail("alias %q must be lowercase letters and digits, with single hyphens between words", alias)
	}
	for _, r := range cfg.Registries {
		switch {
		case strings.EqualFold(r.Repo, repo):
			return fail("%s is already trusted as %q", r.Repo, r.Alias)
		case r.Alias == alias:
			return fail("a registry is already trusted as %q (%s); pass another alias with --as", alias, r.Repo)
		}
	}
	return config.Registry{Alias: alias, Repo: repo}, nil
}

func newRegistryListCmd(b presetBackend) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the trusted preset registries and their cached indexes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cfgPath, err := loadConfig(cmd)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(cfg.Registries) == 0 {
				_, err := fmt.Fprintln(out, noRegistriesHint)
				return err
			}
			tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "ALIAS\tREPO\tINDEX")
			for _, reg := range cfg.Registries {
				index := "not fetched"
				if idx, age, err := b.client(cfgPath, reg).Cached(); err == nil {
					index = fmt.Sprintf("%s, fetched %s", shortRef(idx.Ref), ago(age))
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\n", reg.Alias, reg.Repo, index)
			}
			return tw.Flush()
		},
	}
}

func newRegistryRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <alias>",
		Short: "Stop trusting a preset registry; presets installed from it are kept",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			alias := args[0]
			_, cfgPath, err := loadConfig(cmd)
			if err != nil {
				return err
			}
			var reg config.Registry
			err = config.Update(cfgPath, func(cfg *config.Config) error {
				// Only an alias the config holds, and so a valid one,
				// reaches a path below.
				var ok bool
				if reg, ok = cfg.Trusted(alias); !ok {
					return report.Errorf(report.PresetRegistryUnknown, "No registry is trusted as %q.", alias).
						Step("See the registries that are:", "nearhost preset list")
				}
				var enabled []string
				for _, p := range cfg.Presets {
					if a, _ := config.SplitPreset(p.Name); a == alias {
						enabled = append(enabled, p.Name)
					}
				}
				if len(enabled) > 0 {
					m := report.Errorf(report.PresetRegistryInUse, "Presets from registry %s are enabled: %s.", alias, strings.Join(enabled, ", "))
					for i, name := range enabled {
						text := ""
						if i == 0 {
							text = "Disable them first:"
						}
						m.Step(text, "nearhost preset disable "+name)
					}
					return m
				}
				cfg.Registries = slices.DeleteFunc(cfg.Registries, func(r config.Registry) bool { return r.Alias == alias })
				return nil
			})
			if err != nil {
				return err
			}
			if err := os.RemoveAll(registryDir(cfgPath, alias)); err != nil {
				return err
			}
			msg := fmt.Sprintf("Removed registry %s (%s).", alias, reg.Repo)
			if dir := filepath.Join(presetsDir(cfgPath), alias); exists(dir) {
				msg += fmt.Sprintf(" The presets installed from it are kept in %s.", dir)
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), msg)
			return err
		},
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ago says how long ago something happened, in the largest whole unit.
func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute") + " ago"
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour") + " ago"
	}
	return plural(int(d/(24*time.Hour)), "day") + " ago"
}
