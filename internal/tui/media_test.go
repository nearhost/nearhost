package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/report"
)

// images are media files at paths, as the core gives them.
func images(paths ...string) []documents.MediaFile {
	var out []documents.MediaFile
	for _, p := range paths {
		out = append(out, documents.MediaFile{Name: p[strings.LastIndex(p, "/")+1:], Kind: documents.KindImage, Path: p})
	}
	return out
}

// numbered are n images in one folder, hero-1.jpg first.
func numbered(n int) []documents.MediaFile {
	var paths []string
	for i := range n {
		paths = append(paths, fmt.Sprintf("/home/dev/shop/art/hero-%d.jpg", i+1))
	}
	return images(paths...)
}

// mediaReq is a request from Claude Code on apollo to show six images in one
// folder, called Homepage hero options.
func mediaReq(m *Model) MediaRequest {
	return MediaRequest{
		ID: "m1", Origin: "apollo", Requester: "claude-code", Title: "Homepage hero options",
		Files: numbered(6), CanAlways: true, Expires: m.now().Add(10 * time.Minute),
	}
}

// askMedia gives the model r, as askDoc does a document request.
func askMedia(m *Model, r MediaRequest) {
	settle(m, func() tea.Msg { return mediaMsg{r} })
	wait(m, askGuard)
}

// lacksText fails if the screen holds any of subs as text.
func lacksText(t *testing.T, m *Model, subs ...string) {
	t.Helper()
	text := screenText(m)
	for _, sub := range subs {
		if strings.Contains(text, sub) {
			t.Errorf("screen has %q:\n%s", sub, screen(m))
		}
	}
}

func TestMediaPrompt(t *testing.T) {
	m, _, _ := projectFormModel(t)
	askMedia(m, mediaReq(m))
	mf, ok := m.form.(*mediaForm)
	if !ok {
		t.Fatalf("form %T", m.form)
	}
	if got := mf.heading().title; got != "Show 6 files?" {
		t.Errorf("heading %q", got)
	}
	wantText(t, m, "Claude Code on apollo wants to show Homepage hero options.",
		"In /home/dev/shop/art hero-1.jpg hero-2.jpg hero-3.jpg hero-4.jpg and 2 more",
		"Nearhost will serve these 6 files and nothing else in the folder.",
		"Always allow lets Claude Code on apollo show any image, video or audio file it can read there, without asking.",
		"y yes · n no · A always allow · m all files")
	lacksText(t, m, "hero-5.jpg", "scroll")

	press(m, "m")
	wantText(t, m, "hero-4.jpg hero-5.jpg hero-6.jpg Nearhost will serve")
	lacksText(t, m, "more", "m all files")
}

func TestMediaPromptForOneFile(t *testing.T) {
	m, _, _ := projectFormModel(t)
	m.homeDir = func() (string, error) { return "/Users/dev", nil }
	r := mediaReq(m)
	r.Origin, r.Title, r.Files = config.LocalServer, "", images("/Users/dev/shop/art/hero-linen.jpg")
	askMedia(m, r)
	wantText(t, m, "Show a file?", "Claude Code on this machine wants to show hero-linen.jpg.",
		"In ~/shop/art hero-linen.jpg", "Nearhost will serve this file and nothing else in the folder.")
	if got := keyLabels(m.form); !slices.Equal(got, []string{"y", "n", "A"}) {
		t.Errorf("keys %v", got)
	}
}

func TestMediaPromptUntitled(t *testing.T) {
	m, _, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Title = ""
	askMedia(m, r)
	wantText(t, m, "Claude Code on apollo wants to show 6 files.")
}

