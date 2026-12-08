package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/engine"
)

// A click on a footer key, or on what the key does, acts as the key.
func TestClickFooterKeyActsAsTheKey(t *testing.T) {
	for _, dx := range []int{0, len("enter ")} {
		f := newFake(t, sampleConfig())
		f.setState("website", engine.ProjectStatus{State: engine.StateRunning})
		m := sized(f)
		m.sel = rowKey(rowProject, "website")
		x, y := find(t, m, "enter stop")
		run(m, click(m, x+dx, y))
		if strings.Join(f.stopped, " ") != "website" {
			t.Errorf("a click %d cells into enter stop stopped %v", dx, f.stopped)
		}
	}
}

// Each glyph of a footer item that is several keys acts as its own key, and
// the slash between two keys does nothing.
func TestClickEachGlyphOfAMultiKeyItem(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	press(m, "/")
	x, y := find(t, m, "↑↓ move")
	start := m.sel
	run(m, click(m, x+1, y))
	if m.sel == start {
		t.Fatal("a click on ↓ left the selection where it was")
	}
	run(m, click(m, x, y))
	if m.sel != start {
		t.Errorf("a click on ↑ selected %q, want %q", m.sel, start)
	}

	m = sized(newFake(t, sampleConfig()))
	press(m, "?")
	x, y = find(t, m, "j/k    up and down")
	run(m, click(m, x+1, y))
	if m.filtering || m.sel != homeKey {
		t.Errorf("a click on the slash of j/k filtered %v, selected %q", m.filtering, m.sel)
	}
	run(m, click(m, x, y))
	if m.sel == homeKey {
		t.Error("a click on j did not move the selection down")
	}
	run(m, click(m, x+2, y))
	if m.sel != homeKey {
		t.Errorf("a click on k selected %q", m.sel)
	}
}

// In the narrowest window, the keys the footer still shows act at their
// places, and ? more opens the help.
func TestClickNarrowFooter(t *testing.T) {
	f := newFake(t, sampleConfig())
	m := New(f, "/work/here")
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: 24})
	m.sel = rowKey(rowProject, "myapp")
	x, y := find(t, m, "d remove")
	run(m, click(m, x, y))
	if _, ok := m.form.(*confirmForm); !ok {
		t.Fatalf("a click on d remove opened %T", m.form)
	}
	x, y = find(t, m, "n keep")
	run(m, click(m, x, y))
	if m.form != nil {
		t.Fatalf("a click on n keep left %T open", m.form)
	}
	x, y = find(t, m, "? more")
	run(m, click(m, x+2, y))
	if !m.showHelp {
		t.Error("a click on ? more did not open the help")
	}
}

// The keys at the foot of a box act as the keys: in a form, the alert and
// the password box. The alert's text does nothing.
func TestClickBoxKeys(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	press(m, "s")
	x, y := find(t, m, "esc cancel")
	run(m, click(m, x, y))
	if m.form != nil {
		t.Errorf("a click on esc cancel left %T open", m.form)
	}

	m.showAlert(homeKey, bindRefused())
	x, y = find(t, m, "HTTPS port 443 needs permission")
	run(m, click(m, x+2, y))
	if m.alertBox == nil {
		t.Fatal("a click on the alert's text closed it")
	}
	x, y = find(t, m, "enter close")
	run(m, click(m, x+1, y))
	if m.alertBox != nil {
		t.Error("a click on enter close left the alert open")
	}

	done := askFor(m, "Why.", nil)
	x, y = find(t, m, "esc cancel")
	run(m, click(m, x, y))
	if m.password != nil {
		t.Error("a click on esc cancel left the password box open")
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("the cancelled box answered with no error")
		}
	default:
		t.Error("the cancelled box gave no answer")
	}
}

