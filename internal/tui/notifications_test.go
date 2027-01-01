package tui

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

var notesNow = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

// note is a notification made ago before notesNow, from ci on laptop.
func note(id, title string, ago time.Duration) notify.Seen {
	return notify.Seen{Notification: notify.Notification{
		ID: id, Title: title, App: "ci", Priority: notify.Normal,
		Source: notify.Source{Kind: notify.FromMachine, Name: "laptop"}, Created: notesNow.Add(-ago),
	}}
}

// inboxOf is a listed inbox of ns, which are newest first.
func inboxOf(ns ...notify.Seen) Inbox {
	in := Inbox{Listed: true, Notifications: ns}
	for _, n := range ns {
		if !n.Read {
			in.Unread++
		}
	}
	return in
}

// notesModel is a 100×30 model, its proxy up, whose core lists ns.
func notesModel(t *testing.T, ns ...notify.Seen) (*Model, *fakeBackend) {
	t.Helper()
	f := newFake(t, sampleConfig())
	f.inbox = inboxOf(ns...)
	m := sized(f)
	m.now = func() time.Time { return notesNow }
	m.Update(startedMsg{})
	return m, f
}

func wantOpened(t *testing.T, f *fakeBackend, want ...string) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.Join(f.opened, " ") != strings.Join(want, " ") {
		t.Errorf("opened %q, want %q", f.opened, want)
	}
}

// selectedTitle is the line the list has selected.
func selectedTitle(m *Model) string {
	for _, l := range strings.Split(screen(m), "\n") {
		if _, rest, ok := strings.Cut(l, "▸ "); ok {
			return strings.TrimRight(rest, " │┃")
		}
	}
	return ""
}

func TestNotificationsListsNewestFirst(t *testing.T) {
	high := note("2", "Deploy failed", 3*time.Hour)
	high.Priority = notify.High
	read := note("3", "Backup done", 49*time.Hour)
	read.Read, read.App = true, ""
	own := note("4", "New project blog", 72*time.Hour)
	own.Read, own.App, own.Source.Kind = true, "", notify.FromNearhost
	m, _ := notesModel(t, note("1", "Build passed", 2*time.Minute), high, read, own)

	press(m, "N")

	wantScreen(t, m, "Notifications · 2 unread", "r mark all read", "esc close")
	wantRow(t, m, "▸ ● Build passed")
	wantRow(t, m, "ci on laptop · 2m")
	wantRow(t, m, "● Deploy failed")
	wantRow(t, m, "ci on laptop · 3h · High")
	wantRow(t, m, "laptop · 2d")
	wantRow(t, m, "Nearhost on laptop · 3d")
	s := screen(m)
	if strings.Contains(s, "● Backup done") || strings.Count(s, "High") != 1 {
		t.Errorf("read shown as unread, or High on a normal one:\n%s", s)
	}
	at := -1
	for _, title := range []string{"Build passed", "Deploy failed", "Backup done", "New project blog"} {
		i := strings.Index(s, title)
		if i <= at {
			t.Fatalf("%q is out of order:\n%s", title, s)
		}
		at = i
	}

	run(m, press(m, "esc"))
	if m.form != nil {
		t.Error("esc left the list open")
	}
}

func TestNotificationsEmptyListSaysSo(t *testing.T) {
	m, _ := notesModel(t)
	press(m, "N")
	wantScreen(t, m, "No notifications yet.", "esc close")
	if s := screen(m); strings.Contains(s, "mark all read") {
		t.Errorf("offers to mark nothing:\n%s", s)
	}
	press(m, "enter")
	press(m, "down")
	press(m, "r")
}

