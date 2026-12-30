package tui

import (
	"slices"
	"strings"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/lipgloss/v2"
)

// newHelp is the footer's help, in the brand's colours.
func newHelp() help.Model {
	h := help.New()
	h.ShortSeparator = footerSep
	brandHelp(&h)
	return h
}

// brandHelp gives the footer's help the colours of the palette in use.
func brandHelp(h *help.Model) {
	h.Styles.ShortKey = styleBeacon
	h.Styles.ShortDesc = styleDim
	h.Styles.ShortSeparator = styleDim
	h.Styles.Ellipsis = styleDim
}

// bindings are footer items as key bindings, for the help to draw. Each
// key is drawn as a control that presses it, and so is what it does, which
// presses the item's first key; the items in untaggedHelp are drawn plain.
func bindings(items []footerItem) []key.Binding {
	out := make([]key.Binding, len(items))
	for i, it := range items {
		k, label := it.key, it.label
		if parts := keyParts(it.key); !untaggedHelp[it.key] && parts[0].key != "" {
			var sb strings.Builder
			for _, p := range parts {
				if p.key == "" {
					sb.WriteString(p.text)
				} else {
					sb.WriteString(tagKey(p.key, p.text))
				}
			}
			k, label = sb.String(), tagKey(parts[0].key, it.label)
		}
		out[i] = key.NewBinding(key.WithKeys(it.key), key.WithHelp(k, label))
	}
	return out
}

// untaggedHelp are the help's items that are not keys, but what the mouse
// does: a click on one does nothing.
var untaggedHelp = map[string]bool{"drag": true, "2click": true, "click": true, "wheel": true}

// keyPart is a piece of a footer item's key as drawn: its text, and the
// key a click on it presses, or "" for a slash between two keys.
type keyPart struct{ text, key string }

// keyGlyphs are the keys drawn as a glyph or a short name, by what is
// drawn.
var keyGlyphs = map[string]string{"↑": "up", "↓": "down", "←": "left", "→": "right", "pgdn": "pgdown"}

// keyParts splits a footer item's key into the keys it names: ↑↓ into up
// and down, ←→ and ←/→ into left and right, j/k into j and k, and s/esc
// into s and esc, with each slash a part of its own that presses nothing.
// A single key is one part.
func keyParts(k string) []keyPart {
	name := func(s string) string {
		if g, ok := keyGlyphs[s]; ok {
			return g
		}
		return s
	}
	if k == "/" || !strings.Contains(k, "/") {
		runes := []rune(k)
		arrows := len(runes) > 1
		for _, r := range runes {
			if _, ok := keyGlyphs[string(r)]; !ok {
				arrows = false
			}
		}
		if !arrows {
			return []keyPart{{k, name(k)}}
		}
		parts := make([]keyPart, len(runes))
		for i, r := range runes {
			parts[i] = keyPart{string(r), name(string(r))}
		}
		return parts
	}
	var parts []keyPart
	for i, s := range strings.Split(k, "/") {
		if i > 0 {
			parts = append(parts, keyPart{"/", ""})
		}
		parts = append(parts, keyPart{s, name(s)})
	}
	return parts
}

// helpGroup is a column of the full help.
type helpGroup struct {
	title string
	keys  []key.Binding
}

// helpGroups are every key of the main screen, in four columns. Two
// columns hold the first two and the last two: the mouse's long group sits
// over the short nearhost one, so the help still fits 20 rows. A longer
// description can widen its group, and then four columns take a wider window.
var helpGroups = []helpGroup{
	{"move · mouse", bindings([]footerItem{{"j/k", "up and down"}, {"h/esc", "home, no filter"}, {"tab", "routes, rows"}, {"/", "filter by name"},
		{"drag", "copy text"}, {"2click", "copy a word"}, {"2click", "open a row"}, {"click", "open an address"},
		{"wheel", "scroll or move"}})},
	{"nearhost", bindings([]footerItem{{"n", "add project"}, {"p", "review request"}, {"N", "notifications"}, {"A", "always allow"}, {"l", "full-screen log"}, {"?", "close help"}, {"q", "quit"}})},
	{"project", bindings([]footerItem{{"enter", "start or stop"}, {"o", "open in browser"}, {"e", "edit"}, {"d", "remove"}, {"y", "copy advice"},
		{"i", "show or hide ignored ports"},
		{"r", "re-read .nearhostrc"}, {"a", "review .nearhostrc"}})},
	{"server", bindings([]footerItem{{"s", "add server"}, {"r", "reconnect"}, {"c", "connect or drop"}, {"e", "edit"}, {"d", "remove"},
		{"tab", "always allowed"}, {"enter", "collapse"}, {"x", "revoke or remove"}})},
}