// Files in several folders have whole paths, and no folder line. A path too
// long for the box wraps, so what is approved can all be read.
func TestMediaPromptForSeveralFolders(t *testing.T) {
	m, _, _ := projectFormModel(t)
	m.homeDir = func() (string, error) { return "/home/dev", nil }
	deep := "/home/dev/" + strings.Repeat("folder/", 12) + "last.png"
	r := mediaReq(m)
	r.Files = images("/home/dev/shop/art/a.png", deep)
	askMedia(m, r)
	wantText(t, m, "/home/dev/shop/art/a.png", "last.png",
		"Nearhost will serve these 2 files and nothing else in their folders.")
	if s := strings.ReplaceAll(screenText(m), " ", ""); !strings.Contains(s, deep) {
		t.Errorf("the long path is cut:\n%s", screen(m))
	}
	lacksText(t, m, "In /home", "~", "more")
}

// A Windows server's paths are shown as people there write them.
func TestMediaPromptOnAWindowsServer(t *testing.T) {
	m, _, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Files = images("/C:/Users/dev/art/a.png")
	askMedia(m, r)
	wantText(t, m, `In C:\Users\dev\art a.png`)
}

// A caption follows its file's name, and is cut before the name is.
func TestMediaPromptCaptions(t *testing.T) {
	m, _, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Files = numbered(2)
	r.Files[0].Caption = "Linen"
	r.Files[1].Name = strings.Repeat("n", 50) + ".jpg"
	r.Files[1].Caption = strings.Repeat("caption ", 10)
	askMedia(m, r)
	wantScreen(t, m, "hero-1.jpg · Linen", r.Files[1].Name+" · capt")
	if strings.Contains(screen(m), strings.TrimSpace(r.Files[1].Caption)) || !strings.Contains(screen(m), "…") {
		t.Errorf("the long caption is not cut:\n%s", screen(m))
	}
}

func TestMediaPromptIsCleaned(t *testing.T) {
	m, _, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Title = "He\x1b[31mro\x1b]52;c;AAAA\x07\nopts\u202e"
	r.Files = numbered(1)
	r.Files[0].Name = "a\x1b[2Jb.png"
	r.Files[0].Caption = "Li\x1b[31mnen\u202e"
	askMedia(m, r)
	wantText(t, m, "wants to show Hero opts.", "ab.png · Linen")
	for _, bad := range []string{"\x1b]52", "\x1b[2J", "\u202e"} {
		if strings.Contains(m.View().Content, bad) {
			t.Errorf("the screen holds %q", bad)
		}
	}
	m.form = nil
	f := newFake(t, sampleConfig())
	p := sized(f)
	f.media = []documents.Collection{{ID: "c1", Server: "mini", Requester: "codex", Title: r.Title, Files: r.Files, Opened: p.now()}}
	p.selectRow("files")
	wantRow(t, p, "Hero opts · 1 file · mini · Codex · <1m")
	if strings.Contains(p.View().Content, "\x1b]52") || strings.Contains(p.View().Content, "\u202e") {
		t.Error("the panel draws the title as it came")
	}
}

// In a short window every file can still be reached, and so can the notes.
func TestMediaPromptScrolls(t *testing.T) {
	m, _, _ := projectFormModel(t)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	r := mediaReq(m)
	r.Files = numbered(50)
	askMedia(m, r)
	screen(m)
	press(m, "down") // it all fits, so there is nowhere to go
	press(m, "m")
	wantText(t, m, "hero-1.jpg", "↑↓ scroll")
	lacksText(t, m, "hero-50.jpg", "Nearhost will serve")
	press(m, "up") // already at the top
	press(m, "down")
	lacksText(t, m, "wants to show")
	press(m, "up")
	wantText(t, m, "wants to show")
	for range 100 {
		m.Update(tea.MouseWheelMsg{X: 40, Y: 10, Button: tea.MouseWheelDown})
		screen(m)
	}
	wantText(t, m, "hero-50.jpg", "without asking.")
	press(m, "up")
	lacksText(t, m, "without asking.") // one press moves back from the end
}

// Before m, a short window may already hide the notes: the box says it
// scrolls.
func TestMediaPromptScrollsBeforeM(t *testing.T) {
	m, _, _ := projectFormModel(t)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	r := mediaReq(m)
	r.Title = strings.Repeat("Homepage ", 8)
	askMedia(m, r)
	wantText(t, m, "↑↓ scroll", "m all files", "A always allow")
	for range 10 {
		press(m, "down")
		screen(m)
	}
	wantText(t, m, "without asking.")
}