func TestNotificationsEnterOpensOnlySafeLinks(t *testing.T) {
	for link, want := range map[string]string{
		"/approve/abc":                "https://nearhost.localhost:6327/approve/abc",
		"/projects/web%20x":           "https://nearhost.localhost:6327/projects/web%20x",
		"https://ci.example/run/1?a=": "https://ci.example/run/1?a=",
		"http://ci.example/run/1":     "",
		"//evil.example/x":            "",
		"/\\evil.example":             "",
		"file:///etc/passwd":          "",
		"javascript:alert(1)":         "",
		"ssh://host":                  "",
		"https://user@evil.example/":  "",
		"https://exa\u202emple.test/": "",
		"approve/abc":                 "",
		"":                            "",
	} {
		n := note("1", "Look", time.Minute)
		n.Link = link
		m, f := notesModel(t, n)
		press(m, "N")
		run(m, press(m, "enter"))
		if want == "" {
			wantOpened(t, f)
			if s := screen(m); strings.Contains(s, "enter open") {
				t.Errorf("%q: offers to open it", link)
			}
		} else {
			wantOpened(t, f, want)
			wantScreen(t, m, "enter open")
		}
	}
}

func TestNotificationsPathNeedsThePage(t *testing.T) {
	n := note("1", "Approve", time.Minute)
	n.Link = "/approve/abc"
	m, f := notesModel(t, n)
	f.webPort = 0
	press(m, "N")
	run(m, press(m, "enter"))
	wantOpened(t, f)
	wantText(t, m, "Nearhost's page isn't up, so this can't be opened.")
}

func TestNotificationsSaysWhenALinkCannotBeOpened(t *testing.T) {
	n := note("1", "Look", time.Minute)
	n.Link = "https://ci.example/"
	m, f := notesModel(t, n)
	f.openErr = errBoom
	press(m, "N")
	// It is said on the notification, in the list and in the whole of it, and
	// is no news of the project the sidebar has selected.
	m.sel = rowKey(rowProject, "website")
	for _, view := range []string{"", "space"} {
		if view != "" {
			press(m, view)
		}
		run(m, run(m, press(m, "enter")))
		if f, ok := m.form.(*notificationsForm); !ok || !strings.HasPrefix(f.err, "Could not open https://ci.example/: "+errBoom.Error()) {
			t.Fatalf("after %q the form is %+v", view, m.form)
		}
		wantText(t, m, "Could not open https://ci.example/")
	}
	run(m, press(m, "esc"))
	run(m, press(m, "esc"))
	if m.form != nil {
		t.Fatal("the list is still open")
	}
	if got := m.logs.entries(m.sel, ""); len(got) != 0 {
		t.Errorf("logged on the selected project: %+v", got)
	}

	// The answer can come once the list has been closed. Then Home has it.
	press(m, "N")
	open := press(m, "enter")
	run(m, press(m, "esc"))
	run(m, run(m, open))
	if got := m.logs.entries(m.sel, ""); m.form != nil || len(got) != 0 {
		t.Errorf("logged on the selected project: %+v", got)
	}
	if got := m.logs.entries(homeKey, ""); len(got) == 0 || got[len(got)-1].text != "Could not open https://ci.example/: "+errBoom.Error() {
		t.Errorf("Home's log is %+v", got)
	}
}

func TestNotificationsEnterShowsACutBody(t *testing.T) {
	long := note("1", "Tests failed", time.Minute)
	var body []string
	for i := range 60 {
		body = append(body, fmt.Sprintf("line %02d of the log", i))
	}
	long.Body = strings.Join(body, "\n")
	short := note("2", "Short", time.Hour)
	short.Body = "All good."
	m, f := notesModel(t, long, short)
	press(m, "N")
	wantScreen(t, m, "line 00 of the log line 01", "enter read")
	if s := screen(m); strings.Contains(s, "line 59") {
		t.Fatalf("the box did not cut the body:\n%s", s)
	}

	press(m, "enter")
	wantScreen(t, m, "Tests failed", "line 00 of the log", "esc/space back")
	wantRow(t, m, "line 01 of the log")
	for range 100 {
		press(m, "down")
	}
	wantRow(t, m, "line 59 of the log")
	press(m, "up")
	if s := screen(m); strings.Contains(s, "line 59") {
		t.Errorf("up did not scroll back:\n%s", s)
	}
	press(m, "esc")
	wantRow(t, m, "▸ ● Tests failed")

	press(m, "down")
	press(m, "enter")
	wantRow(t, m, "▸ ● Short")
	wantOpened(t, f)
	if s := screen(m); strings.Contains(s, "enter read") {
		t.Errorf("offers to read a body shown whole:\n%s", s)
	}
}

