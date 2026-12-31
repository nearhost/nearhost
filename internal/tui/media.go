package tui

import (
	"fmt"
	"math"
	"path"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/documents"
)

// fewFiles is how many of a request's files its box lists before m.
const fewFiles = 4

// showing is r as the box that answers it and the log need it.
func (r MediaRequest) showing() showing {
	return showing{r.ID, r.Origin, RequesterName(r.Requester) + " " + docWhere(r.Origin), r.what()}
}

// what names the files in a sentence: their title or, without one, the
// file's name, or how many there are.
func (r MediaRequest) what() string {
	if t := oneLine(r.Title); t != "" {
		return t
	}
	if len(r.Files) == 1 {
		return clean(r.Files[0].Name)
	}
	return plural(len(r.Files), "file")
}

// oneFolder is the folder every file of r is in; ok is false when they are in
// several.
func (r MediaRequest) oneFolder() (dir string, ok bool) {
	for i, f := range r.Files {
		if d := path.Dir(f.Path); i == 0 {
			dir = d
		} else if d != dir {
			return "", false
		}
	}
	return dir, true
}

// mediaForm asks whether to show media for an agent. It lists the files, the
// first fewFiles until m, and scrolls when the window is too short for it.
type mediaForm struct {
	showForm
	r MediaRequest
	// folder is the folder the files are in, as the box shows it, or "" when
	// they are in several, and names is each file's name, or whole path then.
	folder string
	names  []string
	all    bool // every file is listed
	// top is the first line in view, and scrolls is set when the box, as last
	// drawn, was too short for them all.
	top     int
	scrolls bool
}

// newMediaForm is the box that asks about r.
func (m *Model) newMediaForm(r MediaRequest) *mediaForm {
	f := &mediaForm{showForm: showForm{w: m.work, s: r.showing(), give: m.b.AnswerMedia, canAlways: r.CanAlways}, r: r}
	dir, one := r.oneFolder()
	if one {
		f.folder = m.shortRoot(r.Origin, dir)
	}
	for _, file := range r.Files {
		name := clean(file.Name)
		if !one {
			name = m.shortRoot(r.Origin, file.Path)
		}
		f.names = append(f.names, name)
	}
	return f
}

func (f *mediaForm) update(msg tea.Msg) tea.Cmd {
	if km, ok := msg.(tea.KeyPressMsg); ok {
		switch km.String() {
		case "up", "k":
			f.top = max(f.top-1, 0)
			return nil
		case "down", "j":
			if f.scrolls {
				f.top++ // viewFrom stops it at the end
			}
			return nil
		case "m":
			f.all = true
			return nil
		}
	}
	cmd := f.showForm.update(msg)
	if f.busy {
		f.top = math.MaxInt // how the answer goes is said at the end
	}
	return cmd
}

func (f *mediaForm) answered(msg showAnsweredMsg) bool {
	done := f.showForm.answered(msg)
	if f.err != "" {
		f.top = math.MaxInt
	}
	return done
}

func (f *mediaForm) lines(width int) []string {
	n := len(f.r.Files)
	f.scrolls = false // until viewFrom says so
	lines := append(wrap(f.s.who+" wants to show "+f.s.what+".", width), "")
	if f.folder != "" {
		lines = append(lines, wrap("In "+f.folder, width)...)
	}
	listed := n
	if !f.all {
		listed = min(n, fewFiles)
	}
	for i := range listed {
		lines = append(lines, f.fileLines(i, width)...)
	}
	if listed < n {
		lines = append(lines, "  "+styleDim.Render(fmt.Sprintf("and %d more", n-listed)))
	}
	these, their := fmt.Sprintf("these %d files", n), "their folders"
	if n == 1 {
		these = "this file"
	}
	if f.folder != "" {
		their = "the folder"
	}
	lines = append(lines, "")
	lines = append(lines, wrap("Nearhost will serve "+these+" and nothing else in "+their+".", width)...)
	if f.canAlways {
		lines = append(lines, wrap("Always allow lets "+f.s.who+" show any image, video or audio file it can read there, without asking.", width)...)
	}
	return append(lines, f.outcome(width)...)
}

// fileLines draws file i: its name or path, whole, as the user approves it,
// and as much of its caption as fits after it.
func (f *mediaForm) fileLines(i, width int) []string {
	const indent = 2
	lines := wrap(f.names[i], width-indent)
	if c := oneLine(f.r.Files[i].Caption); c != "" {
		last := &lines[len(lines)-1]
		room := width - indent - ansi.StringWidth(*last)
		if room > 6 { // or no letters of it would show
			*last += styleDim.Render(ansi.Truncate(" · "+c, room, "…"))
		}
	}
	for j := range lines {
		lines[j] = strings.Repeat(" ", indent) + lines[j]
	}
	return lines
}

// viewFrom is the first of the total lines the box shows in its room lines.
func (f *mediaForm) viewFrom(total, room int) int {
	f.scrolls = true
	f.top = min(f.top, total-room)
	return f.top
}

func (f *mediaForm) heading() heading {
	if n := len(f.r.Files); n != 1 {
		return heading{title: fmt.Sprintf("Show %d files?", n)}
	}
	return heading{title: "Show a file?"}
}

func (f *mediaForm) keys() []footerItem {
	items := f.showForm.keys()
	if f.busy || f.err != "" {
		return items
	}
	if !f.all && len(f.r.Files) > fewFiles {
		items = append(items, footerItem{"m", "all files"})
	}
	if f.scrolls {
		items = append(items, footerItem{"↑↓", "scroll"})
	}
	return items
}

// mediaShown tells that media opened without asking, as docShown does.
func (m *Model) mediaShown(msg mediaShownMsg) tea.Cmd {
	text := fmt.Sprintf("%s %s opened %s", RequesterName(msg.requester), docWhere(msg.origin), clean(msg.name))
	// One file with no title goes by its own name, which says it is a file.
	if _, file := documents.MediaKindOf(msg.name); msg.files != 1 || !file {
		text += ", " + plural(msg.files, "file")
	}
	m.logs.note(text + ".")
	return m.showToast(text, false)
}

// collectionText is the line of a served collection, in width cells: what it
// is called, which is what is cut, how many files it has, its server, the
// agent it was approved for, and how long ago it was opened.
func (m *Model) collectionText(c documents.Collection, width int) string {
	const least = 10 // of the name, however long the rest is
	rest := " · " + strings.Join([]string{plural(len(c.Files), "file"), clean(c.Server), RequesterName(c.Requester), age(m.now(), c.Opened)}, " · ")
	return ansi.Truncate(clean(c.Name()), max(width-ansi.StringWidth(rest), least), "…") + rest
}

// openCollection opens the collection's page, as openTree does a tree's
// newest document.
func (m *Model) openCollection(c documents.Collection) tea.Cmd {
	b := m.b
	return m.openServed(fmt.Sprintf("Opened %s from %s.", clean(c.Name()), clean(c.Server)), func() error { return b.OpenMedia(c.ID) })
}