func TestMediaPromptAnswers(t *testing.T) {
	for _, tc := range []struct{ key, want, log string }{
		{"y", "answer m1 1", "Opened Homepage hero options for Claude Code on apollo."},
		{"A", "answer m1 2", "Opened Homepage hero options for Claude Code on apollo."},
		{"n", "answer m1 0", "Declined to show Homepage hero options for Claude Code on apollo."},
		{"esc", "answer m1 0", "Declined to show Homepage hero options for Claude Code on apollo."},
	} {
		t.Run(tc.key, func(t *testing.T) {
			m, f, _ := projectFormModel(t)
			askMedia(m, mediaReq(m))
			settle(m, press(m, tc.key))
			if got := f.mediaCallsMade(); !slices.Equal(got, []string{tc.want}) {
				t.Fatalf("calls %v", got)
			}
			if m.form != nil {
				t.Fatalf("form %T still open", m.form)
			}
			if !strings.Contains(logText(m, homeKey), tc.log) {
				t.Fatalf("log:\n%s", logText(m, homeKey))
			}
		})
	}
}

func TestMediaPromptByClick(t *testing.T) {
	m, f, _ := projectFormModel(t)
	askMedia(m, mediaReq(m))
	x, y := find(t, m, "m all files")
	settle(m, click(m, x, y))
	wantText(t, m, "hero-6.jpg")
	wait(m, time.Second)
	x, y = find(t, m, "y yes")
	settle(m, click(m, x, y))
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"answer m1 1"}) || m.form != nil {
		t.Fatalf("calls %v, form %T", got, m.form)
	}
}

func TestMediaPromptNoAlwaysForAgent(t *testing.T) {
	m, f, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Requester, r.CanAlways = "agent", false
	askMedia(m, r)
	wantText(t, m, "An agent on apollo wants to show")
	lacksText(t, m, "lways allow")
	settle(m, press(m, "A"))
	if _, ok := m.form.(*mediaForm); !ok || len(f.mediaCallsMade()) != 0 {
		t.Fatalf("form %T, calls %v", m.form, f.mediaCallsMade())
	}
}

// A failed answer that ended the request says so, in view even when the box
// is short, and closing the box answers nothing more.
func TestMediaPromptYesFailsThenEscCloses(t *testing.T) {
	m, f, _ := projectFormModel(t)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	f.mediaErr = RequestEnded(errors.New("nearhost's page isn't served"))
	askMedia(m, mediaReq(m))
	press(m, "m")
	settle(m, press(m, "y"))
	wantText(t, m, "Nearhost's page isn't served", "This request has ended", "esc close")
	settle(m, press(m, "y"))
	settle(m, press(m, "esc"))
	if m.form != nil {
		t.Fatalf("form %T still open", m.form)
	}
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"answer m1 1"}) {
		t.Fatalf("calls %v, want no No on an ended request", got)
	}
}

// A Yes that failed and left the request waiting is closed, not declined, as
// the box goes.
func TestMediaPromptFailureThatKeepsTheRequest(t *testing.T) {
	m, f, _ := projectFormModel(t)
	f.mediaErr = errBoom
	askMedia(m, mediaReq(m))
	settle(m, press(m, "y"))
	wantText(t, m, "Boom")
	settle(m, press(m, "esc"))
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"answer m1 1", "answer m1 3"}) || m.form != nil {
		t.Fatalf("calls %v, form %T", got, m.form)
	}
}

// Files served without the Always allow that was asked for are logged as
// opened, as a document's are.
func TestMediaPromptAlwaysNotSaved(t *testing.T) {
	m, f, _ := projectFormModel(t)
	f.mediaErr = fmt.Errorf("the disk is full: %w", ErrAllowNotSaved)
	askMedia(m, mediaReq(m))
	settle(m, press(m, "A"))
	wantText(t, m, "The disk is full")
	settle(m, press(m, "esc"))
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"answer m1 2"}) || m.form != nil {
		t.Fatalf("calls %v, form %T", got, m.form)
	}
	if want := "Opened Homepage hero options for Claude Code on apollo, but Always allow was not saved."; !strings.Contains(logText(m, homeKey), want) {
		t.Fatalf("log:\n%s", logText(m, homeKey))
	}
}