func TestNotificationsMarkAllRead(t *testing.T) {
	m, f := notesModel(t, note("1", "One", time.Minute), note("2", "Two", time.Hour))
	press(m, "N")
	cmd := press(m, "r")
	// It shows before the core has answered.
	if s := screen(m); strings.Contains(s, "● One") || strings.Contains(s, "● Two") || strings.Contains(s, "unread") {
		t.Errorf("still unread:\n%s", s)
	}
	run(m, cmd)
	if f.marks != 1 || m.alertBox != nil {
		t.Errorf("marks %d, alert %v", f.marks, m.alertBox)
	}
	run(m, press(m, "r"))
	if f.marks != 1 {
		t.Error("marked with nothing unread")
	}
}

func TestNotificationsMarkRefused(t *testing.T) {
	m, f := notesModel(t, note("1", "One", time.Minute))
	f.markErr = report.Errorf(report.Unexpected, "The core would not.")
	press(m, "N")
	run(m, press(m, "r"))
	wantText(t, m, "Something went wrong", "The core would not.")
	press(m, "esc") // the alert
	wantRow(t, m, "● One")
}

func TestNotificationsSelectionStaysWithItsNotification(t *testing.T) {
	one, two := note("1", "One", time.Minute), note("2", "Two", time.Hour)
	two.Link = "https://two.example/"
	m, f := notesModel(t, one, two)
	press(m, "N")
	press(m, "down")
	f.inbox = inboxOf(note("3", "Three", 0), one, two)
	if got := selectedTitle(m); got != "● Two" {
		t.Fatalf("selected %q", got)
	}
	run(m, press(m, "enter"))
	wantOpened(t, f, "https://two.example/")
	f.inbox = inboxOf(one)
	if got := selectedTitle(m); got != "● One" {
		t.Errorf("selected %q after its own went", got)
	}
}

func TestNotificationsScrollToTheSelection(t *testing.T) {
	var ns []notify.Seen
	for i := range 40 {
		n := note(fmt.Sprint(i), fmt.Sprintf("number %02d", i), time.Duration(i)*time.Minute)
		n.Body = "▸ not a selection ▌"
		ns = append(ns, n)
	}
	m, _ := notesModel(t, ns...)
	press(m, "N")
	for i := range 39 {
		press(m, "down")
		wantRow(t, m, fmt.Sprintf("▸ ● number %02d", i+1))
	}
	for i := 38; i >= 0; i-- {
		press(m, "up")
		wantRow(t, m, fmt.Sprintf("▸ ● number %02d", i))
	}
}

func TestNotificationsClickSelects(t *testing.T) {
	one, two := note("1", "One", time.Minute), note("2", "Two", time.Hour)
	two.Link = "https://two.example/"
	m, f := notesModel(t, one, two)
	press(m, "N")
	run(m, clickText(t, m, "● Two"))
	if got := selectedTitle(m); got != "● Two" {
		t.Fatalf("selected %q", got)
	}
	wantOpened(t, f)
	// The second click of a double-click opens it, as in other lists.
	run(m, clickText(t, m, "● Two"))
	wantOpened(t, f, "https://two.example/")
}

func TestNotificationsHomeLine(t *testing.T) {
	for unread, want := range map[int]string{0: "", 1: "1 unread notification · N", 3: "3 unread notifications · N"} {
		m, f := notesModel(t)
		f.inbox = Inbox{Listed: true, Unread: unread}
		s := screen(m)
		if want == "" && strings.Contains(s, "unread") || want != "" && !strings.Contains(s, want) {
			t.Errorf("%d unread:\n%s", unread, s)
		}
	}
	m, _ := notesModel(t, note("1", "One", time.Minute))
	clickText(t, m, "1 unread notification")
	wantScreen(t, m, "Notifications · 1 unread")
}

