package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/safetext"
)

// treeRoot is the tree's folder as the panel shows it: below this machine's
// home as ~ for a tree on this machine, and as it was sent for one on a
// server.
func (m *Model) treeRoot(tr documents.Tree) string { return m.shortRoot(tr.Server, tr.Root) }

// treeText is the line of a served tree: its folder, the agent it was
// approved for, its newest document and how long ago that was opened.
func (m *Model) treeText(tr documents.Tree) string {
	parts := []string{m.treeRoot(tr), RequesterName(tr.Requester)}
	opened := tr.Opened
	if len(tr.Docs) > 0 {
		parts = append(parts, safetext.Visible(tr.Docs[0].Path))
		opened = tr.Docs[0].Opened
	}
	return strings.Join(append(parts, age(m.now(), opened)), " · ")
}

// openTree opens the tree's newest document in the browser.
func (m *Model) openTree(tr documents.Tree) tea.Cmd {
	doc := "the newest document"
	if len(tr.Docs) > 0 {
		doc = safetext.Visible(tr.Docs[0].Path)
	}
	b := m.b
	return m.openServed(fmt.Sprintf("Opened %s from %s.", doc, m.treeRoot(tr)), func() error { return b.OpenDocument(tr.ID) })
}

// openServed runs open, which opens a row of the files panel in the browser,
// on the worker, as opening the browser blocks. Its outcome is shown on the
// selected row: line in the log, or why it failed.
func (m *Model) openServed(line string, open func() error) tea.Cmd {
	m.panelErr = ""
	key := m.sel
	return m.work.do(func(context.Context) tea.Msg { return servedOpenedMsg{key, line, open()} })
}

// servedOpenedMsg is the outcome of opening a row of the files panel, the
// sidebar row of key. line says that it opened.
type servedOpenedMsg struct {
	key, line string
	err       error
}

// servedOpened logs what opened, or shows why it could not be.
func (m *Model) servedOpened(msg servedOpenedMsg) {
	if msg.err != nil {
		m.refused(msg.key, msg.err)
		return
	}
	m.logs.noteOn(msg.key, msg.line)
}

// unserveForm asks before no longer serving a tree or a collection, and stops
// serving it on yes.
type unserveForm struct {
	noClicks
	w      *worker
	server string
	id     string
	// what is the tree's folder or the collection's name, as the panel shows
	// it, and note what stops with it.
	what, note string
	// remove stops serving the id.
	remove func(id string) error
	busy   bool
	err    string
	seq    int
}

// unservedMsg is the outcome of no longer serving a tree or a collection.
type unservedMsg struct {
	seq          int
	server, what string
	err          error
}

// update answers y by removing it, on the worker, and n or esc by closing the
// question.
func (f *unserveForm) update(msg tea.Msg) tea.Cmd {
	km, ok := msg.(tea.KeyPressMsg)
	if !ok || f.busy {
		return nil // a removal runs to its end
	}
	switch km.String() {
	case "y":
		f.seq = nextSeq()
		f.busy, f.err = true, ""
		seq, remove, server, id, what := f.seq, f.remove, f.server, f.id, f.what
		return f.w.do(func(context.Context) tea.Msg {
			return unservedMsg{seq, server, what, remove(id)}
		})
	case "n", "esc":
		return closeForm
	}
	return nil
}

// lines draws what the question adds to its title.
func (f *unserveForm) lines(width int) []string {
	lines := wrap(f.note, width)
	if f.busy {
		lines = append(lines, "", busyLine("Stopping…"))
	}
	if f.err != "" {
		lines = append(lines, "")
		lines = append(lines, errorLines(f.err, width)...)
	}
	return lines
}

// heading is the question.
func (f *unserveForm) heading() heading {
	return heading{title: "Stop serving " + f.what + "?"}
}

// keys are y and n, and none while the removal runs.
func (f *unserveForm) keys() []footerItem {
	if f.busy {
		return nil
	}
	return []footerItem{{"y", "stop serving"}, {"n", "keep"}}
}

// unserved takes the outcome of a removal: the question closes when it
// was made, and shows why not otherwise.
func (m *Model) unserved(msg unservedMsg) {
	f, ok := m.form.(*unserveForm)
	if !ok || f.seq != msg.seq {
		return
	}
	f.busy = false
	if msg.err != nil {
		f.err = msg.err.Error()
		return
	}
	m.form = nil
	m.logs.noteOn(rowKey(rowServer, msg.server), fmt.Sprintf("Stopped serving %s.", msg.what))
}