// A request box that has only just opened draws no keys, and a click where
// they will be does nothing, as a key press does nothing.
func TestClickDuringAskGuard(t *testing.T) {
	m, f, _ := projectFormModel(t)
	stopClock(m)
	settle(m, func() tea.Msg { return passMsg{passReq(m)} })
	opened := m.now
	m.now = func() time.Time { return opened().Add(time.Second) }
	x, y := find(t, m, "y yes")
	m.now = opened
	if strings.Contains(screen(m), "y yes") {
		t.Fatal("the box shows its keys while its guard lasts")
	}
	run(m, click(m, x, y))
	if got := f.passthroughCalls(); len(got) != 0 {
		t.Errorf("a click during the guard answered: %v", got)
	}
}

// With the help open, a click on a key in it acts as the key. The mouse's
// gestures it lists are not keys, and are not drawn as controls.
func TestClickHelpKeys(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	press(m, "?")
	lines := m.screenLines()
	for _, text := range []string{"drag   copy text", "2click copy a word", "2click open a row", "click  open an address", "wheel  scroll or move"} {
		x, y := find(t, m, text)
		for dx := range len(text) {
			if a, ok := tagAt(lines, point{x + dx, y}); ok {
				t.Errorf("cell %d of %q is a control: %+v", dx, text, a)
			}
		}
	}
	x, y := find(t, m, "q      quit")
	run(m, click(m, x, y))
	if m.quitBox == nil && !m.quitting {
		t.Error("a click on q in the help did not quit")
	}
}

// In the full-screen log, a click on a footer key acts as the key.
func TestClickLogViewFooterKey(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	press(m, "l")
	if m.logView == nil {
		t.Fatal("l did not open the log")
	}
	x, y := find(t, m, "? keys")
	run(m, click(m, x, y))
	if !m.showHelp {
		t.Error("a click on ? keys did not open the log's help")
	}
	x, y = find(t, m, "q      back")
	run(m, click(m, x, y))
	if m.logView != nil {
		t.Error("a click on q back in the log's help left the log open")
	}
}

// The terminal is sent no tag, though the footer is drawn with them, and
// the web links stay.
func TestViewSendsNoTags(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	run(m, func() tea.Msg { return startedMsg{} })
	m.sel = rowKey(rowProject, "website")
	if _, ok := tagAt(m.screenLines(), point{2, m.height - 1}); !ok {
		t.Fatal("the footer is drawn with no tags")
	}
	content := m.View().Content
	if strings.Contains(content, tagScheme) {
		t.Error("a tag reached the terminal")
	}
	if !strings.Contains(content, ";https://") {
		t.Error("the project's web link is gone")
	}
}

// A click on a control, then one on the same cell once it is no longer a
// control, is not a double-click, and copies no word.
func TestClickOnAGoneControlCopiesNoWord(t *testing.T) {
	m, _, _ := clickModel(t)
	drawWith(m, tagScroll("log", "word"))
	run(m, click(m, 1, 0))
	drawWith(m, "word")
	if got := clipboard(click(m, 1, 0)); got != "" {
		t.Errorf("the click copied %q", got)
	}
}

// A double-click on a key presses it once: on a running project's enter
// stop it stops the project and does not start it again, though the
// footer then says enter start in the same place.
func TestDoubleClickOnAKeyPressesItOnce(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.setState("website", engine.ProjectStatus{State: engine.StateRunning})
	m := sized(f)
	stopClock(m)
	m.sel = rowKey(rowProject, "website")
	x, y := find(t, m, "enter stop")
	run(m, click(m, x, y))
	f.setState("website", engine.ProjectStatus{State: engine.StateStopped})
	wantScreen(t, m, "enter start")
	run(m, click(m, x, y))
	if strings.Join(f.stopped, " ") != "website" || len(f.started) != 0 {
		t.Errorf("stopped %v, started %v", f.stopped, f.started)
	}
}

