package tui

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/setup"
)

// The steps of the add-server form.
const (
	serverStepHost = iota
	serverStepName
	serverStepCheck
)

// serverForm adds a server: its SSH host, a name, then a check that it can
// be reached before it is saved.
type serverForm struct {
	b      Backend
	cfg    *config.Config
	step   int
	host   textField
	name   textField
	known  []string // hosts from the SSH config not yet configured
	pick   int      // index into the shown hosts; -1 for the typed text
	top    int      // index of the first host in the visible window
	err    string
	busy   bool
	fail   string // why the check failed
	saving bool   // the check passed and the server is being saved
	seq    int    // the background step whose answer is awaited
	w      *worker
	// hostsSeq is the reading of the SSH config whose answer is awaited.
	hostsSeq int
	edit     *config.Server // the server being edited; nil when adding
}

// newServerEditForm opens the form to edit srv: its host and name, checked
// again before they are saved. A new name is carried to its projects.
func newServerEditForm(b Backend, cfg *config.Config, srv config.Server, w *worker) (*serverForm, tea.Cmd) {
	f, load := newServerForm(b, cfg, w)
	f.edit = &srv
	f.host.set(srv.SSHHost)
	f.name.set(srv.Name)
	return f, load
}

// serverCheckedMsg is the outcome of checking a server, and serverSavedMsg
// of saving it. Saving is a step of its own, taken only while the form still
// waits for the check, so a check that was left with esc saves nothing.
type (
	serverCheckedMsg struct {
		seq int
		srv config.Server
		err error
	}
	serverSavedMsg struct {
		seq int
		srv config.Server
		err error
	}
)

// hostsReadMsg is the hosts of the SSH config.
type hostsReadMsg struct {
	seq   int
	hosts []string
}

// newServerForm opens the add-server form. Run the command it returns: it
// reads the hosts of the SSH config in the background.
func newServerForm(b Backend, cfg *config.Config, w *worker) (*serverForm, tea.Cmd) {
	f := &serverForm{b: b, cfg: cfg, pick: -1, w: w, hostsSeq: nextSeq()}
	seq := f.hostsSeq
	return f, w.do(func(context.Context) tea.Msg { return hostsReadMsg{seq, b.SSHHosts()} })
}

// shown is the known hosts that match what is typed.
func (f *serverForm) shown() []string {
	want := strings.ToLower(f.host.value)
	var out []string
	for _, h := range f.known {
		if strings.Contains(strings.ToLower(h), want) {
			out = append(out, h)
		}
	}
	return out
}

const (
	// hostRows is how many hosts the list shows at once.
	hostRows = 8
	// hostRowsWithError is how many it shows while an error is under it, so
	// the field, the list and the error fit the smallest window together.
	hostRowsWithError = 4
)

// rows is how many hosts the list shows now.
func (f *serverForm) rows() int {
	if f.err != "" {
		return hostRowsWithError
	}
	return hostRows
}

// scroll moves the window the least that keeps the selection in it, and
// keeps the window inside the shown hosts.
func (f *serverForm) scroll() {
	n, rows := len(f.shown()), f.rows()
	if f.pick >= 0 {
		if f.pick < f.top {
			f.top = f.pick
		} else if f.pick >= f.top+rows {
			f.top = f.pick - rows + 1
		}
	}
	f.top = max(min(f.top, n-rows), 0)
}

// hostName is the name a server reached at host gets unless one is typed:
// the host without user@ and :port.
func hostName(host string) string {
	if _, after, ok := strings.Cut(host, "@"); ok {
		host = after
	}
	if before, _, ok := strings.Cut(host, ":"); ok {
		host = before
	}
	return host
}