// mainHelp are the main screen's keys that work: helpGroups, without N on a
// core that lists no notifications.
func (m *Model) mainHelp() []helpGroup {
	if m.b.Inbox().Listed {
		return helpGroups
	}
	groups := slices.Clone(helpGroups)
	for i := range groups {
		groups[i].keys = slices.DeleteFunc(slices.Clone(groups[i].keys), func(b key.Binding) bool { return b.Keys()[0] == "N" })
	}
	return groups
}

// helpKeyWidth is the width of the keys' column in the full help.
const helpKeyWidth = 7

// helpGap is the cells of space between the full help's columns.
const helpGap = 1

// groupWidth is the width of a group's cells: the keys' column and the
// longest description.
func groupWidth(g helpGroup) int {
	w := lipgloss.Width(g.title)
	kw := keyWidth(g)
	for _, b := range g.keys {
		w = max(w, kw+lipgloss.Width(b.Help().Desc))
	}
	return w
}

// keyWidth is the width of a group's keys' column: helpKeyWidth, or more
// for a group with a longer key, such as shift+tab.
func keyWidth(g helpGroup) int {
	w := helpKeyWidth
	for _, b := range g.keys {
		w = max(w, lipgloss.Width(b.Help().Key)+1)
	}
	return w
}

// helpColumns is the full help's layout for a window of width: its columns,
// each a list of groups stacked top to bottom. The four groups sit side by
// side when they fit whole, and in two columns of two otherwise.
func helpColumns(width int) [][]helpGroup { return helpColumnsOf(helpGroups, width) }

// helpColumnsOf is helpColumns for the keys of groups.
func helpColumnsOf(groups []helpGroup, width int) [][]helpGroup {
	wide := 1 // the cell at the left
	for _, g := range groups {
		wide += groupWidth(g) + helpGap
	}
	if wide-helpGap <= width {
		cols := make([][]helpGroup, len(groups))
		for i, g := range groups {
			cols[i] = []helpGroup{g}
		}
		return cols
	}
	half := len(groups) / 2
	return [][]helpGroup{groups[:half], groups[half:]}
}

// helpRows is how many rows the full help takes in a window of width: the
// tallest column, each group with its title.
func helpRows(width int) int { return helpRowsOf(helpGroups, width) }

// helpRowsOf is helpRows for the keys of groups.
func helpRowsOf(groups []helpGroup, width int) int {
	rows := 0
	for _, col := range helpColumnsOf(groups, width) {
		n := 0
		for _, g := range col {
			n += len(g.keys) + 1
		}
		rows = max(rows, n)
	}
	return rows
}

// fullHelp draws every key in columns, each as wide as its longest line.
func (m *Model) fullHelp() string { return m.helpOf(m.mainHelp()) }

// helpOf draws the keys of groups in columns.
func (m *Model) helpOf(groups []helpGroup) string {
	rows := helpRowsOf(groups, m.width)
	var cols []string
	for _, col := range helpColumnsOf(groups, m.width) {
		w := 0
		for _, g := range col {
			w = max(w, groupWidth(g))
		}
		var lines []string
		for _, g := range col {
			lines = append(lines, fit(styleTitle.Render(g.title), w))
			for _, b := range g.keys {
				h := b.Help()
				lines = append(lines, fit(styleBeacon.Render(fit(h.Key, keyWidth(g)))+styleDim.Render(h.Desc), w))
			}
		}
		for len(lines) < rows {
			lines = append(lines, strings.Repeat(" ", w))
		}
		cols = append(cols, strings.Join(lines, "\n"), strings.Repeat(" ", helpGap))
	}
	block := lipgloss.JoinHorizontal(lipgloss.Top, cols[:len(cols)-1]...)
	out := strings.Split(block, "\n")
	for i, l := range out {
		out[i] = " " + fit(l, m.width-1)
	}
	return strings.Join(out, "\n")
}