// A No to a document or to media ends both kinds from that origin, and
// nothing else.
func TestANoHoldsBackDocumentsAndMedia(t *testing.T) {
	const doc = "The request from Claude Code on apollo to show plans/y.md was held back, as you declined another."
	const media = "The request from Claude Code on apollo to show Logos was held back, as you declined another."
	for _, first := range []string{"document", "media"} {
		t.Run(first, func(t *testing.T) {
			m, _, _ := projectFormModel(t)
			if first == "document" {
				askDoc(m, docReq(m))
			} else {
				askMedia(m, mediaReq(m))
			}
			d2, m2, m3 := docReq(m), mediaReq(m), mediaReq(m)
			d2.ID, d2.Doc = "d2", "plans/y.md"
			m2.ID, m2.Title = "m2", "Logos"
			m3.ID, m3.Origin = "m3", "mini"
			askDoc(m, d2)
			askMedia(m, m2)
			askMedia(m, m3)
			ask(m, passReq(m))
			settle(m, press(m, "n"))
			if got := askedIDs(m); !slices.Equal(got, []string{"m3", "r1"}) {
				t.Fatalf("asked %v, want mini's media and apollo's passthrough", got)
			}
			if log := logText(m, homeKey); !strings.Contains(log, doc) || !strings.Contains(log, media) {
				t.Fatalf("log:\n%s", log)
			}
		})
	}
}

func TestMediaRequestEnds(t *testing.T) {
	m, f, _ := projectFormModel(t)
	askMedia(m, mediaReq(m))
	r := mediaReq(m)
	r.ID, r.Title = "m2", "Logos"
	askMedia(m, r)
	end(m, "m2")
	end(m, "m1")
	if m.form != nil || len(m.waiting) != 0 || len(f.mediaCallsMade()) != 0 {
		t.Fatalf("form %T, waiting %d, calls %v", m.form, len(m.waiting), f.mediaCallsMade())
	}
	for _, want := range []string{
		"The request from Claude Code on apollo to show Logos was answered in another window.",
		"The request from Claude Code on apollo to show Homepage hero options was answered in another window, so this box closed.",
	} {
		if !strings.Contains(logText(m, homeKey), want) {
			t.Errorf("the log lacks %q:\n%s", want, logText(m, homeKey))
		}
	}
}

func TestMediaExpiredSkipped(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "s")
	askMedia(m, mediaReq(m))
	wantAsked := askedIDs(m)
	m.now = func() time.Time { return time.Now().Add(time.Hour) }
	m.form = nil
	settle(m, press(m, "p"))
	if m.form != nil || !slices.Equal(wantAsked, []string{"m1"}) {
		t.Fatalf("form %T, had waiting %v", m.form, wantAsked)
	}
	if !strings.Contains(logText(m, homeKey), "The request from Claude Code on apollo to show Homepage hero options expired before it was reviewed.") {
		t.Fatalf("log:\n%s", logText(m, homeKey))
	}
}

func TestMediaNotification(t *testing.T) {
	m, _, _ := projectFormModel(t)
	m.getenv = envOf(map[string]string{"TERM_PROGRAM": "ghostty"})
	_, cmd := m.Update(mediaMsg{mediaReq(m)})
	if got := raws(cmd); len(got) != 1 || got[0] != "\x1b]9;Claude Code on apollo wants to show Homepage hero options\x07" {
		t.Fatalf("%q", got)
	}
}

