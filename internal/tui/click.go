package tui

import tea "charm.land/bubbletea/v2"

// clickAction does what a click on a control does, on the surface on top:
// the password box, the alert box, the quit box, a form, the log view, or
// the main screen. double is whether the click was the second of a
// double-click on the same control.
//
// A click on a key presses the key, on any surface. The alert and quit
// boxes take nothing but their keys and items, so a click on anything else
// while one is open does nothing.
func (m *Model) clickAction(a action, double bool) tea.Cmd {
	switch {
	case m.password != nil:
		return m.clickKey(a)
	case m.alertBox != nil:
		return m.clickKey(a)
	case m.quitBox != nil:
		return m.clickKey(a)
	case m.form != nil:
		return m.clickKey(a)
	case m.logView != nil:
		return m.clickKey(a)
	}
	return m.clickKey(a)
}

// clickKey presses the key of a click on a key, and does nothing for any
// other action.
func (m *Model) clickKey(a action) tea.Cmd {
	if a.kind != actKey {
		return nil
	}
	return m.key(keyPress(a.key))
}