func TestNotificationsNotifiesTheTerminalOfHighOnes(t *testing.T) {
	high := note("1", "Disk full", 0)
	high.Priority = notify.High
	approval := high
	approval.Approval = "p1"
	low := note("2", "Low", 0)
	low.Priority = notify.Low
	for name, tc := range map[string]struct {
		n    notify.Seen
		off  bool
		want []string
	}{
		"high":     {n: high, want: []string{"\x1b]9;Disk full\x07"}},
		"approval": {n: approval},
		"normal":   {n: note("3", "Normal", 0)},
		"low":      {n: low},
		"off":      {n: high, off: true},
	} {
		m, f := notesModel(t, tc.n)
		m.getenv = envOf(map[string]string{"TERM_PROGRAM": "ghostty"})
		if tc.off {
			off := false
			m.cfg.Notifications = &off
		}
		_, cmd := m.Update(notifiedMsg{tc.n})
		if got := raws(cmd); strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
		press(m, "N")
		wantScreen(t, m, tc.n.Title)
		wantOpened(t, f)
	}
}

func TestNotificationsCleansWhatSendersWrite(t *testing.T) {
	n := note("1", "A\x1b]0;owned\x07B\x1b[2J\u202e\n"+strings.Repeat("宽🙂", 150), time.Minute)
	n.Priority = notify.High
	n.App = "ap\x1b[31mp\r" + strings.Repeat("界", 80)
	n.Source.Name = "so\x1b]8;;https://evil.example\x07urce"
	n.Body = "one\x1b[?1049l\ttwo\u2066\n\x07" + strings.Repeat("🙂字", 400)
	n.Link = "javascript:\x1b[2J\u202eowned\x07"
	for _, width := range []int{80, 100} {
		m, _ := notesModel(t, n)
		m.Update(tea.WindowSizeMsg{Width: width, Height: 24})
		m.getenv = envOf(map[string]string{"TERM_PROGRAM": "ghostty"})
		check := func(what string) {
			t.Helper()
			out := m.View().Content
			for _, bad := range []string{"owned", "\x1b[2J", "?1049l", "\u202e", "\u2066", "evil.example", "\t", "\r"} {
				if strings.Contains(out, bad) {
					t.Errorf("%s at %d draws %q", what, width, bad)
				}
			}
			for i, l := range strings.Split(screen(m), "\n") {
				if w := ansi.StringWidth(l); w > width {
					t.Errorf("%s at %d: line %d is %d cells", what, width, i, w)
				}
			}
		}
		press(m, "N")
		wantScreen(t, m, "AB 宽🙂", "High")
		check("list")
		press(m, "enter")
		wantScreen(t, m, "esc/space back")
		check("body")
		_, cmd := m.Update(notifiedMsg{n})
		got := raws(cmd)
		if len(got) != 1 || !strings.HasPrefix(got[0], "\x1b]9;AB 宽🙂") || strings.ContainsAny(got[0][4:len(got[0])-1], "\x1b\x07\n\u202e") || ansi.StringWidth(got[0][4:len(got[0])-1]) > 200 {
			t.Errorf("terminal got %q", got)
		}
	}
}

// A core without the route, or one that has not answered yet, has no list:
// N does nothing and neither the footer nor the help names it.
func TestNotificationsWithoutTheRoute(t *testing.T) {
	m, f := notesModel(t)
	f.inbox = Inbox{}
	m.sel = homeKey
	for range 2 {
		if s := screen(m); strings.Contains(s, "notification") {
			t.Errorf("names notifications:\n%s", s)
		}
		press(m, "N")
		if m.form != nil {
			t.Fatal("N opened the list")
		}
		press(m, "?")
	}
	f.inbox = inboxOf()
	m.showHelp = false
	wantScreen(t, m, "N notifications")
	press(m, "?")
	wantRow(t, m, "N      notifications")
}

func TestNotificationsHelpFitsTheSmallestWindow(t *testing.T) {
	m, f := notesModel(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 20})
	f.inbox = inboxOf()
	press(m, "?")
	s := screen(m)
	for _, want := range []string{"notifications", "close help", "wheel  scroll or move"} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
	if n := len(strings.Split(s, "\n")); n != 20 {
		t.Errorf("%d lines", n)
	}
}

