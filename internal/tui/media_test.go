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
	"github.com/nearhost/nearhost/internal/safetext"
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

// lacksText fails if any of subs is text in the open box or, with none open,
// on the screen. What is behind a box, such as the config's path, differs from
// machine to machine and can hold anything.
func lacksText(t *testing.T, m *Model, subs ...string) {
	t.Helper()
	text := screenText(m)
	if m.form != nil {
		text = strings.Join(strings.Fields(strings.Join(boxLines(t, m), " ")), " ")
	}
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
	m, f, _ := projectFormModel(t)
	f.path = `C:\Users\RUNNER~1\more\config.json` // behind the box, and none of it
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

// A share's folder keeps both its slashes.
func TestMediaPromptForAShare(t *testing.T) {
	r := MediaRequest{Files: images("//srv/share/art/a.png", "//srv/share/art/b.png")}
	if dir, one := r.oneFolder(); !one || dir != "//srv/share/art" {
		t.Errorf("the folder is %q, %v", dir, one)
	}
	r.Files = images("/a.png")
	if dir, one := r.oneFolder(); !one || dir != "/" {
		t.Errorf("the folder of /a.png is %q, %v", dir, one)
	}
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
	wantText(t, m, "wants to show Hero opts.", "a<U+001B>[2Jb.png · Linen")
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

// A collection with no title goes by its first file's name, with nothing in it
// hidden, in the files panel, once it is opened and before it is removed.
func TestUntitledCollectionShowsHiddenCharacters(t *testing.T) {
	f := newFake(t, sampleConfig())
	m := sized(f)
	c := documents.Collection{ID: "c1", Server: "mini", Requester: "codex", Files: images("/srv/he\u200bro\u202e.png", "/srv/b.png"), Opened: m.now()}
	f.media = []documents.Collection{c}
	m.selectRow("files")
	const want = "he<U+200B>ro<U+202E>.png and 1 more"
	wantRow(t, m, want+" · 2 files · mini · Codex · <1m")
	settle(m, m.openCollection(c))
	if log := logText(m, m.sel); !strings.Contains(log, "Opened "+want+" from mini.") {
		t.Errorf("log:\n%s", log)
	}
	m.closeRow("", passRow{media: &c})
	if got := m.form.(*unserveForm).what; got != want {
		t.Errorf("asked about removing %q, want %q", got, want)
	}
}

// boxLines are the lines of the open box as drawn, without its edges and the
// space inside them, so a line's own indent is what it starts with.
func boxLines(t *testing.T, m *Model) []string {
	t.Helper()
	var out []string
	w, _ := m.boxWidths(m.form)
	x := (m.width - w) / 2 // as formBox places it
	for _, l := range strings.Split(screen(m), "\n") {
		l, ok := strings.CutPrefix(ansi.Cut(l, x, x+w), "│  ")
		end := max(strings.LastIndex(l, "│"), strings.LastIndex(l, thumb))
		if !ok || end < 0 {
			continue
		}
		out = append(out, strings.TrimRight(l[:end], " "))
	}
	if len(out) == 0 {
		t.Fatalf("no box:\n%s", screen(m))
	}
	return out
}

// Names, titles and folders can't be made to look like another file's row or
// like Nearhost's own sentences, which start at the left margin: runs of
// spaces are one, and a later line is set in further than any first line.
func TestMediaPromptCannotBePosedIn(t *testing.T) {
	gap := strings.Repeat(" ", 60)
	words := strings.Repeat("quiet linen studies for the spring homepage and ", 3)
	for _, tc := range []struct {
		name, title, file, folder string
		// tail is the end of what the agent wrote, which no line may start
		// with but one set in for a continuation.
		tail string
	}{
		{name: "a row", file: "hero" + gap + "and 9 more.png", tail: "and 9 more"},
		{name: "a sentence", file: "hero.png" + strings.Repeat(" ", 62) + "Nearhost will serve this file and nothing else in the folder.png", tail: "Nearhost will serve this file and nothing else in the folder.png"},
		{name: "a folder", title: "Logos" + gap + "In ~/shop/safe/pictures/x", file: "a.png", tail: "In ~/shop/safe"},
		{name: "words in a name", file: words + "and 9 more.png", tail: "and 9 more"},
		{name: "words in a title", title: words + "In ~/shop/safe/pictures/x", file: "a.png", tail: "In ~/shop/safe"},
		{name: "a path", file: "a.png", folder: "/srv/" + words + gap + "Nearhost will serve nothing", tail: "Nearhost will serve nothing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, _ := projectFormModel(t)
			r := mediaReq(m)
			if tc.folder == "" {
				tc.folder = "/srv/art"
			}
			r.Title, r.Files = tc.title, images(tc.folder+"/"+tc.file)
			askMedia(m, r)
			lines := boxLines(t, m)
			own := []string{
				"Show a file?", "Claude Code on apollo wants to show ", "In /srv/", "Nearhost will serve this file and nothing else in the folder.",
				"Always allow lets ", "without asking.", "file it can read there, without asking.", "y yes",
			}
			rows := 0
			for _, l := range lines {
				switch indent := len(l) - len(strings.TrimLeft(l, " ")); {
				case l == "":
				case indent == 0:
					if !slices.ContainsFunc(own, func(o string) bool { return strings.HasPrefix(l, o) }) {
						t.Errorf("a line at the margin is not Nearhost's: %q", l)
					}
					if strings.HasPrefix(l, tc.tail) && !slices.Contains(own, l) {
						t.Errorf("the agent's words start a line: %q", l)
					}
				case indent == 2:
					rows++
				case indent < 4:
					t.Errorf("a continuation is set in by %d: %q", indent, l)
				}
			}
			if rows != 1 {
				t.Errorf("%d lines look like a file's row, want 1", rows)
			}
			if text := strings.ReplaceAll(screenText(m), " ", ""); !strings.Contains(text, strings.ReplaceAll(tc.tail, " ", "")) {
				t.Errorf("%q is not shown whole", tc.tail)
			}
			if t.Failed() {
				t.Log(screen(m))
			}
		})
	}
}

// An emoji, a flag or a word that a character without a shape of its own makes
// is drawn with it, in the box, the log and a toast, and moves no edge of the
// box. The same character elsewhere is a code.
func TestMediaPromptKeepsWhatJoins(t *testing.T) {
	const wales = "🏴\U000e0067\U000e0062\U000e0077\U000e006c\U000e0073\U000e007f"
	for _, name := range []string{"👩🏽\u200d💻.png", "❤\ufe0f.png", "1\ufe0f\u20e3.png", wales + ".png", "می\u200cخواهم.png", "क्\u200dष.png"} {
		t.Run(name, func(t *testing.T) {
			m, _, _ := projectFormModel(t)
			r := mediaReq(m)
			r.Title, r.Files = "", images("/srv/"+name+"/"+name)
			r.Files[0].Caption = "For " + name
			askMedia(m, r)
			wantText(t, m, "wants to show "+name+".", "In /srv/"+name+" "+name+" · For "+name)
			w, _ := m.boxWidths(m.form)
			x := (m.width - w) / 2
			for _, l := range strings.Split(screen(m), "\n") {
				if edge := strings.LastIndex(l, "│"); strings.Contains(l, name) && ansi.StringWidth(l[:edge]) != x+w-1 {
					t.Errorf("the box's edge is in column %d, want %d: %q", ansi.StringWidth(l[:edge]), x+w-1, l)
				}
			}

			m.form = nil
			m.Update(mediaShownMsg{"apollo", "claude-code", safetext.Visible(name), 1, false})
			if log := logText(m, homeKey); !strings.Contains(log, "opened "+name+".") {
				t.Errorf("the log lacks %q:\n%s", name, log)
			}
			wantScreen(t, m, "opened "+name)
		})
	}
	m, _, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Title, r.Files = "", images("/srv/he\u200dro\u3164.png")
	askMedia(m, r)
	wantText(t, m, "wants to show he<U+200D>ro<U+3164>.png.")
}

// What the agent named stands apart from Nearhost's words around it.
func TestMediaPromptMarksTheAgentsWords(t *testing.T) {
	m, _, _ := projectFormModel(t)
	askMedia(m, mediaReq(m))
	if want := "wants to show " + styleTitle.Render("Homepage hero options") + "."; !strings.Contains(strings.Join(m.form.lines(70), "\n"), want) {
		t.Errorf("the title is not marked:\n%q", m.form.lines(70))
	}
	m.form = nil
	r := mediaReq(m)
	r.ID, r.Title = "m2", ""
	askMedia(m, r)
	if want := "wants to show 6 files."; m.form.lines(70)[0] != "Claude Code on apollo "+want {
		t.Errorf("the count is marked as the agent's: %q", m.form.lines(70)[0])
	}
}

// Names and paths that differ by a character that isn't drawn are told
// apart: it is shown as its code point.
func TestMediaPromptShowsHiddenCharacters(t *testing.T) {
	m, _, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Files = images("/srv/art/hero.png", "/srv/art/he\u200bro.png", "/srv/art/hero\u202egnp.png")
	askMedia(m, r)
	wantText(t, m, "In /srv/art hero.png he<U+200B>ro.png hero<U+202E>gnp.png")

	m.form = nil
	r.ID, r.Title = "m2", ""
	r.Files = images("/srv/a\u2060rt/he\u200bro.png")
	askMedia(m, r)
	wantText(t, m, "wants to show he<U+200B>ro.png.", "In /srv/a<U+2060>rt he<U+200B>ro.png")

	m.form = nil
	r.ID = "m3"
	r.Files = images("/srv/a\u2060rt/a.png", "/srv/b\x1b]52;c;AAAA\a/b.png")
	askMedia(m, r)
	wantText(t, m, "/srv/a<U+2060>rt/a.png /srv/b<U+001B>]52;c;AAAA<U+0007>/b.png")
	if strings.Contains(m.View().Content, "\x1b]52") {
		t.Error("an escape sequence reached the screen")
	}
}

// The agent's own words show a selector or a blank letter as its code too:
// a title and a caption in the box, the log, the notice and the files panel,
// where a run of them would be a gap.
func TestMediaWordsShowHiddenCharacters(t *testing.T) {
	const title, shownTitle = "Hi\ufe00\u3164\u3164", "Hi<U+FE00><U+3164><U+3164>"
	m, _, _ := projectFormModel(t)
	r := mediaReq(m)
	r.Title, r.Files = title, images("/srv/art/a.png")
	r.Files[0].Caption = "Li\u2800nen ❤\ufe0f"
	askMedia(m, r)
	wantText(t, m, "wants to show "+shownTitle+".", "a.png · Li<U+2800>nen ❤\ufe0f")
	if log := logText(m, homeKey); !strings.Contains(log, "wants to show "+shownTitle+".") {
		t.Errorf("the log of the request:\n%s", log)
	}

	m.form = nil
	m.Update(mediaShownMsg{"apollo", "claude-code", title, 6, true})
	if log := logText(m, homeKey); !strings.Contains(log, "opened "+shownTitle+", 6 files.") {
		t.Errorf("the log of what opened:\n%s", log)
	}

	f := newFake(t, sampleConfig())
	m = sized(f)
	c := documents.Collection{ID: "c1", Server: "mini", Requester: "codex", Title: title, Files: r.Files, Opened: m.now()}
	f.media = []documents.Collection{c}
	m.selectRow("files")
	wantRow(t, m, shownTitle+" · 1 file · mini · Codex · <1m")
	m.closeRow("", passRow{media: &c})
	if got := m.form.(*unserveForm).what; got != shownTitle {
		t.Errorf("asked about removing %q, want %q", got, shownTitle)
	}
}

// The files scroll, in a window too short for them all, and what Nearhost
// says of them stays.
func TestMediaPromptScrolls(t *testing.T) {
	m, _, _ := projectFormModel(t)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	r := mediaReq(m)
	r.Files = numbered(50)
	askMedia(m, r)
	notes := func() {
		t.Helper()
		wantText(t, m, "Nearhost will serve these 50 files and nothing else in the folder. Always allow lets Claude Code on apollo show any image, video or audio file it can read there, without asking. y yes")
	}
	notes()
	press(m, "down") // it all fits, so there is nowhere to go
	press(m, "m")
	wantText(t, m, "hero-1.jpg", "↑↓ scroll")
	lacksText(t, m, "hero-50.jpg")
	notes()
	press(m, "up") // already at the top
	press(m, "down")
	lacksText(t, m, "wants to show")
	notes()
	press(m, "up")
	wantText(t, m, "wants to show")
	for range 100 {
		m.Update(tea.MouseWheelMsg{X: 40, Y: 10, Button: tea.MouseWheelDown})
		screen(m)
	}
	wantText(t, m, "hero-50.jpg")
	notes()
	press(m, "up")
	lacksText(t, m, "hero-50.jpg") // one press moves back from the end
}

// deepMedia is a request for six files, each in a deep folder of its own.
func deepMedia(m *Model) MediaRequest {
	r := mediaReq(m)
	var paths []string
	for i := range 6 {
		paths = append(paths, fmt.Sprintf("/home/dev/%soption-%d/hero-%d.jpg", strings.Repeat("campaigns/", 9), i+1, i+1))
	}
	r.Files = images(paths...)
	return r
}

// In the smallest window the interface draws in, Always allow is offered
// with what it covers in view, however far the files are scrolled.
func TestMediaPromptInTheSmallestWindow(t *testing.T) {
	m, f, _ := projectFormModel(t)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	askMedia(m, deepMedia(m))
	press(m, "m")
	wantText(t, m, "Claude Code on apollo wants to show", "A always allow", "↑↓ scroll")
	seen := ""
	for range 30 {
		wantText(t, m, "Nearhost will serve these 6 files and nothing else in their folders.",
			"Always allow lets Claude Code on apollo show any image, video or audio file it can read there, without asking.")
		seen += screenText(m)
		press(m, "down")
	}
	for i := range 6 {
		if want := fmt.Sprintf("hero-%d.jpg", i+1); !strings.Contains(seen, want) {
			t.Errorf("%s can't be scrolled to", want)
		}
	}
	settle(m, press(m, "A"))
	if got := f.mediaCallsMade(); !slices.Equal(got, []string{"answer m1 2"}) {
		t.Errorf("calls %v", got)
	}
}

// Where there is no room to say what Always allow covers, it is neither
// offered nor taken; with room again, it is.
func TestMediaPromptWithNoRoomForAlways(t *testing.T) {
	m, f, _ := projectFormModel(t)
	r := deepMedia(m)
	r.Origin = strings.Repeat("apollo", 80)
	askMedia(m, r)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	wantText(t, m, "Nearhost will serve these 6 files", "y yes · n no · m all files")
	lacksText(t, m, "lways allow")
	settle(m, press(m, "A"))
	if _, ok := m.form.(*mediaForm); !ok || len(f.mediaCallsMade()) != 0 {
		t.Fatalf("form %T, calls %v", m.form, f.mediaCallsMade())
	}
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: 50})
	wantText(t, m, "Always allow lets", "A always allow")

	// Below the smallest window the box isn't drawn, so nothing answers it.
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight - 1})
	screen(m)
	settle(m, press(m, "A"))
	if len(f.mediaCallsMade()) != 0 {
		t.Fatalf("calls %v", f.mediaCallsMade())
	}
}