// A double-click on a key that closes a box closes it, and the second
// click does nothing to what the box covered, even a control.
func TestDoubleClickOnABoxKeyStopsAtTheBox(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	stopClock(m)
	press(m, "s")
	x, y := find(t, m, "esc cancel")
	run(m, click(m, x, y))
	if m.form != nil {
		t.Fatalf("a click on esc cancel left %T open", m.form)
	}
	// What the box covered there is the help's key.
	lines := strings.Split(m.content(), "\n")
	lines[y] = strings.Repeat(" ", x) + tagKey("?", "? help")
	drawWith(m, strings.Join(lines, "\n"))
	if got := clipboard(click(m, x, y)); got != "" {
		t.Errorf("the second click copied %q", got)
	}
	if m.showHelp || m.form != nil {
		t.Errorf("the second click acted: help %v, form %T", m.showHelp, m.form)
	}
	// A click after the double-click's time does act.
	wait(m, time.Second)
	run(m, click(m, x, y))
	if !m.showHelp {
		t.Error("a later click on the control did nothing")
	}
}

// sideRow is where the sidebar row that shows text is on the screen.
func sideRow(t *testing.T, m *Model, text string) (int, int) {
	t.Helper()
	for y, l := range strings.Split(screen(m), "\n") {
		if i := strings.Index(l, text); i >= 0 && ansi.StringWidth(l[:i]) < m.sideWidth() {
			return ansi.StringWidth(l[:i]), y
		}
	}
	t.Fatalf("%q is not in the sidebar:\n%s", text, screen(m))
	return 0, 0
}

// A click on a row of the sidebar selects it: a project, a server, Home
// and the pinned rows.
func TestClickSidebarRowSelects(t *testing.T) {
	for _, c := range []struct{ text, key string }{
		{"website", rowKey(rowProject, "website")},
		{"mini", rowKey(rowServer, "mini")},
		{"passthroughs", "passthroughs"},
		{"documents", "documents"},
		{"home", homeKey},
	} {
		m := sized(newFake(t, sampleConfig()))
		m.sel = rowKey(rowProject, "myapp")
		x, y := sideRow(t, m, c.text)
		run(m, click(m, x+1, y))
		if m.sel != c.key {
			t.Errorf("a click on %q selected %q, want %q", c.text, m.sel, c.key)
		}
		// Anywhere along the row.
		m.sel = rowKey(rowProject, "myapp")
		run(m, click(m, m.sideWidth()-1, y))
		if m.sel != c.key {
			t.Errorf("a click at the end of the %q row selected %q, want %q", c.text, m.sel, c.key)
		}
	}
}

// A double-click on a server's row collapses it, and another expands it.
func TestDoubleClickServerCollapses(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	stopClock(m)
	x, y := sideRow(t, m, "mini")
	run(m, click(m, x, y))
	if m.collapsed["mini"] {
		t.Fatal("one click collapsed the server")
	}
	run(m, click(m, x, y))
	if !m.collapsed["mini"] || m.sel != rowKey(rowServer, "mini") {
		t.Fatalf("a double-click left collapsed=%v, selected %q", m.collapsed["mini"], m.sel)
	}
	m.now = func() time.Time { return time.Now().Add(time.Hour) }
	stopClock(m)
	run(m, click(m, x, y))
	run(m, click(m, x, y))
	if m.collapsed["mini"] {
		t.Error("a second double-click did not expand the server")
	}
}

// A double-click on a running project leaves it running and selected.
func TestDoubleClickRunningProjectDoesNotStop(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.setState("website", engine.ProjectStatus{State: engine.StateRunning})
	m := sized(f)
	stopClock(m)
	x, y := sideRow(t, m, "website")
	run(m, click(m, x, y))
	run(m, click(m, x, y))
	if len(f.stopped) != 0 || len(f.started) != 0 {
		t.Errorf("stopped %v, started %v", f.stopped, f.started)
	}
	if m.sel != rowKey(rowProject, "website") {
		t.Errorf("selected %q", m.sel)
	}
}

