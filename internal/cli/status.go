package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/service"
	"github.com/nearhost/nearhost/internal/update"
)

// statusNotRunning is the error of `nearhost status` when no core answers:
// core.not-running, exit 3, and how to start one, named when a service is
// installed.
func statusNotRunning(serviceInstalled bool) *report.Message {
	m := report.Errorf(report.CoreNotRunning, "Nearhost is not running.").ExitCode(statusNotRunningCode)
	if serviceInstalled {
		m.Because("A service is installed, and nearhost -d starts it.")
	}
	return m.Step("Start it in the background:", "nearhost -d").
		Step("Or open its interface:", "nearhost")
}

// statusNotRunningCode is status's exit code when no core answers, as a
// service manager's status command gives for a service that is not running.
const statusNotRunningCode = 3

// newStatusCmd is `nearhost status`. manager gives the service manager, which
// it asks only when no core runs; nil, or one that returns nil, is none.
func newStatusCmd(manager func() service.Manager) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show what the background Nearhost is serving",
		Long: "Show the running Nearhost, as started by `nearhost -d`: its version, what\n" +
			"started it, and the state of each server and project it serves. With\n" +
			"--json it prints the same as JSON. It exits 3 when Nearhost is not running.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runStatus(cmd, asJSON, manager)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the status as JSON")
	return cmd
}

// runStatus is `nearhost status`.
func runStatus(cmd *cobra.Command, asJSON bool, manager func() service.Manager) error {
	runDir, err := config.RunDir()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	var st control.Status
	c, err := control.Dial(runDir)
	if err == nil {
		st, err = c.Status(ctx)
	}
	if errors.Is(err, control.ErrNotRunning) {
		// Said on stderr, so the output stays JSON, or nothing.
		return statusNotRunning(serviceInstalled(ctx, manager)).Wrap(err)
	}
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if asJSON {
		b, err := json.MarshalIndent(st, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "%s\n", b)
		return err
	}
	// The key is the core's: the one its page checks, wherever this
	// process would look for it. A pipe or a log keeps no secret.
	page := ""
	if st.Page != "" && stdoutIsTerminal() {
		if keyed, err := c.PageKeyURL(ctx); err == nil {
			page = keyed
		}
	}
	return printStatus(out, st, page, sinkOf(cmd))
}

// serviceInstalled reports whether a service is installed. A manager that
// cannot say adds nothing to what status tells.
func serviceInstalled(ctx context.Context, manager func() service.Manager) bool {
	if manager == nil {
		return false
	}
	m := manager()
	if m == nil {
		return false
	}
	// A manager may start a program to answer, as Windows does: it is not
	// waited for long.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, ok, err := m.Installed(ctx)
	return ok && err == nil
}

// stdoutIsTerminal reports whether status writes to a terminal, where the
// page's key may be shown. Tests replace it.
var stdoutIsTerminal = func() bool { return term.IsTerminal(int(os.Stdout.Fd())) }

// startedHow is how the core came to run, in words that follow "started":
// "by its service", "with nearhost -d", "by the interface" or "in a
// terminal". A value this copy does not know, from a newer core, is shown
// as it is.
func startedHow(by control.StartedBy) string {
	switch by {
	case control.StartedService:
		return "by its service"
	case control.StartedDetached:
		return "with nearhost -d"
	case control.StartedTUI:
		return "by the interface"
	case control.StartedForeground:
		return "in a terminal"
	}
	return "by " + printable(string(by))
}

