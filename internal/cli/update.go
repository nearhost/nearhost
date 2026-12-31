package cli

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	slashpath "path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/nearhost/nearhost/internal/doctor"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/update"
)

// updateBackend is the seam between `nearhost update` and the machine.
type updateBackend struct {
	// detach reaches the running core, to restart it on the new binary.
	detach detachBackend
	// latest returns the latest released version.
	latest func(ctx context.Context) (string, error)
	// latestNext returns the highest version of any kind, beta or release,
	// for --next.
	latestNext func(ctx context.Context) (string, error)
	// exe is the running binary's path with symlinks resolved.
	exe    func() string
	getenv func(string) string
	// writable reports whether the current user can write to dir.
	writable func(dir string) bool
	// interactive reports whether a prompt can be answered.
	interactive func() bool
	goos        string
	// run runs the update command.
	run func(ctx context.Context, m update.Method, stdout, stderr io.Writer) error
	// download fetches the release of version and writes its nearhost.exe,
	// checked against the release's checksums, to path, a new file beside
	// the running one: the update of a Windows copy that no package manager
	// owns. On failure it leaves nothing at path.
	download func(ctx context.Context, version, path string) error
	// stepAside moves the running binary out of the way, on Windows only,
	// and returns a function that moves it back.
	stepAside func(exe string) (restore func() error, err error)
	// exists reports whether there is a file at path.
	exists func(path string) bool
	// rename moves the file at from to to, waiting out a virus scanner that
	// holds it open for a moment.
	rename func(from, to string) error
	// remove deletes the file at path.
	remove func(path string) error
	// hold catches Ctrl-C and the console closing, which then arrive on
	// signals instead of ending nearhost, until stop is called.
	hold func() (signals <-chan os.Signal, stop func())
	// downloadLimit is the longest the download may take: downloadTimeLimit
	// in production.
	downloadLimit time.Duration
	// probe runs `<path> version` and returns the version it prints, or
	// an error when the binary does not start or fails.
	probe func(ctx context.Context, path string) (string, error)
	// lookPath finds a command on PATH, as exec.LookPath does.
	lookPath func(name string) (string, error)
	// realPath resolves the symlinks in path, as filepath.EvalSymlinks does.
	realPath func(path string) (string, error)
	// readHead returns the start of the file at path, enough to tell a
	// shell script from a binary and to read a shim's target.
	readHead func(path string) ([]byte, error)
	// netBindCap reports whether the file at path has the file capability
	// cap_net_bind_service. known is false when that cannot be told.
	netBindCap func(path string) (has, known bool)
	// isFile reports whether path is an existing regular file.
	isFile func(path string) bool
	// unprivilegedPortStart is the first port any user may bind
	// (net.ipv4.ip_unprivileged_port_start), and whether it could be read.
	unprivilegedPortStart func() (int, bool)
}

// isRegularFile reports whether path is an existing regular file.
func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// readUnprivilegedPortStart is the first port any user may bind
// (net.ipv4.ip_unprivileged_port_start), and whether it could be read.
func readUnprivilegedPortStart() (int, bool) {
	data, err := os.ReadFile("/proc/sys/net/ipv4/ip_unprivileged_port_start")
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	return n, err == nil
}

// systemUpdate is the production backend. Only NewRoot wires it in.
func systemUpdate() updateBackend {
	return updateBackend{
		detach:     systemDetach(),
		latest:     update.Checker{HTTP: updateHTTP(), Current: strings.TrimPrefix(Version, "v"), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}.Latest,
		latestNext: update.Checker{HTTP: updateHTTP(), Current: strings.TrimPrefix(Version, "v"), Next: true, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}.Latest,
		exe:        realExecutable,
		getenv:     os.Getenv,
		writable: func(dir string) bool {
			f, err := os.CreateTemp(dir, ".nearhost-update-*")
			if err != nil {
				return false
			}
			f.Close()
			os.Remove(f.Name())
			return true
		},
		interactive: func() bool {
			return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
		},
		goos: runtime.GOOS,
		run: func(ctx context.Context, m update.Method, stdout, stderr io.Writer) error {
			c := updateCommand(ctx, m)
			c.Stdout, c.Stderr = stdout, stderr
			return c.Run()
		},
		download:  update.Downloader{HTTP: downloadHTTP()}.Fetch,
		stepAside: update.StepAside,
		exists: func(path string) bool {
			_, err := os.Stat(path)
			return err == nil
		},
		rename: update.MoveIntoPlace,
		remove: os.Remove,
		hold: func() (<-chan os.Signal, func()) {
			signals := make(chan os.Signal, 1)
			signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
			return signals, func() { signal.Stop(signals) }
		},
		downloadLimit:         downloadTimeLimit,
		probe:                 probeVersion,
		lookPath:              exec.LookPath,
		realPath:              filepath.EvalSymlinks,
		readHead:              readHead,
		netBindCap:            fileNetBindCap,
		isFile:                isRegularFile,
		unprivilegedPortStart: readUnprivilegedPortStart,
	}
}

