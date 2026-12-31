package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const (
	// boxWidth is the width of a form's box, and boxHeight the least height
	// of a form with steps, in a window that has room for them; a form with
	// more to say grows the box as far as the window allows.
	boxWidth, boxHeight = 76, 22
	// wideBoxWidth is the width of the box of a form with a table to show,
	// in a window that has room for it.
	wideBoxWidth = 96
)

// wideForm is a form drawn in the wide box.
type wideForm interface {
	wide() bool
}

// boxed is what is drawn in a box: a form, the quit box, or the password box.
type boxed interface {
	lines(width int) []string
	keys() []footerItem
	heading() heading
}

// viewer is a box that says which part of a body taller than its room is
// shown: total is the body's lines, and room the lines there are for them.
type viewer interface {
	viewFrom(total, room int) int
}

// pinner is a form with lines that stay above the keys while its others
// scroll, such as what an answer would allow. pinned gives them for a box
// with room lines for both.
type pinner interface {
	pinned(width, room int) []string
}

// boxInner is the cells across inside f's box: the width of its lines.
func (m *Model) boxInner(f boxed) int {
	_, inner := m.boxWidths(f)
	return inner
}

// boxWidths are the width of f's box and of the lines inside it.
func (m *Model) boxWidths(f boxed) (w, inner int) {
	w = boxWidth
	if wf, ok := f.(wideForm); ok && wf.wide() {
		w = wideBoxWidth
	}
	w = min(w, m.width-4)
	return w, w - 6 // the edges, and two cells of space inside each
}

// formBox draws f, the open form, quit box or password box, in a box over
// base, the screen drawn faint behind it: a terminal has no transparency, so
// dimming is redrawing.
func (m *Model) formBox(base string, f boxed) string {
	w, inner := m.boxWidths(f)
	body := f.lines(inner)
	hd := f.heading()
	title := styleTitle.Render(hd.title)
	if hd.step != "" {
		title += styleDim.Render(" · " + hd.step)
	}
	place := ""
	if hd.of > 0 {
		place = styleDim.Render(fmt.Sprintf("%d of %d", hd.at, hd.of))
	}
	top := []string{spread(title, place, inner)}
	if hd.of > 0 {
		top = append(top, progress(hd.at, hd.of, inner))
	}
	top = append(top, "")
	const below = 2 // a blank line and the keys
	var pinned []string
	if p, ok := f.(pinner); ok {
		pinned = p.pinned(inner, m.height-2-2-len(top)-below)
	}
	// A form with steps keeps one height from step to step; a box without,
	// such as the password box or a question, is as tall as what it says.
	h := len(top) + len(body) + len(pinned) + below + 2
	if hd.of > 0 {
		h = max(boxHeight, h)
	}
	h = min(h, m.height-2)
	room := h - 2 - len(top) - len(pinned) - below
	// A body taller than its room scrolls to keep the selected row in
	// view, with a scrollbar on the box's right edge. A few lines below
	// the row stay in view too, where what it does is said.
	var bar []string
	if len(body) > room && room > 0 {
		from := min(max(selectedLine(body)+scrollMargin-room+1, 0), len(body)-room)
		if v, ok := f.(viewer); ok {
			from = v.viewFrom(len(body), room)
		}
		bar = scrollbarOf(from, room, len(body), room)
		body = body[from : from+room]
	}
	for len(body) < room {
		body = append(body, "")
	}
	// The keys come once viewFrom has said whether the body scrolls.
	keys := m.help
	keys.SetWidth(inner)
	var items []footerItem
	if f != m.form || !m.guarding() {
		items = f.keys() // a request box shows its keys once its guard ends
	}
	body = append(body, pinned...)
	lines := append(append(top, body...), "", keys.ShortHelpView(bindings(items)))
	for i, l := range lines {
		lines[i] = fit(l, inner)
	}
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colourBoxEdge).
		Padding(0, 2).Width(w).Render(strings.Join(lines, "\n"))
	if bar != nil {
		rows := strings.Split(box, "\n")
		for i, b := range bar {
			// The edge keeps its colour; only the glyph becomes the thumb.
			if r := &rows[1+len(top)+i]; b != " " {
				at := strings.LastIndex(*r, edge)
				*r = (*r)[:at] + thumb + (*r)[at+len(edge):]
			}
		}
		box = strings.Join(rows, "\n")
	}
	x, y := (m.width-w)/2, max((m.height-h)/2, 1)
	return lipgloss.NewCompositor(
		lipgloss.NewLayer(faint(base)),
		lipgloss.NewLayer(box).X(x).Y(y).Z(1),
	).Render()
}

// scrollMargin is how many lines below the selected row a scrolled form
// keeps in view.
const scrollMargin = 3

// selectedLine is the index of the line drawn with a selection's mark: ▌
// on a row of a table, ▸ before a choice in a list. It is -1 with none.
func selectedLine(lines []string) int {
	for i, l := range lines {
		text := ansi.Strip(l)
		if strings.Contains(text, "▌") || strings.HasPrefix(strings.TrimLeft(text, " "), "▸ ") {
			return i
		}
	}
	return -1
}

// progress is a bar width cells long, filled at of at.
func progress(at, of, width int) string {
	filled := width * at / of
	return styleBeacon.Render(strings.Repeat("━", filled)) + styleFaint.Render(strings.Repeat("━", width-filled))
}

// faint redraws s in the faint colour, its own colours dropped.
func faint(s string) string {
	lines := strings.Split(ansi.Strip(s), "\n")
	for i, l := range lines {
		lines[i] = styleFaint.Render(l)
	}
	return strings.Join(lines, "\n")
}
