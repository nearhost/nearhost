package tui

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// Inbox is the notifications a core has, as the interface shows them.
type Inbox struct {
	// Listed is set once the core has given its list. An older release has
	// none, and the interface then offers no list.
	Listed bool
	// Notifications are newest first. It is shared and read-only.
	Notifications []notify.Seen
	// Unread is how many are unread: of Notifications once Listed, and of
	// the core's state until then.
	Unread int
}

// Notified gives the interface a notification that has just arrived, in
// order with the proposals. It never blocks.
func (s *Proposals) Notified(n notify.Seen) { s.push(notifiedMsg{n}) }

// Arrived returns the notifications queued and not yet sent to the
// interface, oldest first. It exists for tests.
func (s *Proposals) Arrived() []notify.Seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []notify.Seen
	for _, m := range s.waiting {
		if m, ok := m.(notifiedMsg); ok {
			out = append(out, m.n)
		}
	}
	return out
}

// notifiedMsg is a notification arriving.
type notifiedMsg struct{ n notify.Seen }

// maxNotified is the most cells of a title the terminal is given.
const maxNotified = 200

// gotNotification notifies the terminal of a high notification that has just
// arrived. One about a request is left out, as the request did so already. A
// request that waits on the other core isn't given here, and has no approval.
func (m *Model) gotNotification(n notify.Seen) tea.Cmd {
	title := prose(n.Title)
	if n.Priority != notify.High || n.Approval != "" || title == "" {
		return nil
	}
	return m.notify(ansi.Truncate(title, maxNotified, "…"))
}

// unreadLines are Home's line for the notifications not read yet, or none.
// It names N, and a click on it presses it, only once N opens the list.
func (m *Model) unreadLines(width int) []string {
	in := m.b.Inbox()
	if in.Unread == 0 {
		return nil
	}
	text := plural(in.Unread, "unread notification")
	if in.Listed {
		text = tagKey("N", text+" · "+styleBeacon.Render("N"))
	}
	return field("inbox", text, width)
}

// openNotifications opens the list of notifications, on a core that has one.
func (m *Model) openNotifications() {
	in := m.b.Inbox()
	if !in.Listed {
		return
	}
	f := &notificationsForm{m: m}
	if len(in.Notifications) > 0 {
		f.sel = in.Notifications[0].ID
	}
	m.form = f
}

// notificationList names the list's items for the mouse.
const notificationList = "notification"

// notificationIndent is the cells before each line of an item: its
// selection's mark and its unread dot.
const notificationIndent = 4

// notificationsForm lists the notifications, newest first, and shows the
// whole of one. It reads them from the backend each
// time, so one that arrives while it is open shows.
type notificationsForm struct {
	m *Model
	// sel is the ID of the selected notification, and at its place, which
	// stands in once it has gone.
	sel string
	at  int
	// reading is set while the whole of the selected notification is shown,
	// scrolled down top lines.
	reading bool
	top     int
	// err is why the last link was not opened.
	err string
	// from and to are the lines of the selected item, as lines last drew it.
	from, to int
	// scroll is the list's first line in view. It moves only to keep the
	// selection in view, and clicked, set from a click to the next key,
	// leaves a clicked item that is partly in view where it is: the second
	// click of a double-click must find it there.
	scroll  int
	clicked bool
}

// notificationsReadMsg is what the core said to marking all read.
type notificationsReadMsg struct{ err error }

// selected is the notifications and the place of the selected one among
// them, -1 with none.
func (f *notificationsForm) selected() ([]notify.Seen, int) {
	list := f.m.b.Inbox().Notifications
	at := slices.IndexFunc(list, func(n notify.Seen) bool { return n.ID == f.sel })
	if at < 0 {
		f.reading = false // the one being read has gone
		at = min(f.at, len(list)-1)
		if at >= 0 {
			f.sel = list[at].ID
		}
	}
	f.at = max(at, 0)
	return list, at
}

// move selects the notification delta places down.
func (f *notificationsForm) move(delta int) {
	list, at := f.selected()
	if at < 0 {
		return
	}
	f.at = min(max(at+delta, 0), len(list)-1)
	f.sel, f.err = list[f.at].ID, ""
}

// linkTarget is where link leads: a path in the app is on Nearhost's page, and
// page is then set; an https address is its own. ok is false for any other,
// which is never opened.
func linkTarget(link string) (to string, page, ok bool) {
	link = strings.TrimSpace(link)
	// A sender's text, which an older core may not have checked.
	if !notify.OpensLink(link) {
		return "", false, false
	}
	if strings.HasPrefix(link, "/") {
		return link, true, true
	}
	u, err := url.Parse(link)
	return link, false, err == nil && u.Scheme == "https"
}

// width is the cells the list's lines take in its box.
func (f *notificationsForm) width() int { return f.m.boxInner(f) }

