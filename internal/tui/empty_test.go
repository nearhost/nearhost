package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/transport"
)

// With nothing to serve, the window is the first-run screen: the mark in
// half blocks over the name, what to do, and the machine.
func TestFirstRunScreen(t *testing.T) {
	m := sized(newFake(t, &config.Config{}))
	lines := strings.Split(screen(m), "\n")
	if len(lines) != 30 {
		t.Fatalf("drew %d lines", len(lines))
	}
	for i, l := range lines {
		if ansi.StringWidth(l) != 100 {
			t.Errorf("line %d is %d cells wide", i, ansi.StringWidth(l))
		}
	}
	at := -1
	for i, l := range lines {
		if strings.Contains(l, "▄█▀   ███") {
			at = i - 3
		}
	}
	if at < 0 {
		t.Fatalf("no mark:\n%s", screen(m))
	}
	for i, want := range []string{"▀█▄      ", "  ▀█▄    ", "  ▄█▀ ▄▄▄", "▄█▀   ███", "", "nearhost"} {
		if !lineHas(lines[at+i], want) {
			t.Errorf("line %d is %q, want %q", at+i, lines[at+i], want)
		}
	}
	if col := strings.Index(lines[at+5], "nearhost"); col != 46 {
		t.Errorf("the name starts at %d, want it centred at 46", col)
	}
	wantScreen(t, m, "local CA  ● trusted", "proxy     ◐ starting")
	if s := screen(m); strings.Contains(s, "home") || strings.Contains(s, "│") {
		t.Errorf("the first-run screen has a sidebar:\n%s", s)
	}
	if strings.Contains(screen(m), "https://nearhost.localhost") {
		t.Error("the page is linked before the proxy has started")
	}
	run(m, func() tea.Msg { return startedMsg{} })
	wantScreen(t, m, "proxy     ● https :443 · http :80", "page      https://nearhost.localhost:6327")
	if !strings.Contains(m.View().Content, "\x1b]8;;https://nearhost.localhost:6327") {
		t.Error("the page address is not a link")
	}
}

// With no web port, there is nothing to link to.
func TestFirstRunScreenWithoutAWebPort(t *testing.T) {
	f := newFake(t, &config.Config{})
	f.webPort = 0
	m := sized(f)
	run(m, func() tea.Msg { return startedMsg{} })
	wantScreen(t, m, "proxy     ● https :443 · http :80")
	if strings.Contains(screen(m), "https://nearhost.localhost") {
		t.Errorf("the page is linked without a web port:\n%s", screen(m))
	}
}

