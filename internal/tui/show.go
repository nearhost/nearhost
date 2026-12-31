package tui

import (
	"context"
	"errors"
	"fmt"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/report"
)

// showing is an agent's request to show something, a document or media, as
// the box that answers it and the log need it.
type showing struct {
	kind   showKind
	id     string
	origin string
	who    string // who asked and where: "Claude Code on apollo"
	what   string // what would be shown, made safe to draw
}

// showKind is the kind of what a request asks to show.
type showKind int

const (
	showDocument showKind = iota
	showMedia
)

// showForm is what the boxes that ask to show something share: the answer,
// yes, no, or always allow. It is given on the worker, since serving and
// opening what is shown blocks. Once an answer fails, the box shows why and
// can only be closed, as passForm's does.
type showForm struct {
	noClicks
	w *worker
	s showing
	// give answers the request.
	give func(ctx context.Context, id string, a Answer) error
	// canAlways is set when Always allow may be offered.
	canAlways bool
	busy      bool
	err       string
	// ended is set when the failed answer found the request no longer
	// waiting, or ended it.
	ended bool
	// opened is set when the failed answer still answered the request:
	// what was asked for opened, and only Always allow was not saved.
	opened bool
	// last is the answer given last, which decline gives again when it was
	// No.
	last Answer
}

// showBox is a box that holds a showForm.
type showBox interface {
	shows(msg showAnsweredMsg) bool
	answered(msg showAnsweredMsg) bool
}

// showAnsweredMsg is the outcome of answering a request to show something.
type showAnsweredMsg struct {
	s      showing
	answer Answer
	err    error
}

func (f *showForm) update(msg tea.Msg) tea.Cmd {
	km, ok := msg.(tea.KeyPressMsg)
	if !ok || f.busy {
		return nil // an answer runs to its end
	}
	if f.err != "" {
		switch km.String() {
		case "n", "esc":
			if f.ended || f.opened {
				return closeForm
			}
			return tea.Batch(closeForm, f.decline())
		}
		return nil
	}
	switch km.String() {
	case "y":
		return f.answer(AnswerYes)
	case "A", "shift+a":
		if f.canAlways {
			return f.answer(AnswerAlways)
		}
	case "n", "esc":
		return f.answer(AnswerNo)
	}
	return nil
}

// answer gives a to the backend on the worker.
func (f *showForm) answer(a Answer) tea.Cmd {
	f.last, f.busy, f.err = a, true, ""
	give, s := f.give, f.s
	return f.w.do(func(ctx context.Context) tea.Msg {
		return showAnsweredMsg{s, a, give(ctx, s.id, a)}
	})
}

// decline ends the request on the worker, as the box closes after a failed
// answer that left the request waiting: with the No that failed, or with
// AnswerClose after a Yes or Always allow, as the user did not say No. It
// is best effort: only a No that takes is logged.
func (f *showForm) decline() tea.Cmd {
	give, s, a := f.give, f.s, AnswerClose
	if f.last == AnswerNo {
		a = AnswerNo
	}
	return f.w.do(func(ctx context.Context) tea.Msg {
		if err := give(ctx, s.id, a); err != nil || a != AnswerNo {
			return nil
		}
		// A No that took holds back the server's other requests, which
		// the queue drops as for any No.
		return showAnsweredMsg{s: s, answer: AnswerNo}
	})
}

// answered takes the outcome of an answer; it reports whether the box is
// done.
func (f *showForm) answered(msg showAnsweredMsg) bool {
	if !f.shows(msg) {
		return false
	}
	f.busy = false
	if msg.err != nil {
		f.err, f.ended = msg.err.Error(), errors.Is(msg.err, ErrRequestEnded)
		f.opened = errors.Is(msg.err, ErrAllowNotSaved)
		// A No on a request that has ended has nothing to show.
		return msg.answer == AnswerNo && f.ended
	}
	return true
}

// shows reports whether the box asks about the request msg is the outcome of.
// A No that decline gave again can land once another request's box is open.
func (f *showForm) shows(msg showAnsweredMsg) bool {
	return msg.s.kind == f.s.kind && msg.s.id == f.s.id
}

// outcome draws how the answer goes: that it runs, or why it failed.
func (f *showForm) outcome(width int) []string {
	var lines []string
	if f.busy {
		lines = append(lines, "", busyLine("Opening…"))
	}
	if f.err != "" {
		lines = append(lines, "")
		lines = append(lines, errorLines(f.err, width)...)
		if f.ended {
			lines = append(lines, "", "This request has ended, so the agent has stopped waiting for it.")
		}
	}
	return lines
}

func (f *showForm) keys() []footerItem {
	if f.busy {
		return nil
	}
	if f.err != "" {
		return []footerItem{{"esc", "close"}}
	}
	items := []footerItem{{"y", "yes"}, {"n", "no"}}
	if f.canAlways {
		items = append(items, footerItem{"A", "always allow"})
	}
	return items
}

// gotShow queues a, a request to show something, and says it came.
func (m *Model) gotShow(a asked) tea.Cmd {
	s, _ := a.showing()
	text := fmt.Sprintf("%s wants to show %s", s.who, s.what)
	m.logs.note(text + ".")
	m.waiting = append(m.waiting, a)
	return m.notify(text)
}

// showAnswered logs the outcome of an answer, whatever is open now, as
// passAnswered does, and closes the box only when that is the one that
// answered.
func (m *Model) showAnswered(msg showAnsweredMsg) tea.Cmd {
	shown := false
	if box, ok := m.form.(showBox); ok && box.shows(msg) {
		shown = true
		if box.answered(msg) {
			m.form = nil
		}
	}
	what, who := msg.s.what, msg.s.who
	switch {
	case errors.Is(msg.err, ErrRequestEnded) && (msg.answer == AnswerNo || errors.Is(msg.err, ErrAllowNotSaved)):
		m.logs.note(fmt.Sprintf("The request to show %s for %s had already ended.", what, who))
		return nil
	case errors.Is(msg.err, ErrAllowNotSaved):
		m.logs.note(fmt.Sprintf("Opened %s for %s, but Always allow was not saved.", what, who))
		return nil
	}
	if msg.err != nil {
		if !shown {
			verb := "show"
			if msg.answer == AnswerNo {
				verb = "decline"
			}
			// The user answered, and the box has gone: the alert says it.
			problem := report.From(msg.err)
			problem.Context = withContext(fmt.Sprintf("Could not %s %s for %s", verb, what, who), problem.Context)
			return m.showAlert(homeKey, problem)
		}
		return nil
	}
	line := fmt.Sprintf("Opened %s for %s.", what, who)
	if msg.answer == AnswerNo {
		line = fmt.Sprintf("Declined to show %s for %s.", what, who)
	}
	m.logs.note(line)
	if msg.answer == AnswerNo {
		m.dropHeldShows(msg.s.origin)
	}
	return nil
}

// dropHeldShows drops origin's requests to show documents and media from the
// queue, as a No to one of them ends the rest as held back, and logs each.
func (m *Model) dropHeldShows(origin string) {
	kept := m.waiting[:0]
	for _, a := range m.waiting {
		if s, ok := a.showing(); ok && s.origin == origin {
			m.logs.note(a.what() + " was held back, as you declined another.")
			continue
		}
		kept = append(kept, a)
	}
	m.waiting = kept
}
