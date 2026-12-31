package tui

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/config"
)

// controls are the controls a state draws besides its keys: the rows of
// each list, by id, and the fields, each a list and an id. They are read
// from what the surfaces hold, not from what is drawn.
type controls struct {
	items  map[string][]string
	fields [][2]string
}

// list adds the rows ids of list.
func (c *controls) list(list string, ids ...string) {
	if c.items == nil {
		c.items = map[string][]string{}
	}
	c.items[list] = append(c.items[list], ids...)
}

// indexes adds rows 0 to n-1 of list, whose ids are their indexes.
func (c *controls) indexes(list string, n int) {
	for i := range n {
		c.list(list, strconv.Itoa(i))
	}
}

// field adds the field id of list.
func (c *controls) field(list, id string) { c.fields = append(c.fields, [2]string{list, id}) }

// seen is what the walk of TestEveryControlIsTagged reached: each step
// of the two forms with steps, each kind of sidebar row, and each form
// type, so that one it does not reach fails the test.
var seen = map[string]bool{}

// shownKeys are the keys the state shows, as the surface on top holds
// them: the password box, the alert, the quit box or a form, the log or
// its help, the main screen's help, or the footer.
func shownKeys(m *Model) []footerItem {
	switch {
	case m.password != nil:
		return m.password.keys()
	case m.alertBox != nil || m.quitBox != nil || m.form != nil:
		return m.footerItems()
	case m.logView != nil && m.showHelp:
		return helpItems(logHelpGroups())
	case m.logView != nil:
		return m.logFooterShown()
	case m.showHelp:
		return helpItems(m.mainHelp())
	}
	return m.shownFooterItems(m.footerRoom())
}

// helpItems are the items of the groups of a help, as footer items.
func helpItems(groups []helpGroup) []footerItem {
	var items []footerItem
	for _, g := range groups {
		for _, b := range g.keys {
			items = append(items, footerItem{b.Keys()[0], ansi.Strip(b.Help().Desc)})
		}
	}
	return items
}

// shownControls are the lists and fields the state draws, as its surfaces
// hold them.
func shownControls(t *testing.T, m *Model) controls {
	t.Helper()
	var c controls
	switch {
	case m.password != nil:
		c.field(passwordList, passwordField)
	case m.alertBox != nil:
	case m.quitBox != nil:
		c.list(quitList, quitStop, quitLeaveItem, quitRemember)
	case m.form != nil:
		formControls(t, &c, m.form)
	case m.logView != nil, m.empty():
		// The log's entries are found from the frame, not from tags.
	default:
		mainControls(t, &c, m)
	}
	return c
}

// mainControls are the sidebar's rows and those of the main panel.
func mainControls(t *testing.T, c *controls, m *Model) {
	t.Helper()
	height := m.bodyHeight()
	if height == 0 {
		return // the help hides the body
	}
	// The rows of the sidebar's list in its window, as the sidebar keeps
	// it, and the pinned rows below it.
	all, list := m.sideLines(m.sideWidth()), m.listHeight(height)
	top := sidebarTop(all, m.sel, list)
	if (m.filtering || m.query() != "") && top == 0 {
		c.field(filterList, filterField)
	}
	for _, l := range all[top:min(top+list, len(all))] {
		if l.key != "" {
			c.list("sidebar", l.key)
		}
	}
	if m.pinned(height) {
		c.list("sidebar", row{kind: rowPasses}.key(), row{kind: rowFiles}.key())
	}
	kind, name := m.selected()
	seen[fmt.Sprintf("row kind %d", kind)] = true
	switch kind {
	case rowHome:
	case rowProject:
		p, _ := m.cfg.Project(name)
		for i, r := range p.Routes {
			if r.Role != config.RoleIgnore || m.routeFocus || m.showIgnored {
				c.list("route", strconv.Itoa(i))
			}
		}
	case rowPasses, rowFiles, rowServer:
		list := map[rowKind]string{rowPasses: "pass", rowFiles: "file", rowServer: "grant"}[kind]
		rows, _ := m.panelRows()
		c.indexes(list, len(rows))
	default:
		t.Errorf("no controls are known for the panel of a row of kind %d", kind)
	}
}