// cut reports whether the list shows only a part of n's title or body.
func (f *notificationsForm) cut(n notify.Seen) bool {
	room := f.width() - notificationIndent
	return ansi.StringWidth(prose(n.Title)) > room || ansi.StringWidth(prose(n.Body)) > room
}

// read shows the whole of the selected notification.
func (f *notificationsForm) read() {
	if _, at := f.selected(); at >= 0 {
		f.reading, f.top, f.err = true, 0, ""
	}
}

// enter opens the selected notification's link or, without one, shows the
// whole of it where the list has cut it.
func (f *notificationsForm) enter() tea.Cmd {
	list, at := f.selected()
	if at < 0 {
		return nil
	}
	n := list[at]
	f.err = ""
	to, page, ok := linkTarget(n.Link)
	switch {
	case !ok:
		if !f.reading && f.cut(n) {
			f.read()
		}
		return nil
	case page:
		base := f.m.pageURL()
		if base == "" {
			f.err = "Nearhost's page isn't up, so this can't be opened."
			return nil
		}
		to = base + to
	}
	return func() tea.Msg {
		if err := f.m.b.Open(to); err != nil {
			return linkFailedMsg{f, to, err}
		}
		return nil
	}
}

// linkFailedMsg says that the link url of a notification in form could not be
// opened.
type linkFailedMsg struct {
	form *notificationsForm
	url  string
	err  error
}

// linkFailed says so on the form the link was opened from, or once that is
// closed among the news of Home: it is none of the selected row's.
func (m *Model) linkFailed(msg linkFailedMsg) tea.Cmd {
	warning := report.Warnf(report.InterfaceOpenFailed, "Could not open %s: %s", msg.url, msg.err).Wrap(msg.err)
	if m.form != msg.form {
		return m.warn(homeKey, warning)
	}
	msg.form.err = warning.Title
	return nil
}

// markRead marks all read, which shows at once, and tells the core.
func (f *notificationsForm) markRead() tea.Cmd {
	if f.m.b.Inbox().Unread == 0 {
		return nil
	}
	tell := f.m.b.MarkNotificationsRead()
	return f.m.work.do(func(ctx context.Context) tea.Msg { return notificationsReadMsg{tell(ctx)} })
}

// notificationsRead says why the core refused to mark all read.
func (m *Model) notificationsRead(msg notificationsReadMsg) tea.Cmd {
	if msg.err == nil || m.quitting {
		return nil
	}
	return m.showAlert(homeKey, report.From(msg.err))
}

func (f *notificationsForm) update(msg tea.Msg) tea.Cmd {
	km, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	f.clicked = false
	f.selected() // the one being read may have gone
	if f.reading {
		switch km.String() {
		case "up", "k":
			f.top = max(f.top-1, 0)
		case "down", "j":
			f.top++ // viewFrom stops it at the end
		case "enter":
			return f.enter()
		case "esc", "space":
			f.reading, f.err = false, ""
		}
		return nil
	}
	switch km.String() {
	case "up", "k":
		f.move(-1)
	case "down", "j":
		f.move(1)
	case "enter":
		return f.enter()
	case "space":
		f.read()
	case "r":
		return f.markRead()
	case "esc":
		return closeForm
	}
	return nil
}

// click selects the clicked notification; the second click of a double-click
// does what enter does, when the first selected that one and it still is.
func (f *notificationsForm) click(a action, double bool) tea.Cmd {
	if a.kind != actItem || a.list != notificationList {
		return nil
	}
	again := f.sel == a.id
	f.sel, f.clicked = a.id, true
	f.selected()
	if double && again {
		return f.enter()
	}
	f.err = ""
	return nil
}

// from says who sent n, as "app on source".
func from(n notify.Seen) string {
	app, source := prose(n.App), prose(n.Source.Name)
	if app == "" && n.Source.Kind == notify.FromNearhost {
		app = "Nearhost"
	}
	switch {
	case app == "":
		return source
	case source != "":
		return app + " on " + source
	}
	return app
}

// via says which machine n is from, when the other core made it, or is "".
func via(n notify.Seen) string {
	if machine := prose(n.From); machine != "" {
		return "from " + machine
	}
	return ""
}

// sender is from and via in room cells. What is too long is cut, and leaves the
// other half of them to the other.
func sender(n notify.Seen, room int) string {
	who, machine := from(n), via(n)
	if who != "" && machine != "" {
		const gap = " · "
		both := room - ansi.StringWidth(gap)
		machine = gap + ansi.Truncate(machine, max(both/2, both-ansi.StringWidth(who), 0), "…")
	}
	return ansi.Truncate(who, max(room-ansi.StringWidth(machine), 0), "…") + ansi.Truncate(machine, max(room, 0), "…")
}