// printStatus writes st as a line about the core, then a table of its
// servers and one of its projects, aligned as `ls` aligns its own, then what
// waits for an answer and the page's address: keyed, the address with the
// page's key, when it is set, and otherwise the address without it. What is
// worth knowing about the core (a newer release, a config it does not
// reload) is a note to notes, not part of the output.
func printStatus(out io.Writer, st control.Status, keyed string, notes report.Sink) error {
	// The first write that fails is the error, as for a closed pipe.
	w := &stickyWriter{w: out}
	info := st.Info
	fmt.Fprintf(w, "Nearhost %s is running (pid %d, started %s at %s).\n",
		printable(info.Version), info.PID, startedHow(info.StartedBy), info.Started.Local().Format("2006-01-02 15:04:05"))
	if this := strings.TrimPrefix(Version, "v"); st.Update != "" && update.IsRelease(this) && !update.Newer(this, st.Update) {
		// This copy is already that release, as after brew upgrade: the
		// core is what is out of date.
		notes.Report(report.Notef(report.CoreOutdated, "This copy is %s; restart Nearhost to run it.", this).
			Step("Stop it:", "nearhost stop").Step("Then start it again:", "nearhost -d"))
		// Said here: Main's notice of the same release is dropped. Main
		// reads it only once the command has returned.
		updates = nil
	} else if st.Update != "" {
		notes.Report(report.Notef(report.UpdateAvailable, "Nearhost %s is available.", st.Update).Step("To update, run:", "nearhost update"))
		updates = nil
	}
	if !info.Reloads {
		notes.Report(report.Notef(report.CoreNoReload, "Nearhost serves the projects it was started with and does not reload the config."))
	}
	// What a server or project says can come from ssh or a remote
	// directory: it may not act on the terminal or start a line.
	if len(st.Servers) > 0 {
		rows := [][]string{{"SERVER", "STATE", "MESSAGE"}}
		for _, s := range st.Servers {
			rows = append(rows, []string{printable(s.Name), printable(s.State), printable(s.Message)})
		}
		fmt.Fprintln(w)
		if err := writeTable(w, rows); err != nil {
			return err
		}
	}
	fmt.Fprintln(w)
	if len(st.Projects) == 0 {
		notes.Report(report.Notef(report.ProjectsNone, "No projects are being served.").
			Step("Enable one in the config, or add one:", "nearhost add <path>"))
	} else {
		// The network address has a column only when a project has one.
		networked := false
		for _, p := range st.Projects {
			networked = networked || p.NetworkURL != ""
		}
		rows := [][]string{{"PROJECT", "STATE", "URL", "MESSAGE"}}
		if networked {
			rows = [][]string{{"PROJECT", "STATE", "URL", "NETWORK", "MESSAGE"}}
		}
		for _, p := range st.Projects {
			row := []string{printable(p.Name), printable(p.State), printable(p.URL), printable(p.Message)}
			if networked {
				row = []string{printable(p.Name), printable(p.State), printable(p.URL), printable(p.NetworkURL), printable(p.Message)}
			}
			rows = append(rows, row)
		}
		if err := writeTable(w, rows); err != nil {
			return err
		}
		if m := hostsWait(st.Projects); m != nil {
			notes.Report(m)
		}
	}
	if len(st.Approvals) > 0 {
		fmt.Fprintf(w, "\nWaiting for your answer:\n")
		for _, a := range st.Approvals {
			if a.URL == "" {
				fmt.Fprintf(w, "  %s\n", printable(a.Summary))
			} else {
				fmt.Fprintf(w, "  %s: %s\n", printable(a.Summary), printable(a.URL))
			}
		}
	}
	if st.Page != "" {
		page := st.Page
		if keyed != "" {
			page = keyed
		}
		fmt.Fprintf(w, "\nPage: %s\n", printable(page))
	}
	if n := st.Network; n != nil {
		fmt.Fprintf(w, "%s\n", networkLine(n))
	}
	if st.Link != nil {
		fmt.Fprintf(w, "%s\n", linkLine(st.Link))
	}
	return w.err
}

// networkLine is the line that says how the core serves to the network. A
// problem is the core's own word for why it serves less than the config
// asks, and it is shown whatever else is known, as it is the newer.
func networkLine(n *control.NetworkInfo) string {
	if !n.On {
		return "Network: off (" + printable(n.Problem) + ")"
	}
	where := printable(n.URL)
	if where == "" {
		where = "not served"
	}
	cert := map[string]string{"acme": "Let's Encrypt", "ca": "local CA"}[n.Certificates]
	if cert == "" {
		cert = printable(n.Certificates)
	}
	line := "Network: " + where + " (" + cert + ")"
	if n.Problem != "" {
		line += " (warning: " + printable(n.Problem) + ")"
	}
	return line
}

// stickyWriter writes to w until a write fails, then keeps that error and
// writes nothing more.
type stickyWriter struct {
	w   io.Writer
	err error
}

func (s *stickyWriter) Write(b []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, err := s.w.Write(b)
	s.err = err
	return n, err
}

// writeTable writes rows in aligned columns. Every cell ends with a tab, so
// each column is aligned down the whole table even where a row's last cells
// are empty, and the padding that leaves at the end of a line is trimmed.
func writeTable(w io.Writer, rows [][]string) error {
	var buf bytes.Buffer
	tw := tabwriter.NewWriter(&buf, 0, 4, 2, ' ', 0)
	for _, row := range rows {
		fmt.Fprintln(tw, strings.Join(row, "\t")+"\t")
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	for _, line := range strings.SplitAfter(buf.String(), "\n") {
		if line == "" {
			continue
		}
		if _, err := io.WriteString(w, strings.TrimRight(line, " \n")+"\n"); err != nil {
			return err
		}
	}
	return nil
}

// hostsWait is a warning naming the projects the core left stopped until
// the hosts file is updated, with the command that updates it, which the
// table's messages leave out; nil when no project waits.
// An older core, which sends no problem, says the command in its message,
// so it gets no warning: hostsWait leaves the message out.
func hostsWait(projects []control.ProjectInfo) *report.Message {
	var names []string
	for _, p := range projects {
		if waitsForTerminal(engine.ProjectStatus{State: engine.State(p.State), Problem: p.Problem}) {
			names = append(names, p.Name)
		}
	}
	switch len(names) {
	case 0:
		return nil
	case 1:
		return report.Warnf(report.HostsNeedsUpdate, "%s waits for the hosts file to be updated.", names[0]).
			Step("Update it from a terminal, and Nearhost starts it:", engine.HostsUpdateCommand)
	}
	list := strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
	return report.Warnf(report.HostsNeedsUpdate, "%s wait for the hosts file to be updated.", list).
		Step("Update it from a terminal, and Nearhost starts them:", engine.HostsUpdateCommand)
}