// formControls are the lists and fields of the open form's step. A form
// type, or a step, it does not know fails the test.
func formControls(t *testing.T, c *controls, f form) {
	t.Helper()
	seen[fmt.Sprintf("%T", f)] = true
	switch f := f.(type) {
	case *serverForm:
		seen[fmt.Sprintf("server step %d", f.step)] = true
		switch f.step {
		case serverStepHost:
			c.field(serverList, hostField)
			for i := f.top; i < min(f.top+f.rows(), len(f.shown())); i++ {
				c.list(hostsList, strconv.Itoa(i))
			}
		case serverStepName:
			c.field(serverList, hostField)
			c.field(serverList, nameField)
		case serverStepCheck:
			// The fields are plain text while the check runs or failed.
		default:
			t.Errorf("no controls are known for step %d of the server form", f.step)
		}
	case *projectForm:
		if f.sub != nil {
			formControls(t, c, f.sub)
			return
		}
		seen[fmt.Sprintf("project step %d", f.step)] = true
		switch f.step {
		case projectStepServer:
			c.indexes(serversList, len(f.servers)+1) // the last is New server…
		case projectStepPath:
			if f.edit == nil && f.busy == "" && f.files != nil {
				c.field(pathField, pathField)
				if n := len(f.candidates()); n > 1 {
					c.indexes(suggestList, n)
				}
			}
		case projectStepRegistry:
			c.indexes(registryList, len(registryChoices))
		case projectStepPresets:
			c.indexes(approveList, len(f.draft.Presets))
		case projectStepRoutes:
			if len(f.routes) == 0 {
				c.field(webPortField, webPortField)
				break
			}
			c.indexes(routesList, len(f.routes))
			c.list(roleList, rolePrev, roleNext)
			if f.editingHosts {
				c.field(hostsField, hostsField)
			}
		case projectStepDetails:
			c.field(detailsList, nameItem)
			c.field(detailsList, aliasItem)
		case projectStepConfirm:
			// The last look has keys alone.
		default:
			t.Errorf("no controls are known for step %d of the project form", f.step)
		}
	case *notificationsForm:
		if !f.reading {
			for _, n := range f.m.b.Inbox().Notifications {
				c.list(notificationList, n.ID)
			}
		}
	case *connectForm:
		c.indexes(connectList, len(f.names))
	case *changeForm, *confirmForm, *docForm, *mediaForm, *passForm, *firstRunForm, *unserveForm, *revokeForm:
		// Keys alone.
	default:
		t.Errorf("no controls are known for the form %T", f)
	}
}

// keysOnlyForms are the form types with keys alone, which the walk must
// each reach.
var keysOnlyForms = []form{&changeForm{}, &confirmForm{}, &docForm{}, &mediaForm{}, &passForm{}, &firstRunForm{}, &unserveForm{}, &revokeForm{}}

