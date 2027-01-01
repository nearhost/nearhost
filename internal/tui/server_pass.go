package tui

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/grants"
)

// passRow is a row of the agent rows a panel lists, one of four: an open
// passthrough on the pinned passthroughs row's panel, a served tree of
// documents or collection of media on the pinned files row's, or an Always
// allow grant in a server panel's always allowed section.
type passRow struct {
	pass  *engine.Passthrough
	tree  *documents.Tree
	media *documents.Collection
	grant *grants.Grant
}

// key names the row's passthrough, tree, collection or grant, so the
// selection can follow it while rows come and go around it.
func (r passRow) key() string {
	switch {
	case r.grant != nil:
		return "grant " + r.grant.Kind + " " + r.grant.Requester
	case r.tree != nil:
		return "tree " + r.tree.ID
	case r.media != nil:
		return "media " + r.media.ID
	}
	return "pass " + r.pass.ID
}

// served is the server of a row of the files panel, and when it was opened.
func (r passRow) served() (server string, opened time.Time) {
	if r.media != nil {
		return r.media.Server, r.media.Opened
	}
	return r.tree.Server, r.tree.Opened
}

// kindOrder places passthrough grants before documents grants, and any
// other kind after both.
func kindOrder(kind string) int {
	switch kind {
	case grants.KindPassthrough:
		return 0
	case grants.KindDocuments:
		return 1
	}
	return 2
}

// panelRows are the rows of the selected row's panel, and the error that
// kept its grants from being read, when one did. A server's panel has its
// grants, sorted by requester and kind. The passthroughs row has every
// server's passthroughs and the files row every server's trees and
// collections. They are read from the backend each time, so what the engine
// closes is gone at once. The grants are those fetchGrants last read, since
// reading them blocks. The focus on the rows ends when none are left. The
// selected row is found again by its key, so a row opened or closed
// meanwhile does not move the selection onto another; when it is gone, the
// selection stays at its place within the rows.
func (m *Model) panelRows() ([]passRow, error) {
	kind, name := m.selected()
	return m.follow(m.rowsOf(kind, name))
}

// rowsOf are the rows of the panel of the row of kind and name, as they are
// now, and the grants' error.
func (m *Model) rowsOf(kind rowKind, name string) ([]passRow, error) {
	var rows []passRow
	switch kind {
	case rowPasses:
		passes := slices.Clone(m.b.Passthroughs(""))
		sort.SliceStable(passes, func(i, j int) bool {
			if a, b := serverRank(m.cfg, passes[i].Server), serverRank(m.cfg, passes[j].Server); a != b {
				return a < b
			}
			return passes[i].Remote < passes[j].Remote
		})
		for i := range passes {
			rows = append(rows, passRow{pass: &passes[i]})
		}
		return rows, nil
	case rowFiles:
		trees, media := slices.Clone(m.b.Documents("")), slices.Clone(m.b.Media(""))
		for i := range trees {
			rows = append(rows, passRow{tree: &trees[i]})
		}
		for i := range media {
			rows = append(rows, passRow{media: &media[i]})
		}
		// By server, the newest first on each.
		sort.SliceStable(rows, func(i, j int) bool {
			si, oi := rows[i].served()
			sj, oj := rows[j].served()
			if a, b := serverRank(m.cfg, si), serverRank(m.cfg, sj); a != b {
				return a < b
			}
			return oi.After(oj)
		})
		return rows, nil
	case rowServer:
	default:
		return nil, nil
	}
	var gs []grants.Grant
	var err error
	if e := m.grantCache[name]; e != nil {
		gs, err = slices.Clone(e.list), e.err
	}
	sort.SliceStable(gs, func(i, j int) bool {
		if gs[i].Requester != gs[j].Requester {
			return gs[i].Requester < gs[j].Requester
		}
		return kindOrder(gs[i].Kind) < kindOrder(gs[j].Kind)
	})
	for i := range gs {
		rows = append(rows, passRow{grant: &gs[i]})
	}
	return rows, err
}