// A No that failed is given again as its box closes. When it lands, the box
// that has opened since stays, whether it asks to show media or a document.
func TestARetriedNoLeavesTheNextBox(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
		ask  func(m *Model)
	}{
		{"media", "m2", func(m *Model) { r := mediaReq(m); r.ID, r.Title = "m2", "Logos"; askMedia(m, r) }},
		{"a document", "d1", func(m *Model) { askDoc(m, docReq(m)) }},
		// IDs are the core's, so nothing says two kinds never share one.
		{"a document with the same ID", "m1", func(m *Model) { r := docReq(m); r.ID = "m1"; askDoc(m, r) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, f, _ := projectFormModel(t)
			askMedia(m, mediaReq(m))
			f.mediaNoErr = errBoom
			settle(m, press(m, "n"))
			wantText(t, m, "Boom")
			tc.ask(m)
			f.mediaNoErr = nil
			late := closeOnly(t, m, press(m, "esc"))
			wait(m, askGuard)
			next := m.form
			if got := askedIDs(m); !slices.Equal(got, []string{tc.id}) || next == nil {
				t.Fatalf("asked %v", got)
			}
			settle(m, late)
			if m.form != next {
				t.Fatalf("the retried No closed the next box: form %T", m.form)
			}
			if !strings.Contains(logText(m, homeKey), "Declined to show Homepage hero options for Claude Code on apollo.") {
				t.Errorf("log:\n%s", logText(m, homeKey))
			}
		})
	}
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
			screen(m) // Always allow is taken once what it covers is drawn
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