// checkTagged fails unless every control the state shows is drawn as one:
// each key it shows has a key's tag on the cells of its key and of what
// it does, each row of its lists an item's tag, and each field a field's
// tag. No tag is left once the tags are taken out.
func checkTagged(t *testing.T, state string, m *Model) {
	t.Helper()
	content := m.content()
	if strings.Contains(untag(content), tagScheme) || strings.Contains(m.View().Content, tagScheme) {
		t.Errorf("%s: a tag is left once they are taken out", state)
	}
	lines := m.screenLines()
	rows := strings.Split(screen(m), "\n")

	for _, it := range shownKeys(m) {
		if untaggedHelp[it.key] {
			continue
		}
		re := regexp.MustCompile(`(^|[\s│·])(` + regexp.QuoteMeta(it.key) + ` +)` + regexp.QuoteMeta(it.label))
		found := false
		for y, r := range rows {
			for _, at := range re.FindAllStringSubmatchIndex(r, -1) {
				found = true
				x := ansi.StringWidth(r[:at[4]])
				parts := keyParts(it.key)
				for _, p := range parts {
					for _, g := range p.text {
						a, ok := tagAt(lines, point{x, y})
						switch {
						case p.key == "" && ok:
							t.Errorf("%s: the slash of %q is a control: %+v", state, it.key+" "+it.label, a)
						case p.key != "" && (!ok || a.kind != actKey || a.key != p.key):
							t.Errorf("%s: %q of %q is not a click on %s (tag %+v)", state, string(g), it.key+" "+it.label, p.key, a)
						}
						x += ansi.StringWidth(string(g))
					}
				}
				x = ansi.StringWidth(r[:at[5]])
				for _, g := range it.label {
					if a, ok := tagAt(lines, point{x, y}); !ok || a.kind != actKey || a.key != parts[0].key {
						t.Errorf("%s: %q of the label of %q is not a click on %s (tag %+v)", state, string(g), it.key+" "+it.label, parts[0].key, a)
					}
					x += ansi.StringWidth(string(g))
				}
			}
		}
		if !found {
			t.Errorf("%s: the key %q is not on the screen:\n%s", state, it.key+" "+it.label, screen(m))
		}
	}

	// Where each row's tag is: a cell of it on each line it is on.
	items, fields := map[[2]string]map[int]int{}, map[[2]string]bool{}
	for y, l := range lines {
		for x := range l {
			a, ok := parseTag(l[x].Link.URL)
			switch {
			case !ok:
			case a.kind == actItem:
				id := [2]string{a.list, a.id}
				if items[id] == nil {
					items[id] = map[int]int{}
				}
				if _, ok := items[id][y]; !ok {
					items[id][y] = x
				}
			case a.kind == actField:
				fields[[2]string{a.list, a.id}] = true
			}
		}
	}
	want := shownControls(t, m)
	lists := make([]string, 0, len(want.items))
	for list := range want.items {
		lists = append(lists, list)
	}
	slices.Sort(lists)
	for _, list := range lists {
		for _, id := range want.items[list] {
			at := items[[2]string{list, id}]
			if at == nil {
				t.Errorf("%s: row %s of the list %s is not a control:\n%s", state, id, list, screen(m))
			}
			for y, x := range at {
				if !wholeRow(m, lines, y, x) {
					t.Errorf("%s: row %s of the list %s is a control on only part of line %d:\n%s", state, id, list, y, screen(m))
				}
			}
		}
	}
	for _, f := range want.fields {
		if !fields[f] {
			t.Errorf("%s: the field %s of %s is not a control:\n%s", state, f[1], f[0], screen(m))
		}
	}
}

// wholeRow reports whether the tag at x on line y covers its row's text on
// the line: the first and the last cell of text in the panel or box that
// holds it, leaving out the cells of other controls, such as a route's
// role marks or the other suggestions, have the tag.
func wholeRow(m *Model, lines []uv.Line, y, x int) bool {
	url := lines[y][x].Link.URL
	lo, hi := m.spanAt(lines, point{x, y})
	first, last := -1, -1
	for i := lo; i < min(hi, len(lines[y])); i++ {
		c := lines[y][i]
		if strings.TrimSpace(c.Content) == "" {
			continue
		}
		if _, other := parseTag(c.Link.URL); other && c.Link.URL != url {
			continue
		}
		if first < 0 {
			first = i
		}
		last = i
	}
	return first >= 0 && lines[y][first].Link.URL == url && lines[y][last].Link.URL == url
}