func TestProposalsMedia(t *testing.T) {
	var s Proposals
	s.Media(MediaRequest{ID: "m1"})
	s.Media(MediaRequest{ID: "m2"})
	s.ShownMedia("apollo", "codex", "Logos", 3)
	s.Ended("m1")
	asked, shown := s.WaitingMedia()
	if len(asked) != 1 || asked[0].ID != "m2" {
		t.Errorf("asked %+v", asked)
	}
	if !slices.Equal(shown, []string{"codex on apollo: Logos (3)"}) {
		t.Errorf("shown %v", shown)
	}
}

func TestMediaShownNotice(t *testing.T) {
	for _, c := range []struct {
		name  string
		files int
		want  string
	}{
		{"Homepage hero options", 6, "Claude Code on apollo opened Homepage hero options, 6 files."},
		{"Homepage hero", 1, "Claude Code on apollo opened Homepage hero, 1 file."},
		{"hero-linen.jpg", 1, "Claude Code on apollo opened hero-linen.jpg."},
	} {
		m, _, _ := projectFormModel(t)
		m.Update(mediaShownMsg{"apollo", "claude-code", c.name, c.files})
		if log := logText(m, homeKey); !strings.Contains(log, c.want) {
			t.Errorf("log lacks %q:\n%s", c.want, log)
		}
		wantScreen(t, m, strings.TrimSuffix(c.want, "."))
	}
}

// filesModel is docsPanelModel with a collection on leto, older than one of
// its trees and newer than the other, and one on apollo.
func filesModel(t *testing.T) (*Model, *fakeBackend) {
	t.Helper()
	m, f := docsPanelModel(t)
	f.media = []documents.Collection{
		{ID: "c1", Server: "leto", Requester: "claude-code", Title: "Homepage hero options", Files: numbered(6), Opened: m.now().Add(-40 * time.Minute)},
		{ID: "c2", Server: "apollo", Requester: "codex", Files: images("/srv/one.png"), Opened: m.now().Add(-4 * time.Minute)},
	}
	return m, f
}

func TestFilesPanelListsDocumentsAndMedia(t *testing.T) {
	m, _ := filesModel(t)
	var got []string
	for _, l := range m.agentsPanel(rowFiles, 70, 40) {
		if l = strings.TrimSpace(ansi.Strip(l)); l != "" {
			got = append(got, l)
		}
	}
	want := []string{
		"files",
		"~/code/app · Claude Code · plans/y.md · 5m",
		"from local · Claude Code · 5m",
		"/home/dev/app · Claude Code · plans/x.md · 12m",
		"from leto · Claude Code · 12m",
		"Homepage hero options · 6 files · leto · Claude Code · 40m",
		"/home/dev/old · Claude Code · old.md · 2h",
		"from leto · Claude Code · 2h",
		"one.png · 1 file · apollo · Codex · 4m",
		"/srv/site · Codex · index.html · 3h",
		"from apollo · Codex · 3h",
	}
	if !slices.Equal(got, want) {
		t.Errorf("lines\n%q, want\n%q", got, want)
	}
}

// A long title is cut, and what follows it stays.
func TestCollectionRowCutsTheTitle(t *testing.T) {
	m, f := filesModel(t)
	f.trees = nil
	f.media = f.media[:1]
	f.media[0].Title = strings.Repeat("Homepage ", 9)
	lines := m.agentsPanel(rowFiles, 60, 20)
	row := strings.TrimRight(ansi.Strip(lines[2]), " ")
	if !strings.HasPrefix(row, "  Homepage ") || !strings.HasSuffix(row, "… · 6 files · leto · Claude Code · 40m") || ansi.StringWidth(row) > 60 {
		t.Errorf("row %q", row)
	}
}

func TestFilesRowCountsBoth(t *testing.T) {
	m, f := filesModel(t)
	row := func() string { lines := sideText(m); return strings.TrimSpace(lines[len(lines)-1]) }
	if got := row(); !strings.Contains(got, "files") || !strings.HasSuffix(got, "● 6") {
		t.Errorf("row %q", got)
	}
	f.trees, f.media = nil, nil
	if got := row(); !strings.Contains(got, "files") || !strings.HasSuffix(got, "none") {
		t.Errorf("empty row %q", got)
	}
}