// about says who sent n and how long ago, and High where it is, in width
// cells; the sender is what is cut.
func (f *notificationsForm) about(n notify.Seen, width int) string {
	tail := age(f.m.now(), n.Created)
	if from(n) != "" || via(n) != "" {
		tail = " · " + tail
	}
	high := ""
	if n.Priority == notify.High {
		tail, high = tail+" · ", "High"
	}
	who := sender(n, width-ansi.StringWidth(tail+high))
	return styleDim.Render(who+tail) + styleAmber.Render(high)
}

// whole is all of n: its title, who sent it, its age and priority, its body
// and its link.
func (f *notificationsForm) whole(n notify.Seen, width int) []string {
	out := wrap(styleTitle.Render(prose(n.Title)), width)
	priority := "Normal"
	switch n.Priority {
	case notify.High:
		priority = "High"
	case notify.Low:
		priority = "Low"
	}
	parts := []string{from(n), via(n), age(f.m.now(), n.Created), priority}
	parts = slices.DeleteFunc(parts, func(s string) bool { return s == "" })
	for _, l := range wrap(strings.Join(parts, " · "), width) {
		out = append(out, styleDim.Render(l))
	}
	if n.Body != "" {
		out = append(out, "")
		for _, l := range strings.Split(n.Body, "\n") {
			out = append(out, wrap(clean(l), width)...)
		}
	}
	if link := oneLine(n.Link); link != "" {
		// Tagged as the notification, so that no part of a wrapped address
		// is opened as if it were the whole: a double-click here does what
		// enter does.
		out = append(out, "")
		out = append(out, tagLines(notificationList, n.ID, wrap(link, width), width)...)
	}
	if f.err != "" {
		out = append(out, "")
		out = append(out, errorLines(f.err, width)...)
	}
	return out
}

// lines draws the list, or the whole of the notification being read.
func (f *notificationsForm) lines(width int) []string {
	list, at := f.selected()
	if at < 0 {
		return []string{"No notifications yet."}
	}
	if f.reading {
		return f.whole(list[at], width)
	}
	var out []string
	room := width - notificationIndent
	for i, n := range list {
		if i > 0 {
			out = append(out, "")
		}
		mark, dot, indent := "  ", "  ", strings.Repeat(" ", notificationIndent)
		title := ansi.Truncate(prose(n.Title), room, "…")
		if i == at {
			mark, title = styleBeacon.Render("▸ "), styleSelected.Render(title)
		}
		if !n.Read {
			dot = styleBeacon.Render("● ")
		}
		item := []string{mark + dot + title, indent + f.about(n, room)}
		if body := prose(n.Body); body != "" {
			item = append(item, indent+styleDim.Render(ansi.Truncate(body, room, "…")))
		}
		if i == at {
			f.from, f.to = len(out), len(out)+len(item)
		}
		out = append(out, tagLines(notificationList, n.ID, item, width)...)
	}
	if f.err != "" {
		// Under the selected item, where it stays in view.
		why := append([]string{""}, errorLines(f.err, width)...)
		out = slices.Insert(out, f.to, why...)
		f.to += len(why)
	}
	return out
}

// viewFrom is the first of the total lines the box shows in its room lines:
// as far down as the whole view has been scrolled, or where the list was,
// moved as little as brings the selected item into view.
func (f *notificationsForm) viewFrom(total, room int) int {
	if f.reading {
		f.top = min(f.top, total-room)
		return f.top
	}
	held := f.clicked && f.err == "" && f.from < f.scroll+room && f.to > f.scroll
	if !held {
		f.scroll = min(max(f.scroll, f.to-room), f.from)
	}
	f.scroll = max(min(f.scroll, total-room), 0)
	return f.scroll
}

func (f *notificationsForm) heading() heading {
	h := heading{title: "Notifications"}
	if n := f.m.b.Inbox().Unread; n > 0 {
		h.step = fmt.Sprintf("%d unread", n)
	}
	return h
}

func (f *notificationsForm) keys() []footerItem {
	list, at := f.selected()
	switch {
	case f.reading:
		items := []footerItem{{"↑↓", "scroll"}}
		if _, _, ok := linkTarget(list[at].Link); ok {
			items = append(items, footerItem{"enter", "open"})
		}
		return append(items, footerItem{"esc/space", "back"})
	case at < 0:
		return []footerItem{{"esc", "close"}}
	}
	items := []footerItem{{"↑↓", "select"}}
	if _, _, ok := linkTarget(list[at].Link); ok {
		items = append(items, footerItem{"enter", "open"})
	} else if f.cut(list[at]) {
		items = append(items, footerItem{"enter", "read"})
	}
	items = append(items, footerItem{"space", "view"})
	if f.m.b.Inbox().Unread > 0 {
		items = append(items, footerItem{"r", "mark all read"})
	}
	return append(items, footerItem{"esc", "close"})
}
