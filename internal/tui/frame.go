package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
)

const (
	// narrowBelow is the width under which the compact layout is drawn.
	narrowBelow = 100
	// wideSidebar and narrowSidebar are the sidebar's widths.
	wideSidebar, narrowSidebar = 28, 18
	// bodyTop is the screen row the body starts on, below the header and
	// its rule.
	bodyTop = 2
)

// gap is the blank line between sections of a panel, or nothing where the
// terminal's line height already spaces its cells out (see cellsTall).
func (m *Model) gap() []string {
	if m.tallCells {
		return nil
	}
	return []string{""}
}

// narrow reports whether the window gets the compact layout.
func (m *Model) narrow() bool { return m.width < narrowBelow }

// sideWidth is the sidebar's width, its border not included.
func (m *Model) sideWidth() int {
	if m.narrow() {
		return narrowSidebar
	}
	return wideSidebar
}

// mainX is the screen column the main panel starts on: the sidebar, its
// border and two cells of space.
func (m *Model) mainX() int { return m.sideWidth() + 3 }

// mainWidth is the main panel's width, leaving a cell at the right edge.
func (m *Model) mainWidth() int { return m.width - m.mainX() - 1 }

// bodyHeight is the number of rows between the header's rule and the
// footer's.
// It is 0 while the help takes the body's place, and never negative.
func (m *Model) bodyHeight() int {
	if m.helpHidesBody() {
		return 0
	}
	return max(m.height-bodyTop-1-m.footerHeight(), 0)
}

// minBody is the fewest rows of body worth drawing beside the full help.
const minBody = 5

// helpHidesBody reports whether the open help leaves the body fewer than
// minBody rows, so the help takes the body's place.
func (m *Model) helpHidesBody() bool {
	return m.showHelp && m.height-bodyTop-1-helpRowsOf(m.mainHelp(), m.width) < minBody
}

// footerHeight is the number of rows the footer takes.
func (m *Model) footerHeight() int {
	if m.showHelp {
		return helpRowsOf(m.mainHelp(), m.width)
	}
	return 1
}

// bar draws a line of the header or footer: a cell of space at each end,
// left at the start and right at the end.
func (m *Model) bar(left, right string) string {
	return " " + spread(left, right, m.width-2) + " "
}

// header is the top line: the mark and name, and how the machine is.
func (m *Model) header() string {
	left := styleMark.Render(">") + styleText.Render(".") + " " + styleTitle.Render("nearhost")
	return m.bar(left, m.machineSummary())
}

// machineSummary says in a few words how the proxy, the local CA and the
// hosts block are. The compact layout shows one dot for all three.
func (m *Model) machineSummary() string {
	https, _ := m.b.Ports()
	sep := styleDim.Render(" · ")
	proxy := glyph(markRunning).String() + fmt.Sprintf(" :%d", https)
	proxyOK := true
	switch {
	case m.proxyErr != nil:
		proxy, proxyOK = glyph(markError).String()+styleRed.Render(" down"), false
	case !m.started:
		proxy = busyMark().String() + styleAmber.Render(" starting")
	}
	ca := "trusted"
	if !m.caTrusted {
		ca = styleAmber.Render("not trusted")
	}
	hostsText, hostsOK := hostsWord(m.hostsState)
	problems := len(m.problems())
	if m.narrow() {
		dot := glyph(markRunning).String()
		switch {
		case !proxyOK || problems > 0:
			dot = glyph(markError).String()
		case !m.started || !m.caTrusted || !hostsOK:
			dot = glyph(markAttention).String()
		}
		return dot + " " + styleDim.Render("proxy · CA · hosts")
	}
	summary := styleDim.Render("proxy") + " " + proxy + sep +
		styleDim.Render("CA") + " " + ca + sep +
		styleDim.Render("hosts") + " " + hostsText
	switch {
	case problems == 1:
		summary += sep + styleRed.Render("1 problem")
	case problems > 1:
		summary += sep + styleRed.Render(fmt.Sprintf("%d problems", problems))
	}
	return summary
}

// hostsChecking is the hosts state the backend gives before its first look
// at the hosts file.
const hostsChecking = "checking"

// hostsWord is what the header says about the hosts block, from what the
// backend says about it, and whether that is fine.
func hostsWord(state string) (string, bool) {
	switch {
	case state == "":
		return styleDim.Render("…"), true
	case state == hostsChecking:
		// The backend has not looked yet. That is no reason to warn, and
		// there is nothing to fix.
		return styleDim.Render("checking…"), true
	case strings.HasPrefix(state, "not managed"):
		return styleDim.Render("off"), true
	case state == "no names configured", strings.HasSuffix(state, " name"), strings.HasSuffix(state, " names"):
		return "ok", true
	}
	return styleAmber.Render("needs update"), false
}

// frame draws the whole screen: the header, the body and the footer, each
// set off by a rule.
func (m *Model) frame(body []string, footer string) string {
	lines := make([]string, 0, m.height)
	lines = append(lines, m.header(), rule(m.width))
	lines = append(lines, body...)
	if m.helpHidesBody() {
		// The help is the rest of the window; it needs the rule's row.
		lines = append(strings.Split(strings.Join(lines, "\n"), "\n"), strings.Split(footer, "\n")...)
		if len(lines) > m.height {
			lines = lines[:m.height]
		}
		for len(lines) < m.height {
			lines = append(lines, strings.Repeat(" ", m.width))
		}
		return strings.Join(lines, "\n")
	}
	lines = append(lines, rule(m.width), footer)
	return strings.Join(lines, "\n")
}

// columns draws the body: the sidebar, its border, and the main panel.
func (m *Model) columns() []string {
	height := m.bodyHeight()
	if height == 0 {
		return nil
	}
	side, sideBar := m.sidebar(m.sideWidth(), height)
	main, logBar := m.main(m.mainWidth(), height)
	border := styleRule.Render("│")
	lines := make([]string, height)
	for i := range lines {
		// The border is the sidebar's scrollbar's track, and the cell at
		// the right the panel log's.
		edge := border
		if sideBar[i] != " " {
			edge = sideBar[i]
		}
		lines[i] = side[i] + edge + "  " + main[i] + logBar[i]
	}
	return lines
}

// small reports whether the window is smaller than the interface needs. It
// decides both what is drawn and whether input acts, so the two agree.
func (m *Model) small() bool {
	return m.width < minWidth || m.height < minHeight
}

// tooSmall is the screen drawn in a window smaller than the interface needs.
func (m *Model) tooSmall() string {
	msg := fmt.Sprintf("Make the window larger (%d×%d at least). q quits.", minWidth, minHeight)
	return lipgloss.Place(m.width, m.height, lipgloss.Center, lipgloss.Center,
		lipgloss.NewStyle().Width(max(m.width, 1)).Render(msg))
}