// updateCommand is the command that runs m, found on PATH, with m.Env added
// to the environment. It has the terminal on stdin, for a package manager
// that asks something, except the install script's: piped into sh, the
// installer never had one, so it printed the setcap advice instead of
// asking, and it still does.
func updateCommand(ctx context.Context, m update.Method) *exec.Cmd {
	c := exec.CommandContext(ctx, m.Args[0], m.Args[1:]...)
	c.Env = updateEnv(os.Environ(), m)
	if m.Kind != update.Script {
		c.Stdin = os.Stdin
	}
	return c
}

// probeTimeLimit is the longest `<exe> version` may take after an update.
const probeTimeLimit = 10 * time.Second

// probeVersion runs `<path> version` and returns the version it prints.
func probeVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeLimit)
	defer cancel()
	c := exec.CommandContext(ctx, path, "version")
	c.WaitDelay = time.Second
	out, err := c.Output()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("it gave no answer within %s", probeTimeLimit)
	}
	if err != nil {
		return "", err
	}
	return installedVersion(string(out)), nil
}

// installedVersion is the version in the output of `nearhost version`,
// "nearhost <version>", or the output's first line when it is not that.
func installedVersion(out string) string {
	line, _, _ := strings.Cut(out, "\n")
	line = strings.TrimSpace(line)
	if v, ok := strings.CutPrefix(line, "nearhost "); ok {
		return strings.TrimSpace(v)
	}
	return line
}

// probePath is the nearhost the user's next run starts once m has updated
// exe, the running binary with symlinks resolved, or "" when that cannot
// be told. A Homebrew upgrade installs the new version in a new Caskroom
// folder and links it as <prefix>/bin/nearhost, while the old folder can
// stay. pnpm's store has the version in the path too, so its shim on PATH
// is what runs next. Every other method puts the new binary at exe: the
// install script and go install write to its folder, npm and bun to the
// same package path each version, and the Windows replacement renames the
// new copy to exe.
func probePath(b updateBackend, m update.Method, exe string) string {
	return nextPath(b.lookPath, m, exe)
}

// nextPath is probePath with lookPath, which finds a command on PATH, in
// place of the update backend.
func nextPath(lookPath func(string) (string, error), m update.Method, exe string) string {
	switch m.Kind {
	case update.Homebrew:
		if prefix, _, ok := strings.Cut(exe, "/Caskroom/nearhost/"); ok {
			return prefix + "/bin/nearhost"
		}
		// Not reached: Detect names Homebrew only for a Caskroom path.
		fallthrough
	case update.PNPM:
		if p, err := lookPath("nearhost"); err == nil {
			return p
		}
		return ""
	}
	return exe
}

// verifyUpdate checks that the nearhost the next run starts is latest, now
// that the update command m has succeeded, and returns its path, "" when that
// cannot be told. It prints and returns the failure: the binary does not
// start, or it is still another version.
func verifyUpdate(ctx context.Context, cmd *cobra.Command, b updateBackend, m update.Method, exe, latest string) (string, error) {
	path := probePath(b, m, exe)
	if path == "" {
		return "", nil
	}
	byHand := m.String()
	if byHand == "" { // a Windows copy nearhost replaces itself
		byHand = update.InstallScriptWindows
	}
	shown := printable(filepath.Clean(path))
	installed, err := b.probe(ctx, path)
	var failed *report.Message
	switch {
	case err != nil:
		failed = report.Errorf(report.UpdateFailed, "The update ran, but %s did not start: %s.", shown, err).Wrap(err)
	case installed == "":
		failed = report.Errorf(report.UpdateFailed, "The update ran, but %s printed no version.", shown)
	case !update.SameVersion(installed, latest):
		failed = report.Errorf(report.UpdateFailed, "The update ran, but %s is still %s.", shown, installed)
		if m.Kind == update.PNPM && shadowsPnpm(b, path) {
			failed.Because("Another nearhost comes before pnpm's on PATH.")
		}
	default:
		return path, nil
	}
	return "", failed.Step("Run it again, or install by hand:", byHand).With("path", path)
}