// linked are n notifications, each with a link and a body.
func linked(n int) []notify.Seen {
	var ns []notify.Seen
	for i := range n {
		x := note(fmt.Sprint(i), fmt.Sprintf("number %02d", i), time.Duration(i)*time.Minute)
		x.Link, x.Body = fmt.Sprintf("https://ci.example/%02d", i), "The body."
		ns = append(ns, x)
	}
	return ns
}

// rowOf is the line of the screen that holds text, or -1.
func rowOf(m *Model, text string) int {
	return slices.IndexFunc(strings.Split(screen(m), "\n"), func(l string) bool { return strings.Contains(l, text) })
}

// A click in a scrolled list selects without moving the list, so the second
// click of a double-click is on the same notification and opens its link.
func TestNotificationsDoubleClickInAScrolledList(t *testing.T) {
	m, f := notesModel(t, linked(30)...)
	press(m, "N")
	for range 20 {
		press(m, "down")
	}
	// Every title in view, the topmost and the lowest included.
	var shown []string
	for i := range 30 {
		if title := fmt.Sprintf("number %02d", i); rowOf(m, title) >= 0 {
			shown = append(shown, title)
		}
	}
	for _, title := range []string{shown[0], shown[len(shown)-1], shown[1]} {
		f.mu.Lock()
		f.opened = nil
		f.mu.Unlock()
		press(m, "up")
		press(m, "down")
		x, y := find(t, m, title)
		run(m, click(m, x, y))
		if got := rowOf(m, title); got != y {
			t.Fatalf("a click on %s moved it from line %d to %d:\n%s", title, y, got, screen(m))
		}
		wantOpened(t, f)
		run(m, click(m, x, y))
		wantOpened(t, f, "https://ci.example/"+strings.TrimPrefix(title, "number "))
		m.mouse = mouseState{}
	}
}

func TestNotificationsDoubleClickOpensOnlyWhatTheFirstClickSelected(t *testing.T) {
	ns := linked(30)
	m, f := notesModel(t, ns[1:]...)
	press(m, "N")
	// One arrives between the clicks, and moves another under the pointer.
	x, y := find(t, m, "number 03")
	run(m, click(m, x, y))
	f.inbox = inboxOf(ns...)
	run(m, click(m, x, y))
	wantOpened(t, f)

	// The selection moves on between the clicks: the second only selects.
	m.mouse = mouseState{}
	x, y = find(t, m, "number 03")
	run(m, click(m, x, y))
	press(m, "down")
	run(m, click(m, x, y))
	wantOpened(t, f)
	if got := selectedTitle(m); got != "● number 03" {
		t.Errorf("selected %q", got)
	}
}

func TestNotificationsSpaceShowsTheWholeNotification(t *testing.T) {
	long := note("1", "A title "+strings.Repeat("very ", 30)+"long to the end", 2*time.Minute)
	long.Link = "https://ci.example/run/" + strings.Repeat("abcdefgh/", 12) + "last"
	bare := note("2", "Another "+strings.Repeat("quite ", 20)+"long one", time.Hour)
	bare.Priority = notify.Low
	short := note("3", "Short", 3*time.Hour)
	short.Priority = notify.High
	m, f := notesModel(t, long, bare, short)
	press(m, "N")
	wantScreen(t, m, "↑↓ select · enter open · space view · r mark all read · esc close")

	press(m, "space")
	wantText(t, m, "very very long to the end", "ci on laptop · 2m · Normal", "enter open", "esc/space back")
	if s := strings.ReplaceAll(screenText(m), " ", ""); !strings.Contains(s, long.Link) {
		t.Errorf("the link is not shown as text:\n%s", screen(m))
	}
	run(m, press(m, "enter"))
	wantOpened(t, f, long.Link)
	// A double-click on any line of the link opens the whole of it.
	f.opened = nil
	x, y := find(t, m, "/last")
	run(m, click(m, x, y))
	wantOpened(t, f)
	run(m, click(m, x, y))
	wantOpened(t, f, long.Link)
	press(m, "space")
	wantScreen(t, m, "esc close")

	// Without a link, a title cut short is enough for enter.
	f.opened = nil
	press(m, "down")
	wantScreen(t, m, "enter read")
	press(m, "enter")
	wantText(t, m, "quite quite long one", "1h · Low", "esc/space back")
	if s := screen(m); strings.Contains(s, "enter open") {
		t.Errorf("offers to open:\n%s", s)
	}
	press(m, "enter")
	wantScreen(t, m, "esc/space back")
	press(m, "esc")

	press(m, "down")
	if s := screen(m); strings.Contains(s, "enter read") {
		t.Errorf("offers to read what is shown whole:\n%s", s)
	}
	press(m, "enter")
	wantScreen(t, m, "esc close")
	press(m, "space")
	wantText(t, m, "Short", "ci on laptop · 3h · High", "esc/space back")
	wantOpened(t, f)
}

