package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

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
	for _, text := range []string{"drag   copy text", "2click copy a word", "click  open an address"} {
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