// Every control drawn, in every state the interface has, is drawn as one,
// so a click reaches it: the keys a state shows, the rows of its lists and
// its fields, all read from what the state holds.
func TestEveryControlIsTagged(t *testing.T) {
	clear(seen)
	t.Run("main", func(t *testing.T) {
		f := newFake(t, sampleConfig())
		f.inbox = inboxOf(note("1", "One", time.Minute))
		m := sized(f)
		for _, sel := range []string{homeKey, rowKey(rowServer, "mini"), rowKey(rowProject, "myapp"), rowKey(rowProject, "website")} {
			m.selectRow(sel)
			checkTagged(t, sel, m)
		}
		press(m, "tab") // website's routes
		checkTagged(t, "route focus", m)
		press(m, "tab")

		m.selectRow(rowKey(rowProject, "myapp"))
		press(m, "i")
		checkTagged(t, "ignored routes shown", m)
		press(m, "i")

		press(m, "/")
		typeText(m, "app")
		checkTagged(t, "filtering", m)
		press(m, "esc")
		press(m, "esc")

		press(m, "?")
		checkTagged(t, "help", m)
		press(m, "?")

		press(m, "l")
		checkTagged(t, "log view", m)
		press(m, "?")
		checkTagged(t, "log view help", m)
	})

	t.Run("notifications", func(t *testing.T) {
		long, linked := note("1", "Tests failed", time.Minute), note("2", "Deployed", time.Hour)
		long.Body = strings.Repeat("a long line of the log ", 20)
		linked.Link = "https://ci.example/"
		m, f := notesModel(t, long, linked)
		press(m, "N")
		checkTagged(t, "notifications", m)
		press(m, "down")
		checkTagged(t, "a notification with a link", m)
		press(m, "up")
		press(m, "enter")
		checkTagged(t, "a whole notification", m)
		press(m, "esc")
		press(m, "down")
		press(m, "space")
		checkTagged(t, "a whole notification with a link", m)
		m.form = nil
		f.inbox = inboxOf()
		press(m, "N")
		checkTagged(t, "no notifications", m)
	})

	t.Run("server with grants", func(t *testing.T) {
		m, _ := passModel(t)
		checkTagged(t, "server", m)
		press(m, "tab")
		checkTagged(t, "grant focus", m)
		press(m, "x")
		checkTagged(t, "revoke", m)
	})

	t.Run("passthroughs", func(t *testing.T) {
		m, _ := panelModel(t)
		checkTagged(t, "passthroughs", m)
		press(m, "tab")
		checkTagged(t, "passthrough focus", m)
	})

	t.Run("documents", func(t *testing.T) {
		m, _ := docsPanelModel(t)
		checkTagged(t, "documents", m)
		press(m, "tab")
		checkTagged(t, "document focus", m)
		press(m, "x")
		checkTagged(t, "remove documents", m)
	})

	t.Run("media", func(t *testing.T) {
		m, _ := filesModel(t)
		checkTagged(t, "files", m)
		press(m, "tab")
		press(m, "down")
		press(m, "down")
		checkTagged(t, "collection focus", m)
		press(m, "x")
		checkTagged(t, "remove a collection", m)
	})

	t.Run("server form", func(t *testing.T) {
		m, f := serverFormModel(t)
		checkTagged(t, "host step", m)
		press(m, "down")
		press(m, "enter")
		checkTagged(t, "name step", m)
		f.forms.checkErr = errBoom
		settle(m, press(m, "enter"))
		if sf, ok := m.form.(*serverForm); !ok || sf.step != serverStepCheck {
			t.Fatalf("not on the check step: %T", m.form)
		}
		checkTagged(t, "check step", m)
	})

	t.Run("project form", func(t *testing.T) {
		m, f, files := projectFormModel(t)
		stopClock(m)
		f.forms.askRegistry = true
		files.drafts["/work/here"] = Draft{
			Routes:  []config.Route{ignored(8080, "app (APP_PORT)"), ignored(5173, "vite (VITE_PORT)")},
			Presets: []SuggestedPreset{{Name: "nearhost/vite", Title: "Vite", Repo: "nearhost/presets"}},
		}
		files.drafts["/work/here+presets"] = Draft{Routes: []config.Route{web(8080, "app (APP_PORT)"), ignored(5173, "vite")}}
		press(m, "n")
		checkTagged(t, "server step", m)
		pf := m.form.(*projectForm)
		on := func(step int) {
			t.Helper()
			if pf.step != step {
				t.Fatalf("on step %d, want %d: err %q", pf.step, step, pf.err)
			}
		}
		pf.cursor = len(pf.servers)
		settle(m, press(m, "enter"))
		if pf.sub == nil {
			t.Fatal("New server… opened no server form")
		}
		checkTagged(t, "new server", m)
		settle(m, press(m, "esc"))

		pf.cursor = 1 // mini
		settle(m, press(m, "enter"))
		press(m, "ctrl+u")
		typeSettled(m, "~/code/b")
		if len(pf.candidates()) < 2 {
			t.Fatalf("~/code/b suggests %q", pf.candidates())
		}
		checkTagged(t, "path step with suggestions", m)
		settle(m, press(m, "esc"))

		pf.cursor = 0 // local
		settle(m, press(m, "enter"))
		on(projectStepPath)
		checkTagged(t, "path step", m)
		settle(m, press(m, "enter"))
		on(projectStepRegistry)
		checkTagged(t, "registry step", m)
		settle(m, press(m, "enter"))
		on(projectStepPresets)
		checkTagged(t, "presets step", m)
		settle(m, press(m, "enter"))
		on(projectStepRoutes)
		checkTagged(t, "routes step", m)
		press(m, "h") // 8080 is web
		if !pf.editingHosts {
			t.Fatalf("h did not open the hosts: err %q", pf.err)
		}
		checkTagged(t, "routes step with hosts", m)
		press(m, "esc")
		press(m, "enter")
		on(projectStepDetails)
		checkTagged(t, "details step", m)
		settle(m, press(m, "enter"))
		on(projectStepConfirm)
		checkTagged(t, "confirm step", m)
	})

	t.Run("project form with an approval", func(t *testing.T) {
		m, f, files := projectFormModel(t)
		files.drafts["/work/here"] = Draft{
			Routes:     []config.Route{{Port: 8220, Role: config.RoleWeb, Label: "app", Hosts: []string{"app.local.dd.io"}}},
			Nearhostrc: &config.RcSnapshot{SHA256: "abc", Routes: []config.Route{{Port: 8220, Role: config.RoleWeb, Hosts: []string{"app.local.dd.io"}}}},
		}
		f.forms.public = map[string]string{"app.local.dd.io": "93.184.216.34"}
		toPath(t, m, 0)
		settle(m, press(m, "enter"))
		press(m, "enter")
		settle(m, press(m, "enter"))
		if !slices.Contains(m.footerItems(), footerItem{"enter", "approve and save"}) {
			t.Fatalf("the confirm step asks no approval: %v", m.footerItems())
		}
		checkTagged(t, "confirm step with an approval", m)
	})

	t.Run("edit project", func(t *testing.T) {
		m, _, _ := editModel(t)
		pf, ok := m.form.(*projectForm)
		if !ok || pf.step != projectStepRoutes {
			t.Fatalf("e opened %T", m.form)
		}
		checkTagged(t, "edit routes", m)
		press(m, "enter")
		checkTagged(t, "edit details", m)
		settle(m, press(m, "enter"))
		checkTagged(t, "edit confirm", m)

		// A project whose folder has gone stops on its path, which this
		// step only reads again.
		f := newFake(t, sampleConfig())
		f.forms.files = &fakeFiles{home: "/home/dev", dirs: map[string]bool{}}
		m = sized(f)
		m.selectRow(rowKey(rowProject, "myapp"))
		settle(m, press(m, "e"))
		if pf, ok := m.form.(*projectForm); !ok || pf.step != projectStepPath {
			t.Fatalf("e on a gone folder opened %T", m.form)
		}
		checkTagged(t, "edit path", m)
	})

	t.Run("edit server", func(t *testing.T) {
		m, _ := serverRowModel(t)
		settle(m, press(m, "e"))
		if _, ok := m.form.(*serverForm); !ok {
			t.Fatalf("e opened %T", m.form)
		}
		checkTagged(t, "edit host", m)
		press(m, "enter")
		checkTagged(t, "edit name", m)
	})

	t.Run("narrow main footer", func(t *testing.T) {
		m := New(newFake(t, sampleConfig()), "/work/here")
		m.Update(tea.WindowSizeMsg{Width: minWidth, Height: 24})
		m.selectRow(rowKey(rowProject, "myapp"))
		if !slices.Contains(m.shownFooterItems(m.footerRoom()), footerItem{"?", "more"}) {
			t.Fatalf("the footer at %d columns has no ? more: %v", minWidth, m.shownFooterItems(m.footerRoom()))
		}
		checkTagged(t, "narrow footer", m)
	})

	t.Run("project form without ports", func(t *testing.T) {
		m, _, files := projectFormModel(t)
		files.drafts["/work/here"] = Draft{}
		toPath(t, m, 0)
		settle(m, press(m, "enter"))
		checkTagged(t, "web port", m)
	})

	t.Run("simple forms", func(t *testing.T) {
		m := sized(newFake(t, sampleConfig()))
		m.selectRow(rowKey(rowProject, "myapp"))
		press(m, "d")
		checkTagged(t, "remove project", m)

		m, _ = pendingModel(t)
		settle(m, press(m, "a"))
		checkTagged(t, "review a change", m)

		m, _, _ = projectFormModel(t)
		stopClock(m)
		ask(m, passReq(m))
		checkTagged(t, "passthrough request", m)

		m, _, _ = projectFormModel(t)
		stopClock(m)
		askDoc(m, docReq(m))
		checkTagged(t, "document request", m)

		m, _, _ = projectFormModel(t)
		stopClock(m)
		askMedia(m, mediaReq(m))
		checkTagged(t, "media request", m)
		press(m, "m")
		checkTagged(t, "media request, all files", m)
		m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
		checkTagged(t, "media request in a small window", m)

		withGOOS(t, "linux")
		m, _ = started(t, false)
		checkTagged(t, "first run", m)

		m = emptyAt(t, 100, 30, false)
		checkTagged(t, "empty screen", m)
		m = sized(newFake(t, &config.Config{Servers: []config.Server{{Name: "apollo", SSHHost: "apollo"}, {Name: "leto", SSHHost: "leto"}}}))
		press(m, "c")
		checkTagged(t, "connect a server", m)
	})

	t.Run("boxes", func(t *testing.T) {
		m := sized(newFake(t, sampleConfig()))
		m.showAlert(homeKey, bindRefused())
		checkTagged(t, "alert", m)

		m, _ = askingModel(t)
		press(m, "q")
		checkTagged(t, "quit box", m)

		m = sized(newFake(t, sampleConfig()))
		askFor(m, "Why.", nil)
		typeText(m, "pw")
		checkTagged(t, "password box", m)
	})

	// The walk reached every step, kind of row and form, so that a new one
	// it does not know fails above.
	var want []string
	for step := projectStepServer; step <= projectStepConfirm; step++ {
		want = append(want, fmt.Sprintf("project step %d", step))
	}
	for step := serverStepHost; step <= serverStepCheck; step++ {
		want = append(want, fmt.Sprintf("server step %d", step))
	}
	for kind := rowHome; kind <= rowFiles; kind++ {
		want = append(want, fmt.Sprintf("row kind %d", kind))
	}
	for _, f := range append(keysOnlyForms, &connectForm{}, &serverForm{}, &projectForm{}, &notificationsForm{}) {
		want = append(want, fmt.Sprintf("%T", f))
	}
	for _, w := range want {
		if !seen[w] {
			t.Errorf("the walk never reached %s", w)
		}
	}
}