func TestNotificationsWholeViewSaysWhyAPathDoesNotOpen(t *testing.T) {
	n := note("1", "Approve", time.Minute)
	n.Link = "/approve/abc"
	m, f := notesModel(t, n)
	f.webPort = 0
	press(m, "N")
	press(m, "space")
	wantText(t, m, "/approve/abc")
	run(m, press(m, "enter"))
	wantOpened(t, f)
	wantText(t, m, "Nearhost's page isn't up, so this can't be opened.")
}

// Until N works, Home gives the count alone.
func TestNotificationsHomeLineBeforeTheList(t *testing.T) {
	m, f := notesModel(t)
	f.inbox = Inbox{Unread: 3}
	wantScreen(t, m, "3 unread notifications")
	if s := screen(m); strings.Contains(s, "· N") {
		t.Errorf("names a key that does nothing:\n%s", s)
	}
	x, y := find(t, m, "3 unread notifications")
	if a, ok := tagAt(m.screenLines(), point{x, y}); ok {
		t.Errorf("drawn as a control: %+v", a)
	}
}

// N typed into the filter, a form's field or the quit box is not the key.
func TestNotificationsKeyIsNotTakenWhileTyping(t *testing.T) {
	m, _ := notesModel(t)
	press(m, "/")
	press(m, "N")
	if m.form != nil || m.filter.Value() != "N" {
		t.Errorf("the filter: form %v, value %q", m.form, m.filter.Value())
	}
	press(m, "esc")
	press(m, "s")
	f := m.form
	press(m, "N")
	if m.form != f {
		t.Error("N replaced the open form")
	}
	m.form = nil
	m.quitBox = &quitBox{}
	press(m, "N")
	if m.form != nil {
		t.Error("N opened the list under the quit box")
	}
}

// A project's routes and a panel's rows leave N to the main screen, and it
// works on the first-run screen too.
func TestNotificationsOpenFromRoutesAndTheFirstRunScreen(t *testing.T) {
	m, _ := notesModel(t)
	m.sel = rowKey(rowProject, "myapp")
	press(m, "tab")
	press(m, "N")
	wantScreen(t, m, "No notifications yet.")

	f := newFake(t, sampleConfig())
	f.cfg.Projects = nil
	f.inbox = inboxOf()
	m = sized(f)
	wantScreen(t, m, "N notifications")
	press(m, "N")
	wantScreen(t, m, "No notifications yet.")
}

// One of the other core's says which machine it is from, in the list and the
// whole of it, and opens there as any external link does.
func TestNotificationsFromTheOtherCore(t *testing.T) {
	const address = "https://nearhost.mini.example.dev:6327/approve/a1"
	n := note("1", "A request waits", 2*time.Minute)
	n.From, n.Link, n.Priority = "mini", address, notify.High
	m, f := notesModel(t, n, note("2", "Build passed", time.Hour))
	f.webPort = 0 // this core's page isn't what opens
	press(m, "N")
	wantRow(t, m, "ci on laptop · from mini · 2m · High")
	wantRow(t, m, "ci on laptop · 1h")
	run(m, press(m, "enter"))
	wantOpened(t, f, address)
	press(m, "space")
	wantRow(t, m, "ci on laptop · from mini · 2m · High")
	run(m, press(m, "enter"))
	wantOpened(t, f, address, address)
}

