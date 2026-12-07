package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/engine"
)

// A click on a toast does nothing to the control under it, which the
// user cannot see; a click on the part of the same control the toast
// leaves showing still presses it.
func TestClickOnAToastPressesNothingUnderIt(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	stopClock(m)
	press(m, "s")
	// Where esc cancel is, with no toast over it.
	x, y := -1, -1
	for row, l := range strings.Split(ansi.Strip(m.content()), "\n") {
		if i := strings.Index(l, "esc cancel"); i >= 0 {
			x, y = ansi.StringWidth(l[:i]), row
		}
	}
	if y < 0 {
		t.Fatalf("no esc cancel:\n%s", screen(m))
	}
	// A toast whose left edge is at the c of cancel, so that it covers
	// cancel and leaves esc showing: its box is the text, the dot and its
	// space, the padding and the edges wide, and ends two cells from the
	// right.
	at := x + len("esc ")
	m.showToast(strings.Repeat("x", m.width-2-at-6), false)
	if got := strings.Split(screen(m), "\n")[y]; !strings.Contains(got, "esc ") || strings.Contains(got, "esc cancel") {
		t.Fatalf("the toast does not cover cancel and leave esc:\n%s", screen(m))
	}
	run(m, click(m, at+2, y))
	if m.form == nil {
		t.Fatal("a click on the toast pressed the esc cancel under it")
	}
	m.Update(tea.MouseWheelMsg{X: at + 2, Y: y, Button: tea.MouseWheelDown})
	if sf := m.form.(*serverForm); sf.step != serverStepHost {
		t.Fatalf("the wheel over the toast acted on the form")
	}
	wait(m, doubleClick*2)
	run(m, click(m, x, y))
	if m.form != nil {
		t.Error("a click on esc, beside the toast, did not cancel the form")
	}
}

// A click on the filter's line gives the filter the keys, as / does, with
// the cursor where the click was; while it has them, a click moves the
// cursor.
func TestClickFilterFieldFocusesIt(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	stopClock(m)
	press(m, "/")
	typeText(m, "app")
	press(m, "enter")
	if m.filtering {
		t.Fatal("the filter kept the keys after enter")
	}
	x, y := sideRow(t, m, "/ app")
	run(m, click(m, x+len("/ a"), y)) // on the first p
	if !m.filtering {
		t.Fatal("a click on the filter did not give it the keys")
	}
	if got := m.filter.Position(); got != 1 {
		t.Errorf("the cursor is at %d, want 1", got)
	}
	typeText(m, "z")
	if got := m.filter.Value(); got != "azpp" {
		t.Errorf("typing after the click made %q", got)
	}
	wait(m, doubleClick*2)
	x, y = sideRow(t, m, "/ azpp")
	run(m, click(m, x+len("/ "), y)) // on the a
	if !m.filtering || m.filter.Position() != 0 {
		t.Errorf("a click while filtering left filtering %v, cursor %d", m.filtering, m.filter.Position())
	}
	wait(m, doubleClick*2)
	run(m, click(m, x, y)) // on the slash: the cursor goes to the end
	if !m.filtering || m.filter.Position() != len("azpp") {
		t.Errorf("a click on the slash left filtering %v, cursor %d", m.filtering, m.filter.Position())
	}
}

// The wheel over the filter's lines moves the sidebar's selection, as it
// does over the rest of the sidebar.
func TestWheelOverFilterMovesSelection(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	press(m, "/")
	typeText(m, "app")
	m.selectRow(rowKey(rowProject, "myapp"))
	for _, text := range []string{"/ app", "match"} {
		_, y := sideRow(t, m, text)
		before := m.sel
		m.Update(tea.MouseWheelMsg{X: 3, Y: y, Button: tea.MouseWheelUp})
		if m.sel == before {
			t.Errorf("a notch up over %q left the selection at %q", text, m.sel)
		}
		m.selectRow(rowKey(rowProject, "myapp"))
	}
}

// A triple-click on a key presses it once: the clicks after the first, in
// a quick run on the same key, do nothing, however many there are.
func TestTripleClickOnAKeyPressesItOnce(t *testing.T) {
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
	run(m, click(m, x, y))
	run(m, click(m, x, y))
	if strings.Join(f.stopped, " ") != "website" || len(f.started) != 0 {
		t.Errorf("stopped %v, started %v", f.stopped, f.started)
	}
	// Once the run is over, a click presses the key again.
	wait(m, doubleClick*2)
	run(m, click(m, x, y))
	if strings.Join(f.started, " ") != "website" {
		t.Errorf("a later click started %v", f.started)
	}
}

// No cell of log text is a control, on the main panel or in the log view:
// text from a project or the network never decides what a click does.
func TestNoTagOnLogText(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	m.selectRow(rowKey(rowProject, "website"))
	texts := []string{"enter stop the server", "GET https://evil.example/a done", "press q quit now"}
	for _, s := range texts {
		m.logs.noteOn(m.sel, s)
	}
	check := func(state string) {
		t.Helper()
		lines := m.screenLines()
		for _, s := range texts {
			found := false
			for y, l := range strings.Split(ansi.Strip(m.content()), "\n") {
				i := strings.Index(l, s)
				if i < 0 {
					continue
				}
				found = true
				x0 := ansi.StringWidth(l[:i])
				for x := x0; x < x0+ansi.StringWidth(s); x++ {
					if u := lines[y][x].Link.URL; u != "" {
						t.Errorf("%s: cell %d of %q links to %q", state, x-x0, s, u)
					}
				}
			}
			if !found {
				t.Errorf("%s: %q is not on the screen:\n%s", state, s, screen(m))
			}
		}
	}
	check("main panel")
	press(m, "l")
	check("log view")
}

// While quitting, a click on what the quit box drew does nothing: the
// quit box has been answered.
func TestClickOnTheQuitBoxWhileQuittingDoesNothing(t *testing.T) {
	m, _ := askingModel(t)
	press(m, "q")
	m.quitting = true
	if cmd := clickText(t, m, "[ Stop ]"); cmd != nil || m.quitBox == nil {
		t.Errorf("the click acted: command %v, box open %v", cmd != nil, m.quitBox != nil)
	}
}