// A double-click on a project row copies no word.
func TestDoubleClickRowCopiesNoWord(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	stopClock(m)
	x, y := sideRow(t, m, "website")
	run(m, click(m, x+1, y))
	if got := clipboard(click(m, x+1, y)); got != "" {
		t.Errorf("the double-click copied %q", got)
	}
}

// One notch of the wheel over the sidebar moves the selection as down and up
// do, over a row or a blank line, and leaves the log where selectRow put it.
func TestWheelOverSidebarMovesSelection(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	_, y := sideRow(t, m, "website")
	m.scroll = 5
	m.Update(tea.MouseWheelMsg{X: 3, Y: y, Button: tea.MouseWheelDown})
	if m.sel != rowKey(rowServer, config.LocalServer) {
		t.Fatalf("selected %q after one notch down", m.sel)
	}
	if m.scroll != 0 {
		t.Fatalf("the log kept its scroll %d after the selection moved", m.scroll)
	}
	m.Update(tea.MouseWheelMsg{X: 3, Y: y, Button: tea.MouseWheelDown})
	if m.sel != rowKey(rowProject, "website") || m.scroll != 0 {
		t.Fatalf("selected %q, scroll %d", m.sel, m.scroll)
	}
	// The blank line under Home.
	m.Update(tea.MouseWheelMsg{X: 3, Y: bodyTop + 1, Button: tea.MouseWheelUp})
	if m.sel != rowKey(rowServer, config.LocalServer) {
		t.Errorf("a notch up over the blank line selected %q", m.sel)
	}
	// Over the main panel the wheel still scrolls the log.
	m.sel = rowKey(rowProject, "website")
	for i := 0; i < 10; i++ {
		m.logs.add(goldenEntry(i, goldenAt), m.sel)
	}
	m.scroll = 0
	m.Update(tea.MouseWheelMsg{X: m.mainX() + 5, Y: bodyTop + 3, Button: tea.MouseWheelUp})
	if m.sel != rowKey(rowProject, "website") {
		t.Errorf("the wheel over the main panel moved the selection to %q", m.sel)
	}
	if m.scroll != 3 {
		t.Errorf("a notch up over the main panel left the log's scroll at %d, want 3", m.scroll)
	}
}

// The tags behind an open box are gone, so only the box's own controls act.
func TestNoTagsBehindABox(t *testing.T) {
	m, _ := serverFormModel(t)
	x, y := sideRow(t, m, "website")
	if a, ok := tagAt(m.screenLines(), point{x + 1, y}); ok {
		t.Errorf("the sidebar row behind the form has the tag %v", a)
	}
	q, _ := askingModel(t)
	press(q, "q")
	x, y = sideRow(t, q, "website")
	if a, ok := tagAt(q.screenLines(), point{x + 1, y}); ok {
		t.Errorf("the sidebar row behind the quit box has the tag %v", a)
	}
}

// With a form open, a click on a sidebar row behind it does nothing: the
// tags behind a box are gone, so the selection and the form stay.
func TestClickBehindABoxDoesNothing(t *testing.T) {
	m, _ := serverFormModel(t)
	sel, form := m.sel, m.form
	x, y := sideRow(t, m, "website")
	run(m, click(m, x+1, y))
	if m.sel != sel || m.form != form {
		t.Errorf("a click behind the form left sel %q and form %T, was %q and %T", m.sel, m.form, sel, form)
	}
	// The same while the quit box is open.
	q, _ := askingModel(t)
	press(q, "q")
	sel = q.sel
	x, y = sideRow(t, q, "website")
	run(q, click(q, x+1, y))
	if q.sel != sel || q.quitBox == nil {
		t.Errorf("a click behind the quit box left sel %q (was %q), box open %v", q.sel, sel, q.quitBox != nil)
	}
}