// follow moves the selection to where its row now is among rows, as the
// focus on the rows needs.
func (m *Model) follow(rows []passRow, err error) ([]passRow, error) {
	if m.passFocus {
		if i := slices.IndexFunc(rows, func(r passRow) bool { return r.key() == m.passSel }); i >= 0 {
			m.passRow = i
		} else {
			m.passRow = max(min(m.passRow, len(rows)-1), 0)
		}
		m.passFocus = len(rows) > 0
		if m.passFocus {
			m.passSel = rows[m.passRow].key()
		}
	}
	return rows, err
}

// serverRank orders servers: this machine first, then the config's order,
// and a server the config lacks last.
func serverRank(cfg *config.Config, server string) int {
	if server == config.LocalServer {
		return 0
	}
	for i, s := range cfg.Servers {
		if s.Name == server {
			return i + 1
		}
	}
	return len(cfg.Servers) + 1
}

// age is how long ago t was, as a short word: "12m".
func age(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	return fmt.Sprintf("%dd", int(d/(24*time.Hour)))
}

// rowText is the row's line.
func (m *Model) rowText(r passRow) string {
	now := m.now()
	if g := r.grant; g != nil {
		return RequesterName(g.Requester) + " · " + clean(g.Kind) + " · since " + g.Created.Local().Format("2 Jan")
	}
	if tr := r.tree; tr != nil {
		return m.treeText(*tr)
	}
	p := r.pass
	parts := []string{fmt.Sprintf("%d → localhost:%d", p.Remote, p.Local), RequesterName(p.Requester)}
	if l := agentWords(p.Label); l != "" {
		parts = append(parts, l)
	}
	if s := clean(p.Session); s != "" {
		parts = append(parts, string([]rune(s)[:min(len([]rune(s)), 8)]))
	}
	return strings.Join(append(parts, age(now, p.Opened)), " · ")
}

// passLines draws the server's grants for its panel, in at most room lines
// where it can: a label line, then a line a row, the selected one filled while the rows have the focus. The labels are longer
// than a field's, so they have lines of their own. When the rows do not
// fit, a window of them that holds the selection is shown, as many rows as
// fit and at least the selected one, and a dim "+N more" line says how many
// are hidden above it, under the first row's label, and below it.
func (m *Model) passLines(name string, width, room int) []string {
	rows, err := m.follow(m.rowsOf(rowServer, name))
	// A grants error is news only beside what agents have open, or with
	// the rows selected; otherwise every server panel of a run without
	// agents would carry it.
	var errLines []string
	if err != nil && (m.passFocus || m.openCounts(name) != "") {
		if len(rows) == 0 {
			errLines = append(errLines, styleLabel.UnsetWidth().Render("always allowed"))
		}
		for _, l := range wrap(sentence(clean(err.Error())), width-2) {
			errLines = append(errLines, "  "+styleAmber.Render(l))
		}
	}
	label := func(passRow) string { return "always allowed" }
	drawn := make([][]string, len(rows))
	labels, total := map[string]bool{}, len(errLines)
	for i, r := range rows {
		sel := m.passFocus && i == m.passRow
		for j, l := range wrap(m.rowText(r), width-2) {
			lead, style := "  ", styleText
			if sel {
				style = style.Background(colourSelected)
				if j == 0 {
					lead = styleBeacon.Render("▌") + " "
				}
			}
			drawn[i] = append(drawn[i], lead+style.Render(l))
		}
		if !labels[label(r)] {
			labels[label(r)] = true
			total++
		}
		total += len(drawn[i])
	}
	from, to := 0, len(rows)
	if total > room && len(rows) > 0 {
		from, to = m.passWindow(drawn, room-(total-lineCount(drawn))-2)
	}
	// The marker above the rows is left out when it, and the marker below
	// them, would push the rows shown, and so the selected one, past the
	// panel's end.
	below := 0
	if to < len(rows) {
		below = 1
	}
	above := from > 0
	if above {
		heads := map[string]bool{}
		for _, r := range rows[from:to] {
			heads[label(r)] = true
		}
		above = len(heads)+1+below+lineCount(drawn[from:to]) <= room
	}
	var lines []string
	shown := map[string]bool{}
	for i := from; i < to; i++ {
		if l := label(rows[i]); !shown[l] {
			lines = append(lines, styleLabel.UnsetWidth().Render(l))
			shown[l] = true
		}
		if i == from && above {
			lines = append(lines, "  "+styleDim.Render(fmt.Sprintf("+%d more", from)))
		}
		// Each line of a grant shown, to the panel's edge, is a click on it.
		lines = append(lines, tagLines("grant", strconv.Itoa(i), drawn[i], width)...)
	}
	if to < len(rows) {
		lines = append(lines, "  "+styleDim.Render(fmt.Sprintf("+%d more", len(rows)-to)))
	}
	return append(lines, errLines...)
}

