package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/herdrmod"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/update"
)

// herdrBackend is what the herdr commands use of the system, swapped in
// tests.
type herdrBackend struct {
	getenv func(string) string
	// home is the user's home folder.
	home string
	// executable is the path of this nearhost, which the panel runs.
	executable func() (string, error)
	// statePath is herdr.json, which records the Herdr home the panel was
	// installed in.
	statePath func() (string, error)
	lookPath  func(string) (string, error)
	// check runs herdr-app check on dir and returns what it printed.
	check func(dir string) (string, error)
	// tmp is the temp folder that marks a recorded program as temporary;
	// "" means the system's, less a root or home-wide one.
	tmp string
	// goos is the system whose rules judge the recorded path; "" means this one.
	goos  string
	panel herdrmod.Panel
}

// systemHerdr is the production backend.
func systemHerdr() herdrBackend {
	home, _ := os.UserHomeDir()
	return herdrBackend{
		getenv:     os.Getenv,
		home:       home,
		executable: systemExecutable,
		statePath:  config.HerdrPath,
		lookPath:   exec.LookPath,
		check: func(dir string) (string, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, "herdr-app", "check", dir).CombinedOutput()
			return string(out), err
		},
		panel: herdrmod.Embedded(),
	}
}

// systemExecutable is the path of this nearhost for the panel to run, or ""
// when there's none worth recording.
func systemExecutable() (string, error) {
	home, _ := os.UserHomeDir()
	return stableExecutable(os.Executable, runtime.GOOS, os.Getenv, exec.LookPath, usableTemp(runtime.GOOS, os.TempDir(), home))
}

// stableExecutable is the nearhost that runs after an upgrade, given exe,
// which returns the running binary's path. The path is not resolved: a
// Homebrew or pnpm link is the stable name, and what it leads to is in a
// folder named for the version. Where exe is that versioned path already
// (Linux reports the resolved one), it is mapped as an update's check maps
// it: Caskroom to <prefix>/bin/nearhost, pnpm's store to the shim on PATH.
// It falls back to exe when the mapping can't tell.
//
// It returns "" for a path the panel shouldn't run, so the panel runs
// nearhost from PATH: a temporary copy (npx's or bunx's cache, a go run
// build, anything under tmp, the system's temp folder) that a cache clean
// can delete or, worse, leave behind at an old version; and on Windows
// anything but an .exe (pnpm's shim is a .cmd), which Herdr's exec may not
// start without a shell.
func stableExecutable(exe func() (string, error), goos string, getenv func(string) string, lookPath func(string) (string, error), tmp string) (string, error) {
	path, err := exe()
	if err != nil {
		return "", err
	}
	m := update.DetectOn(goos, path, getenv)
	if m.Kind == update.Ephemeral || transient(goos, path, tmp) {
		return "", nil
	}
	if next := nextPath(lookPath, m, path); next != "" {
		path = next
	}
	if goos == "windows" && !strings.EqualFold(winExt(path), ".exe") {
		return "", nil
	}
	return path, nil
}