func (f *serverForm) update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case hostsReadMsg:
		if msg.seq != f.hostsSeq {
			return nil
		}
		configured := map[string]bool{}
		for _, s := range f.cfg.Servers {
			configured[s.SSHHost] = true
			configured[s.Name] = true
		}
		for _, h := range msg.hosts {
			if !configured[h] {
				f.known = append(f.known, h)
			}
		}
	case serverCheckedMsg:
		if msg.seq != f.seq {
			return nil // the step was left
		}
		if msg.err != nil {
			f.busy, f.fail = false, msg.err.Error()
			return nil
		}
		f.saving = true
		seq, srv, b := f.seq, msg.srv, f.b
		if f.edit != nil {
			was := f.edit.Name
			return f.w.do(func(context.Context) tea.Msg {
				return serverSavedMsg{seq, srv, b.EditConfig(func(cfg *config.Config) error {
					return setup.RenameServer(cfg, was, srv)
				})}
			})
		}
		return f.w.do(func(context.Context) tea.Msg { return serverSavedMsg{seq, srv, b.AddServer(srv)} })
	case serverSavedMsg:
		if msg.seq != f.seq {
			return nil
		}
		f.busy, f.saving = false, false
		if msg.err != nil {
			f.fail = msg.err.Error()
			return nil
		}
		srv, edited := msg.srv, f.edit != nil
		return func() tea.Msg { return serverAddedMsg{srv, edited} }
	case tea.KeyPressMsg:
		return f.key(msg)
	case tea.PasteMsg:
		switch f.step {
		case serverStepHost:
			f.host.paste(msg.Content)
			f.pick, f.top, f.err = -1, 0, ""
		case serverStepName:
			f.name.paste(msg.Content)
			f.err = ""
		}
	}
	return nil
}

func (f *serverForm) key(k tea.KeyPressMsg) tea.Cmd {
	if k.String() == "esc" {
		return f.back()
	}
	switch f.step {
	case serverStepHost:
		switch k.String() {
		case "up":
			f.pick = max(f.pick-1, -1)
			f.scroll()
			return nil
		case "down":
			f.pick = min(f.pick+1, len(f.shown())-1)
			f.scroll()
			return nil
		case "enter":
			host := strings.TrimSpace(f.host.value)
			if shown := f.shown(); f.pick >= 0 && f.pick < len(shown) {
				host = shown[f.pick]
			}
			// The rule nearhost add applies.
			if host == "" || strings.HasPrefix(host, "-") || strings.IndexFunc(host, unicode.IsSpace) >= 0 {
				f.err = "an SSH host cannot be empty, start with - or contain spaces"
				f.scroll() // the list shrinks to make room for the error
				return nil
			}
			f.host.set(host)
			// The list filters by the host now, so a pick or a window
			// kept from the full list would mark or hide the wrong row
			// after esc back.
			f.pick, f.top, f.err = -1, 0, ""
			if f.edit == nil {
				f.name.set(hostName(host)) // an edited server keeps its name
			}
			f.step = serverStepName
			return nil
		}
		if f.host.key(k) {
			f.pick, f.top, f.err = -1, 0, ""
		}
	case serverStepName:
		if k.String() == "enter" {
			name := strings.TrimSpace(f.name.value)
			switch _, taken := f.cfg.Server(name); {
			case name == "":
				f.err = "a server needs a name"
			case name == config.LocalServer:
				f.err = "the name local is kept for this machine"
			case taken && (f.edit == nil || name != f.edit.Name):
				f.err = "a server called " + name + " already exists"
			default:
				f.name.set(name)
				f.err = ""
				f.step = serverStepCheck
				return f.check()
			}
			return nil
		}
		if f.name.key(k) {
			f.err = ""
		}
	case serverStepCheck:
		if k.String() == "r" && !f.busy {
			return f.check()
		}
	}
	return nil
}

// check connects to the server; the answer saves it when that worked.
func (f *serverForm) check() tea.Cmd {
	f.seq = nextSeq()
	f.busy, f.fail = true, ""
	seq, b := f.seq, f.b
	srv := config.Server{Name: f.name.value, SSHHost: f.host.value}
	return f.w.do(func(ctx context.Context) tea.Msg {
		return serverCheckedMsg{seq, srv, b.CheckServer(ctx, srv)}
	})
}

// back goes back a step, or closes the form from the first.
func (f *serverForm) back() tea.Cmd {
	if f.saving {
		return nil // a save runs to its end
	}
	f.err = ""
	switch f.step {
	case serverStepHost:
		return closeForm
	case serverStepName:
		f.step = serverStepHost
	case serverStepCheck:
		f.seq = nextSeq() // what the check says now is not wanted
		f.busy, f.fail = false, ""
		f.step = serverStepName
	}
	return nil
}

// The tags of the add-server form: its two fields, and the rows of the
// host list, whose ids are their indexes among the shown hosts.
const (
	serverList = "server"
	hostField  = "host"
	nameField  = "name"
	hostsList  = "hosts"
)

