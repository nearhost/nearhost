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
	Notifications []notify.Notification
	// Unread is how many are unread: of Notifications once Listed, and of
	// the core's state until then.
	Unread int
}

// Notified gives the interface a notification that has just arrived, in
// order with the proposals. It never blocks.
func (s *Proposals) Notified(n notify.Notification) { s.push(notifiedMsg{n}) }

// Arrived returns the notifications queued and not yet sent to the
// interface, oldest first. It exists for tests.
func (s *Proposals) Arrived() []notify.Notification {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []notify.Notification
	for _, m := range s.waiting {
		if m, ok := m.(notifiedMsg); ok {
			out = append(out, m.n)
		}
	}
	return out
}

// notifiedMsg is a notification arriving.
type notifiedMsg struct{ n notify.Notification }

// maxNotified is the most cells of a title the terminal is given.
const maxNotified = 200

// gotNotification notifies the terminal of a high notification that has just
// arrived. One about a request is left out, as the request did so already.
func (m *Model) gotNotification(n notify.Notification) tea.Cmd {
	title := prose(n.Title)
	if n.Priority != notify.High || n.Approval != "" || title == "" {
		return nil
	}
	return m.notify(ansi.Truncate(title, maxNotified, "…"))
}

// unreadLines are Home's line for the notifications not read yet, or none.
func (m *Model) unreadLines(width int) []string {
	n := m.b.Inbox().Unread
	if n == 0 {
		return nil
	}
	return field("inbox", tagKey("N", plural(n, "unread notification")+" · "+styleBeacon.Render("N")), width)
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
// whole body of one the list has cut. It reads them from the backend each
// time, so one that arrives while it is open shows.
type notificationsForm struct {
	m *Model
	// sel is the ID of the selected notification, and at its place, which
	// stands in once it has gone.
	sel string
	at  int
	// reading is set while the selected notification's whole body is shown,
	// scrolled down top lines.
	reading bool
	top     int
	// err is why the last link was not opened.
	err string
	// from and to are the lines of the selected item, as lines last drew it.
	from, to int
}

// notificationsReadMsg is what the core said to marking all read.
type notificationsReadMsg struct{ err error }

// selected is the notifications and the place of the selected one among
// them, -1 with none.
func (f *notificationsForm) selected() ([]notify.Notification, int) {
	list := f.m.b.Inbox().Notifications
	at := slices.IndexFunc(list, func(n notify.Notification) bool { return n.ID == f.sel })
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
	if !notify.TakesLink(link) {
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

// cut reports whether the list shows only a part of n's body.
func (f *notificationsForm) cut(n notify.Notification) bool {
	return ansi.StringWidth(prose(n.Body)) > f.width()-notificationIndent
}

// enter opens the selected notification's link or, without one, shows its
// whole body where the list has cut it.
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
		if f.cut(n) {
			f.reading, f.top = true, 0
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
	return f.m.openWith(to, f.m.b.Open)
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
	f.selected() // the body being read may have gone
	if f.reading {
		switch km.String() {
		case "up", "k":
			f.top = max(f.top-1, 0)
		case "down", "j":
			f.top++ // viewFrom stops it at the end
		case "esc":
			f.reading = false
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
	case "r":
		return f.markRead()
	case "esc":
		return closeForm
	}
	return nil
}

// click selects the clicked notification; the second click of a double-click
// does what enter does.
func (f *notificationsForm) click(a action, double bool) tea.Cmd {
	if a.kind != actItem || a.list != notificationList {
		return nil
	}
	f.sel, f.err = a.id, ""
	f.selected()
	if double {
		return f.enter()
	}
	return nil
}

// about says who sent n and how long ago, and High where it is, in width
// cells; the sender is what is cut.
func (f *notificationsForm) about(n notify.Notification, width int) string {
	app, source := prose(n.App), prose(n.Source.Name)
	if app == "" && n.Source.Kind == notify.FromNearhost {
		app = "Nearhost"
	}
	from := app
	switch {
	case app == "":
		from = source
	case source != "":
		from += " on " + source
	}
	tail := age(f.m.now(), n.Created)
	if from != "" {
		tail = " · " + tail
	}
	high := ""
	if n.Priority == notify.High {
		tail, high = tail+" · ", "High"
	}
	from = ansi.Truncate(from, max(width-ansi.StringWidth(tail+high), 0), "…")
	return styleDim.Render(from+tail) + styleAmber.Render(high)
}

// lines draws the list, or the whole of the notification being read.
func (f *notificationsForm) lines(width int) []string {
	list, at := f.selected()
	if at < 0 {
		return []string{"No notifications yet."}
	}
	if f.reading {
		n := list[at]
		out := append(wrap(styleTitle.Render(prose(n.Title)), width), f.about(n, width), "")
		for _, l := range strings.Split(n.Body, "\n") {
			out = append(out, wrap(clean(l), width)...)
		}
		return out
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
// as far down as the body has been scrolled, or as far as keeps the selected
// item whole.
func (f *notificationsForm) viewFrom(total, room int) int {
	if f.reading {
		f.top = min(f.top, total-room)
		return f.top
	}
	return min(max(f.to-room, 0), f.from, total-room)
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
		return []footerItem{{"↑↓", "scroll"}, {"esc", "back"}}
	case at < 0:
		return []footerItem{{"esc", "close"}}
	}
	items := []footerItem{{"↑↓", "select"}}
	if _, _, ok := linkTarget(list[at].Link); ok {
		items = append(items, footerItem{"enter", "open"})
	} else if f.cut(list[at]) {
		items = append(items, footerItem{"enter", "read"})
	}
	if f.m.b.Inbox().Unread > 0 {
		items = append(items, footerItem{"r", "mark all read"})
	}
	return append(items, footerItem{"esc", "close"})
}
