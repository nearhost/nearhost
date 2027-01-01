package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/safetext"
)

// fewFiles is how many of a request's files its box lists before m.
const fewFiles = 4

// showing is r as the box that answers it and the log need it.
func (r MediaRequest) showing() showing {
	return showing{showMedia, r.ID, r.Origin, RequesterName(r.Requester) + " " + docWhere(r.Origin), r.what()}
}

// what names the files in a sentence: as the agent did or, for several with
// no title, by how many there are.
func (r MediaRequest) what() string {
	if n := r.named(); n != "" {
		return n
	}
	return plural(len(r.Files), "file")
}

// named is what the agent calls the files: their title or, without one, the
// only file's name. It is "" for several files with no title.
func (r MediaRequest) named() string {
	if t := agentWords(r.Title); t != "" {
		return t
	}
	if len(r.Files) == 1 {
		return safetext.Visible(r.Files[0].Name)
	}
	return ""
}

// oneFolder is the folder every file of r is in; ok is false when they are in
// several.
func (r MediaRequest) oneFolder() (dir string, ok bool) {
	for i, f := range r.Files {
		// Not path.Dir, which drops a slash of a share's //srv/share.
		d := f.Path[:strings.LastIndex(f.Path, "/")+1]
		if len(d) > 1 {
			d = strings.TrimSuffix(d, "/")
		}
		if i == 0 {
			dir = d
		} else if d != dir {
			return "", false
		}
	}
	return dir, true
}

// fewLines is the least the title and the files get of a short box.
const fewLines = 3

// mediaForm asks whether to show media for an agent. It lists the files, the
// first fewFiles until m. In a window too short for them the title and the
// files scroll, and what Nearhost says an answer would do stays in view.
//
// What the agent wrote can't pass for another file or for Nearhost's words:
// it never starts a line at the left margin (see hang).
type mediaForm struct {
	showForm
	r MediaRequest
	// folder is the folder the files are in, as the box shows it, or "" when
	// they are in several, and names is each file's name, or whole path then.
	folder string
	names  []string
	all    bool // every file is listed
	// top is the first line in view, unless atEnd is set, which keeps the
	// last one in view however tall the box is. scrolls is set when the box,
	// as last drawn, was too short for them all.
	top            int
	atEnd, scrolls bool
}

// newMediaForm is the box that asks about r. Always allow waits for pinned.
func (m *Model) newMediaForm(r MediaRequest) *mediaForm {
	f := &mediaForm{showForm: showForm{w: m.work, s: r.showing(), give: m.b.AnswerMedia}, r: r}
	dir, one := r.oneFolder()
	if one {
		f.folder = safetext.Visible(m.shortPath(r.Origin, dir))
	}
	for _, file := range r.Files {
		name := safetext.Visible(file.Name)
		if !one {
			name = safetext.Visible(m.shortPath(r.Origin, file.Path))
		}
		f.names = append(f.names, name)
	}
	return f
}

func (f *mediaForm) update(msg tea.Msg) tea.Cmd {
	if km, ok := msg.(tea.KeyPressMsg); ok {
		switch km.String() {
		case "up", "k":
			if f.scrolls {
				f.top, f.atEnd = max(f.top-1, 0), false
			}
			return nil
		case "down", "j":
			if f.scrolls {
				f.top++ // viewFrom stops it at the end
			}
			return nil
		case "m":
			f.all = f.all || f.canList()
			return nil
		}
	}
	cmd := f.showForm.update(msg)
	if f.busy {
		f.atEnd = true // how the answer goes is said there
	}
	return cmd
}

func (f *mediaForm) answered(msg showAnsweredMsg) bool {
	done := f.showForm.answered(msg)
	if f.err != "" {
		f.atEnd = true
	}
	return done
}

// canList reports whether m may be offered, and taken: there are more files to
// list, and nothing is said of an answer, which they would push out of view.
func (f *mediaForm) canList() bool {
	return !f.all && len(f.r.Files) > fewFiles && !f.busy && f.err == ""
}