// click does what a click in the form does. On the host step a click on a
// host selects it, as the arrow keys would, and a double-click picks it, as
// enter would; a click in the host field puts the cursor there. On the name
// step a click in the name field puts the cursor there, and one in the host
// field goes back to the host step with the cursor there. The check step
// takes no clicks: its fields are not drawn as controls.
func (f *serverForm) click(a action, double bool) tea.Cmd {
	switch {
	case f.step == serverStepHost && a.kind == actItem && a.list == hostsList:
		i, err := strconv.Atoi(a.id)
		if err != nil || i < 0 || i >= len(f.shown()) {
			return nil
		}
		f.pick = i
		f.scroll()
		if double {
			return f.key(keyPress("enter"))
		}
	case a.kind == actField && a.list == serverList && a.id == hostField:
		if f.step == serverStepName {
			f.back()
		}
		if f.step == serverStepHost {
			f.host.clickAt(a.at)
		}
	case a.kind == actField && a.list == serverList && a.id == nameField:
		if f.step == serverStepName {
			f.name.clickAt(a.at)
		}
	}
	return nil
}

// fieldView draws the field id, with the focus when focused. It is a
// control on the host and name steps, and plain text on the check step.
func (f *serverForm) fieldView(t *textField, id string, focused bool) string {
	if f.step == serverStepCheck {
		return t.view(focused)
	}
	return t.viewTagged(focused, serverList, id)
}

func (f *serverForm) lines(width int) []string {
	lines := field("host", f.fieldView(&f.host, hostField, f.step == serverStepHost), width)
	if f.step == serverStepHost {
		shown := f.shown()
		rows := f.rows()
		// A list longer than the window reserves a line above and below
		// for the "more" notes, so the box keeps its height as you move.
		long := len(shown) > rows
		pad := strings.Repeat(" ", labelWidth)
		if long {
			note := ""
			if f.top > 0 {
				note = fmt.Sprintf("↑ %d more", f.top)
			}
			lines = append(lines, pad+"  "+styleDim.Render(note))
		}
		for i := f.top; i < min(f.top+rows, len(shown)); i++ {
			mark := "  "
			if i == f.pick {
				mark = styleBeacon.Render("▸ ")
			}
			lines = append(lines, tagItem(hostsList, strconv.Itoa(i), pad+mark+clean(shown[i])))
		}
		if long {
			note := ""
			if below := len(shown) - f.top - rows; below > 0 {
				note = fmt.Sprintf("↓ %d more", below)
			}
			lines = append(lines, pad+"  "+styleDim.Render(note))
		}
	} else {
		lines = append(lines, field("name", f.fieldView(&f.name, nameField, f.step == serverStepName), width)...)
	}
	if f.step == serverStepCheck {
		lines = append(lines, "")
		switch {
		case f.saving:
			lines = append(lines, busyLine("Saving "+clean(f.name.value)+"…"))
		case f.busy:
			lines = append(lines, busyLine("Connecting to "+clean(f.host.value)+"…"))
		case f.fail != "":
			lines = append(lines, errorLines(f.fail, width)...)
		}
	}
	if f.err != "" {
		lines = append(lines, "")
		lines = append(lines, errorLines(f.err, width)...)
	}
	return lines
}

func (f *serverForm) heading() heading {
	title := "Add server"
	if f.edit != nil {
		title = "Edit " + clean(f.edit.Name)
	}
	return heading{title: title, step: serverStepTitles[f.step], at: f.step + 1, of: serverStepCheck + 1}
}

// serverStepTitles name the add-server form's steps.
var serverStepTitles = map[int]string{serverStepHost: "host", serverStepName: "name", serverStepCheck: "check"}

func (f *serverForm) keys() []footerItem {
	switch f.step {
	case serverStepHost:
		return []footerItem{{"enter", "next"}, {"↑↓", "choose"}, {"←→", "move"}, {"esc", "cancel"}}
	case serverStepName:
		return []footerItem{{"enter", "check"}, {"←→", "move"}, {"esc", "back"}}
	}
	if f.fail != "" {
		return []footerItem{{"r", "check again"}, {"esc", "back"}}
	}
	return []footerItem{{"esc", "back"}}
}
