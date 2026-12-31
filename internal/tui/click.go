package tui

import (
	"strconv"

	tea "charm.land/bubbletea/v2"
)

// clickAction does what a click on a control does, on the surface on top:
// the password box, the alert box, the quit box, a form, the log view, or
// the main screen. double is whether the click was the second of a
// double-click on the same control.
//
// A click on a key presses the key, on any surface, through m.key, so it
// meets the same guards as the key: a request box that has only just
// opened ignores it, and the filter, the routes and the passthroughs with
// the focus take it as their own.
func (m *Model) clickAction(a action, double bool) tea.Cmd {
	switch {
	case m.password != nil:
		// The password box takes a click on a key or in its field.
		if a.kind == actField {
			m.password.clickField(a)
			return nil
		}
		return m.clickKey(a, double)
	case m.alertBox != nil:
		// The alert box takes a click on a key and nothing else: it has no
		// items, fields or anything to scroll.
		return m.clickKey(a, double)
	case m.quitBox != nil && !m.quitting:
		// The quit box takes a click on a key or one of its items. The
		// second click of a double-click on an item does nothing: the first
		// chose or ticked it.
		if a.kind == actItem && !double {
			return m.quitAnswered(m.quitBox.click(a))
		}
		return m.clickKey(a, double)
	case m.form != nil:
		// A form takes a click on a key as the key, and one on its items
		// or fields as its own, under the same guard as the keys: a
		// request box that has only just opened ignores it.
		if a.kind == actKey {
			return m.clickKey(a, double)
		}
		if m.guarding() || m.quitting {
			return nil
		}
		return m.form.click(a, double)
	case m.logView != nil:
		return m.clickKey(a, double)
	}
	if a.kind == actField && a.list == filterList {
		return m.clickFilter(a)
	}
	if a.kind == actItem {
		switch a.list {
		case "sidebar":
			return m.clickSidebar(a, double)
		case "route":
			return m.clickRoute(a)
		case "pass", "file", "grant":
			return m.clickPassRow(a, double)
		}
	}
	return m.clickKey(a, double)
}

// clickRoute gives the project panel's routes the focus with the clicked
// route selected. A double-click does nothing more: a click never changes
// a route's role. While the filter has the keys, a click here does
// nothing, as the routes' keys would not reach them.
func (m *Model) clickRoute(a action) tea.Cmd {
	kind, name := m.selected()
	p, ok := m.cfg.Project(name)
	i, err := strconv.Atoi(a.id)
	if m.filtering || kind != rowProject || !ok || err != nil || i < 0 || i >= len(p.Routes) {
		return nil
	}
	m.focusRoute(i)
	return nil
}

// clickPassRow gives the rows of the passthroughs or files panel, or
// a server panel's grants, the focus with the clicked row selected. The
// second click of a double-click on a passthrough, a tree or a collection
// opens it, as o does: a passthrough or a collection's page in the browser, a
// tree's newest document; on a grant it does nothing more. It never
// closes, removes or revokes one, which x alone does. When the rows moved
// between the two clicks, so that the second fell on another row, the second
// only selects it.
func (m *Model) clickPassRow(a action, double bool) tea.Cmd {
	want := rowPasses
	switch a.list {
	case "file":
		want = rowFiles
	case "grant":
		want = rowServer
	}
	kind, _ := m.selected()
	i, err := strconv.Atoi(a.id)
	if m.filtering || kind != want || err != nil {
		return nil
	}
	rows, _ := m.panelRows()
	if i < 0 || i >= len(rows) {
		return nil
	}
	again := m.passFocus && m.passSel == rows[i].key()
	m.focusPassRow(rows, i)
	if !double || !again || want == rowServer {
		return nil
	}
	cmd, _ := m.passKey("o")
	return cmd
}

// clickSidebar selects the row of a click on the sidebar. The second click
// of a double-click on a server's row also collapses or expands it; on any
// other row it does nothing more, as a double-click never starts or stops a
// project.
func (m *Model) clickSidebar(a action, double bool) tea.Cmd {
	m.selectRow(a.id)
	if double {
		if kind, name := m.selected(); kind == rowServer {
			m.collapsed[name] = !m.collapsed[name]
		}
	}
	return nil
}

// clickKey presses the key of a click on a key, and does nothing for any
// other action. The second click of a double-click on a key does nothing:
// the first pressed it, and a double-click never starts or stops a project
// or changes anything twice.
func (m *Model) clickKey(a action, double bool) tea.Cmd {
	if a.kind != actKey || double {
		return nil
	}
	return m.key(keyPress(a.key))
}