// Where the terminal says its cells are about twice as tall as usual, the
// first-run screen draws the mark in 2 rows so it keeps its shape.
func TestFirstRunScreenTallCells(t *testing.T) {
	m := sized(newFake(t, &config.Config{}))
	m.Update(uv.CellSizeEvent{Width: 13, Height: 52})
	lines := strings.Split(screen(m), "\n")
	at := -1
	for i, l := range lines {
		if strings.Contains(l, "▀▀█▄▄") {
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("no short mark:\n%s", screen(m))
	}
	for i, want := range []string{"▄▄█▀▀ ▄▄▄", "", "nearhost"} {
		if !lineHas(lines[at+1+i], want) {
			t.Errorf("line %d is %q, want %q", at+1+i, lines[at+1+i], want)
		}
	}
	m.Update(uv.CellSizeEvent{Width: 13, Height: 28})
	if s := screen(m); !strings.Contains(s, "▄█▀   ███") {
		t.Errorf("usual cells did not bring the full mark back:\n%s", s)
	}
}

// The short mark takes over from cells 8/3 as tall as wide, where the two
// marks are equally far from square; a terminal that does not know its cell
// size keeps the full one.
func TestCellsTall(t *testing.T) {
	for _, c := range []struct {
		w, h int
		want bool
	}{{8, 16, false}, {10, 23, false}, {3, 8, false}, {3, 9, true}, {13, 52, true}, {0, 0, false}, {0, 20, false}} {
		if got := cellsTall(c.w, c.h); got != c.want {
			t.Errorf("cellsTall(%d, %d) = %v, want %v", c.w, c.h, got, c.want)
		}
	}
}

// lineHas reports whether line holds want, or is blank when want is empty.
func lineHas(line, want string) bool {
	if want == "" {
		return strings.TrimSpace(line) == ""
	}
	return strings.Contains(line, want)
}

// Keys and clicks for rows that are not shown do nothing.
func TestFirstRunScreenIgnoresRowKeys(t *testing.T) {
	cfg := &config.Config{Servers: []config.Server{{Name: "mini", SSHHost: "mini.lan"}}}
	f := newFake(t, cfg)
	m := sized(f)
	for _, k := range []string{"j", "j", "d", "e", "enter"} {
		press(m, k)
	}
	click(m, 3, bodyTop+3)
	if m.sel != homeKey || m.form != nil {
		t.Errorf("selected %q, form %T", m.sel, m.form)
	}
	press(m, "n")
	if _, ok := m.form.(*projectForm); !ok {
		t.Errorf("n opened %T", m.form)
	}
}

// emptyAt is the first-run screen in a window of w by h, after the proxy
// failed to start with a long reason.
func emptyAt(t *testing.T, w, h int, failed bool) *Model {
	t.Helper()
	m := New(newFake(t, &config.Config{}), "/work/here")
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	if failed {
		m.Update(startedMsg{errors.New("listen tcp 127.0.0.1:443: bind: address already in use, and nothing else can say why it is so")})
	} else {
		m.Update(startedMsg{})
	}
	return m
}

// assertEmptyFits fails unless the screen is exactly h lines of at most w
// cells with the footer as its last line.
func assertEmptyFits(t *testing.T, m *Model, w, h int, footer string) {
	t.Helper()
	lines := strings.Split(screen(m), "\n")
	if len(lines) != h {
		t.Errorf("%dx%d: drew %d lines:\n%s", w, h, len(lines), strings.Join(lines, "\n"))
	}
	for i, l := range lines {
		if ansi.StringWidth(l) > w {
			t.Errorf("%dx%d: line %d is %d cells wide", w, h, i, ansi.StringWidth(l))
		}
	}
	if foot := strings.Join(lines[max(len(lines)-m.footerHeight(), 0):], "\n"); !strings.Contains(foot, footer) {
		t.Errorf("%dx%d: the footer is %q, want %q", w, h, foot, footer)
	}
}

// A proxy that failed to start adds lines to the first-run screen; it still
// fits the window and keeps the footer.
func TestEmptyFitsWithProxyError(t *testing.T) {
	for _, sz := range [][2]int{{80, 20}, {80, 24}} {
		assertEmptyFits(t, emptyAt(t, sz[0], sz[1], true), sz[0], sz[1], "add project")
	}
}

// The full help takes rows from the first-run screen, which gives up its
// mark and blank lines first.
func TestEmptyHelpFits(t *testing.T) {
	for _, sz := range [][2]int{{80, 20}, {80, 24}, {100, 20}} {
		m := emptyAt(t, sz[0], sz[1], true)
		press(m, "?")
		assertEmptyFits(t, m, sz[0], sz[1], "close help")
	}
}

// With a server configured and nothing to serve, c connects the server and
// opens the main screen on it, so that an agent there can reach Nearhost and
// ask to add its project.
func TestFirstRunScreenConnectsTheServer(t *testing.T) {
	f := newFake(t, &config.Config{Servers: []config.Server{{Name: "leto", SSHHost: "leto"}}})
	m := sized(f)
	wantScreen(t, m, "Nothing to serve yet.", "c  connect a server, so its agents reach Nearhost",
		" n add project · s add server · c connect server · ? help · q quit")
	settle(m, press(m, "c"))
	if got := f.edit.connected; len(got) != 1 || got[0] != "leto" {
		t.Fatalf("connected %v, want [leto]", got)
	}
	if m.empty() || m.sel != rowKey(rowServer, "leto") {
		t.Fatalf("empty %v, selected %q", m.empty(), m.sel)
	}
	wantScreen(t, m, "▾ leto", "Connecting leto.")
}

// With several servers, c asks which one to connect.
func TestFirstRunScreenPicksTheServerToConnect(t *testing.T) {
	f := newFake(t, &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo"}, {Name: "leto", SSHHost: "leto"}}})
	m := sized(f)
	press(m, "c")
	wantScreen(t, m, "Connect a server", "▸ apollo", "leto")
	settle(m, press(m, "esc"))
	if m.form != nil || !m.empty() || len(f.edit.connected) != 0 {
		t.Fatalf("esc left form %T, empty %v, connected %v", m.form, m.empty(), f.edit.connected)
	}
	press(m, "c")
	press(m, "down")
	wantScreen(t, m, "▸ leto")
	settle(m, press(m, "enter"))
	if got := f.edit.connected; len(got) != 1 || got[0] != "leto" {
		t.Fatalf("connected %v, want [leto]", got)
	}
	if m.form != nil || m.empty() || m.sel != rowKey(rowServer, "leto") {
		t.Fatalf("form %T, empty %v, selected %q", m.form, m.empty(), m.sel)
	}
}

// With no server, there is nothing for c to connect.
func TestFirstRunScreenWithoutAServerHasNoConnect(t *testing.T) {
	f := newFake(t, &config.Config{})
	m := sized(f)
	if strings.Contains(screen(m), "connect") {
		t.Errorf("offers to connect with no server:\n%s", screen(m))
	}
	settle(m, press(m, "c"))
	if m.form != nil || !m.empty() || len(f.edit.connected) != 0 {
		t.Fatalf("c gave form %T, empty %v, connected %v", m.form, m.empty(), f.edit.connected)
	}
}

// r on the first-run screen tries the proxy again when it failed to start,
// as on Home, and a second r while that start runs starts nothing.
func TestFirstRunScreenRetriesTheProxy(t *testing.T) {
	f := newFake(t, &config.Config{})
	f.startErrs = []error{nil}
	m := proxyDown(t, f, errBoom)
	wantScreen(t, m, "✕ proxy  down", "r tries again")
	first := press(m, "r")
	if first == nil {
		t.Fatal("r did nothing on the first-run screen")
	}
	if second := press(m, "r"); second != nil {
		t.Error("a second r started another retry")
	}
	run(m, first)
	if f.startCalls != 1 {
		t.Fatalf("Start called %d times, want 1", f.startCalls)
	}
	if strings.Contains(screen(m), "tries again") {
		t.Errorf("the hint stays after a good retry:\n%s", screen(m))
	}
}

// With nothing wrong, r on the first-run screen does nothing.
func TestFirstRunScreenIgnoresRWithoutAProblem(t *testing.T) {
	f := newFake(t, &config.Config{})
	m := sized(f)
	run(m, func() tea.Msg { return startedMsg{} })
	if cmd := press(m, "r"); cmd != nil {
		t.Error("r acted with nothing to retry")
	}
	if f.startCalls != 0 {
		t.Errorf("Start called %d times", f.startCalls)
	}
}

// A server that cannot connect shows on the first-run screen with r and y,
// and both act there as on Home.
func TestFirstRunScreenRetriesAndCopiesForAServer(t *testing.T) {
	cfg := &config.Config{Servers: []config.Server{{Name: "vps", SSHHost: "deploy@vps.example"}}}
	f := newFake(t, cfg)
	f.servers["vps"] = transport.StatusAuthFailed
	f.srvErrs["vps"] = "Permission denied (publickey)"
	m := sized(f)
	wantScreen(t, m, "r retry now · y copy command")
	run(m, press(m, "r"))
	if strings.Join(f.edit.reconnected, ",") != "vps" {
		t.Errorf("reconnected %v", f.edit.reconnected)
	}
	if got := clipboardOf(press(m, "y")); got != "ssh deploy@vps.example" {
		t.Errorf("copied %q", got)
	}
}

// A server added from the first-run screen is selected while the screen
// stays first-run; r and y there still do what Home's do: r retries the
// proxy and the failing servers, and leaves the added one alone, and y
// copies the ssh command.
func TestFirstRunScreenKeysActAsHomeWhateverIsSelected(t *testing.T) {
	cfg := &config.Config{Servers: []config.Server{
		{Name: "vps", SSHHost: "deploy@vps.example"},
		{Name: "box", SSHHost: "box.lan"},
	}}
	f := newFake(t, cfg)
	f.servers["vps"] = transport.StatusAuthFailed
	f.srvErrs["vps"] = "Permission denied (publickey)"
	f.servers["box"] = transport.StatusConnected
	f.startErrs = []error{nil}
	m := proxyDown(t, f, errBoom)
	m.Update(serverAddedMsg{srv: config.Server{Name: "box", SSHHost: "box.lan"}})
	if !m.empty() || m.sel != rowKey(rowServer, "box") {
		t.Fatalf("empty %v, selected %q", m.empty(), m.sel)
	}
	run(m, press(m, "r"))
	if f.startCalls != 1 {
		t.Errorf("Start called %d times, want 1", f.startCalls)
	}
	if got := strings.Join(f.edit.reconnected, ","); got != "vps" {
		t.Errorf("reconnected %q, want vps", got)
	}
	if got := clipboardOf(press(m, "y")); got != "ssh deploy@vps.example" {
		t.Errorf("copied %q", got)
	}
}

// An agent that has opened something needs the sidebar's passthroughs and
// documents rows, so the first-run screen gives way until it closes.
func TestFirstRunGivesWayWhileAgentsHaveSomethingOpen(t *testing.T) {
	f := newFake(t, &config.Config{})
	m := sized(f)
	if !m.empty() {
		t.Fatal("the first-run screen is not drawn with nothing open")
	}
	f.passes = []engine.Passthrough{{PassthroughSpec: engine.PassthroughSpec{ID: "p1", Server: config.LocalServer, Requester: "codex", Remote: 5173},
		Local: 5173, Opened: m.now()}}
	if m.empty() {
		t.Fatal("the first-run screen hides an open passthrough")
	}
	wantScreen(t, m, "home", "passthroughs", "documents")
	f.passes = nil
	if !m.empty() {
		t.Fatal("the first-run screen does not return when the passthrough closes")
	}
}

// The empty screen's mark is the prompt mark: a chevron in the accent
// pointing at a dot in the text colour, low on the right, as on the 64
// grid. Both shapes are 9 cells wide, in the half blocks the arch used.
func TestMarkIsThePromptMark(t *testing.T) {
	restoreDark(t)
	usePalette(darkPalette)
	for _, c := range []struct {
		name  string
		lines []string
		want  []string
		// chevron and dot are each line's runs in the accent and the
		// text colour.
		chevron, dot []string
	}{
		{"markLines", markLines,
			[]string{"▀█▄      ", "  ▀█▄    ", "  ▄█▀ ▄▄▄", "▄█▀   ███"},
			[]string{"▀█▄", "▀█▄", "▄█▀", "▄█▀"},
			[]string{"", "", "▄▄▄", "███"}},
		{"shortMarkLines", shortMarkLines,
			[]string{"▀▀█▄▄    ", "▄▄█▀▀ ▄▄▄"},
			[]string{"▀▀█▄▄", "▄▄█▀▀"},
			[]string{"", "▄▄▄"}},
	} {
		if len(c.lines) != len(c.want) {
			t.Fatalf("%s has %d lines, want %d", c.name, len(c.lines), len(c.want))
		}
		for i, l := range c.lines {
			plain := ansi.Strip(l)
			if plain != c.want[i] {
				t.Errorf("%s[%d] is %q, want %q", c.name, i, plain, c.want[i])
			}
			if w := ansi.StringWidth(l); w != 9 {
				t.Errorf("%s[%d] is %d cells wide, want 9", c.name, i, w)
			}
			for _, arch := range []string{"▄█████▄", "▄█▀▀▀▀▀█▄", "██     ██"} {
				if strings.Contains(plain, arch) {
					t.Errorf("%s[%d] still draws the arch: %q", c.name, i, plain)
				}
			}
			if !strings.Contains(l, fgOf(darkPalette.beacon)+"m"+c.chevron[i]) {
				t.Errorf("%s[%d]'s chevron %q is not in the accent: %q", c.name, i, c.chevron[i], l)
			}
			if c.dot[i] != "" && !strings.Contains(l, fgOf(darkPalette.text)+"m"+c.dot[i]) {
				t.Errorf("%s[%d]'s dot %q is not in the text colour: %q", c.name, i, c.dot[i], l)
			}
		}
	}
}

// A click on a server in the connect form selects it; a double-click only
// selects it too, as connecting starts something and takes enter.
func TestClickConnectFormSelectsOnly(t *testing.T) {
	f := newFake(t, &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo"}, {Name: "leto", SSHHost: "leto"}}})
	m := sized(f)
	stopClock(m)
	press(m, "c")
	x, y := find(t, m, "leto")
	settle(m, click(m, x, y))
	wantScreen(t, m, "▸ leto")
	settle(m, click(m, x, y))
	if m.form == nil || len(f.edit.connected) != 0 {
		t.Fatalf("a double-click on leto left form %T, connected %v", m.form, f.edit.connected)
	}
	settle(m, press(m, "enter"))
	if got := f.edit.connected; len(got) != 1 || got[0] != "leto" {
		t.Fatalf("connected %v, want [leto]", got)
	}
}
