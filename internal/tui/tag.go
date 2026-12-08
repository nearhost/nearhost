package tui

import (
	"net/url"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// A control the mouse can click is drawn inside a terminal hyperlink in a
// scheme of Nearhost's own, which says what a click there does. The tag is
// read back from the cells of the screen when the button is released, and
// taken out of what goes to the terminal, which never sees one.

// tagScheme starts the address of every tag.
const tagScheme = "nearhost-ui:"

// actionKind is what sort of thing a tagged cell does.
type actionKind int

const (
	actKey    actionKind = iota + 1 // presses a key
	actItem                         // picks a row of a list
	actField                        // puts the cursor in a field
	actScroll                       // scrolls an area
)

// tagKinds are the names of the kinds in a tag, in the order of the kinds.
var tagKinds = [...]string{actKey: "key", actItem: "item", actField: "field", actScroll: "scroll"}

// action is what a tagged cell does. key is set for actKey; list and id
// for actItem (id is a row key or an index as text); list, id and at
// (the rune index the cell shows) for actField; list for actScroll.
type action struct {
	kind          actionKind
	key, list, id string
	at            int
}

// tag draws s inside a hyperlink to the tag of kind with parts.
func tag(kind actionKind, s string, parts ...string) string {
	return tagOpen(kind, parts...) + s + ansi.ResetHyperlink()
}

// tagOpen starts a hyperlink to the tag of kind with parts; what follows
// it, up to ansi.ResetHyperlink, is the tag's.
func tagOpen(kind actionKind, parts ...string) string {
	var sb strings.Builder
	sb.WriteString(tagScheme)
	sb.WriteString(tagKinds[kind])
	for _, p := range parts {
		sb.WriteByte('/')
		sb.WriteString(url.PathEscape(p))
	}
	return ansi.SetHyperlink(sb.String())
}

// tagLines draws each line that is not blank as a click on the item id of
// list, padded to width so the click reaches the line's end.
func tagLines(list, id string, lines []string, width int) []string {
	open := tagOpen(actItem, list, id)
	out := make([]string, len(lines))
	for i, l := range lines {
		if l == "" {
			continue
		}
		out[i] = open + l + strings.Repeat(" ", max(width-ansi.StringWidth(l), 0)) + ansi.ResetHyperlink()
	}
	return out
}

// tagKey is s drawn as a click on key.
func tagKey(key, s string) string { return tag(actKey, s, key) }

// tagItem is s drawn as a click on the item id of list.
func tagItem(list, id, s string) string { return tag(actItem, s, list, id) }

// tagField is s drawn as a click in the field id of list, at the rune at.
func tagField(list, id string, at int, s string) string {
	return tag(actField, s, list, id, strconv.Itoa(at))
}

// tagScroll is s drawn as a click that scrolls area.
func tagScroll(area, s string) string { return tag(actScroll, s, area) }

// parseTag is the action a tag's address stands for, and false for any
// other address.
func parseTag(u string) (action, bool) {
	rest, ok := strings.CutPrefix(u, tagScheme)
	if !ok {
		return action{}, false
	}
	fields := strings.Split(rest, "/")
	parts := make([]string, 0, len(fields)-1)
	for _, f := range fields[1:] {
		p, err := url.PathUnescape(f)
		if err != nil {
			return action{}, false
		}
		parts = append(parts, p)
	}
	switch fields[0] {
	case tagKinds[actKey]:
		if len(parts) == 1 && parts[0] != "" {
			return action{kind: actKey, key: parts[0]}, true
		}
	case tagKinds[actItem]:
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return action{kind: actItem, list: parts[0], id: parts[1]}, true
		}
	case tagKinds[actField]:
		if len(parts) == 3 && parts[0] != "" && parts[1] != "" {
			if at, err := strconv.Atoi(parts[2]); err == nil {
				return action{kind: actField, list: parts[0], id: parts[1], at: at}, true
			}
		}
	case tagKinds[actScroll]:
		if len(parts) == 1 && parts[0] != "" {
			return action{kind: actScroll, list: parts[0]}, true
		}
	}
	return action{}, false
}

// tagAt is the action of the tag at p, and false where there is none.
func tagAt(lines []uv.Line, p point) (action, bool) {
	if p.y < 0 || p.y >= len(lines) || p.x < 0 || p.x >= len(lines[p.y]) {
		return action{}, false
	}
	return parseTag(lines[p.y][p.x].Link.URL)
}

// untag is content without its tags: each hyperlink to a tag becomes the
// end of a hyperlink, so the text keeps no link, and the terminal never
// sees one. Links to web addresses stay as they are.
func untag(content string) string {
	const start = "\x1b]8;"
	if !strings.Contains(content, tagScheme) {
		return content
	}
	var sb strings.Builder
	sb.Grow(len(content))
	rest := content
	for {
		i := strings.Index(rest, start)
		if i < 0 {
			break
		}
		// The sequence is \x1b]8;params;address, ended by BEL or ST.
		body := rest[i+len(start):]
		end, size := strings.IndexByte(body, '\a'), 1
		upTo := body
		if end >= 0 {
			upTo = body[:end] // an ST is only the end if it comes first
		}
		if st := strings.Index(upTo, "\x1b\\"); st >= 0 {
			end, size = st, 2
		}
		if end < 0 {
			break
		}
		seq := rest[:i+len(start)+end+size]
		sb.WriteString(rest[:i])
		_, address, _ := strings.Cut(body[:end], ";")
		if strings.HasPrefix(address, tagScheme) {
			sb.WriteString(ansi.ResetHyperlink())
		} else {
			sb.WriteString(seq[i:])
		}
		rest = rest[len(seq):]
	}
	sb.WriteString(rest)
	return sb.String()
}

// keyPress is the key press its name names, as tea.Key's String names it:
// "enter", "esc", "tab", "shift+tab", "space", "up", "down", "left",
// "right", "backspace", "pgup", "pgdown", ctrl+ and a character, or one
// character.
func keyPress(name string) tea.KeyPressMsg {
	switch name {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEsc}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "shift+tab":
		return tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "left":
		return tea.KeyPressMsg{Code: tea.KeyLeft}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	case "pgup":
		return tea.KeyPressMsg{Code: tea.KeyPgUp}
	case "pgdown":
		return tea.KeyPressMsg{Code: tea.KeyPgDown}
	}
	if c, ok := strings.CutPrefix(name, "ctrl+"); ok && len([]rune(c)) == 1 {
		return tea.KeyPressMsg{Code: []rune(c)[0], Mod: tea.ModCtrl}
	}
	r := []rune(name)
	if len(r) != 1 {
		return tea.KeyPressMsg{}
	}
	return tea.KeyPressMsg{Code: r[0], Text: name}
}
