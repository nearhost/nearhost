package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
)

// cellsOf is s parsed into cells, as the screen is.
func cellsOf(s string) []uv.Line {
	return uv.NewStyledString(s).Lines(ansi.WcWidth)
}

// drawWith makes the model read the screen as s, as if it had drawn it: the
// cells a click is matched against are cached for the content of the screen.
func drawWith(m *Model, s string) {
	m.drawn = drawnScreen{content: m.content(), lines: cellsOf(s)}
}

// Every kind of tag reads back as the action it was drawn with.
func TestTagsRoundTrip(t *testing.T) {
	cases := []struct {
		tagged string
		want   action
	}{
		{tagKey("enter", "enter start"), action{kind: actKey, key: "enter"}},
		{tagKey("/", "/ filter"), action{kind: actKey, key: "/"}},
		{tagKey("?", "? help"), action{kind: actKey, key: "?"}},
		{tagKey("shift+tab", "shift+tab back"), action{kind: actKey, key: "shift+tab"}},
		{tagItem("rows", "project:my app", "my app"), action{kind: actItem, list: "rows", id: "project:my app"}},
		{tagItem("choices", "3", "the fourth"), action{kind: actItem, list: "choices", id: "3"}},
		{tagField("form", "name", 7, "a name/with a slash"), action{kind: actField, list: "form", id: "name", at: 7}},
		{tagScroll("log", "│"), action{kind: actScroll, list: "log"}},
	}
	for _, c := range cases {
		lines := cellsOf("  " + c.tagged + "  ")
		for x := 2; x < 2+ansi.StringWidth(c.tagged); x++ {
			if got, ok := tagAt(lines, point{x, 0}); !ok || got != c.want {
				t.Errorf("cell %d of %q reads %+v, %v; want %+v", x, ansi.Strip(c.tagged), got, ok, c.want)
			}
		}
		if got, ok := tagAt(lines, point{0, 0}); ok {
			t.Errorf("the cell before %q reads %+v", ansi.Strip(c.tagged), got)
		}
		if got, ok := tagAt(lines, point{2 + ansi.StringWidth(c.tagged), 0}); ok {
			t.Errorf("the cell after %q reads %+v", ansi.Strip(c.tagged), got)
		}
	}
	if _, ok := tagAt(cellsOf(tagKey("q", "q")), point{0, 5}); ok {
		t.Error("a row off the screen reads as a tag")
	}
}

// A web address is not a tag, nor is one with a kind it does not know, or
// with a part it needs left empty.
func TestParseTagRejectsWebLinks(t *testing.T) {
	for _, u := range []string{"https://x.test", "http://x.test", "", "nearhost-ui:", "nearhost-ui:what/x", "nearhost-ui:field/a/b/x",
		"nearhost-ui:key/", "nearhost-ui:item//1", "nearhost-ui:item/rows/", "nearhost-ui:field//name/0", "nearhost-ui:field/form//0",
		"nearhost-ui:scroll/"} {
		if a, ok := parseTag(u); ok {
			t.Errorf("parseTag(%q) = %+v", u, a)
		}
	}
}

// A tag is not an address: linkAt finds none on it, and a click there opens
// nothing.
func TestLinkAtIgnoresTags(t *testing.T) {
	lines := cellsOf(tagKey("enter", "enter start"))
	for x := range 11 {
		if url, _, _, _ := linkAt(lines, point{x, 0}); url != "" {
			t.Errorf("cell %d opens %q", x, url)
		}
	}
	m, _, opened := clickModel(t)
	drawWith(m, tagKey("enter", "enter start"))
	run(m, click(m, 3, 0))
	if len(*opened) != 0 {
		t.Errorf("a click on a tag opened %v", *opened)
	}
}

// A click on a tagged key presses the key.
func TestClickOnATaggedKeyPressesIt(t *testing.T) {
	m, _, _ := clickModel(t)
	drawWith(m, "  "+tagKey("?", "? help"))
	run(m, click(m, 2, 0))
	if !m.showHelp {
		t.Error("a click on the ? key did not open the help")
	}
}