// A core's address can take a path past what a sender's link may have.
func TestNotificationsOpenALongLinkOfTheOtherCore(t *testing.T) {
	n := note("1", "A document", time.Minute)
	n.From, n.Link = "mini", "https://nearhost.mini.example.dev:6327/"+strings.Repeat("x", 2047)
	m, f := notesModel(t, n)
	press(m, "N")
	run(m, press(m, "enter"))
	wantOpened(t, f, n.Link)
}

// Names too long for the line are cut, and neither takes the whole of it.
func TestNotificationsFromLongNames(t *testing.T) {
	long := strings.Repeat("a-long-name-", 20)
	for _, c := range []struct{ app, from, want string }{
		{"ci", "mini", "ci on laptop · from mini · 1m · High"},
		{long, "mini", "… · from mini · 1m · High"},
		{"ci", long, "ci on laptop · from a-long-name-"},
		{long, long, " · from a-long-name-"},
		{"ci", "mini\x1b[2J\nx", "ci on laptop · from mini"},
	} {
		n := note("1", "Look", time.Minute)
		n.App, n.From, n.Priority = c.app, c.from, notify.High
		m, _ := notesModel(t, n)
		press(m, "N")
		f := m.form.(*notificationsForm)
		for _, width := range []int{20, 40, 72} {
			line := f.about(n, width)
			if got := ansi.StringWidth(line); got > width {
				t.Errorf("%.9s from %.9s takes %d of %d cells: %q", c.app, c.from, got, width, line)
			}
			if !strings.HasSuffix(ansi.Strip(line), " · 1m · High") {
				t.Errorf("the age is cut from %q", line)
			}
		}
		if line := ansi.Strip(f.about(n, 72)); !strings.Contains(line, c.want) || strings.ContainsAny(line, "\x1b\n") {
			t.Errorf("the line is %q, want %q in it", line, c.want)
		}
	}
}

// However odd the link that the other core gave, nothing that the interface opens
// for its notification is on this core's page.
func TestNotificationsOfTheOtherCoreNeverOpenHere(t *testing.T) {
	const mini = "https://nearhost.mini.example.dev:6327"
	s := notify.New(notify.Options{
		Store: notify.OpenStore(filepath.Join(t.TempDir(), "notifications.json"), time.Now), Core: "core-leto",
		Other: func() (notify.OtherCore, bool) {
			return notify.OtherCore{Core: "core-mini", Machine: "mini", URL: mini}, true
		},
	})
	t.Cleanup(s.Close)
	opens := map[string]string{ // and no other does
		"/approve/x": mini + "/approve/x", " /approve/x": mini + "/approve/x", "\t/approve/x": mini + "/approve/x",
		"\n/approve/x": mini + "/approve/x", "\r/approve/x": mini + "/approve/x", "\u00a0/approve/x": mini + "/approve/x",
		"/approve/x ": mini + "/approve/x", "/approve/x\n": mini + "/approve/x",
		"HtTpS://ci.example.dev/1": "HtTpS://ci.example.dev/1", " https://ci.example.dev/1": "https://ci.example.dev/1",
	}
	links := slices.Collect(maps.Keys(opens))
	links = append(links, "\x00/approve/x", "\u200b/approve/x", "\ufeff/approve/x", "/app\trove/x", "//hera.example.dev/x", " //hera.example.dev/x",
		"/\\hera.example.dev/x", "\\/hera.example.dev/x", "./x", "?q", "#f", "x", "https:/approve/x", "https:///approve/x", "JavaScript:alert(1)", "FILE:///x", "")
	for _, link := range links {
		n := note("1", "Look", time.Minute)
		n.Core, n.Link = "core-mini", link
		to, page, ok := linkTarget(s.SeenFrom(n.Notification, "core-leto").Link)
		if page || ok != (opens[link] != "") || ok && to != opens[link] {
			t.Errorf("%q opens %q, on this core's page %v, %v; want %q", link, to, page, ok, opens[link])
		}
	}
}