// transient reports whether path, a binary on goos, is a copy that won't
// last: in npx's cache, in a go run build folder, or under tmp, the system's
// temp folder.
func transient(goos, path, tmp string) bool {
	p, under := path, slashed(goos, tmp)
	if goos == "windows" {
		p = strings.ToLower(strings.ReplaceAll(path, `\`, "/"))
	}
	if strings.Contains(p, "/_npx/") || strings.Contains(p, "/go-build") {
		return true
	}
	return under != "" && strings.HasPrefix(p, under+"/")
}

// slashed is p with trailing slashes dropped. On Windows it is also lowercased
// and its backslashes become slashes, so paths compare the way Windows does.
func slashed(goos, p string) string {
	if goos == "windows" {
		p = strings.ToLower(strings.ReplaceAll(p, `\`, "/"))
	}
	return strings.TrimRight(p, "/")
}

// usableTemp is tmp, the system's temp folder, or "" when "under tmp" can't
// tell a temporary copy from a real one: tmp is a filesystem root (/, C:\ or
// the root of a \\server\share), or it is home or holds home, as when TMPDIR
// is set to the home folder.
func usableTemp(goos, tmp, home string) string {
	t := slashed(goos, tmp)
	if t == "" {
		return ""
	}
	if goos == "windows" {
		if len(t) == 2 && t[1] == ':' {
			return ""
		}
		if rest, ok := strings.CutPrefix(t, "//"); ok && strings.Count(rest, "/") <= 1 {
			return ""
		}
	}
	if h := slashed(goos, home); h != "" && (h == t || strings.HasPrefix(h, t+"/")) {
		return ""
	}
	return tmp
}

// winExt is path's extension by Windows rules, which also split at "/".
func winExt(path string) string {
	base := path[strings.LastIndexAny(path, `\/`)+1:]
	if i := strings.LastIndex(base, "."); i >= 0 {
		return base[i:]
	}
	return ""
}

// herdrPanelURL is the README section on adding the panel to a layout.
const herdrPanelURL = "https://github.com/nearhost/herdr#show-it"

func newHerdrCmd(b herdrBackend) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "herdr",
		Short: "Show Nearhost in the Herdr desktop app",
		Long: "Install or remove Nearhost's panel for Herdr (https://herdr.dev): the\n" +
			"servers, projects, documents and log of the Nearhost running here, in a\n" +
			"Herdr sidebar. The panel comes with this copy of nearhost, and Nearhost\n" +
			"brings an installed panel up to date when it starts after an update.",
		RunE: groupRun,
	}
	var force bool
	install := &cobra.Command{
		Use:   "install",
		Short: "Install the Herdr panel, or bring it up to date",
		Long: "Write the panel into Herdr's mods folder: $HERDR_APP_HOME/mods/nearhost, or\n" +
			"~/.config/herdr-app/mods/nearhost. A panel linked in from a clone is left\n" +
			"alone; one changed by hand, or that Nearhost didn't install, is replaced only\n" +
			"with --force.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runHerdrInstall(cmd, b, force) },
	}
	install.Flags().BoolVar(&force, "force", false, "replace a panel that was changed by hand or that Nearhost didn't install")
	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the Herdr panel",
		Long: "Remove the panel from Herdr's mods folder. A panel linked in from a clone is\n" +
			"left alone; one changed by hand, or that Nearhost didn't install, is removed\n" +
			"only with --force.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runHerdrUninstall(cmd, b, force) },
	}
	uninstall.Flags().BoolVar(&force, "force", false, "remove a panel that was changed by hand or that Nearhost didn't install")
	status := &cobra.Command{
		Use:   "status",
		Short: "Say whether the Herdr panel is installed and up to date",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return runHerdrStatus(cmd, b) },
	}
	cmd.AddCommand(install, uninstall, status)
	return cmd
}

// herdrState is herdr.json.
type herdrState struct {
	Home string `json:"home"`
}

// recordedHome returns the Herdr home herdr.json records, or "" when there
// is none.
func (b herdrBackend) recordedHome() string {
	path, err := b.statePath()
	if err != nil {
		return ""
	}
	return herdrmod.RecordedHome(path)
}

// herdrHome is the Herdr home to work in: the one the panel was installed
// in, else the one Herdr uses here.
func (b herdrBackend) herdrHome() string {
	if h := b.recordedHome(); h != "" {
		return h
	}
	return herdrmod.Home(b.getenv, b.home)
}

func (b herdrBackend) record(home string) error {
	path, err := b.statePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.Marshal(herdrState{Home: home})
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func runHerdrInstall(cmd *cobra.Command, b herdrBackend, force bool) error {
	// Install where Herdr is now, which an install with HERDR_APP_HOME set
	// moves, rather than where it was recorded.
	home := herdrmod.Home(b.getenv, b.home)
	st, err := herdrmod.Install(home, b.panel, force)
	if m, ok := report.As(err); ok && m.Code == report.HerdrLinked {
		sinkOf(cmd).Report(m)
		return nil
	}
	if err != nil {
		return err
	}
	if err := b.record(home); err != nil {
		return report.Errorf(report.HerdrWriteFailed, "Nearhost couldn't record where it installed the Herdr panel.").
			Because("Without the record, Nearhost started at login can't keep the panel up to date.").
			Quote(err.Error()).
			Wrap(err)
	}
	if err := b.recordExecutable(home); err != nil {
		return report.Errorf(report.HerdrWriteFailed, "Nearhost couldn't record where it is for the Herdr panel.").
			Because("Without it the panel can't find nearhost when it isn't on Herdr's PATH.").
			Quote(err.Error()).
			Wrap(err)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Installed the Herdr panel %s in %s.\n", st.Version, st.Dir)
	fmt.Fprintln(out, "Open it in Herdr from the command palette: Nearhost.")
	fmt.Fprintf(out, "To keep it in a layout, see %s\n", herdrPanelURL)
	if _, err := b.lookPath("herdr-app"); err == nil {
		if printed, err := b.check(st.Dir); err != nil && strings.Contains(strings.ToLower(printed), "headless") {
			// Herdr couldn't open a window, so the check never ran; the panel
			// isn't at fault.
			fmt.Fprintln(out, "Herdr's check of the panel needs a desktop session, so it was skipped.")
		} else if err != nil {
			w := report.Warnf(report.HerdrCheckFailed, "Herdr's check of the panel failed, so Herdr may not show it.").
				Because("Herdr may be older than the panel expects; updating Herdr usually fixes it.")
			if lines := nonBlankLines(printed); len(lines) > 0 {
				w = w.Quote(lines...)
			} else {
				w = w.Quote(err.Error())
			}
			sinkOf(cmd).Report(w)
		}
	}
	return nil
}

func runHerdrUninstall(cmd *cobra.Command, b herdrBackend, force bool) error {
	home := b.herdrHome()
	st, err := herdrmod.Inspect(home)
	if err != nil {
		return err
	}
	if err := herdrmod.Uninstall(home, force); err != nil {
		if m, ok := report.As(err); ok && m.Code == report.HerdrLinked {
			sinkOf(cmd).Report(m)
			return nil
		}
		return err
	}
	if path, err := b.statePath(); err == nil {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := herdrmod.ForgetExecutable(home); err != nil {
		return err
	}
	if st.Kind == herdrmod.Missing {
		fmt.Fprintln(cmd.OutOrStdout(), "The Herdr panel isn't installed.")
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Removed the Herdr panel from %s.\n", st.Dir)
	return nil
}

func runHerdrStatus(cmd *cobra.Command, b herdrBackend) error {
	st, err := herdrmod.Inspect(b.herdrHome())
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Herdr panel: "+herdrStatusLine(st, b.panel.Version))
	return nil
}

// herdrStatusLine says in a line what st is, given the version that comes
// with this Nearhost.
func herdrStatusLine(st herdrmod.State, version string) string {
	switch st.Kind {
	case herdrmod.Missing:
		return "not installed: run nearhost herdr install"
	case herdrmod.Linked:
		target, _ := os.Readlink(st.Dir)
		return "a linked clone at " + target
	case herdrmod.Changed:
		return fmt.Sprintf("%s, changed by hand: %s", st.Version, strings.Join(st.Changed, ", "))
	case herdrmod.Foreign:
		return "not installed by Nearhost, in " + st.Dir
	}
	if st.Version == version {
		return fmt.Sprintf("%s, up to date, in %s", st.Version, st.Dir)
	}
	return fmt.Sprintf("%s, %s comes with this Nearhost: run nearhost herdr install", st.Version, version)
}

// nonBlankLines returns s's lines that hold more than spaces, trimmed of
// trailing spaces.
func nonBlankLines(s string) []string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimRight(l, " \t\r"); strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// recordExecutable records this nearhost's path in home for the panel. When
// this copy isn't worth recording (a one-off npx run, say), it leaves an old
// record alone if that still points at a program that exists and would itself
// be recorded; otherwise it removes it, so the panel runs nearhost from PATH
// rather than a copy that is gone or out of date.
func (b herdrBackend) recordExecutable(home string) error {
	if b.goos == "" {
		b.goos = runtime.GOOS
	}
	if b.tmp == "" {
		h, _ := os.UserHomeDir()
		b.tmp = usableTemp(b.goos, os.TempDir(), h)
	}
	exe, err := b.executable()
	if err != nil {
		return err
	}
	if exe == "" {
		if keepRecorded(b.goos, herdrmod.RecordedExecutable(home), b.tmp, os.Stat) {
			return nil
		}
		return herdrmod.ForgetExecutable(home)
	}
	return herdrmod.RecordExecutable(home, exe)
}

// keepRecorded reports whether the recorded program is still good: a file,
// isn't a temporary copy, and on Windows is an .exe.
func keepRecorded(goos, recorded, tmp string, stat func(string) (os.FileInfo, error)) bool {
	if recorded == "" {
		return false
	}
	if fi, err := stat(recorded); err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if transient(goos, recorded, tmp) {
		return false
	}
	return goos != "windows" || strings.EqualFold(winExt(recorded), ".exe")
}

// systemHerdrCatchUp returns what a core runs when it starts to bring an
// installed Herdr panel up to date and to record where this nearhost is. A
// failure to record comes back as a warning, and never stops the core.
func systemHerdrCatchUp() func() *report.Message {
	return herdrCatchUp(config.HerdrPath, systemExecutable, herdrmod.Embedded())
}

func herdrCatchUp(statePath func() (string, error), executable func() (string, error), panel herdrmod.Panel) func() *report.Message {
	return func() *report.Message {
		path, err := statePath()
		if err != nil {
			return nil
		}
		msg := herdrmod.CatchUp(path, panel)
		home := herdrmod.RecordedHome(path)
		if home == "" {
			return msg
		}
		if st, err := herdrmod.Inspect(home); err != nil || (st.Kind != herdrmod.Installed && st.Kind != herdrmod.Changed) {
			return msg
		}
		b := herdrBackend{executable: executable}
		if err := b.recordExecutable(home); err != nil && msg == nil {
			return report.Warnf(report.HerdrWriteFailed, "Nearhost couldn't record where it is for the Herdr panel.").
				Because("Without it the panel can't find nearhost when it isn't on Herdr's PATH.").
				Quote(err.Error())
		}
		return msg
	}
}