// While filtering, a click on a filtered row selects it.
func TestClickFilterLine(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	press(m, "/")
	for _, r := range "app" {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	x, y := sideRow(t, m, "myapp")
	run(m, click(m, x, y))
	if m.sel != rowKey(rowProject, "myapp") {
		t.Errorf("selected %q", m.sel)
	}
}

// mainRow is where text is in the main panel, right of the sidebar.
func mainRow(t *testing.T, m *Model, text string) (int, int) {
	t.Helper()
	for y, l := range strings.Split(screen(m), "\n") {
		if i := strings.Index(l, text); i >= 0 && ansi.StringWidth(l[:i]) >= m.sideWidth() {
			return ansi.StringWidth(l[:i]), y
		}
	}
	t.Fatalf("%q is not in the main panel:\n%s", text, screen(m))
	return 0, 0
}

// A click on a route row gives the routes the focus with that route
// selected, as tab and the arrows do, and the footer has the routes' keys.
// A double-click selects it and does nothing more: no role changes.
func TestClickRouteRowEntersRouteFocus(t *testing.T) {
	f := newFake(t, sampleConfig())
	m := sized(f)
	stopClock(m)
	m.sel = rowKey(rowProject, "myapp")
	x, y := mainRow(t, m, "vite (VITE_PORT)")
	run(m, click(m, x, y))
	if !m.routeFocus || m.routeRow != 1 {
		t.Fatalf("a click on the vite route left focus %v, row %d", m.routeFocus, m.routeRow)
	}
	if got := footer(m); !strings.Contains(got, "space loopback/ignore") || !strings.Contains(got, "w web") {
		t.Errorf("footer %q lacks the routes' keys", got)
	}
	run(m, click(m, x, y))
	p, _ := m.cfg.Project("myapp")
	if !m.routeFocus || m.routeRow != 1 || m.editing || f.edit.edits != 0 || p.Routes[1].Role != config.RoleLoopback {
		t.Errorf("a double-click left focus %v, row %d, editing %v, %d edits, role %s",
			m.routeFocus, m.routeRow, m.editing, f.edit.edits, p.Routes[1].Role)
	}
	// The ignored route, shown now the routes have the focus, is a row too,
	// at either end of it.
	wait(m, time.Second)
	_, y = mainRow(t, m, "3306")
	run(m, click(m, m.width-2, y))
	if m.routeRow != 2 {
		t.Errorf("a click on the ignored route selected row %d", m.routeRow)
	}
}

// The first column of a route row that is not selected, where the selected
// row has its beacon, is part of the row.
func TestClickRouteRowFirstColumn(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	m.sel = rowKey(rowProject, "myapp")
	_, y := mainRow(t, m, "vite (VITE_PORT)")
	x, _ := mainRow(t, m, "port")
	run(m, click(m, x-1, y))
	if !m.routeFocus || m.routeRow != 1 {
		t.Errorf("a click on the row's first column left focus %v, row %d", m.routeFocus, m.routeRow)
	}
}

// A click on a document row selects it, and a double-click opens it, as
// enter does.
func TestDoubleClickDocumentOpensIt(t *testing.T) {
	m, f := docsPanelModel(t)
	stopClock(m)
	x, y := mainRow(t, m, "plans/x.md")
	run(m, click(m, x, y))
	if !m.passFocus || m.passRow != 1 || m.passSel != "tree l2" {
		t.Fatalf("a click left focus %v, row %d, sel %q", m.passFocus, m.passRow, m.passSel)
	}
	if got := f.documentTreeCalls(); len(got) != 0 {
		t.Fatalf("one click made the calls %q", got)
	}
	run(m, click(m, x, y))
	if got := f.documentTreeCalls(); !slices.Equal(got, []string{"open l2"}) {
		t.Errorf("a double-click made the calls %q", got)
	}
	// The row's second line is part of it.
	wait(m, time.Second)
	_, y = mainRow(t, m, "from apollo")
	run(m, click(m, x, y))
	if m.passRow != 3 {
		t.Errorf("a click on the last row's second line selected row %d", m.passRow)
	}
}