// Once an answer has failed, m, which isn't offered then, lists no more files
// in the error's place. The view stays at the error as the window shrinks, and
// the box says that the rest can be scrolled to.
func TestMediaPromptKeepsItsFailureInView(t *testing.T) {
	m, f, _ := projectFormModel(t)
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: 50})
	f.mediaErr = errBoom
	askMedia(m, deepMedia(m))
	settle(m, press(m, "y"))
	wantText(t, m, "Boom", "and 2 more", "esc close")
	lacksText(t, m, "↑↓ scroll") // it all fits
	press(m, "m")
	press(m, "up") // nowhere to go
	wantText(t, m, "Boom", "and 2 more")

	for h := 49; h >= minHeight; h-- {
		m.Update(tea.WindowSizeMsg{Width: minWidth, Height: h})
		wantText(t, m, "Boom")
	}
	wantText(t, m, "esc close", "↑↓ scroll")
	lacksText(t, m, "m all files", "wants to show")

	// Scrolled back, it stays where the user put it.
	for range 30 {
		press(m, "up")
		screen(m)
	}
	wantText(t, m, "wants to show", "↑↓ scroll")
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight + 1})
	wantText(t, m, "wants to show")
	for range 30 {
		press(m, "down")
		screen(m)
	}
	m.Update(tea.WindowSizeMsg{Width: minWidth, Height: minHeight})
	wantText(t, m, "Boom")
}

