package tui

import tea "charm.land/bubbletea/v2"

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
		return m.clickKey(a, double)
	case m.alertBox != nil, m.quitBox != nil:
		// The alert and quit boxes take a click on a key or an item and
		// nothing else: they have no fields and nothing to scroll, so any
		// other click while one is open does nothing.
		if a.kind != actKey && a.kind != actItem {
			return nil
		}
		return m.clickKey(a, double)
	case m.form != nil:
		return m.clickKey(a, double)
	case m.logView != nil:
		return m.clickKey(a, double)
	}
	if a.kind == actItem && a.list == "sidebar" {
		return m.clickSidebar(a, double)
	}
	return m.clickKey(a, double)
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