// lineCount is how many lines the rows drawn take.
func lineCount(drawn [][]string) int {
	n := 0
	for _, d := range drawn {
		n += len(d)
	}
	return n
}

// passWindow is the rows from and up to to that are shown of those drawn,
// in room lines: the selected row, and as many around it as fit. A panel
// too short for even that row still shows it, and nothing more. The window
// moves only as far as the selection
// needs it to, so it stays put while the selection moves within it, and it
// is filled again from above when rows below it go.
func (m *Model) passWindow(drawn [][]string, room int) (int, int) {
	fits := func(from, to int) bool {
		return to-from <= 1 || lineCount(drawn[from:to]) <= room
	}
	sel := 0
	if m.passFocus {
		sel = m.passRow
	} else {
		m.passTop = 0
	}
	top := max(min(m.passTop, sel), 0)
	for !fits(top, sel+1) {
		top++
	}
	end := sel + 1
	for end < len(drawn) && fits(top, end+1) {
		end++
	}
	for top > 0 && fits(top-1, end) {
		top--
	}
	m.passTop = top
	return top, end
}

// passKey handles a key while a panel's rows have the focus: a server's
// always allowed grants, or the passthroughs or files of a pinned row.
// It reports whether the key was one of theirs.
func (m *Model) passKey(s string) (tea.Cmd, bool) {
	kind, name := m.selected()
	if kind != rowServer && kind != rowPasses && kind != rowFiles {
		m.passFocus = false
		return nil, false
	}
	sel := m.passSel
	rows, _ := m.panelRows()
	if !m.passFocus {
		return nil, false // the rows were all closed
	}
	// The selected row was closed since it was drawn, and the selection
	// moved to a row the user has not seen selected yet.
	moved := rows[m.passRow].key() != sel
	switch s {
	case "tab", "esc":
		m.passFocus, m.panelErr = false, ""
	case "up", "k":
		m.passRow = max(m.passRow-1, 0)
		m.passSel = rows[m.passRow].key()
	case "down", "j":
		m.passRow = min(m.passRow+1, len(rows)-1)
		m.passSel = rows[m.passRow].key()
	case "enter":
		r := rows[m.passRow]
		if r.tree == nil && r.media == nil {
			return nil, false
		}
		if moved {
			return nil, true // the next draw shows the row enter would open
		}
		return m.openFiles(r), true
	case "x":
		if moved {
			return nil, true // the next draw shows the row x would close
		}
		if p := rows[m.passRow].pass; p != nil && m.passClosing[p.ID] {
			return nil, true // its close is running
		}
		r := rows[m.passRow]
		server := name
		switch {
		case r.pass != nil:
			server = r.pass.Server
		case r.tree != nil:
			server = r.tree.Server
		case r.media != nil:
			server = r.media.Server
		}
		return m.closeRow(server, r), true
	case "o":
		if r := rows[m.passRow]; kind == rowFiles {
			if moved {
				return nil, true
			}
			return m.openFiles(r), true
		}
		p := rows[m.passRow].pass
		if p == nil || kind != rowPasses {
			return nil, false
		}
		if moved {
			return nil, true
		}
		url, key := passURL(*p), m.sel
		return func() tea.Msg { return openedMsg{key, url, m.b.Open(url)} }, true
	case "y":
		p := rows[m.passRow].pass
		if p == nil || kind != rowPasses {
			return nil, false
		}
		if moved {
			return nil, true
		}
		return copyText(m.sel, passURL(*p)), true
	default:
		return nil, false
	}
	return nil, true
}

