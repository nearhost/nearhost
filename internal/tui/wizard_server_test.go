package tui

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/config"
)

// typeText types s into the model, one key per character.
func typeText(m *Model, s string) {
	for _, r := range s {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// serverFormModel is a model with the add-server form open, and hosts in
// the SSH config.
func serverFormModel(t *testing.T) (*Model, *fakeBackend) {
	t.Helper()
	f := newFake(t, sampleConfig())
	f.forms.hosts = []string{"mini.lan", "apollo", "vps", "app.internal"}
	m := sized(f)
	settle(m, press(m, "s"))
	if _, ok := m.form.(*serverForm); !ok {
		t.Fatalf("s opened %T", m.form)
	}
	return m, f
}

func TestServerFormOffersHostsFromTheSSHConfig(t *testing.T) {
	m, _ := serverFormModel(t)
	// mini.lan is configured already, so it is not offered.
	wantScreen(t, m, "Add server", "host      ▏", "  apollo", "  vps", "  app.internal", "enter next · ↑↓ choose · ←→ move · esc cancel")
	if strings.Contains(screen(m), "mini.lan") {
		t.Error("a configured host was offered")
	}
	typeText(m, "ap")
	if s := screen(m); strings.Contains(s, "vps") || !strings.Contains(s, "apollo") || !strings.Contains(s, "app.internal") {
		t.Errorf("filtering by ap:\n%s", s)
	}
	press(m, "down")
	wantScreen(t, m, "▸ apollo")
	press(m, "enter")
	wantScreen(t, m, "host      apollo", "name      apollo▏", "enter check · ←→ move · esc back")
}

func TestServerFormNamesTheServerAfterItsHost(t *testing.T) {
	m, _ := serverFormModel(t)
	typeText(m, "dev@build.lan:2222")
	press(m, "enter")
	wantScreen(t, m, "name      build.lan▏")
}

func TestServerFormRefusesBadHostsAndNames(t *testing.T) {
	m, _ := serverFormModel(t)
	typeText(m, "-oProxyCommand=x")
	press(m, "enter")
	wantScreen(t, m, "An SSH host cannot be empty, start with - or contain spaces")
	press(m, "ctrl+u")
	typeText(m, "box")
	press(m, "enter")
	for _, name := range []string{"local", "mini", ""} {
		press(m, "ctrl+u")
		typeText(m, name)
		press(m, "enter")
		if _, ok := m.form.(*serverForm); !ok || m.form.(*serverForm).step != serverStepName {
			t.Fatalf("name %q was taken", name)
		}
	}
	wantScreen(t, m, "A server needs a name")
}

func TestServerFormChecksSavesAndSelects(t *testing.T) {
	m, f := serverFormModel(t)
	f.forms.checkErr = errors.New("ssh: connect to host box: Connection refused; run `ssh box` once in a terminal to fix access, then press r to try again")
	typeText(m, "box")
	press(m, "enter")
	cmd := press(m, "enter")
	wantScreen(t, m, "◐ Connecting to box…", "esc back")
	run(m, cmd)
	wantScreen(t, m, "Ssh: connect to host box: Connection refused", "r check again · esc back")
	if len(f.forms.addedSrv) != 0 {
		t.Fatal("a server that failed the check was saved")
	}
	f.forms.checkErr = nil
	run(m, run(m, run(m, press(m, "r")))) // check, save, added
	want := config.Server{Name: "box", SSHHost: "box"}
	if len(f.forms.addedSrv) != 1 || f.forms.addedSrv[0] != want {
		t.Fatalf("saved %+v", f.forms.addedSrv)
	}
	if m.form != nil {
		t.Error("the form stayed open")
	}
	if m.sel != rowKey(rowServer, "box") {
		t.Errorf("selected %q", m.sel)
	}
	wantScreen(t, m, "Added server box.")
}

func TestServerFormBackAndCancel(t *testing.T) {
	m, f := serverFormModel(t)
	typeText(m, "box")
	press(m, "enter")
	cmd := press(m, "enter") // the check begins
	press(m, "esc")          // and is left
	run(m, cmd)
	if len(f.forms.addedSrv) != 0 {
		t.Error("a check that was left saved the server")
	}
	wantScreen(t, m, "name      box▏")
	press(m, "esc")
	wantScreen(t, m, "host      box▏")
	run(m, press(m, "esc"))
	if m.form != nil {
		t.Error("esc on the first step did not close the form")
	}
}

// While a form is open its fields take the keys the main screen uses, except
// ctrl+c.
func TestFormTakesTheKeys(t *testing.T) {
	m, f := serverFormModel(t)
	typeText(m, "qnhs/o")
	wantScreen(t, m, "host      qnhs/o▏")
	if m.quitting || len(f.forms.opened) != 0 || len(f.forms.checked) != 0 {
		t.Error("a shortcut ran while the form was open")
	}
	m.Update(tea.MouseClickMsg{X: 3, Y: bodyTop + 2, Button: tea.MouseLeft})
	if m.sel != homeKey {
		t.Errorf("a click in the sidebar selected %q", m.sel)
	}
	press(m, "ctrl+c")
	if !m.quitting {
		t.Error("ctrl+c did not quit")
	}
}

// The hosts of the SSH config are read in the background, not while the
// interface is drawing.
func TestServerFormReadsHostsInTheBackground(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.forms.hosts = []string{"apollo"}
	m := sized(f)
	load := press(m, "s")
	if load == nil || strings.Contains(screen(m), "apollo") {
		t.Fatal("the hosts were read while opening the form")
	}
	settle(m, load)
	wantScreen(t, m, "  apollo")
}

// A host with any kind of space in it is refused, as nearhost add refuses it.
func TestServerFormRefusesAnySpace(t *testing.T) {
	m, _ := serverFormModel(t)
	typeText(m, "box\u00a0lan")
	press(m, "enter")
	wantScreen(t, m, "An SSH host cannot be empty, start with - or contain spaces")
}

// manyHostsModel is the add-server form with n hosts in the SSH config, named
// h01, h02 and so on.
func manyHostsModel(t *testing.T, n int) *Model {
	t.Helper()
	f := newFake(t, sampleConfig())
	for i := 1; i <= n; i++ {
		f.forms.hosts = append(f.forms.hosts, fmt.Sprintf("h%02d", i))
	}
	m := sized(f)
	settle(m, press(m, "s"))
	return m
}

// hostBoxHeight is the number of lines the form's body takes.
func hostBoxHeight(m *Model) int {
	return len(m.form.(*serverForm).lines(70))
}

func TestServerFormListScrollsWithTheSelection(t *testing.T) {
	m := manyHostsModel(t, 12)
	if s := screen(m); !strings.Contains(s, "h08") || strings.Contains(s, "h09") || !strings.Contains(s, "↓ 4 more") || hasUpNote(s) {
		t.Fatalf("top of the list:\n%s", s)
	}
	for range 8 {
		press(m, "down")
	}
	wantScreen(t, m, "▸ h08", "↓ 4 more")
	press(m, "down") // row 9: the window moves by one
	s := screen(m)
	for _, want := range []string{"▸ h09", "↑ 1 more", "↓ 3 more", "h02"} {
		if !strings.Contains(s, want) {
			t.Errorf("row 9 lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "h01") {
		t.Errorf("h01 still shown:\n%s", s)
	}
	press(m, "down")
	wantScreen(t, m, "▸ h10", "↑ 2 more", "↓ 2 more")
	press(m, "up")
	press(m, "up")
	wantScreen(t, m, "▸ h08", "↑ 2 more", "↓ 2 more") // the window stays until the selection leaves it
	for range 7 {
		press(m, "up")
	}
	s = screen(m)
	if !strings.Contains(s, "▸ h01") || hasUpNote(s) || !strings.Contains(s, "↓ 4 more") {
		t.Errorf("back at the top:\n%s", s)
	}
}

func TestServerFormListKeepsItsHeight(t *testing.T) {
	m := manyHostsModel(t, 12)
	top := hostBoxHeight(m)
	for range 6 {
		press(m, "down")
	}
	mid := hostBoxHeight(m)
	for range 6 {
		press(m, "down")
	}
	if bottom := hostBoxHeight(m); top != mid || mid != bottom {
		t.Errorf("height changed: top %d, middle %d, bottom %d", top, mid, bottom)
	}
	if !strings.Contains(screen(m), "▸ h12") {
		t.Errorf("last row not selected:\n%s", screen(m))
	}
}

func TestServerFormFilterResetsTheWindow(t *testing.T) {
	m := manyHostsModel(t, 12)
	for range 11 {
		press(m, "down")
	}
	typeText(m, "h0")
	s := screen(m)
	if hasUpNote(s) || !strings.Contains(s, "↓ 1 more") || !strings.Contains(s, "h01") {
		t.Errorf("after filtering to nine hosts:\n%s", s)
	}
	press(m, "ctrl+u")
	typeText(m, "h1")
	s = screen(m)
	if strings.Contains(s, "more") || !strings.Contains(s, "h10") || !strings.Contains(s, "h12") {
		t.Errorf("after filtering to three hosts:\n%s", s)
	}
	press(m, "down")
	press(m, "down")
	press(m, "down")
	wantScreen(t, m, "▸ h12")
}

// hasUpNote reports whether the screen shows a "↑ N more" line (the footer's
// ↑↓ hint does not count).
func hasUpNote(s string) bool { return regexp.MustCompile(`↑ \d+ more`).MatchString(s) }

func TestServerFormListFitsTheSmallestWindow(t *testing.T) {
	m := manyHostsModel(t, 12)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	for range 12 {
		press(m, "down")
	}
	wantScreen(t, m, "host      ", "↑ 4 more", "▸ h12", "enter next")
}

// hyphenHostsModel is the form at 80x20 with 12 hosts that all hold a hyphen.
func hyphenHostsModel(t *testing.T) *Model {
	t.Helper()
	f := newFake(t, sampleConfig())
	for i := 1; i <= 12; i++ {
		f.forms.hosts = append(f.forms.hosts, fmt.Sprintf("h-%02d", i))
	}
	m := sized(f)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	settle(m, press(m, "s"))
	return m
}

func TestServerFormErrorShowsWithTheFieldAndAShorterList(t *testing.T) {
	m := hyphenHostsModel(t)
	typeText(m, "-")
	press(m, "enter")
	wantScreen(t, m, "host      -▏", "An SSH host cannot be empty", "h-01", "↓ 8 more", "enter next")
	press(m, "down")
	for range 6 {
		press(m, "down")
	}
	wantScreen(t, m, "host      -", "An SSH host cannot be empty", "▸ h-07", "↑ 3 more", "↓ 5 more")
	press(m, "backspace") // the host field is back to "-" and the hosts match again
	typeText(m, "0")
	s := screen(m)
	if strings.Contains(s, "An SSH host") || !strings.Contains(s, "h-08") || strings.Contains(s, "h-09") {
		t.Errorf("after an edit the list should show eight rows and no error:\n%s", s)
	}
}

// After enter on a host picked from the list and esc back from the name
// step, the list marks no host: enter takes the host in the field, which
// is the one picked.
func TestServerFormBackFromAPickedHostMarksNothing(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.forms.hosts = []string{"x", "db", "prod-db"}
	m := sized(f)
	settle(m, press(m, "s"))
	press(m, "down")
	press(m, "down") // db
	press(m, "enter")
	wantScreen(t, m, "name      db▏")
	press(m, "esc")
	if s := screen(m); strings.Contains(s, "▸ ") {
		t.Errorf("a host is marked after esc back:\n%s", s)
	}
	press(m, "enter")
	if got := m.form.(*serverForm).host.value; got != "db" {
		t.Errorf("enter took %q, want db", got)
	}
}

// After enter on a host picked low in a long list and esc back, the list
// draws that host.
func TestServerFormBackFromAHostLowInTheListDrawsIt(t *testing.T) {
	m := manyHostsModel(t, 12)
	for range 10 {
		press(m, "down") // h10, with the window moved down
	}
	press(m, "enter")
	press(m, "esc")
	found := false
	for _, l := range m.form.(*serverForm).lines(70)[1:] {
		if strings.HasSuffix(strings.TrimRight(ansi.Strip(l), " "), "h10") {
			found = true
		}
	}
	if !found {
		t.Errorf("the list does not draw h10:\n%s", screen(m))
	}
}

// A click in the name field puts the cursor there, so typing goes there,
// and a click in the host text from the name step goes back to the host
// with the cursor where the click was.
func TestClickServerFormFields(t *testing.T) {
	m, _ := serverFormModel(t)
	typeText(m, "build.lan")
	press(m, "enter")
	wantScreen(t, m, "name      build.lan▏")
	x, y := find(t, m, "name      build.lan")
	run(m, click(m, x+labelWidth, y))
	typeText(m, "my")
	sf := m.form.(*serverForm)
	if sf.step != serverStepName || sf.name.value != "mybuild.lan" {
		t.Fatalf("after a click at the start of the name: step %d, name %q", sf.step, sf.name.value)
	}

	x, y = find(t, m, "host      build.lan")
	run(m, click(m, x+labelWidth+len("build"), y))
	if sf.step != serverStepHost {
		t.Fatalf("a click in the host left the form on step %d", sf.step)
	}
	typeText(m, "-1")
	if sf.host.value != "build-1.lan" {
		t.Fatalf("typing after a click in the host made %q", sf.host.value)
	}
	// A click past the end of the text puts the cursor at the end.
	x, y = find(t, m, "host      build-1.lan")
	run(m, click(m, x+labelWidth+len("build-1.lan"), y))
	typeText(m, "x")
	if sf.host.value != "build-1.lanx" {
		t.Errorf("typing after a click past the end made %q", sf.host.value)
	}
}

// A click on a host in the list selects it, as the arrow keys would, and a
// double-click picks it, as enter would.
func TestClickServerFormHost(t *testing.T) {
	m, _ := serverFormModel(t)
	stopClock(m)
	x, y := find(t, m, "vps")
	run(m, click(m, x, y))
	sf := m.form.(*serverForm)
	if sf.pick != 1 || sf.step != serverStepHost {
		t.Fatalf("a click on vps left pick %d on step %d", sf.pick, sf.step)
	}
	wantScreen(t, m, "▸ vps")
	x, y = find(t, m, "app.internal")
	run(m, click(m, x+2, y))
	if sf.pick != 2 || sf.step != serverStepHost {
		t.Fatalf("a click on app.internal left pick %d on step %d", sf.pick, sf.step)
	}
	run(m, click(m, x+2, y))
	if sf.step != serverStepName || sf.host.value != "app.internal" {
		t.Fatalf("a double-click on app.internal left step %d, host %q", sf.step, sf.host.value)
	}
	wantScreen(t, m, "name      app.internal▏")
}

// A notch of the wheel over the form moves the selection in the host list
// as down and up do, and the list scrolls to keep it in view.
func TestWheelInServerFormList(t *testing.T) {
	m := manyHostsModel(t, 12)
	x, y := find(t, m, "h03")
	sf := m.form.(*serverForm)
	m.Update(tea.MouseWheelMsg{X: x, Y: y, Button: tea.MouseWheelDown})
	if sf.pick != 0 {
		t.Fatalf("one notch down picked %d", sf.pick)
	}
	for range 8 {
		m.Update(tea.MouseWheelMsg{X: x, Y: y, Button: tea.MouseWheelDown})
	}
	wantScreen(t, m, "▸ h09", "↑ 1 more", "↓ 3 more")
	if sf.top != 1 {
		t.Errorf("the window starts at %d, want 1", sf.top)
	}
	// Over the form's heading too.
	x, y = find(t, m, "Add server")
	m.Update(tea.MouseWheelMsg{X: x, Y: y, Button: tea.MouseWheelUp})
	if sf.pick != 7 {
		t.Errorf("a notch up over the heading picked %d, want 7", sf.pick)
	}
}

// A host too long for one line wraps, and only the cells of its text are
// in the field: the lead under the label is not.
func TestServerFormWrappedHostTagsOnlyItsText(t *testing.T) {
	m, _ := serverFormModel(t)
	typeText(m, strings.Repeat("abcdefghij", 9))
	x, y := find(t, m, "host      abcdefghij")
	lines := m.screenLines()
	if a, ok := tagAt(lines, point{x + labelWidth, y + 1}); !ok || a.id != hostField {
		t.Fatalf("the second line's text has the tag %v", a)
	}
	for dx := range labelWidth {
		if a, ok := tagAt(lines, point{x + dx, y + 1}); ok {
			t.Errorf("the lead of the second line, %d cells in, has the tag %v", dx, a)
		}
	}
}
