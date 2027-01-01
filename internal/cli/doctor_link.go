package cli

import (
	"strings"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/report"
)

// checkLink reports how the link to another core is; nothing when there is none.
// A running core says how it goes, asked as in checkPush, which has the row for
// one that didn't say. With none running link.json is read, and left as it is:
// the other core isn't called from here.
func checkLink(b doctorBackend, answered bool, status func() (control.Status, error)) []check {
	path := ""
	if b.pushFiles != nil {
		if files, err := b.pushFiles(); err == nil {
			path = files.link
		}
	}
	if answered {
		st, err := status()
		switch {
		case err != nil || st.Link == nil:
			return nil
		case !st.Link.Linked:
			return []check{linkFileRow(path)}
		}
		return linkRows(*st.Link, st.Push)
	}
	if path == "" {
		return nil
	}
	p, linked, err := link.Read(path)
	switch {
	case err != nil:
		return []check{linkFileRow(path)}
	case !linked:
		return nil
	}
	detail := "how the link is can't be said, as Nearhost isn't running here"
	if p.Unwatched {
		detail += linkUnwatched
	}
	return append([]check{problem("Link", levelInfo, report.DoctorNotChecked, linkedWithRow(p.Machine)+detail,
		"start it with nearhost -d, then run nearhost doctor again")}, throughRow(p.Joined, p.Machine)...)
}

// linkRows are the rows of l, which is linked. push is how this core's pushes go.
func linkRows(l control.LinkInfo, push *control.PushStatus) []check {
	var rows []check
	for i, w := range linkSays(l, linkNow(), linkHere) {
		c := w.check
		if i == 0 {
			c.detail = linkedWithRow(l.Machine) + c.detail
		}
		if c.code == report.LinkKeysDiffer && push != nil {
			// Whose the other core's are isn't known here.
			var names []string
			for _, d := range push.Devices {
				if d.Subscribed {
					names = append(names, printable(d.Name))
				}
			}
			if len(names) > 0 {
				c.detail += ": here, " + andList(names)
			}
		}
		rows = append(rows, c)
	}
	return append(rows, throughRow(l.Joined, l.Machine)...)
}

func linkedWithRow(machine string) string { return "Linked with " + printable(machine) + " — " }

// throughRow is the row that says whose app this core's notifications come
// through, if it joined the one on machine.
func throughRow(joined bool, machine string) []check {
	if !joined {
		return nil
	}
	return []check{{name: "Push", detail: "notifications from this machine go through the app from " + printable(machine)}}
}

// linkFileRow is the row of a link file at path that can't be used. The core says
// only that it can't: its status goes to paired devices.
func linkFileRow(path string) check {
	m := link.FileProblem(path)
	c := problem("Link file", levelFail, m.Code, printable(m.Title), stepLine(m.Fix[0]))
	c.steps = m.Fix
	return c
}

// andList is names in a sentence.
func andList(names []string) string {
	last := len(names) - 1
	if last < 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:last], ", ") + " and " + names[last]
}