// openFiles opens the row of the files panel in the browser: a tree's newest
// document, or a collection's page.
func (m *Model) openFiles(r passRow) tea.Cmd {
	if r.media != nil {
		return m.openCollection(*r.media)
	}
	return m.openTree(*r.tree)
}

// closeRow closes the selected passthrough, or asks before revoking the
// selected grant or no longer serving the selected tree or collection.
func (m *Model) closeRow(server string, r passRow) tea.Cmd {
	m.panelErr = ""
	if g := r.grant; g != nil {
		m.form = &revokeForm{b: m.b, w: m.work, server: server, requester: g.Requester, kind: g.Kind}
		return nil
	}
	if tr := r.tree; tr != nil {
		m.form = &unserveForm{w: m.work, server: server, id: tr.ID, what: m.treeRoot(*tr), remove: m.b.RemoveDocuments,
			note: "Its pages stop loading in the browser. The files stay where they are."}
		return nil
	}
	if c := r.media; c != nil {
		m.form = &unserveForm{w: m.work, server: server, id: c.ID, what: collectionName(*c), remove: m.b.RemoveMedia,
			note: "Its page stops loading in the browser. The files stay where they are."}
		return nil
	}
	b, p, key := m.b, *r.pass, m.sel
	if m.passClosing == nil {
		m.passClosing = map[string]bool{}
	}
	m.passClosing[p.ID] = true
	return m.work.do(func(ctx context.Context) tea.Msg {
		return passClosedMsg{key, p, b.ClosePassthrough(ctx, p.ID)}
	})
}

// passClosedMsg is the outcome of closing a passthrough from its server's
// panel, the row of key.
type passClosedMsg struct {
	key string
	p   engine.Passthrough
	err error
}

// passClosed logs a passthrough closed from the panel, or shows why it could
// not be. Either way, x may close it again.
func (m *Model) passClosed(msg passClosedMsg) {
	delete(m.passClosing, msg.p.ID)
	if msg.err != nil {
		m.refused(msg.key, msg.err)
		return
	}
	m.logs.noteOn(msg.key, fmt.Sprintf("Closed port %d for %s.", msg.p.Remote, RequesterName(msg.p.Requester)))
}

// revokeForm asks before taking back a grant, and takes it back on yes. It is
// not a confirmForm, which edits the config file.
type revokeForm struct {
	noClicks
	b                       Backend
	w                       *worker
	server, requester, kind string
	busy                    bool
	err                     string
	seq                     int
}

// revokedMsg is the outcome of taking back a grant.
type revokedMsg struct {
	seq                     int
	server, requester, kind string
	err                     error
}

// update answers y by taking the grant back, on the worker, and n or esc by
// closing the question.
func (f *revokeForm) update(msg tea.Msg) tea.Cmd {
	km, ok := msg.(tea.KeyPressMsg)
	if !ok || f.busy {
		return nil // a revoke runs to its end
	}
	switch km.String() {
	case "y":
		f.seq = nextSeq()
		f.busy, f.err = true, ""
		seq, b, server, requester, kind := f.seq, f.b, f.server, f.requester, f.kind
		return f.w.do(func(context.Context) tea.Msg {
			return revokedMsg{seq, server, requester, kind, b.RevokeGrant(server, requester, kind)}
		})
	case "n", "esc":
		return closeForm
	}
	return nil
}

// lines draws what the question adds to its title.
func (f *revokeForm) lines(width int) []string {
	note := "Open passthroughs stay open."
	switch f.kind {
	case grants.KindDocuments:
		note = "Documents being served stay served."
	case grants.KindMedia:
		note = "Files being served stay served."
	}
	lines := wrap(note, width)
	if f.busy {
		lines = append(lines, "", busyLine("Revoking…"))
	}
	if f.err != "" {
		lines = append(lines, "")
		lines = append(lines, errorLines(f.err, width)...)
	}
	return lines
}

// heading is the question.
func (f *revokeForm) heading() heading {
	return heading{title: "Stop always allowing " + RequesterName(f.requester) + grantWhat(f.kind) + " " + docWhere(f.server) + "?"}
}