// downloadTimeLimit is the longest the Windows download may take. The
// message for a download that takes longer names it.
const downloadTimeLimit = 5 * time.Minute

// errDownloadSlow and errDownloadInterrupted say why the download's context
// ended.
var (
	errDownloadSlow        = errors.New("the download took longer than 5 minutes")
	errDownloadInterrupted = errors.New("the update was cancelled")
)

// checkFailed is the update.check-failed error of a check for a newer
// release that failed with err, which says why.
func checkFailed(err error, next bool) *report.Message {
	what := "release"
	if next {
		what = "beta or release"
	}
	return report.Errorf(report.UpdateCheckFailed, "Nearhost could not find out whether a newer %s is out.", what).
		Because("%s", err).Wrap(err)
}

// updateCheckFailedCode is the exit code of `nearhost update --check` when
// the check itself failed. 0 is up to date and 1 is a newer release; 3 is
// the elevated hosts helper's (elevate.HelperRefusedCode).
const updateCheckFailedCode = 2

func newUpdateCmd(b updateBackend) *cobra.Command {
	var check, yes, next bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update nearhost to the latest release",
		Long: "Update nearhost to the latest release, the way this copy was installed:\n" +
			"with Homebrew, npm, pnpm, bun, go install or the install script. On\n" +
			"Windows, a copy from the PowerShell installer or a zip is replaced with\n" +
			"the release's nearhost.exe, downloaded from GitHub and checked against\n" +
			"the release's checksums.\n\n" +
			"With --next it updates to the newest beta instead, or the newest release\n" +
			"if no beta is newer, pinned to that version. Homebrew has no betas.\n\n" +
			"nearhost also checks for a new release at most once a day and says so\n" +
			"when one is out. Set NEARHOST_NO_UPDATE_CHECK=1 to turn that off.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runUpdateCmd(cmd, b, check, yes, next)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only report whether an update is available; exits 0 when up to date, 1 when a newer release is out, 2 when the check failed")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "update without asking")
	cmd.Flags().BoolVar(&next, "next", false, "update to the newest beta, or the newest release if no beta is newer")
	return cmd
}