// While an answer runs, m does nothing either.
func TestMediaPromptIgnoresMWhileAnswering(t *testing.T) {
	m, _, _ := projectFormModel(t)
	askMedia(m, mediaReq(m))
	cmd := press(m, "y")
	press(m, "m")
	wantText(t, m, "Opening…", "and 2 more")
	lacksText(t, m, "hero-5.jpg")
	settle(m, cmd)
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
	screen(m)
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
	s.ShownMedia("apollo", "codex", "Logos", 3, true)
	s.Ended("m1")
	asked, shown := s.WaitingMedia()
	if len(asked) != 1 || asked[0].ID != "m2" {
		t.Errorf("asked %+v", asked)
	}
	if !slices.Equal(shown, []string{"codex on apollo: Logos, 3 files"}) {
		t.Errorf("shown %v", shown)
	}
}

func TestMediaShownNotice(t *testing.T) {
	for _, c := range []struct {
		name   string
		files  int
		titled bool
		want   string
	}{
		{"Homepage hero options", 6, true, "Claude Code on apollo opened Homepage hero options, 6 files."},
		{"Homepage hero", 1, true, "Claude Code on apollo opened Homepage hero, 1 file."},
		{"hero.png", 1, true, "Claude Code on apollo opened hero.png, 1 file."},
		{"hero-linen.jpg", 1, false, "Claude Code on apollo opened hero-linen.jpg."},
		{"hero-linen.jpg and 5 more", 6, false, "Claude Code on apollo opened hero-linen.jpg and 5 more."},
	} {
		m, _, _ := projectFormModel(t)
		m.Update(mediaShownMsg{"apollo", "claude-code", c.name, c.files, c.titled})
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