// keys are y and n, and none while the revoke runs.
func (f *revokeForm) keys() []footerItem {
	if f.busy {
		return nil
	}
	return []footerItem{{"y", "revoke"}, {"n", "keep"}}
}

// grantWhat is what a grant of kind lets its requester do, as words that
// follow the requester's name: " to show documents" for a documents grant,
// " to show media" for a media grant, and nothing for a passthrough grant, the
// first kind there was.
func grantWhat(kind string) string {
	switch kind {
	case grants.KindDocuments:
		return " to show documents"
	case grants.KindMedia:
		return " to show media"
	}
	return ""
}

// revoked takes the outcome of a revoke: the question closes when it was
// made, and shows why not otherwise.
func (m *Model) revoked(msg revokedMsg) {
	f, ok := m.form.(*revokeForm)
	if !ok || f.seq != msg.seq {
		return
	}
	f.busy = false
	if msg.err != nil {
		f.err = msg.err.Error()
		return
	}
	m.form = nil
	if e := m.grantCache[msg.server]; e != nil {
		// A read still running began before the revoke, and may hold the
		// grant: its outcome is dropped, and the grants read again at
		// once.
		e.gen++
		e.list = slices.DeleteFunc(slices.Clone(e.list), func(g grants.Grant) bool {
			return g.Requester == msg.requester && g.Kind == msg.kind
		})
		e.at, e.busy = time.Time{}, false
	}
	m.logs.noteOn(rowKey(rowServer, msg.server), fmt.Sprintf("Stopped always allowing %s%s.", RequesterName(msg.requester), grantWhat(msg.kind)))
}

// openCounts says what is open on the server for agents, as the open field
// shows it: "1 passthrough, 2 documents, 1 collection", and "" when nothing is.
func (m *Model) openCounts(server string) string {
	var counts []string
	if n := len(m.b.Passthroughs(server)); n > 0 {
		counts = append(counts, plural(n, "passthrough"))
	}
	if n := len(m.b.Documents(server)); n > 0 {
		counts = append(counts, plural(n, "document"))
	}
	if n := len(m.b.Media(server)); n > 0 {
		counts = append(counts, plural(n, "collection"))
	}
	return strings.Join(counts, ", ")
}

// grantsEvery is how long the grants read for a server are fresh.
const grantsEvery = 5 * time.Second

// grantsEntry is the grants last read for a server.
type grantsEntry struct {
	list []grants.Grant
	err  error
	at   time.Time // when they were read; zero when they must be read again
	busy bool      // a read is running
	// gen counts the revokes made on the server; a read begun before the
	// latest is stale.
	gen int
}

// grantsMsg is the outcome of reading a server's grants, a read begun at
// generation gen of its entry.
type grantsMsg struct {
	server string
	list   []grants.Grant
	err    error
	gen    int
}

// fetchGrants reads the selected server's grants on the worker when they are
// not known or no longer fresh. Reading them blocks, so the panel draws
// from what was last read.
func (m *Model) fetchGrants() tea.Cmd {
	kind, name := m.selected()
	if kind != rowServer || m.quitting {
		return nil
	}
	if m.grantCache == nil {
		m.grantCache = map[string]*grantsEntry{}
	}
	e := m.grantCache[name]
	if e == nil {
		e = &grantsEntry{}
		m.grantCache[name] = e
	}
	if e.busy || (!e.at.IsZero() && m.now().Sub(e.at) < grantsEvery) {
		return nil
	}
	e.busy = true
	b, gen := m.b, e.gen
	return m.work.do(func(context.Context) tea.Msg {
		list, err := b.Grants(name)
		return grantsMsg{name, list, err, gen}
	})
}

// gotGrants keeps the grants that were read, unless a revoke was made
// since the read began, as the read may still hold the grant revoked.
func (m *Model) gotGrants(msg grantsMsg) {
	if m.grantCache == nil {
		m.grantCache = map[string]*grantsEntry{}
	}
	gen := 0
	if e := m.grantCache[msg.server]; e != nil {
		if msg.gen < e.gen {
			return
		}
		gen = e.gen
	}
	m.grantCache[msg.server] = &grantsEntry{list: msg.list, err: msg.err, at: m.now(), gen: gen}
}