func runUpdateCmd(cmd *cobra.Command, b updateBackend, check, yes, next bool) error {
	out := cmd.OutOrStdout()
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	// --next reads the beta line, and may move a release copy onto it.
	ask, newer, again := b.latest, update.Newer, "nearhost update"
	if next {
		ask, newer, again = b.latestNext, update.NewerNext, "nearhost update --next"
	}
	latest, err := ask(ctx)
	if err != nil {
		if check {
			// A script tells "could not check" (2) from "a newer release is
			// out" (1).
			return checkFailed(err, next).ExitCode(updateCheckFailedCode)
		}
		return checkFailed(err, next)
	}
	current := strings.TrimPrefix(Version, "v")
	if !newer(current, latest) {
		if update.IsRelease(current) {
			// A beta copy follows betas anyway, so --next adds nothing to say.
			if next && !update.IsPrerelease(current) {
				fmt.Fprintf(out, "nearhost %s is the latest, and no beta is newer.\n", current)
			} else {
				fmt.Fprintf(out, "nearhost %s is the latest.\n", current)
			}
			if !check {
				return restartOlderCore(cmd, b, yes, current)
			}
		} else if latest == "" {
			fmt.Fprintf(out, "This is a development build of nearhost (%s). The newest release has no files for this platform.\n", Version)
		} else {
			// On a development build nothing checked that latest, which is
			// GitHub's text, is a version.
			what := "latest release"
			if next {
				what = "newest beta or release"
			}
			fmt.Fprintf(out, "This is a development build of nearhost (%s). The %s is %s.\n", Version, what, printable(latest))
		}
		return nil
	}
	exe := b.exe()
	m := update.DetectOn(b.goos, exe, b.getenv)
	prerelease := update.IsPrerelease(current)
	if prerelease || next {
		// "latest" never means a pre-release, so name the version.
		m = m.Pinned(latest)
	}
	// The tap never gets a beta, so brew has no beta to install; a release
	// it has, and --next then upgrades as plain update does.
	betaOnBrew := next && m.Kind == update.Homebrew && update.IsPrerelease(latest)
	if check {
		// A notice, returned as the command's error with exit status 1,
		// so a script sees a newer release.
		n := report.Notef(report.UpdateAvailable, "nearhost %s is available; this is %s, installed with %s.", latest, current, m.Kind)
		if betaOnBrew {
			n = n.Step("Betas are not on Homebrew. Remove the Homebrew copy:", "brew uninstall --cask nearhost").
				Step("Then install the beta with npm:", "npm install -g @nearhost/cli@next")
		} else {
			n = n.Step("Update it:", again)
		}
		return n.ExitCode(1)
	}
	fmt.Fprintf(out, "nearhost %s → %s is available. This copy was installed with %s.\n", current, latest, m.Kind)

	switch {
	case betaOnBrew:
		return report.Errorf(report.UpdateNextHomebrew, "Betas are not published to Homebrew, so this copy cannot update to %s.", latest).
			Step("Remove the Homebrew copy:", "brew uninstall --cask nearhost").
			Step("Then install the beta with npm:", "npm install -g @nearhost/cli@next").
			Step("Or with the install script:", "curl -fsSL https://nearhost.dev/install.sh | NEARHOST_VERSION=v"+latest+" sh").
			Step("If a service runs Nearhost, point it at the new copy:", "nearhost service install")
	case m.Kind == update.Ephemeral:
		tag := "latest"
		switch {
		case next:
			tag = "next"
		case prerelease:
			tag = latest
		}
		fmt.Fprintf(out, "npx fetched this copy for one run. Run `npx @nearhost/cli@%s` to use the latest.\n", tag)
		return nil
	case m.Kind == update.Script && b.goos == "windows" && !b.writable(m.Dir):
		pin := ""
		if v := envOf(m, "NEARHOST_VERSION"); v != "" {
			pin = "$env:NEARHOST_VERSION='" + update.PSQuote(v) + "'; "
		}
		fmt.Fprintf(out, "You cannot write to %s. Open Windows Terminal as administrator and run:\n\n  $env:NEARHOST_INSTALL_DIR='%s'; $env:NEARHOST_NO_PATH='1'; %s%s\n", m.Dir, update.PSQuote(m.Dir), pin, update.InstallScriptWindows)
		return nil
	case m.Kind == update.Script && !b.writable(m.Dir):
		pin := ""
		if v := envOf(m, "NEARHOST_VERSION"); v != "" {
			pin = " NEARHOST_VERSION=" + v
		}
		fmt.Fprintf(out, "You cannot write to %s, so run the installer as root:\n\n  curl -fsSL https://nearhost.dev/install.sh | sudo NEARHOST_INSTALL_DIR=%s%s sh\n", m.Dir, shellQuote(m.Dir), pin)
		return nil
	}

	// A Windows copy from the PowerShell installer or a zip: nearhost
	// downloads the release itself.
	native := m.Kind == update.Script && b.goos == "windows"
	// One reader for every question: a reader of its own for each would
	// leave the next answer in the buffer of the one before.
	in := bufio.NewReader(cmd.InOrStdin())
	if !yes {
		switch {
		case !b.interactive() && native:
			fmt.Fprintf(out, "Run `nearhost update --yes` to have nearhost download %s from GitHub and replace %s.\n", latest, exe)
			return nil
		case !b.interactive():
			fmt.Fprintf(out, "Run `%s`, or `nearhost update --yes` to have nearhost run it.\n", m)
			return nil
		case native:
			fmt.Fprintf(out, "Download %s from GitHub and replace %s? [Y/n] ", latest, exe)
		default:
			fmt.Fprintf(out, "Run `%s`? [Y/n] ", m)
		}
		answer, rerr := in.ReadString('\n')
		answer = strings.ToLower(strings.TrimSpace(answer))
		// An empty line is the default, yes. A read that failed or hit the
		// end of input with no text (stdin closed, /dev/null, Ctrl-D) is
		// no: nobody answered. Text without a final newline still counts.
		noAnswer := rerr != nil && answer == ""
		if noAnswer || (answer != "" && answer != "y" && answer != "yes") {
			if noAnswer {
				fmt.Fprintln(out)
			}
			fmt.Fprintln(out, "Not updated. Nothing was changed.")
			return nil
		}
	}
	if b.goos != "windows" {
		// The installer installs exactly the version checked below, whatever
		// NEARHOST_VERSION the user's shell exports. The command shown stays
		// the plain one.
		run := m
		if m.Kind == update.Script {
			run = m.Pinned(latest)
		}
		if err := b.run(ctx, run, out, cmd.ErrOrStderr()); err != nil {
			return fmt.Errorf("`%s` failed: %w", m, err)
		}
	} else if err := runAside(ctx, cmd, b, m, exe, latest, native); err != nil {
		return err
	}
	path, err := verifyUpdate(ctx, cmd, b, m, exe, latest)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Updated to %s.\n", latest)
	noBind := false
	if b.goos == "linux" {
		noBind = reportSetcap(sinkOf(cmd), b, m, exe)
	}
	return restartAfterUpdate(cmd, b, in, yes, noBind, latest, restartExe(b, m, exe, path))
}