func (f *mediaForm) lines(width int) []string {
	n := len(f.r.Files)
	f.scrolls = false // until viewFrom says so
	plain := lipgloss.NewStyle()
	what := seg{styleTitle, f.r.named()}
	if what.text == "" {
		what = seg{plain, f.s.what}
	}
	lines := append(hang(0, width, seg{plain, f.s.who + " wants to show "}, what, seg{plain, "."}), "")
	if f.folder != "" {
		lines = append(lines, hang(0, width, seg{plain, "In " + f.folder})...)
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
	return append(lines, f.outcome(width)...)
}

// fileLines draws file i: its name or path, whole, as the user approves it,
// and as much of its caption as fits after it.
func (f *mediaForm) fileLines(i, width int) []string {
	lines := hang(2, width, seg{lipgloss.NewStyle(), f.names[i]})
	if c := agentWords(f.r.Files[i].Caption); c != "" {
		last := &lines[len(lines)-1]
		room := width - ansi.StringWidth(*last)
		if room > 6 { // or no letters of it would show
			*last += styleDim.Render(ansi.Truncate(" · "+c, room, "…"))
		}
	}
	return lines
}

// pinned are Nearhost's own sentences: what a Yes serves, and what Always
// allow would. In a window too short for the latter, Always allow is neither
// offered nor taken, as nothing then says what it covers.
func (f *mediaForm) pinned(width, room int) []string {
	n := len(f.r.Files)
	these, their := fmt.Sprintf("these %d files", n), "their folders"
	if n == 1 {
		these = "this file"
	}
	if f.folder != "" {
		their = "the folder"
	}
	lines := append([]string{""}, wrap("Nearhost will serve "+these+" and nothing else in "+their+".", width)...)
	f.canAlways = false
	if f.r.CanAlways {
		always := wrap("Always allow lets "+f.s.who+" show any image, video or audio file it can read there, without asking.", width)
		if f.canAlways = len(lines)+len(always)+fewLines <= room; f.canAlways {
			lines = append(lines, always...)
		}
	}
	return lines
}

// viewFrom is the first of the total lines the box shows in its room lines.
func (f *mediaForm) viewFrom(total, room int) int {
	f.scrolls = true
	end := total - room
	if f.atEnd || f.top >= end {
		f.top = end
		// Scrolled back to why an answer failed, it stays there.
		f.atEnd = f.atEnd || f.err != ""
	}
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
	if f.busy {
		return items
	}
	if f.canList() {
		items = append(items, footerItem{"m", "all files"})
	}
	if f.scrolls {
		items = append(items, footerItem{"↑↓", "scroll"})
	}
	return items
}

// mediaShown tells that media opened without asking, as docShown does.
func (m *Model) mediaShown(msg mediaShownMsg) tea.Cmd {
	text := fmt.Sprintf("%s %s opened %s", RequesterName(msg.requester), docWhere(msg.origin), msg.what())
	m.logs.note(text + ".")
	return m.showToast(text, false)
}

// what names the media in a sentence. A title is followed by how many files
// it is for; a name made from the files' says it already.
func (msg mediaShownMsg) what() string {
	if msg.titled {
		return agentWords(msg.name) + ", " + plural(msg.files, "file")
	}
	return clean(msg.name)
}

// collectionName is what c is called, safe to draw with nothing in it hidden:
// its title, or its first file's name.
func collectionName(c documents.Collection) string {
	if c.Title != "" {
		return agentWords(c.Title)
	}
	return safetext.Visible(c.Name())
}

// collectionText is the line of a served collection, in width cells: what it
// is called, which is what is cut, how many files it has, its server, the
// agent it was approved for, and how long ago it was opened.
func (m *Model) collectionText(c documents.Collection, width int) string {
	const least = 10 // of the name, however long the rest is
	rest := " · " + strings.Join([]string{plural(len(c.Files), "file"), clean(c.Server), RequesterName(c.Requester), age(m.now(), c.Opened)}, " · ")
	return ansi.Truncate(collectionName(c), max(width-ansi.StringWidth(rest), least), "…") + rest
}

// openCollection opens the collection's page, as openTree does a tree's
// newest document.
func (m *Model) openCollection(c documents.Collection) tea.Cmd {
	b := m.b
	return m.openServed(fmt.Sprintf("Opened %s from %s.", collectionName(c), clean(c.Server)), func() error { return b.OpenMedia(c.ID) })
}