// What goes to the terminal keeps the web links and loses the tags, and
// shows the same text.
func TestUntagKeepsWebLinks(t *testing.T) {
	line := tagKey("q", "q quit") + "  " + lipgloss.NewStyle().Hyperlink("https://shop.test").Render("shop.test") +
		"  " + tagItem("rows", "a b", lipgloss.NewStyle().Bold(true).Render("row"))
	got := untag(line)
	if strings.Contains(got, "nearhost-ui:") {
		t.Errorf("a tag reached the terminal: %q", got)
	}
	if !strings.Contains(got, ansi.SetHyperlink("https://shop.test")) {
		t.Errorf("the web link was lost: %q", got)
	}
	if ansi.Strip(got) != ansi.Strip(line) {
		t.Errorf("the text changed: %q, want %q", ansi.Strip(got), ansi.Strip(line))
	}
	// "q quit  " is cells 0 to 7, and shop.test 8 to 16.
	for x, c := range cellsOf(got)[0] {
		want := ""
		if x >= 8 && x < 17 {
			want = "https://shop.test"
		}
		if c.Link.URL != want {
			t.Errorf("cell %d links to %q, want %q", x, c.Link.URL, want)
		}
	}
	// A link may end with ST as well as BEL.
	st := "\x1b]8;id=1;nearhost-ui:key/q\x1b\\q\x1b]8;;\x1b\\ \x1b]8;;https://a.test\x1b\\a\x1b]8;;\x1b\\"
	if got := untag(st); strings.Contains(got, "nearhost-ui:") || !strings.Contains(got, "https://a.test") || ansi.Strip(got) != "q a" {
		t.Errorf("untag of links ended by ST is %q", got)
	}
	if plain := "no tags \x1b[1mhere\x1b[0m"; untag(plain) != plain {
		t.Errorf("untag changed a line with no tags: %q", untag(plain))
	}
}

// keyPress makes the key its name names.
func TestKeyPressNames(t *testing.T) {
	for _, n := range []string{"enter", "esc", "tab", "shift+tab", "space", "up", "down", "left", "right", "backspace",
		"pgup", "pgdown", "ctrl+r", "q", "/", "?", "n", "G", "1"} {
		if got := keyPress(n).String(); got != n {
			t.Errorf("keyPress(%q) is %q", n, got)
		}
	}
	if got := keyPress("space").Text; got != " " {
		t.Errorf("space types %q", got)
	}
}

// With the alert open, a click on one of its keys presses the key, and a
// click anywhere else does nothing.
func TestAlertTakesOnlyItsControls(t *testing.T) {
	m, _, _ := clickModel(t)
	m.showAlert(homeKey, bindRefused())
	drawWith(m, "  "+tagKey("esc", "esc close")+"  enter")
	run(m, click(m, 11, 0))
	if m.alertBox == nil {
		t.Fatal("a click beside the alert's keys closed it")
	}
	run(m, click(m, 3, 0))
	if m.alertBox != nil {
		t.Error("a click on the alert's esc key did not close it")
	}
}

// A click on a control between the two clicks on an address in log text
// means the second does not open it.
func TestClickOnAControlEndsAnAddressClick(t *testing.T) {
	m, _, opened := clickModel(t)
	m.logs.noteOn(m.sel, "GET https://evil.example/a done")
	x, y := find(t, m, "https://evil.example/a")
	run(m, click(m, x+3, y))
	// A control that does nothing yet, drawn at the start of the top row.
	drawWith(m, tagScroll("log", "x")+m.content())
	run(m, click(m, 0, 0))
	m.drawn = drawnScreen{}
	run(m, click(m, x+3, y))
	if len(*opened) != 0 {
		t.Errorf("the address opened after a click between: %v", *opened)
	}
}