// restartOlderCore restarts a core in the background that runs a release
// before current, this copy's, as after an update: this copy may have been
// updated another way, as by brew upgrade, with the old core left running.
// The restart asks and refuses as restartAfterUpdate does. A core of this
// release or a later one, or none, is left be. A beta copy counts as later
// than the release before it, so after update --next a core still on that
// release is restarted too.
func restartOlderCore(cmd *cobra.Command, b updateBackend, yes bool, current string) error {
	if b.detach.dial == nil {
		return nil
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if _, info, ok := detachInfo(ctx, b.detach); !ok || !update.NewerNext(info.Version, current) {
		return nil
	}
	exe := b.exe()
	m := update.DetectOn(b.goos, exe, b.getenv)
	noBind := false
	if b.goos == "linux" {
		// The copy was replaced, which drops a capability as an update does.
		noBind = reportSetcap(sinkOf(cmd), b, m, exe)
	}
	// The path the next run starts, as after an update, once it says it is
	// this release; otherwise this copy, which is.
	path := probePath(b, m, exe)
	if path != "" && path != exe {
		if v, err := b.probe(ctx, path); err != nil || !update.SameVersion(v, current) {
			path = exe
		}
	}
	if path == "" {
		path = exe
	}
	in := bufio.NewReader(cmd.InOrStdin())
	return restartAfterUpdate(cmd, b, in, yes, noBind, current, restartExe(b, m, exe, path))
}

// restartExe is the new binary a core is restarted on: path, the one
// verifyUpdate checked, or the binary behind it when that is pnpm's shim. On
// Windows, where the running exe was moved aside, the new one is at its path.
// It is "" when what was found is not a binary: a .cmd, .bat or .ps1 shim or
// a #! script would run a shell or node in between, with a console window on
// Windows and a pid that is not the core's, so the core is left for the user
// to restart.
func restartExe(b updateBackend, m update.Method, exe, path string) string {
	if m.Kind == update.PNPM {
		if bin, ok := realBinary(b, m, exe); ok {
			path = bin
		}
	}
	if path == "" {
		return ""
	}
	switch strings.ToLower(filepath.Ext(strings.ReplaceAll(path, `\`, "/"))) {
	case ".cmd", ".bat", ".ps1":
		return ""
	}
	if head, err := b.readHead(path); err != nil || bytes.HasPrefix(head, []byte("#!")) {
		return ""
	}
	return path
}

// reportSetcap reports to sink the port.needs-permission warning that the
// new binary cannot bind ports 80 and 443, with the command that lets it,
// when it cannot. A file capability belongs to the file, so every update
// that replaces the binary drops it. Nothing is said when the new binary
// has the capability; when that cannot be checked, it is said anyway. It
// reports whether it said it.
func reportSetcap(sink report.Sink, b updateBackend, m update.Method, exe string) bool {
	if first, ok := b.unprivilegedPortStart(); ok && first <= 80 {
		return false // this system lets any program bind ports 80 and 443
	}
	bin, found := realBinary(b, m, exe)
	if found {
		if has, known := b.netBindCap(bin); known && has {
			return false
		}
	}
	w := report.Warnf(report.PortNeedsPermission, "The new binary has no permission to bind ports 80 and 443.").
		Because("An update replaces the binary, and the permission belongs to the file it was given to.")
	if found {
		w.Fix = []report.Step{setcapStep(bin, true)}
		sink.Report(w.With("path", bin))
		return true
	}
	// The path the user runs may be a launcher script, which a capability
	// does nothing for, so say so rather than give it as the binary.
	run := probePath(b, m, exe)
	sink.Report(w.Step("Nearhost could not tell which file is the binary, so check that "+run+" is the binary and not a launcher script before running:", doctor.SetcapFix(run)).With("path", run))
	return true
}

// realBinary is the file the new nearhost runs as, the one setcap must
// name, or false when that cannot be told. A symlink or a shell shim on PATH
// is not it: the capability goes on the file the link or shim leads to.
func realBinary(b updateBackend, m update.Method, exe string) (string, bool) {
	p := probePath(b, m, exe)
	if p == "" {
		return "", false
	}
	var bin string
	switch m.Kind {
	case update.Homebrew:
		real, err := b.realPath(p)
		if err != nil {
			return "", false
		}
		bin = real
	case update.PNPM:
		var ok bool
		if bin, ok = pnpmBinary(b, p); !ok {
			return "", false
		}
	default:
		bin = p
	}
	return bin, b.isFile(bin)
}

// pnpmBinary finds the platform binary behind pnpm's shim at shim. The
// shim is a symlink to the npm launcher (nearhost.js) or a shell script
// that runs it, and the launcher resolves the platform package
// (@nearhost/cli-<os>-<arch>) beside its own, which this repeats.
func pnpmBinary(b updateBackend, shim string) (string, bool) {
	real, err := b.realPath(shim)
	if err != nil {
		return "", false
	}
	launcher := ""
	if strings.HasSuffix(real, ".js") {
		launcher = real
	} else {
		head, err := b.readHead(real)
		if err != nil {
			return "", false
		}
		if !bytes.HasPrefix(head, []byte("#!")) {
			return real, true // a binary, linked or copied
		}
		m := shimTarget.FindSubmatch(head)
		if m == nil {
			return "", false
		}
		launcher = slashpath.Join(slashpath.Dir(real), string(m[1]))
		if resolved, err := b.realPath(launcher); err == nil {
			launcher = resolved
		}
	}
	// <...>/node_modules/@nearhost/cli/bin/nearhost.js
	// These are Linux paths, so they take slashes whatever system built this.
	scope := slashpath.Dir(slashpath.Dir(slashpath.Dir(launcher)))
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	bin := slashpath.Join(scope, "cli-linux-"+arch, "bin", "nearhost")
	return bin, b.isFile(bin)
}

// shimTarget finds the launcher in a pnpm shell shim: the quoted
// "$basedir/<path>/nearhost.js" its exec line runs.
var shimTarget = regexp.MustCompile(`"\$basedir/([^"]*/nearhost\.js)"`)

// shellQuote is s as one word of a POSIX shell command: unchanged when it
// has only characters the shell leaves alone, otherwise in single quotes
// with each embedded single quote written '\”.
func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// runAside runs the update on Windows, which will not let anything overwrite
// or delete the running exe: it moves exe out of the way first, and puts it
// back when the update fails, so there is always a working nearhost.
func runAside(ctx context.Context, cmd *cobra.Command, b updateBackend, m update.Method, exe, latest string, native bool) error {
	// A Ctrl-C reaches the installer too, which then fails; closing the
	// console window (SIGTERM to Go) ends the installer and gives nearhost a
	// few seconds. Either way nearhost must not end before the old copy is
	// back, so both are held from before it moves.
	held, stop := b.hold()
	defer stop()
	if native {
		return replaceExe(ctx, b, exe, latest, held)
	}
	restore, err := b.stepAside(exe)
	if err != nil {
		return fmt.Errorf("nothing was updated, as the running nearhost could not be moved out of the way: %w", err)
	}
	failed := func(err error) error {
		if rerr := restore(); rerr != nil {
			return fmt.Errorf("%w, and the old nearhost could not be put back: %v", err, rerr)
		}
		return fmt.Errorf("%w; the old nearhost is back at %s", err, exe)
	}
	if err := b.run(ctx, m, cmd.OutOrStdout(), cmd.ErrOrStderr()); err != nil {
		return failed(fmt.Errorf("`%s` failed: %w", m, err))
	}
	if !samePathEveryVersion(m.Kind) || b.exists(exe) {
		return nil
	}
	// A copy renamed from nearhost.exe: `go install` put the new version
	// at <dir>\nearhost.exe, and the renamed one is the old one again.
	if installed := m.Dir + `\nearhost.exe`; m.Kind == update.Go &&
		!strings.EqualFold(installed, exe) && b.exists(installed) {
		if rerr := restore(); rerr != nil {
			return fmt.Errorf("`%s` installed the new nearhost at %s, not at %s, and the old nearhost could not be put back: %v", m, installed, exe, rerr)
		}
		return fmt.Errorf("`%s` installed the new nearhost at %s; %s is still the old one", m, installed, exe)
	}
	return failed(fmt.Errorf("`%s` left no nearhost at %s", m, exe))
}

// replaceExe updates a Windows copy that no package manager owns. It
// downloads the release to <exe>.new and checks it while exe stays where it
// is; only a complete, checked file goes on to the swap: exe moves aside,
// and <exe>.new is renamed to exe. A failed download, a Ctrl-C (held) or
// the time limit during it leaves exe untouched, and the download removes
// <exe>.new. Once
// the swap starts, a Ctrl-C no longer stops it: it finishes, or puts the old
// copy back, so there is always a nearhost at exe.
func replaceExe(ctx context.Context, b updateBackend, exe, latest string, held <-chan os.Signal) error {
	staged := exe + ".new"
	interrupted, interrupt := context.WithCancelCause(ctx)
	defer interrupt(nil)
	dctx, cancel := context.WithTimeoutCause(interrupted, b.downloadLimit, errDownloadSlow)
	defer cancel()
	go func() {
		select {
		case <-held:
			interrupt(errDownloadInterrupted)
		case <-dctx.Done():
		}
	}()
	// download removes what it wrote when it fails. A file at staged then
	// is not this run's: another update running at the same moment may own
	// it, so it stays.
	if err := b.download(dctx, latest, staged); err != nil {
		if cause := context.Cause(dctx); errors.Is(cause, errDownloadSlow) || errors.Is(cause, errDownloadInterrupted) {
			err = cause
		}
		return fmt.Errorf("nearhost %s could not be downloaded: %w; %s is unchanged", latest, err, exe)
	}
	restore, err := b.stepAside(exe)
	if err != nil {
		b.remove(staged)
		return fmt.Errorf("nothing was updated, as the running nearhost could not be moved out of the way: %w", err)
	}
	if err := b.rename(staged, exe); err != nil {
		err = fmt.Errorf("the new nearhost could not be moved to %s: %w", exe, err)
		if rerr := restore(); rerr != nil {
			// The checked new copy stays as a second way back.
			return fmt.Errorf("%w, and the old nearhost could not be put back: %v. The new nearhost is at %s; rename it to %s", err, rerr, staged, exe)
		}
		b.remove(staged)
		return fmt.Errorf("%w; the old nearhost is back at %s", err, exe)
	}
	return nil
}

// samePathEveryVersion reports whether an update of kind puts the new binary
// at the running one's path. pnpm's global store has the version in the
// path, so its new binary is elsewhere and only its exit status counts.
func samePathEveryVersion(k update.Kind) bool {
	switch k {
	case update.Script, update.Go, update.NPM, update.Bun:
		return true
	}
	return false
}

// shadowsPnpm reports whether path, the nearhost found on PATH, is outside
// pnpm's bin folder, so another copy runs before pnpm's. That folder is
// PNPM_HOME, or PNPM_HOME/bin in newer pnpm. It is false when PNPM_HOME is
// not set.
func shadowsPnpm(b updateBackend, path string) bool {
	home := b.getenv("PNPM_HOME")
	if home == "" {
		return false
	}
	dir := path
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		dir = path[:i]
	}
	home = strings.TrimRight(home, `/\`)
	for _, bin := range []string{home, home + "/bin", home + `\bin`} {
		if dir == bin || b.goos == "windows" && strings.EqualFold(dir, bin) {
			return false
		}
	}
	return true
}

// installerVars are the install script's variables that would change what
// it installs or where it downloads from. A script update sets the ones it
// needs in m.Env and drops the rest from the environment it inherits, so a
// variable left exported in the user's shell cannot pin, redirect or
// dry-run the update.
var installerVars = []string{"NEARHOST_VERSION=", "NEARHOST_BASE_URL=", "NEARHOST_INSTALL_DRY_RUN=", "NEARHOST_INSTALL_DIR="}

// updateEnv is the environment the update command m runs with: environ and
// m.Env, without installerVars from environ for the install script.
func updateEnv(environ []string, m update.Method) []string {
	env := slices.Clone(environ)
	if m.Kind == update.Script {
		env = slices.DeleteFunc(env, func(e string) bool {
			return slices.ContainsFunc(installerVars, func(p string) bool { return strings.HasPrefix(e, p) })
		})
	}
	return append(env, m.Env...)
}

// envOf is the value m sets name to, or "". A pre-release build's method
// sets NEARHOST_VERSION.
func envOf(m update.Method, name string) string {
	for _, e := range m.Env {
		if v, ok := strings.CutPrefix(e, name+"="); ok {
			return v
		}
	}
	return ""
}

// updateHTTP is the client for update checks, short enough that a slow
// network never holds anything up for long.
func updateHTTP() *http.Client { return &http.Client{Timeout: 3 * time.Second} }

// shouldCheckForUpdate reports whether this run of nearhost checks for a new
// release in the background: not for the commands about versions and help,
// not for `notify`, which scripts run,
// not for bare `nearhost`, `up` and `daemon`, whose core says so through the
// events they show, not elevated (as root, or an elevated Windows process),
// which is the hosts helper running with administrator rights, not when stderr is
// not a terminal to say so on, not for a development build, and not when
// NEARHOST_NO_UPDATE_CHECK is set.
func shouldCheckForUpdate(root *cobra.Command, args []string, getenv func(string) string, version string, elevated bool, tty bool) bool {
	if !updateChecksAllowed(getenv, version) || elevated || !tty {
		return false
	}
	for _, a := range args {
		switch a {
		case "update", "version", "help", "completion", "__complete", "--help", "-h", "--version":
			return false
		}
	}
	// The command cobra resolves, past any root flags before it: the root
	// itself is the interface, or `nearhost -d`.
	cmd, _, err := root.Find(args)
	if err != nil || cmd == root {
		return false
	}
	switch cmd.Name() {
	case "up", "daemon":
		return false
	}
	// Scripts and cron jobs send notifications and make their tokens, and
	// must not wait on a check.
	for c := cmd; c != root; c = c.Parent() {
		if c.Name() == "notify" {
			return false
		}
	}
	return true
}

// backgroundCheck is a check for a new release that runs while the command
// does.
type backgroundCheck struct {
	current string
	done    chan struct{}
	latest  string
}

// startBackgroundCheck starts latest in the background.
func startBackgroundCheck(current string, latest func(context.Context) (string, error)) *backgroundCheck {
	c := &backgroundCheck{current: strings.TrimPrefix(current, "v"), done: make(chan struct{})}
	go func() {
		defer close(c.done)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if v, err := latest(ctx); err == nil {
			c.latest = v
		}
	}()
	return c
}

// updateGrace is the longest a command that has finished waits for the
// check. A check answered from the cache is done at once, so only a check
// that asks GitHub waits, and backgroundHTTP gives up within the grace, so
// even a GitHub that does not answer leaves a cache entry for later runs.
const updateGrace = 2 * time.Second

// backgroundHTTP is the background check's client: its timeout is under
// updateGrace, so the check ends, and saves what it found, before the
// command exits.
func backgroundHTTP() *http.Client { return &http.Client{Timeout: 1500 * time.Millisecond} }

// notice is the line saying a new release is out, or "" when there is none
// or the check has not finished within grace. A command that ends quickly
// gives the check a moment, so it can finish and fill the cache; the cached
// answer is then ready at once on later runs.
func (c *backgroundCheck) notice(grace time.Duration) *report.Message {
	if c == nil {
		return nil
	}
	select {
	case <-c.done:
	default:
		select {
		case <-c.done:
		case <-time.After(grace):
			return nil
		}
	}
	if !update.Newer(c.current, c.latest) {
		return nil
	}
	return updateNotice(c.current, c.latest)
}

// cachedLatest is the background check's source: GitHub, asked at most once
// a day.
func cachedLatest(ctx context.Context) (string, error) {
	path, err := update.CachePath()
	if err != nil {
		return "", err
	}
	return update.Checker{HTTP: backgroundHTTP(), CachePath: path, Current: strings.TrimPrefix(Version, "v"), GOOS: runtime.GOOS, GOARCH: runtime.GOARCH}.Cached(ctx)
}

// downloadHTTP is the client for the Windows download. It has no overall
// timeout, which would cut off a slow download that is still going (the
// download's context has downloadTimeLimit), but it gives up on a server
// that does not connect or answer.
func downloadHTTP() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSHandshakeTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: tr}
}

// readHead returns up to the first 4 KiB of the file at path.
func readHead(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}