func TestFilesPanelOpensAndRemovesACollection(t *testing.T) {
	m, f := filesModel(t)
	press(m, "tab")
	press(m, "down")
	press(m, "down")
	if got := footer(m); got != "↑↓ select · enter open · x remove · esc done" {
		t.Errorf("footer %q", got)
	}
	run(m, press(m, "enter"))
	run(m, press(m, "o"))
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"open c1", "open c1"}) {
		t.Fatalf("calls %v", got)
	}
	if log := logText(m, "files"); !strings.Contains(log, "Opened Homepage hero options from leto.") {
		t.Errorf("log:\n%s", log)
	}
	press(m, "x")
	wantText(t, m, "Stop serving Homepage hero options?", "Its page stops loading in the browser. The files stay where they are.", "y stop serving · n keep")
	settle(m, press(m, "n"))
	press(m, "x")
	settle(m, press(m, "y"))
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"open c1", "open c1", "remove c1"}) || m.form != nil {
		t.Fatalf("calls %v, form %T", got, m.form)
	}
	lacksText(t, m, "Homepage hero options · 6 files")
	if log := logText(m, rowKey(rowServer, "leto")); !strings.Contains(log, "Stopped serving Homepage hero options.") {
		t.Errorf("log:\n%s", log)
	}
}

func TestCollectionRowByMouse(t *testing.T) {
	m, f := filesModel(t)
	stopClock(m)
	x, y := mainRow(t, m, "Homepage hero options")
	run(m, click(m, x, y))
	if !m.passFocus || m.passSel != "media c1" || len(f.mediaCallsMade()) != 0 {
		t.Fatalf("a click left focus %v, sel %q, calls %v", m.passFocus, m.passSel, f.mediaCallsMade())
	}
	run(m, click(m, x, y))
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"open c1"}) {
		t.Fatalf("a double-click made the calls %v", got)
	}
	wait(m, time.Second)
	x, y = find(t, m, "x remove")
	run(m, click(m, x, y))
	wantText(t, m, "Stop serving Homepage hero options?")
}

// On a core that opens no links, opening says to use the app.
func TestOpenCollectionInTheApp(t *testing.T) {
	m, f := filesModel(t)
	f.mediaErr = report.Errorf(report.DocumentsOpenInApp, "Nearhost on leto doesn't open a browser.").
		Because("It is networked, so what it would open is in the app instead.")
	press(m, "tab")
	press(m, "down")
	press(m, "down")
	run(m, press(m, "enter"))
	wantText(t, m, "Nearhost on leto doesn't open a browser.")
}

func TestRemoveCollectionFailureShown(t *testing.T) {
	m, f := filesModel(t)
	f.trees, f.mediaErr = nil, errBoom
	press(m, "tab")
	press(m, "x")
	settle(m, press(m, "y"))
	wantScreen(t, m, "Boom")
	if m.form == nil {
		t.Error("the question closed on a failure")
	}
}

func TestServerPanelCountsCollections(t *testing.T) {
	m, f := passModel(t)
	f.passes = f.passes[:1]
	f.trees = []documents.Tree{{ID: "t1", Server: "apollo", Root: "/a"}, {ID: "t2", Server: "apollo", Root: "/b"}}
	f.media = []documents.Collection{{ID: "c1", Server: "apollo", Files: numbered(6)}, {ID: "c2", Server: "mini", Files: numbered(1)}}
	m.Update(tea.WindowSizeMsg{Width: 140, Height: 30})
	wantText(t, m, "open 1 passthrough, 2 documents, 1 collection")
	f.passes, f.trees = []engine.Passthrough{}, nil
	wantText(t, m, "open 1 collection")
}

func TestFirstRunGivesWayToACollection(t *testing.T) {
	f := newFake(t, &config.Config{})
	m := sized(f)
	f.media = []documents.Collection{{ID: "c1", Server: config.LocalServer, Files: numbered(1)}}
	if m.empty() {
		t.Fatal("the first-run screen hides a collection being served")
	}
}
