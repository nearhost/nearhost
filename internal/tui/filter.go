package tui

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// newFilter is the sidebar's filter by name.
func newFilter() textinput.Model {
	in := textinput.New()
	in.Prompt = ""
	in.CharLimit = 64
	brandInput(&in)
	return in
}

// brandInput gives a text input the colours of the palette in use.
func brandInput(in *textinput.Model) {
	st := in.Styles()
	st.Focused.Text = styleText
	st.Blurred.Text = styleText
	st.Cursor.Color = colourBeacon
	st.Cursor.Blink = false
	in.SetStyles(st)
}

// query is what the sidebar is filtered by; empty when it is not.
func (m *Model) query() string { return strings.TrimSpace(m.filter.Value()) }

// matches reports whether a project's name holds the query, ignoring case.
func matches(name, query string) bool {
	at, _ := matchAt(name, query)
	return at >= 0
}

// matchAt is where query first appears in name, ignoring case, and where
// it ends, counted in runes; -1 when it does not appear. Runes are compared
// one by one, so a name whose lower case is longer than it, such as one
// with İ, is never cut inside a rune.
func matchAt(name, query string) (start, end int) {
	rn, rq := []rune(name), []rune(query)
	for i := 0; i+len(rq) <= len(rn); i++ {
		found := true
		for j, q := range rq {
			if unicode.ToLower(rn[i+j]) != unicode.ToLower(q) {
				found = false
				break
			}
		}
		if found {
			return i, i + len(rq)
		}
	}
	return -1, -1
}

// filterKey handles a key while the filter is being typed.
func (m *Model) filterKey(k tea.KeyPressMsg) tea.Cmd {
	switch k.String() {
	case "enter":
		m.filtering = false
		m.filter.Blur()
		return nil
	case "esc":
		m.clearFilter()
		return nil
	case "up", "down":
		return m.action(k.String())
	}
	var cmd tea.Cmd
	m.filter, cmd = m.filter.Update(k)
	m.keepSelectionShown()
	return cmd
}

// clearFilter stops filtering and shows every row again.
func (m *Model) clearFilter() {
	m.filtering = false
	m.filter.Blur()
	m.filter.SetValue("")
}

// keepSelectionShown selects the first row shown when the selected one has
// been filtered out.
func (m *Model) keepSelectionShown() {
	all := m.rows()
	for _, r := range all {
		if r.key() == m.sel {
			return
		}
	}
	for _, r := range all {
		if r.kind == rowProject {
			m.selectRow(r.key())
			return
		}
	}
	if len(all) > 0 {
		m.selectRow(all[0].key())
	}
}

// filterList and filterField name the filter's line in its tags.
const (
	filterList  = "filter"
	filterField = "query"
)

// filterLines are the sidebar's first lines while it is filtered: what is
// typed, and how many projects match. The first is the filter's field: a
// click on a character of what is typed puts the cursor before it, and one
// on the slash or past the text puts it at the end. The second scrolls the
// sidebar, as its blank lines do.
func (m *Model) filterLines(width int) []string {
	value := m.filter.Value()
	end := utf8.RuneCountInString(value)
	typed := textField{value: value, cur: m.filter.Position()}
	line := tagField(filterList, filterField, end, " "+styleBeacon.Render("/")+" ") +
		typed.viewTagged(m.filtering, filterList, filterField)
	if pad := width - ansi.StringWidth(line); pad > 0 {
		line += tagField(filterList, filterField, end, strings.Repeat(" ", pad))
	}
	shown := 0
	for _, r := range m.rows() {
		if r.kind == rowProject {
			shown++
		}
	}
	count := fmt.Sprintf("%d of %d match", shown, len(m.cfg.Projects))
	return []string{
		// Cut short, the line may have lost the end of its last tag.
		fit(line, width) + ansi.ResetHyperlink(),
		tagScroll("sidebar", fit(" "+styleDim.Render(count), width)),
	}
}

// clickFilter gives the filter the keys, as / does, and puts its cursor
// where the click was. While the filter has the keys, a click only moves
// the cursor.
func (m *Model) clickFilter(a action) tea.Cmd {
	if a.id != filterField {
		return nil
	}
	var cmd tea.Cmd
	if !m.filtering {
		if cmd = m.key(keyPress("/")); !m.filtering {
			return cmd
		}
	}
	m.filter.SetCursor(a.at)
	return cmd
}

// highlight draws name in style with the part matching query underlined in
// the beacon colour, as segs.
func highlight(name, query string, style seg) []seg {
	at, end := matchAt(name, query)
	if query == "" || at < 0 {
		return []seg{{style.style, name}}
	}
	rn := []rune(name)
	return []seg{
		{style.style, string(rn[:at])},
		{style.style.Foreground(colourBeacon).Underline(true), string(rn[at:end])},
		{style.style, string(rn[end:])},
	}
}

// pasteLine is the one line of pasted text a single-line input takes: the
// first line that holds anything, with control characters and escape
// sequences replaced by spaces, and the edges trimmed.
func pasteLine(s string) string {
	for _, line := range strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }) {
		if line = strings.TrimSpace(clean(line)); line != "" {
			return line
		}
	}
	return ""
}

// pasteText puts pasted text in the text input that has the focus: the log
// view's search while it is typed in, otherwise the sidebar filter. With
// neither focused it does nothing. The input's own limit applies.
func (m *Model) pasteText(content string) tea.Cmd {
	text := pasteLine(content)
	if text == "" || m.quitting {
		return nil
	}
	if v := m.logView; v != nil {
		if !v.searching {
			return nil
		}
		var cmd tea.Cmd
		v.search, cmd = v.search.Update(tea.PasteMsg{Content: text})
		return cmd
	}
	if !m.filtering {
		return nil
	}
	var cmd tea.Cmd
	m.filter, cmd = m.filter.Update(tea.PasteMsg{Content: text})
	m.keepSelectionShown()
	return cmd
}
