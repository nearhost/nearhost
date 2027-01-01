package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/safetext"
)

// realHome is this machine's home folder with its symlinks resolved, as the
// folders of documents on it are given.
func realHome() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		return r, nil
	}
	return home, nil
}

// docWhere names a document's machine in a sentence: "on apollo", "on this
// machine".
func docWhere(origin string) string {
	if origin == config.LocalServer {
		return "on this machine"
	}
	return "on " + clean(origin)
}

// who names the requester and its machine: "Claude Code on apollo".
func (r DocRequest) who() string { return RequesterName(r.Requester) + " " + docWhere(r.Origin) }

// shownRoot is the folder r would serve as the prompt shows it (see
// shortRoot).
func (m *Model) shownRoot(r DocRequest) string { return m.shortRoot(r.Origin, r.Root) }

// shortRoot is a folder on origin as Nearhost shows it: below this
// machine's home as ~ for a folder on this machine, and as it was sent for
// one on a server, whose home is not this one, but with a Windows server's
// /C:/x as C:\x. Nothing in it is hidden, as the user approves it.
func (m *Model) shortRoot(origin, root string) string {
	return safetext.Visible(m.shortPath(origin, root))
}

// shortPath is shortRoot before it is made safe to draw.
func (m *Model) shortPath(origin, root string) string {
	if origin != config.LocalServer {
		return remotepath.Display(root)
	}
	if m.homeDir == nil {
		return root
	}
	home, err := m.homeDir()
	if err != nil || home == "" || home == "/" {
		return root
	}
	return shortHome(root, home, runtime.GOOS == "windows")
}

// shortHome is root with the home folder at its start as ~. On a Windows
// laptop the folder may be written with either separator, and its name
// compares without case; the prefix must end at a separator, so C:\Users\meow
// is not below C:\Users\me.
func shortHome(root, home string, windowsLocal bool) string {
	if windowsLocal {
		home = strings.TrimRight(home, `/\`)
		n := len(home)
		slashed := strings.NewReplacer(`\`, "/")
		if n == 0 || len(root) < n || !strings.EqualFold(slashed.Replace(root[:n]), slashed.Replace(home)) {
			return root
		}
		switch {
		case len(root) == n:
			return "~"
		case root[n] == '/' || root[n] == '\\':
			return "~" + root[n:]
		}
		return root
	}
	switch {
	case root == home:
		return "~"
	case strings.HasPrefix(root, home+"/"):
		return "~" + root[len(home):]
	}
	return root
}

// showing is r as the box that answers it and the log need it.
func (r DocRequest) showing() showing {
	return showing{showDocument, r.ID, r.Origin, r.who(), safetext.Visible(r.Doc)}
}

// docForm asks whether to show a document for an agent.
type docForm struct {
	showForm
	r DocRequest
	// root is the folder to serve, as the box shows it.
	root string
}

// newDocForm is the box that asks about r.
func (m *Model) newDocForm(r DocRequest) *docForm {
	return &docForm{showForm: showForm{w: m.work, s: r.showing(), give: m.b.AnswerDocument, canAlways: r.CanAlways}, r: r, root: m.shownRoot(r)}
}

func (f *docForm) lines(width int) []string {
	what := f.r.who() + " wants to show " + f.s.what
	if l := agentWords(f.r.Label); l != "" {
		what += " (" + l + ")"
	}
	lines := wrap(what, width)
	serves := "Nearhost will serve files in " + f.root + ", except dotfiles."
	if all := wholeOf(f.r.Root); all != "" {
		serves = "Nearhost will serve everything on " + safetext.Visible(all) + ", except dotfiles."
	}
	if documents.InHiddenFolder(f.r.Root) {
		serves = "Nearhost will serve files in " + f.root + ". It is in a hidden folder, so only documents and their assets are served from it."
	}
	lines = append(lines, wrap(serves, width)...)
	if f.r.NewRoot && f.r.CanAlways {
		granted := RequesterName(f.r.Requester) + " has Always allow " + docWhere(f.r.Origin) +
			", but not for this folder. Always allow adds it."
		lines = append(lines, wrap(granted, width)...)
	}
	return append(lines, f.outcome(width)...)
}

// wholeOf names the drive or Windows share that root is the top of, and is ""
// for a folder on one.
func wholeOf(root string) string {
	if drive := remotepath.Drive(root); drive != "" && remotepath.Within(drive, root) {
		return "drive " + drive
	}
	if share, ok := strings.CutPrefix(root, "//"); ok && strings.Count(strings.TrimSuffix(share, "/"), "/") == 1 {
		return `the share \\` + strings.ReplaceAll(strings.TrimSuffix(share, "/"), "/", `\`)
	}
	return ""
}

func (f *docForm) heading() heading { return heading{title: "Show a document"} }

// docShown tells that a document opened without asking: in the status line
// and the log, with no terminal notification.
func (m *Model) docShown(msg docShownMsg) tea.Cmd {
	text := fmt.Sprintf("%s %s opened %s", RequesterName(msg.requester), docWhere(msg.origin), safetext.Visible(msg.doc))
	m.logs.note(text + ".")
	return m.showToast(text, false)
}
