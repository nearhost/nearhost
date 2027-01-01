package agentapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/report"
)

// notMediaText is why notes.txt can't be shown.
const notMediaText = "notes.txt isn't an image, video or audio file Nearhost shows. Images can be PNG, JPEG, GIF, WebP, AVIF or SVG; video MP4 or WebM; audio MP3, M4A or WAV."

// fakeMediaShower finds every path but those missing, through links, and
// serves collections from a table. ShowMedia waits for gate to close when
// set, and fails with showErr.
type fakeMediaShower struct {
	table *documents.Collections

	mu         sync.Mutex
	gate       chan struct{}
	resolveErr error
	showErr    error
	noOpen     bool
	missing    map[string]bool
	links      map[string]string
	shows      []documents.Collection
	resolves   [][]string // the paths of each ResolveMedia
	reshown    []string   // the collections ReshowMedia was asked for
	// onResolve and onServing, when set, run as ResolveMedia, and as
	// ServingMedia and ReshowMedia, are called.
	onResolve, onServing func()
	// onServed, when set, runs once ServedMedia has its answer.
	onServed func()
	// onReshown, when set, runs once ReshowMedia has its answer.
	onReshown func()
	// served are the requesters ServedMedia was asked about.
	served []string
}

func newFakeMediaShower(c *clock) *fakeMediaShower {
	return &fakeMediaShower{table: documents.NewCollections(c.Now), missing: map[string]bool{}, links: map[string]string{}}
}

// set changes f as change does, while a request may be reading it.
func (f *fakeMediaShower) set(change func(f *fakeMediaShower)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *fakeMediaShower) ResolveMedia(_ context.Context, _ string, asked []MediaPath) ([]documents.MediaFile, error) {
	if f.onResolve != nil {
		f.onResolve()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var paths []string
	for _, a := range asked {
		paths = append(paths, a.Path)
	}
	f.resolves = append(f.resolves, paths)
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	var out []documents.MediaFile
	var bad []MediaProblem
	for i, p := range paths {
		real := p
		if to, ok := f.links[p]; ok {
			real = to
		}
		kind, ok := documents.MediaKindOf(real)
		switch {
		case f.missing[p]:
			bad = append(bad, MediaProblem{Path: asked[i].Given, Code: report.AgentMediaNotThere, Why: path.Base(p) + " isn't there."})
		case !ok:
			bad = append(bad, NotMedia(asked[i].Given, path.Base(p)))
		default:
			out = append(out, documents.MediaFile{Name: path.Base(real), Kind: kind, Path: real})
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("resolving: %w", &MediaProblems{Files: bad})
	}
	return out, nil
}

func (f *fakeMediaShower) ServedMedia(origin, requester string, paths []string) (string, bool) {
	f.mu.Lock()
	f.served = append(f.served, requester)
	f.mu.Unlock()
	c, ok := f.table.Find(origin, requester, paths)
	if f.onServed != nil {
		f.onServed()
	}
	return c.ID, ok
}

func (f *fakeMediaShower) ServingMedia(id string) bool {
	if f.onServing != nil {
		f.onServing()
	}
	_, ok := f.table.Get(id)
	return ok
}

func (f *fakeMediaShower) ReshowMedia(id string) bool {
	if f.onServing != nil {
		f.onServing()
	}
	f.mu.Lock()
	f.reshown = append(f.reshown, id)
	f.mu.Unlock()
	served, _ := f.table.Touch(id)
	if f.onReshown != nil {
		f.onReshown()
	}
	return served
}

func (f *fakeMediaShower) ShowMedia(_ context.Context, c documents.Collection) (string, string, bool, error) {
	f.mu.Lock()
	f.shows = append(f.shows, c)
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.showErr != nil {
		return "", "", false, f.showErr
	}
	id := f.table.Add(c).ID
	return id, documents.MediaURL("https://localhost:6327", id), !f.noOpen, nil
}

func (f *fakeMediaShower) showed() []documents.Collection {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]documents.Collection(nil), f.shows...)
}

// mediaEnv is a docEnv that shows media too.
type mediaEnv struct {
	*docEnv
	ms *fakeMediaShower
	mg *fakeGrants // the media grants
}

func newMediaServer(t *testing.T, review bool) *mediaEnv {
	t.Helper()
	e := &mediaEnv{mg: &fakeGrants{tokens: map[[2]string]string{}}}
	e.docEnv = newDocServerWith(t, review, func(o *Options) {
		e.ms = newFakeMediaShower(&clock{now: o.Now()})
		o.Media, o.MediaGrants = e.ms, e.mg
	})
	return e
}

// grant gives claude-code the media token "good" on apollo.
func (e *mediaEnv) grant() {
	e.mg.mu.Lock()
	e.mg.tokens[[2]string{"apollo", "claude-code"}] = "good"
	e.mg.mu.Unlock()
}

const goodToken = `, "token": "good"`

// show posts body to /v1/media on apollo's socket.
func (e *mediaEnv) show(t *testing.T, body string) (int, map[string]any) {
	t.Helper()
	return call(t, e.remote, "POST", "/v1/media", body)
}

// askMedia asks apollo to show paths and returns the pending request's ID.
func (e *mediaEnv) askMedia(t *testing.T, paths ...string) string {
	t.Helper()
	st, out := e.show(t, mediaBody("claude-code", "", paths...))
	if st != 202 {
		t.Fatalf("asking for %v: %d %v", paths, st, out)
	}
	return out["id"].(string)
}

// get reads the media request id on apollo's socket.
func (e *mediaEnv) get(t *testing.T, id string) map[string]any {
	t.Helper()
	st, out := call(t, e.remote, "GET", "/v1/media/"+id, "")
	if st != 200 {
		t.Fatalf("GET %s: %d %v", id, st, out)
	}
	return out
}

func (e *mediaEnv) answer(t *testing.T, id string, a Answer) string {
	t.Helper()
	got, err := e.s.AnswerMedia(context.Background(), id, a)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// mediaBody is a request by requester to show paths, with extra JSON fields
// appended.
func mediaBody(requester, extra string, paths ...string) string {
	files := make([]string, len(paths))
	for i, p := range paths {
		files[i] = fmt.Sprintf(`{"path": %q}`, p)
	}
	return fmt.Sprintf(`{"files": [%s], "requester": %q%s}`, strings.Join(files, ", "), requester, extra)
}

// manyPaths are n paths of images.
func manyPaths(n int) []string {
	paths := make([]string, n)
	for i := range paths {
		paths[i] = fmt.Sprintf("/srv/many/%d.png", i)
	}
	return paths
}

func TestMediaCapability(t *testing.T) {
	e := newMediaServer(t, true)
	_, out := call(t, e.remote, "GET", "/v1", "")
	if fmt.Sprint(out["capabilities"]) != "[documents media passthrough]" {
		t.Fatalf("with media: %v", out)
	}
	// Media alone gives the id too, and either option without the other is
	// no media.
	out = helloWith(t, Options{ID: "laptop-id", Source: fakeSource{}, Media: e.ms, MediaGrants: e.mg})
	if fmt.Sprint(out["capabilities"]) != "[media]" || out["id"] != "laptop-id" {
		t.Fatalf("media alone: %v", out)
	}
	for _, o := range []Options{{Media: e.ms}, {MediaGrants: e.mg}} {
		o.ID, o.Source = "laptop-id", fakeSource{}
		if out := helloWith(t, o); fmt.Sprint(out["capabilities"]) != "[]" || out["id"] != nil {
			t.Fatalf("half of media: %v", out)
		}
	}
	d := newDocServer(t, true)
	for _, c := range [][3]string{{"POST", "/v1/media", mediaBody("claude-code", "", "/srv/a.png")}, {"GET", "/v1/media", ""}, {"GET", "/v1/media/x", ""}} {
		if st, out := call(t, d.remote, c[0], c[1], c[2]); st != 404 || out["code"] != string(report.AgentNoSuchCall) {
			t.Fatalf("%s %s without media: %d %v", c[0], c[1], st, out)
		}
	}
	if _, err := d.s.AnswerMedia(context.Background(), "x", AnswerYes); err == nil {
		t.Fatal("an answer without media was taken")
	}
}

func TestMediaAnswerYes(t *testing.T) {
	e := newMediaServer(t, true)
	st, out := e.show(t, `{"title": "Homepage hero options", "files": [{"path": "/srv/app/hero-linen.jpg", "caption": "Linen"}, {"path": "/srv/app/walk.mp4"}], "requester": "claude-code", "session": "s1"}`)
	if st != 202 || out["expires_at"] != "2026-10-28T12:10:00Z" || out["title"] != "Homepage hero options" || out["count"] != 2.0 {
		t.Fatalf("%d %v", st, out)
	}
	id := out["id"].(string)
	files := []documents.MediaFile{
		{Name: "hero-linen.jpg", Caption: "Linen", Kind: documents.KindImage, Path: "/srv/app/hero-linen.jpg"},
		{Name: "walk.mp4", Kind: documents.KindVideo, Path: "/srv/app/walk.mp4"},
	}
	want := MediaRequest{ID: id, Origin: "apollo", Requester: "claude-code", Session: "s1", Title: "Homepage hero options",
		Files: files, CanAlways: true, Expires: e.c.Now().Add(10 * time.Minute)}
	if got := e.r.mediaPrompts(); len(got) != 1 || fmt.Sprint(got[0]) != fmt.Sprint(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if out := e.get(t, id); out["state"] != "pending" || len(e.ms.showed()) != 0 {
		t.Fatalf("before the answer: %v, shown %v", out, e.ms.showed())
	}

	// A poll waiting for the answer ends with it.
	poll := callAsync(e.remote, "GET", "/v1/media/"+id+"?wait=30", "")
	cid := e.answer(t, id, AnswerYes)
	got := <-poll
	if got.err != nil || got.out["state"] != "open" || got.out["url"] != "https://localhost:6327/d/"+cid+"/" || got.out["opened"] != true || cid == "" {
		t.Fatalf("after yes: collection %q, %+v", cid, got)
	}
	if _, ok := got.out["token"]; ok {
		t.Fatalf("a token after yes: %v", got.out)
	}
	shows := e.ms.showed()
	if len(shows) != 1 || fmt.Sprint(shows[0]) != fmt.Sprint(documents.Collection{Server: "apollo", Requester: "claude-code", Title: "Homepage hero options", Files: files}) {
		t.Fatalf("shows %+v", shows)
	}
	if len(e.r.shownSets()) != 0 {
		t.Fatal("prompted media was announced as shown without asking")
	}
	wantEndedOnce(t, e.r, id)

	for _, id := range []string{id, "nope"} {
		if _, err := e.s.AnswerMedia(context.Background(), id, AnswerYes); !errors.Is(err, ErrPassEnded) {
			t.Fatalf("an answer to %s, which doesn't wait: %v", id, err)
		}
	}
	if got := e.answer(t, "nope", AnswerNo); got != "" {
		t.Fatalf("no to an unknown id gave %q", got)
	}
}

func TestMediaAlways(t *testing.T) {
	e := newMediaServer(t, true)
	id := e.askMedia(t, "/srv/a.png")
	cid := e.answer(t, id, AnswerAlways)
	// The set is served now, so asking again opens it without a prompt, and
	// never with the token.
	st, out := e.show(t, mediaBody("claude-code", "", "/srv/a.png"))
	if _, ok := out["token"]; st != 201 || ok {
		t.Fatalf("again: %d %v", st, out)
	}
	if out := e.get(t, id); out["state"] != "open" || out["token"] != "tok-1" {
		t.Fatalf("first poll: %v", out)
	}
	if out := e.get(t, id); out["token"] != nil {
		t.Fatalf("second poll: %v", out)
	}
	if got := e.mg.allowed(); len(got) != 1 || got[0] != [2]string{"apollo", "claude-code"} {
		t.Fatalf("allowed %v", got)
	}
	if len(e.g.allowed()) != 0 || len(e.pg.allowed()) != 0 {
		t.Fatal("another kind's grants were given one")
	}

	// The token shows other files, in any folder, without a prompt.
	st, out = e.show(t, mediaBody("claude-code", `, "token": "tok-1", "title": "More"`, "/home/dev/b.mp3", "/srv/c.png"))
	if _, ok := out["token"]; st != 201 || out["state"] != "open" || out["title"] != "More" || out["count"] != 2.0 || ok {
		t.Fatalf("with the token: %d %v", st, out)
	}
	if n := len(e.r.mediaPrompts()); n != 1 {
		t.Fatalf("%d prompts", n)
	}
	got := e.r.shownSets()
	if len(got) != 2 || got[0].ID != cid || got[0].Name != "a.png" || got[0].Titled {
		t.Fatalf("shown %+v", got)
	}
	want := ShownMedia{Origin: "apollo", Requester: "claude-code", ID: got[1].ID, Name: "More", Files: 2, Titled: true, URL: out["url"].(string)}
	if got[1] != want || want.ID == cid || want.URL != "https://localhost:6327/d/"+want.ID+"/" {
		t.Fatalf("shown %+v, want %+v", got[1], want)
	}
}

func TestMediaTokensDontCross(t *testing.T) {
	e := newMediaServer(t, true)
	e.g.grant("apollo", "claude-code", "docs", "/srv/app")
	e.grant()
	if st, out := e.show(t, mediaBody("claude-code", `, "token": "docs"`, "/srv/app/a.png")); st != 401 {
		t.Fatalf("a documents token for media: %d %v", st, out)
	}
	if st, out := e.ask(t, docBody("plan.md", "claude-code", goodToken)); st != 401 {
		t.Fatalf("a media token for a document: %d %v", st, out)
	}
	if st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/app/a.png")); st != 201 {
		t.Fatalf("a media token for media: %d %v", st, out)
	}
	e.mg.mu.Lock()
	clear(e.mg.tokens)
	e.mg.mu.Unlock()
	if st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/app/a.png")); st != 401 || !strings.Contains(fmt.Sprint(out["error"]), "revoked or never existed") {
		t.Fatalf("a revoked token: %d %v", st, out)
	}
	if len(e.r.mediaPrompts()) != 0 || len(e.r.docPrompts()) != 0 {
		t.Fatal("a refused token raised a prompt")
	}
}

func TestMediaHowManyFiles(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	st, out := e.show(t, mediaBody("claude-code", goodToken))
	if st != 400 || out["code"] != string(report.AgentBadRequest) {
		t.Fatalf("no files: %d %v", st, out)
	}
	many := manyPaths(51)
	if st, out := e.show(t, mediaBody("claude-code", goodToken, many...)); st != 400 || out["code"] != string(report.AgentMediaTooMany) {
		t.Fatalf("51 files: %d %v", st, out)
	}
	if st, out := e.show(t, mediaBody("claude-code", goodToken, many[:50]...)); st != 201 || out["count"] != 50.0 {
		t.Fatalf("50 files: %d %v", st, out)
	}
	// The last leads to the first, so there are 50.
	e.ms.links[many[50]] = many[0]
	if st, out := e.show(t, mediaBody("claude-code", goodToken, many...)); st != 201 || out["count"] != 50.0 {
		t.Fatalf("51 paths of 50 files: %d %v", st, out)
	}

	// A file listed twice, as it is or by another path, is kept the first
	// time, with that caption.
	e.ms.links["/srv/link.png"] = "/srv/a.png"
	st, out = e.show(t, `{"files": [{"path": "/srv/a.png", "caption": "one"}, {"path": "/srv/b.png", "caption": "two"},
		{"path": "/srv/./a.png", "caption": "three"}, {"path": "/srv/link.png", "caption": "four"}], "requester": "claude-code", "token": "good"}`)
	shows := e.ms.showed()
	got := shows[len(shows)-1].Files
	if st != 201 || out["count"] != 2.0 || len(got) != 2 || got[0].Path != "/srv/a.png" || got[0].Caption != "one" || got[1].Path != "/srv/b.png" || got[1].Caption != "two" {
		t.Fatalf("duplicates: %d %v, shown %+v", st, out, got)
	}
}

// A request with any file that can't be shown fails whole, names every such
// file, and asks the user nothing.
func TestMediaAllOrNothing(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	e.ms.missing["/srv/gone.png"], e.ms.missing["/srv/lost.mp4"] = true, true
	st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/a.png", "/srv/gone.png", "/srv/notes.txt", "/srv/b.png", "/srv/lost.mp4"))
	want := "gone.png isn't there. " + notMediaText + " lost.mp4 isn't there."
	if st != 400 || out["code"] != string(report.AgentNotMedia) || out["error"] != want {
		t.Fatalf("three bad files: %d %v", st, out)
	}
	if data, _ := out["data"].(map[string]any); fmt.Sprint(data["paths"]) != "[/srv/gone.png /srv/notes.txt /srv/lost.mp4]" {
		t.Fatalf("the paths of the bad files: %v", out)
	}
	st, out = e.show(t, mediaBody("claude-code", "", "/srv/gone.png", "/srv/a.png", "/srv/lost.mp4"))
	if st != 404 || out["code"] != string(report.AgentMediaNotThere) || out["error"] != "gone.png isn't there. lost.mp4 isn't there." {
		t.Fatalf("missing files alone: %d %v", st, out)
	}
	if len(e.r.events()) != 0 || len(e.ms.showed()) != 0 {
		t.Fatalf("the user was asked, or shown: %v %v", e.r.events(), e.ms.showed())
	}
}

func TestMediaTextLimits(t *testing.T) {
	e := newMediaServer(t, true)
	body := func(title, caption string) string {
		b, _ := json.Marshal(map[string]any{"title": title, "requester": "claude-code",
			"files": []map[string]string{{"path": "/srv/a.png"}, {"path": "/srv/b.png", "caption": caption}}})
		return string(b)
	}
	for name, c := range map[string][3]string{
		"long title":     {strings.Repeat("é", 81), "", "title "},
		"title line":     {"two\nlines", "", "title "},
		"title escape":   {"a\x1b[2J", "", "title "},
		"long caption":   {"", strings.Repeat("é", 121), "files[1].caption "},
		"caption line":   {"", "two\nlines", "files[1].caption "},
		"caption escape": {"", "a\x1b[2J", "files[1].caption "},
	} {
		st, out := e.show(t, body(c[0], c[1]))
		if st != 400 || out["code"] != string(report.AgentBadRequest) || !strings.HasPrefix(fmt.Sprint(out["error"]), c[2]) {
			t.Errorf("%s: %d %v", name, st, out)
		}
	}
	title, caption := strings.Repeat("é", 80), strings.Repeat("é", 120)
	if st, out := e.show(t, body(title, caption)); st != 202 || out["title"] != title {
		t.Fatalf("the longest: %d %v", st, out)
	}
	if got := e.r.mediaPrompts(); len(got) != 1 || got[0].Files[1].Caption != caption {
		t.Fatalf("prompts %+v", got)
	}
}

// Only a media request may be over 4 KiB, up to 64.
func TestMediaBodyLimit(t *testing.T) {
	e := newMediaServer(t, true)
	pad := func(n int) string { return strings.Repeat(" ", n<<10) }
	if st, out := e.show(t, mediaBody("claude-code", pad(60), "/srv/a.png")); st != 202 {
		t.Fatalf("60 KiB: %d %v", st, out)
	}
	if st, out := e.show(t, mediaBody("claude-code", pad(65), "/srv/a.png")); st != 400 || out["code"] != string(report.AgentBadRequest) {
		t.Fatalf("65 KiB: %d %v", st, out)
	}
	if st, out := e.ask(t, docBody("plan.md", "claude-code", pad(5))); st != 400 || out["error"] != "the request is over 4 KiB" {
		t.Fatalf("a document at 5 KiB: %d %v", st, out)
	}
}

// Every reply for one request is flat, as the skill's field reads JSON by
// its last matching name.
func TestMediaRepliesAreFlat(t *testing.T) {
	e := newMediaServer(t, true)
	flat := func(what string, out map[string]any) {
		t.Helper()
		for k, v := range out {
			switch v.(type) {
			case map[string]any, []any:
				t.Errorf("%s nests %s: %v", what, k, out)
			}
		}
		if out["title"] != "Two" || out["count"] != 2.0 {
			t.Errorf("%s doesn't say what it is: %v", what, out)
		}
	}
	body := mediaBody("claude-code", `, "title": "Two"`, "/srv/a.png", "/srv/b.png")
	_, out := e.show(t, body)
	flat("202", out)
	id := out["id"].(string)
	_, out = e.show(t, body)
	flat("a repeat's 202", out)
	flat("pending", e.get(t, id))
	e.answer(t, id, AnswerYes)
	flat("open", e.get(t, id))
	_, out = e.show(t, body)
	flat("201", out)
	_, list := call(t, e.remote, "GET", "/v1/media", "")
	for _, m := range list["media"].([]any) {
		flat("listed", m.(map[string]any))
	}
}

func TestMediaSameSetAgain(t *testing.T) {
	e := newMediaServer(t, true)
	cid := e.answer(t, e.askMedia(t, "/srv/a.png", "/srv/b.png"), AnswerYes)
	// The same files in another order, one of them twice, with new text.
	st, out := e.show(t, mediaBody("claude-code", `, "title": "Again"`, "/srv/b.png", "/srv/a.png", "/srv/b.png"))
	if _, ok := out["token"]; st != 201 || out["url"] != "https://localhost:6327/d/"+cid+"/" || ok {
		t.Fatalf("the same set: %d %v, want collection %s", st, out, cid)
	}
	if got := e.r.shownSets(); len(got) != 1 || got[0].ID != cid || got[0].Name != "Again" {
		t.Fatalf("shown %+v", got)
	}
	if c, ok := e.ms.table.Get(cid); !ok || c.Title != "Again" || c.Files[0].Path != "/srv/b.png" {
		t.Fatalf("served %+v", c)
	}
	// Any other set, or another agent, is asked about.
	for name, body := range map[string]string{
		"fewer":         mediaBody("claude-code", "", "/srv/a.png"),
		"more":          mediaBody("claude-code", "", "/srv/a.png", "/srv/b.png", "/srv/c.png"),
		"another agent": mediaBody("codex", "", "/srv/a.png", "/srv/b.png"),
	} {
		if st, out := e.show(t, body); st != 202 {
			t.Errorf("%s: %d %v", name, st, out)
		}
	}
}

// A tool that doesn't say which it is is asked about each time, whatever is
// served for it, and is never offered Always allow.
func TestMediaUnknownRequesterAlwaysAsks(t *testing.T) {
	e := newMediaServer(t, true)
	body := mediaBody(RequesterUnknown, "", "/srv/a.png")
	_, out := e.show(t, body)
	id := out["id"].(string)
	if _, err := e.s.AnswerMedia(context.Background(), id, AnswerAlways); err == nil || errors.Is(err, ErrPassEnded) {
		t.Fatalf("always allow for agent: %v", err)
	}
	e.answer(t, id, AnswerYes)
	st, out := e.show(t, body)
	if st != 202 || out["id"] == id {
		t.Fatalf("again: %d %v", st, out)
	}
	ps := e.r.mediaPrompts()
	if len(ps) != 2 || ps[0].CanAlways || ps[1].CanAlways {
		t.Fatalf("prompts %+v", ps)
	}
	if len(e.ms.served) != 0 {
		t.Fatalf("ServedMedia was asked for %v", e.ms.served)
	}
	// Not even a token the grants hold opens it.
	e.mg.tokens[[2]string{"apollo", RequesterUnknown}] = "good"
	if st, out := e.show(t, mediaBody(RequesterUnknown, goodToken, "/srv/b.png")); st != 202 {
		t.Fatalf("with a token: %d %v", st, out)
	}
}

func TestMediaRepeatWhileWaiting(t *testing.T) {
	e := newMediaServer(t, true)
	st, first := e.show(t, `{"title": "One", "files": [{"path": "/srv/a.png", "caption": "first"}, {"path": "/srv/b.png"}], "requester": "claude-code", "session": "s1"}`)
	if st != 202 {
		t.Fatalf("%d %v", st, first)
	}
	st, again := e.show(t, `{"title": "Two", "files": [{"path": "/srv/b.png"}, {"path": "/srv/a.png", "caption": "second"}], "requester": "claude-code", "session": "s1"}`)
	if st != 202 || again["id"] != first["id"] || again["title"] != "One" {
		t.Fatalf("again: %d %v, first %v", st, again, first)
	}
	e.answer(t, first["id"].(string), AnswerYes)
	if n := len(e.r.mediaPrompts()); n != 1 {
		t.Fatalf("%d prompts", n)
	}
	if c := e.ms.showed()[0]; c.Title != "One" || c.Files[0].Caption != "first" {
		t.Fatalf("shown %+v, want the text the user approved", c)
	}
	// Another session is another request.
	e.askMedia(t, "/srv/c.png")
	if st, other := e.show(t, mediaBody("claude-code", `, "session": "s2"`, "/srv/c.png")); st != 202 || len(e.r.mediaPrompts()) != 3 {
		t.Fatalf("another session: %d %v", st, other)
	}
}

// A repeat that brings a valid token lends it to the prompt that waits, so
// Always allow leaves the agent the token it has.
func TestMediaAlwaysKeepsAValidToken(t *testing.T) {
	e := newMediaServer(t, true)
	id := e.askMedia(t, "/srv/z.png")
	e.grant()
	for i, p := range manyPaths(maxFreeOpens) {
		if st, out := e.show(t, mediaBody("claude-code", goodToken, p)); st != 201 {
			t.Fatalf("open %d: %d %v", i, st, out)
		}
	}
	st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/z.png"))
	if st != 202 || out["id"] != id {
		t.Fatalf("past the free opens: %d %v", st, out)
	}
	e.answer(t, id, AnswerAlways)
	if out := e.get(t, id); out["state"] != "open" || out["token"] != nil || len(e.mg.allowed()) != 0 {
		t.Fatalf("always allow replaced the grant: %v, allowed %v", out, e.mg.allowed())
	}

	// One replaced while its prompt waits gives a new token.
	_, out = e.show(t, mediaBody("claude-code", goodToken, "/srv/y.png"))
	id = out["id"].(string)
	e.mg.mu.Lock()
	e.mg.tokens[[2]string{"apollo", "claude-code"}] = "newer"
	e.mg.mu.Unlock()
	e.answer(t, id, AnswerAlways)
	if out := e.get(t, id); out["token"] != "tok-1" {
		t.Fatalf("after a replaced token: %v", out)
	}
}

// A loop that opens the same media over and over opens it once in
// reopenWindow, unless its text or order changed.
func TestMediaOpenedTwiceOpensOnce(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	body := mediaBody("claude-code", goodToken, "/srv/a.png", "/srv/b.png")
	_, first := e.show(t, body)
	if st, again := e.show(t, body); st != 201 || fmt.Sprint(again) != fmt.Sprint(first) || len(e.ms.showed()) != 1 {
		t.Fatalf("again: %d %v, first %v", st, again, first)
	}
	if served := e.ms.table.List(""); len(served) != 1 || !slices.Equal(e.ms.reshown, []string{served[0].ID}) {
		t.Fatalf("reshown %v, serving %+v", e.ms.reshown, served)
	}
	if st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/b.png", "/srv/a.png")); st != 201 || out["url"] != first["url"] || len(e.ms.showed()) != 2 {
		t.Fatalf("in another order: %d %v", st, out)
	}
	e.c.add(reopenWindow)
	if st, out := e.show(t, body); st != 201 || out["url"] != first["url"] || len(e.ms.showed()) != 3 {
		t.Fatalf("after the window: %d %v", st, out)
	}
}

// The files may have been written again by a repeat, so each has the backend
// show them anew, without its lock. None counts as an open.
func TestMediaRepeatsAreShownAnew(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	body := mediaBody("claude-code", goodToken, "/srv/a.png")
	e.show(t, body)
	e.ms.onServing = func() {
		if !e.s.mu.TryLock() {
			t.Error("asked with the lock held")
			return
		}
		e.s.mu.Unlock()
	}
	const repeats = 2 * maxFreeOpens
	for range repeats {
		if st, out := e.show(t, body); st != 201 {
			t.Fatalf("a repeat: %d %v", st, out)
		}
	}
	e.s.mu.Lock()
	opens := len(e.s.freeOpens["apollo"])
	e.s.mu.Unlock()
	if len(e.ms.reshown) != repeats || len(e.ms.showed()) != 1 || opens != 1 {
		t.Fatalf("%d reshown, %d shown, %d free opens used, want %d, 1 and 1", len(e.ms.reshown), len(e.ms.showed()), opens, repeats)
	}
}

// A request like an earlier one is no repeat of it once the page has changed:
// the files are shown again as it asks, and that counts as an open.
func TestMediaPageEndsAsLastAsked(t *testing.T) {
	const ab = `[{"path": "/srv/a.png"}, {"path": "/srv/b.png"}]`
	for _, tc := range []struct{ name, first, second string }{
		{"order", `"files": ` + ab, `"files": [{"path": "/srv/b.png"}, {"path": "/srv/a.png"}]`},
		{"title", `"title": "One", "files": ` + ab, `"title": "Two", "files": ` + ab},
		{"captions", `"files": ` + ab, `"files": [{"path": "/srv/a.png", "caption": "Linen"}, {"path": "/srv/b.png"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newMediaServer(t, true)
			e.grant()
			show := func(what string) documents.Collection {
				t.Helper()
				if st, out := e.show(t, `{`+what+`, "requester": "claude-code"`+goodToken+`}`); st != 201 {
					t.Fatalf("%d %v", st, out)
				}
				all := e.ms.table.List("")
				if len(all) != 1 {
					t.Fatalf("%d collections, want 1", len(all))
				}
				return all[0]
			}
			want := show(tc.first)
			show(tc.second)
			for range 2 { // the second is a repeat of the latest
				if got := show(tc.first); got.Title != want.Title || !slices.Equal(got.Files, want.Files) {
					t.Errorf("the page is %+v, want %+v", got, want)
				}
			}
			e.s.mu.Lock()
			opens := len(e.s.freeOpens["apollo"])
			e.s.mu.Unlock()
			if n := len(e.ms.showed()); n != 3 || opens != 3 {
				t.Errorf("%d shown and %d free opens used, want 3 of each", n, opens)
			}
		})
	}
}

// A repeat within reopenWindow isn't given the link of a collection the user
// has removed since: a grant shows the files again, and without one the user
// is asked.
func TestMediaOpenedAgainAfterItsRemoval(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	body := mediaBody("claude-code", goodToken, "/srv/a.png")
	_, first := e.show(t, body)
	remove := func() {
		t.Helper()
		all := e.ms.table.List("")
		if len(all) != 1 {
			t.Fatalf("%d collections, want 1", len(all))
		}
		e.ms.table.Remove(all[0].ID)
	}
	remove()
	st, again := e.show(t, body)
	if st != 201 || again["url"] == first["url"] || len(e.ms.showed()) != 2 {
		t.Fatalf("with the grant: %d %v, first %v", st, again, first)
	}

	// Removed as the repeat, which has no token, is being answered.
	var once sync.Once
	e.ms.onServed = func() { once.Do(remove) }
	st, out := e.show(t, mediaBody("claude-code", "", "/srv/a.png"))
	if st != 202 || out["url"] != nil || len(e.ms.showed()) != 2 {
		t.Fatalf("with no grant: %d %v", st, out)
	}
}

// A repeat whose collection goes just after it was found served, which another
// repeat then notices, isn't given the dead link either.
func TestMediaRemovedAsARepeatIsAnswered(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	body := mediaBody("claude-code", goodToken, "/srv/a.png")
	_, first := e.show(t, body)
	var other map[string]any
	e.ms.onReshown = func() {
		e.ms.onReshown = nil
		e.ms.table.Remove(e.ms.table.List("")[0].ID)
		_, other = e.show(t, body)
	}
	st, out := e.show(t, body)
	if st != 201 || out["url"] == first["url"] || out["url"] != other["url"] || len(e.ms.table.List("")) != 1 {
		t.Fatalf("%d %v, the other %v, first %v", st, out, other, first)
	}
}

// openingMediaTwice starts two opens of a.png on e with a token, and holds
// one in ShowMedia while the other waits for it. It returns their results
// and the gate that releases ShowMedia.
func openingMediaTwice(t *testing.T, e *mediaEnv) (one, two <-chan callResult, gate chan struct{}) {
	t.Helper()
	gate = make(chan struct{})
	waiting := make(chan struct{}, 1)
	e.ms.gate = gate
	e.s.mu.Lock()
	e.s.reopenWaiting = func() { waiting <- struct{}{} }
	e.s.mu.Unlock()
	body := mediaBody("claude-code", goodToken, "/srv/a.png")
	one, two = callAsync(e.remote, "POST", "/v1/media", body), callAsync(e.remote, "POST", "/v1/media", body)
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("the second open never waited for the first")
	}
	return one, two, gate
}

// An open that waited for another is checked again before it shows the files
// itself: with its grant it does, and once that is revoked it asks.
func TestMediaOpenWaitingOnAFailedShow(t *testing.T) {
	for _, revoked := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked=%v", revoked), func(t *testing.T) {
			e := newMediaServer(t, true)
			e.grant()
			one, two, gate := openingMediaTwice(t, e)
			e.ms.mu.Lock()
			e.ms.showErr = errors.New("the tunnel dropped")
			e.ms.mu.Unlock()
			want, prompts, shows := "502 502", 0, 2
			if revoked {
				e.mg.mu.Lock()
				clear(e.mg.tokens)
				e.mg.mu.Unlock()
				want, prompts, shows = "202 502", 1, 1
			}
			close(gate)
			a, b := <-one, <-two
			if got := fmt.Sprint(min(a.st, b.st), max(a.st, b.st)); got != want {
				t.Fatalf("answers %+v and %+v, want %s", a, b, want)
			}
			if p, n := len(e.r.mediaPrompts()), len(e.ms.showed()); p != prompts || n != shows {
				t.Fatalf("%d prompts and %d shows, want %d and %d", p, n, prompts, shows)
			}
		})
	}
}

// The grant is checked once the files are found, which can take a while.
func TestMediaGrantRevokedWhileResolving(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	e.ms.onResolve = func() {
		e.mg.mu.Lock()
		clear(e.mg.tokens)
		e.mg.mu.Unlock()
	}
	if st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/a.png")); st != 401 || out["code"] != string(report.AgentTokenRevoked) {
		t.Fatalf("%d %v", st, out)
	}
	if len(e.ms.showed()) != 0 || len(e.r.mediaPrompts()) != 0 {
		t.Fatal("it was shown, or asked about")
	}
}

// Each approval of a tool that didn't say which it is is a collection of its
// own, as the next may be another tool.
func TestMediaUnknownRequesterKeepsEachCollection(t *testing.T) {
	e := newMediaServer(t, true)
	want := map[string]string{} // title by address
	for _, title := range []string{"One", "Two"} {
		_, out := e.show(t, mediaBody(RequesterUnknown, `, "title": "`+title+`"`, "/srv/a.png"))
		cid := e.answer(t, out["id"].(string), AnswerYes)
		want[documents.MediaURL("https://localhost:6327", cid)] = title
		if c, ok := e.ms.table.Get(cid); !ok || c.Title != title {
			t.Fatalf("%s is served as %+v", title, c)
		}
	}
	_, out := call(t, e.remote, "GET", "/v1/media", "")
	got := map[string]string{}
	for _, m := range out["media"].([]any) {
		m := m.(map[string]any)
		got[m["url"].(string)] = m["title"].(string)
	}
	if len(want) != 2 || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

// While one prompt waits, only the very same request from a tool that didn't
// say which it is counts as a repeat: another title may be another tool's.
func TestMediaUnknownRequesterWaitingRepeats(t *testing.T) {
	e := newMediaServer(t, true)
	ask := func(title string) string {
		t.Helper()
		st, out := e.show(t, mediaBody(RequesterUnknown, `, "title": "`+title+`"`, "/srv/a.png"))
		if st != 202 {
			t.Fatalf("%d %v", st, out)
		}
		return out["id"].(string)
	}
	one := ask("One")
	if again := ask("One"); again != one {
		t.Errorf("the same request again is %s, want %s", again, one)
	}
	if two := ask("Two"); two == one {
		t.Error("another title joined the first prompt")
	}
	if ps := e.r.mediaPrompts(); len(ps) != 2 {
		t.Errorf("%d prompts, want 2", len(ps))
	}
}

// Records of collections no longer served are forgotten as an agent asks to
// show more, not only as it lists them, and without the lock held while the
// MediaShower is asked.
func TestMediaForgetsRemovedCollections(t *testing.T) {
	e := newMediaServer(t, true)
	gone := e.askMedia(t, "/srv/a.png")
	cid := e.answer(t, gone, AnswerYes)
	kept := e.askMedia(t, "/srv/b.png")
	e.answer(t, kept, AnswerYes)
	e.ms.table.Remove(cid)
	e.c.add(keep)
	asked := 0
	e.ms.onServing = func() {
		asked++
		if !e.s.mu.TryLock() {
			t.Error("asked with the lock held")
			return
		}
		e.s.mu.Unlock()
	}
	e.askMedia(t, "/srv/c.png")
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	if e.s.media[gone] != nil || e.s.media[kept] == nil || asked != 2 {
		t.Fatalf("%d records, %d asked", len(e.s.media), asked)
	}
}

// Spaces around the text go, and blank text is none.
func TestMediaTextIsTrimmed(t *testing.T) {
	e := newMediaServer(t, true)
	ask := func(title, caption string) MediaRequest {
		t.Helper()
		body := fmt.Sprintf(`{"title": %q, "files": [{"path": "/srv/a.png", "caption": %q}], "requester": "claude-code", "session": %q}`, title, caption, title)
		if st, out := e.show(t, body); st != 202 {
			t.Fatalf("%d %v", st, out)
		}
		ps := e.r.mediaPrompts()
		return ps[len(ps)-1]
	}
	if r := ask("  Heroes ", " Linen  "); r.Title != "Heroes" || r.Files[0].Caption != "Linen" {
		t.Errorf("trimmed: %+v", r)
	}
	if r := ask("   ", "  "); r.Title != "" || r.Files[0].Caption != "" || r.name() != "a.png" {
		t.Errorf("blank: %+v", r)
	}
	// So is text of letters and symbols that draw as blank.
	if r := ask("\u3164 \u2800", "\uffa0"); r.Title != "" || r.Files[0].Caption != "" || r.name() != "a.png" {
		t.Errorf("blank letters: %+v", r)
	}
	if st, _ := e.show(t, mediaBody("claude-code", `, "title": "Heroes\n"`, "/srv/a.png")); st != 400 {
		t.Errorf("a line break at the end: %d", st)
	}
}

// A title is taken with a selector or a blank letter among those to see, kept
// as it came, and named with them shown.
func TestMediaTitleShowsHiddenCharacters(t *testing.T) {
	e := newMediaServer(t, true)
	if st, out := e.show(t, mediaBody("claude-code", `, "title": "He\u3164ro\ufe00"`, "/srv/a.png")); st != 202 {
		t.Fatalf("%d %v", st, out)
	}
	if r := e.r.mediaPrompts()[0]; r.Title != "He\u3164ro\ufe00" || r.name() != "He<U+3164>ro<U+FE00>" {
		t.Errorf("title %q, called %q", r.Title, r.name())
	}
}

// A file name can hold what a terminal acts on, and is named without it.
func TestMediaNamesAreSafeInErrors(t *testing.T) {
	const odd = "a\x1b[2J\nb"
	if got := NotMedia("/srv/"+odd+".txt", odd+".txt").Why; !strings.HasPrefix(got, "a<U+001B>[2J<U+000A>b.txt isn't an image") {
		t.Errorf("NotMedia: %q", got)
	}
	bad := &MediaProblems{Files: []MediaProblem{{Path: odd, Code: report.AgentMediaNotThere, Why: odd + " isn't there."}}}
	if got := bad.Error(); got != "a[2J b isn't there." {
		t.Errorf("MediaProblems: %q", got)
	}
	e := newMediaServer(t, true)
	body, _ := json.Marshal(map[string]any{"files": []map[string]string{{"path": "/srv/" + odd + ".png"}}, "requester": "claude-code"})
	_, out := e.show(t, string(body))
	id := out["id"].(string)
	e.answer(t, id, AnswerYes)
	if _, err := e.s.AnswerMedia(context.Background(), id, AnswerYes); err == nil || err.Error() != "the request for a<U+001B>[2J<U+000A>b.png has ended: open" {
		t.Errorf("AnswerMedia: %v", err)
	}
}

// Finding files can take a round trip each, so a request that names far more
// paths than it can show is refused before any is looked for.
func TestMediaBoundsThePathsItResolves(t *testing.T) {
	e := newMediaServer(t, true)
	st, out := e.show(t, mediaBody("claude-code", "", manyPaths(maxMediaPaths+1)...))
	if st != 400 || out["code"] != string(report.AgentMediaTooMany) || len(e.ms.resolves) != 0 {
		t.Fatalf("over the bound: %d %v, resolved %d times", st, out, len(e.ms.resolves))
	}
	if st, _ := e.show(t, mediaBody("claude-code", "", manyPaths(maxMediaPaths)...)); st != 400 || len(e.ms.resolves) != 1 {
		t.Fatalf("at the bound: %d, resolved %d times", st, len(e.ms.resolves))
	}
	// The same path again costs nothing.
	same := make([]string, 1000)
	for i := range same {
		same[i] = "/srv/a.png"
	}
	if st, out := e.show(t, mediaBody("claude-code", "", same...)); st != 202 || out["count"] != 1.0 || len(e.ms.resolves[1]) != 1 {
		t.Fatalf("one path many times: %d %v", st, out)
	}
}

// A second open of media still being shown waits for the first, and gets
// its answer.
func TestMediaOpenedTwiceAtOnceOpensOnce(t *testing.T) {
	e := newMediaServer(t, true)
	e.grant()
	one, two, gate := openingMediaTwice(t, e)
	close(gate)
	a, b := <-one, <-two
	if a.st != 201 || b.st != 201 || a.out["id"] == nil || fmt.Sprint(a.out) != fmt.Sprint(b.out) || len(e.ms.showed()) != 1 {
		t.Fatalf("answers %+v and %+v, %d shows", a, b, len(e.ms.showed()))
	}
}

func TestMediaAndDocumentsShareThePromptLimit(t *testing.T) {
	e := newMediaServer(t, true)
	askDoc(t, e.docEnv, "a.md")
	askDoc(t, e.docEnv, "b.md")
	e.askMedia(t, "/srv/a.png")
	const want = "3 document and media requests are already waiting for approval; wait for them first"
	if st, out := e.show(t, mediaBody("claude-code", "", "/srv/b.png")); st != 429 || out["error"] != want || out["code"] != string(report.AgentTooManyWaiting) {
		t.Fatalf("more media: %d %v", st, out)
	}
	if st, out := e.ask(t, docBody("c.md", "claude-code", "")); st != 429 || out["error"] != want {
		t.Fatalf("another document: %d %v", st, out)
	}
	if st, out := call(t, e.local, "POST", "/v1/media", mediaBody("claude-code", "", "/srv/b.png")); st != 202 {
		t.Fatalf("another origin: %d %v", st, out)
	}
	// Those that expired count no more, whichever kind asks.
	e.c.add(expiry)
	e.askMedia(t, "/srv/b.png")
	e.c.add(expiry)
	for _, d := range []string{"d.md", "e.md", "f.md"} {
		askDoc(t, e.docEnv, d)
	}
}

func TestMediaAndDocumentsShareTheFreeOpens(t *testing.T) {
	for _, last := range []string{"media", "document"} {
		t.Run(last, func(t *testing.T) {
			e := newMediaServer(t, true)
			e.grant()
			e.g.grant("apollo", "claude-code", "good", "/srv/app")
			for i := range 3 {
				if st, out := e.ask(t, docBody(fmt.Sprintf("%d.md", i), "claude-code", goodToken)); st != 201 {
					t.Fatalf("document %d: %d %v", i, st, out)
				}
			}
			for _, p := range manyPaths(2) {
				if st, out := e.show(t, mediaBody("claude-code", goodToken, p)); st != 201 {
					t.Fatalf("%s: %d %v", p, st, out)
				}
			}
			sixth := func() (int, map[string]any) {
				if last == "media" {
					return e.show(t, mediaBody("claude-code", goodToken, "/srv/a.png"))
				}
				return e.ask(t, docBody("9.md", "claude-code", goodToken))
			}
			if st, out := sixth(); st != 202 {
				t.Fatalf("the sixth: %d %v", st, out)
			}
			e.c.add(freeOpenWindow)
			if st, out := sixth(); st != 201 {
				t.Fatalf("a minute later: %d %v", st, out)
			}
		})
	}
}

// A No to either kind ends the origin's other prompts of both, and refuses
// both for backoff.
func TestMediaAndDocumentsShareTheHold(t *testing.T) {
	for _, kind := range []string{kindMedia, kindDocument} {
		t.Run(kind, func(t *testing.T) {
			e := newMediaServer(t, true)
			media, doc := e.askMedia(t, "/srv/a.png"), askDoc(t, e.docEnv, "a.md")
			_, out := call(t, e.local, "POST", "/v1/media", mediaBody("claude-code", "", "/srv/a.png"))
			local := out["id"].(string)
			_, out = call(t, e.local, "POST", "/v1/documents", docBody("a.md", "claude-code", ""))
			localDoc := out["id"].(string)

			var held string // the calls and IDs of the held requests
			var refused string
			if kind == kindMedia {
				held, refused = "/v1/documents/"+doc, "/v1/media/"+media
				other := e.askMedia(t, "/srv/b.png")
				if cid := e.answer(t, media, AnswerNo); cid != "" {
					t.Fatalf("no gave the collection %q", cid)
				}
				if out := e.get(t, other); out["state"] != "declined" || out["held"] != true {
					t.Fatalf("other media: %v", out)
				}
			} else {
				held, refused = "/v1/media/"+media, "/v1/documents/"+doc
				if err := e.s.AnswerDocument(context.Background(), doc, AnswerNo); err != nil {
					t.Fatal(err)
				}
			}
			_, out = call(t, e.remote, "GET", held, "")
			if out["state"] != "declined" || out["held"] != true || out["retry_after"] != 30.0 ||
				out["reason"] != "the user refused another "+kind+" request from this machine moments ago" {
				t.Fatalf("held: %v", out)
			}
			if _, out := call(t, e.remote, "GET", refused, ""); out["state"] != "declined" || out["held"] != nil {
				t.Fatalf("refused: %v", out)
			}
			wantEndedOnce(t, e.r, media)
			wantEndedOnce(t, e.r, doc)
			for _, p := range []string{"/v1/media/" + local, "/v1/documents/" + localDoc} {
				if _, out := call(t, e.local, "GET", p, ""); out["state"] != "pending" {
					t.Fatalf("another origin's %s: %v", p, out)
				}
			}

			e.c.add(10 * time.Second)
			for _, c := range [][2]string{{"/v1/media", mediaBody("claude-code", "", "/srv/c.png")}, {"/v1/documents", docBody("c.md", "claude-code", "")}} {
				if st, retry, out := askFull(t, e.remote, c[0], c[1]); st != 429 || retry != "20" || out["code"] != string(report.AgentRefused) {
					t.Fatalf("%s during the pause: %d %q %v", c[0], st, retry, out)
				}
			}
			e.c.add(20 * time.Second)
			e.askMedia(t, "/srv/c.png")
			askDoc(t, e.docEnv, "c.md")
		})
	}
}

func TestMediaCloseHoldsNothingBack(t *testing.T) {
	e := newMediaServer(t, true)
	id, other := e.askMedia(t, "/srv/a.png"), e.askMedia(t, "/srv/b.png")
	e.answer(t, id, AnswerClose)
	if out := e.get(t, id); out["state"] != "declined" || out["reason"] != closedReason {
		t.Fatalf("closed: %v", out)
	}
	if out := e.get(t, other); out["state"] != "pending" {
		t.Fatalf("the other: %v", out)
	}
	e.askMedia(t, "/srv/c.png")
}

// Of two answers at once one shows the media. The other finds it being
// answered, or ended once it is open.
func TestTwoAnswersAtOnce(t *testing.T) {
	e := newMediaServer(t, true)
	id := e.askMedia(t, "/srv/a.png")
	gate := make(chan struct{})
	e.ms.gate = gate
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := e.s.AnswerMedia(context.Background(), id, AnswerYes)
			errs <- err
		}()
	}
	// The one that shows it waits at the gate, so the first back is the other.
	if err := <-errs; !errors.Is(err, ErrBeingAnswered) || err.Error() != "the request for a.png is already being answered" {
		t.Fatalf("the answer that lost: %v", err)
	}
	// It doesn't expire, nor is it held back, while it is being shown.
	e.c.add(expiry)
	doc := askDoc(t, e.docEnv, "a.md")
	if err := e.s.AnswerDocument(context.Background(), doc, AnswerNo); err != nil {
		t.Fatal(err)
	}
	close(gate)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AnswerMedia(context.Background(), id, AnswerYes); !errors.Is(err, ErrPassEnded) {
		t.Fatalf("a later answer: %v", err)
	}
	if out := e.get(t, id); out["state"] != "open" || len(e.ms.showed()) != 1 {
		t.Fatalf("%v, %d shows", out, len(e.ms.showed()))
	}
	wantEndedOnce(t, e.r, id)
}

func TestMediaAnswerFailures(t *testing.T) {
	e := newMediaServer(t, true)
	e.ms.showErr = fmt.Errorf("%w: --web-port is 0", ErrNoPage)
	id := e.askMedia(t, "/srv/a.png")
	cid, err := e.s.AnswerMedia(context.Background(), id, AnswerYes)
	if cid != "" || !errors.Is(err, ErrPassEnded) || !errors.Is(err, ErrNotOpened) || !errors.Is(err, ErrNoPage) {
		t.Fatalf("a failed show: %q %v", cid, err)
	}
	if out := e.get(t, id); out["state"] != "declined" || !strings.Contains(fmt.Sprint(out["reason"]), "--web-port is 0") {
		t.Fatalf("after a failed show: %v", out)
	}
	wantEndedOnce(t, e.r, id)

	e.ms.showErr, e.mg.allowErr = nil, errors.New("disk full")
	id = e.askMedia(t, "/srv/a.png")
	cid, err = e.s.AnswerMedia(context.Background(), id, AnswerAlways)
	if cid == "" || !errors.Is(err, ErrAllowNotSaved) || errors.Is(err, ErrPassEnded) {
		t.Fatalf("a grant that failed to save: %q %v", cid, err)
	}
	if out := e.get(t, id); out["state"] != "open" || out["token"] != nil {
		t.Fatalf("after the failed grant: %v", out)
	}
}

func TestMediaExpires(t *testing.T) {
	e := newMediaServer(t, true)
	id := e.askMedia(t, "/srv/a.png")
	e.c.add(expiry)
	if out := e.get(t, id); out["state"] != "expired" {
		t.Fatalf("%v", out)
	}
	wantEndedOnce(t, e.r, id)
	if _, err := e.s.AnswerMedia(context.Background(), id, AnswerYes); !errors.Is(err, ErrPassEnded) {
		t.Fatalf("an answer after expiry: %v", err)
	}
	e.askMedia(t, "/srv/a.png")
	e.c.add(keep)
	if st, _ := call(t, e.remote, "GET", "/v1/media/"+id, ""); st != 404 {
		t.Fatalf("still known after keep: %d", st)
	}
}

func TestMediaHeadless(t *testing.T) {
	e := newMediaServer(t, false)
	if st, out := e.show(t, mediaBody("claude-code", "", "/srv/a.png")); st != 409 || out["error"] != noReviewerCopy {
		t.Fatalf("%d %v", st, out)
	}
	e.grant()
	if st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/a.png")); st != 201 || out["state"] != "open" {
		t.Fatalf("with a token: %d %v", st, out)
	}
	e.ms.showErr = fmt.Errorf("%w: --web-port is 0", ErrNoPage)
	if st, out := e.show(t, mediaBody("claude-code", goodToken, "/srv/b.png")); st != 409 || out["code"] != string(report.AgentNoPage) {
		t.Fatalf("with no page: %d %v", st, out)
	}
}

func TestMediaIsOnlyItsOriginsToAskAbout(t *testing.T) {
	e := newMediaServer(t, true)
	id := e.askMedia(t, "/srv/a.png")
	cid := e.answer(t, e.askMedia(t, "/srv/b.png"), AnswerYes)
	if st := status(t, e.local, "GET", "/v1/media/"+id); st != 404 {
		t.Fatalf("from local: %d", st)
	}
	if _, out := call(t, e.local, "GET", "/v1/media", ""); fmt.Sprint(out) != "map[media:[]]" {
		t.Fatalf("local's list: %v", out)
	}
	// Shown again, the collection is listed once, as it is now.
	if st, out := e.show(t, mediaBody("claude-code", `, "title": "B", "session": "s2"`, "/srv/b.png")); st != 201 {
		t.Fatalf("again: %d %v", st, out)
	}
	list := func() []any {
		t.Helper()
		_, out := call(t, e.remote, "GET", "/v1/media", "")
		return out["media"].([]any)
	}
	got := list()
	if len(got) != 2 {
		t.Fatalf("list %v", got)
	}
	a, b := got[0].(map[string]any), got[1].(map[string]any)
	if a["id"] != id || a["state"] != "pending" || a["expires_at"] != "2026-10-28T12:10:00Z" || a["requester"] != "claude-code" {
		t.Fatalf("waiting %v", a)
	}
	if b["state"] != "open" || b["title"] != "B" || b["session"] != "s2" || b["url"] != "https://localhost:6327/d/"+cid+"/" {
		t.Fatalf("served %v", b)
	}
	// One no longer served is left out.
	e.ms.table.Remove(cid)
	if got := list(); len(got) != 1 {
		t.Fatalf("after its removal: %v", got)
	}
}

func TestMediaEndsWithTheServerAndTheReviewer(t *testing.T) {
	e := newMediaServer(t, true)
	id := e.askMedia(t, "/srv/a.png")
	next := &fakeReviewer{}
	e.s.SetReviewer(next)
	second := e.askMedia(t, "/srv/b.png")
	e.s.Close()
	if n := e.r.endedCount(id); n != 0 || next.endedCount(id) != 0 {
		t.Fatal("a reviewer was told of the request the replaced one was shown")
	}
	wantEndedOnce(t, next, second)
}

// Links to media follow those to documents: at the network address on a
// networked core.
func TestMediaLinks(t *testing.T) {
	const page, network = "https://nearhost.localhost:6327", "https://nearhost.lab.example.dev:6327"
	for _, net := range []string{"", network} {
		e := newMediaServer(t, true)
		e.ms.noOpen = net != ""
		e.s.opts.PageURL = func() string { return page }
		e.s.opts.NetworkPageURL = func() string { return net }
		_, out := e.show(t, mediaBody("claude-code", "", "/srv/a.png"))
		id := out["id"].(string)
		cid := e.answer(t, id, AnswerYes)
		got := e.get(t, id)
		local := "https://localhost:6327/d/" + cid + "/"
		if net == "" {
			if out["approve_url"] != page+"/approve/"+id || out["local_approve_url"] != nil || got["url"] != local || got["local_url"] != nil || got["opened"] != true {
				t.Errorf("not networked: %v, then %v", out, got)
			}
			continue
		}
		if out["approve_url"] != net+"/approve/"+id || out["local_approve_url"] != page+"/approve/"+id ||
			got["url"] != net+"/d/"+cid+"/" || got["local_url"] != local || got["network_url"] != nil || got["opened"] != false {
			t.Errorf("networked: %v, then %v", out, got)
		}
	}
}

// A server's Windows path is asked for in the /C:/ form, as a document's
// is, and its network paths are refused.
func TestMediaAtAWindowsPath(t *testing.T) {
	e := newMediaServer(t, true)
	e.askMedia(t, `C:\Users\ecs\a.png`, `\\?\C:\Users\ecs\b.png`)
	fs := e.r.mediaPrompts()[0].Files
	if len(fs) != 2 || fs[0].Path != "/C:/Users/ecs/a.png" || fs[1].Path != "/C:/Users/ecs/b.png" {
		t.Fatalf("files %+v", fs)
	}
	// The paths of files that can't be shown are given back as they came.
	given := []string{`C:\Users\ecs\notes.txt`, `\\?\C:\Users\ecs\.\more.txt`}
	st, out := e.show(t, mediaBody("claude-code", "", given...))
	if data, _ := out["data"].(map[string]any); st != 400 || fmt.Sprint(data["paths"]) != fmt.Sprint(given) {
		t.Fatalf("files that can't be shown: %d %v", st, out)
	}
	st, out = e.show(t, mediaBody("claude-code", "", `\\server\share\a.png`))
	if st != 400 || out["code"] != string(report.AgentBadPath) || !strings.Contains(fmt.Sprint(out["error"]), "network path") {
		t.Fatalf("a network path: %d %v", st, out)
	}
	if st, _ := e.show(t, mediaBody("claude-code", "", "/"+strings.Repeat("a", maxDocPath)+".png")); st != 400 {
		t.Fatalf("a long path: %d", st)
	}
}

// NotMedia calls the file what it is told to, and keeps its path as it came.
func TestNotMediaNamesTheFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "notes.txt")
	if got := NotMedia(p, "notes.txt"); got.Why != notMediaText || got.Path != p || got.Code != report.AgentNotMedia {
		t.Fatalf("got %+v", got)
	}
}

// A title, caption or label takes the format characters that make an emoji or
// join letters, and reaches whoever is asked as it was sent. It takes no other.
func TestAgentsWordsTakeWhatJoins(t *testing.T) {
	const wales = "🏴\U000e0067\U000e0062\U000e0077\U000e006c\U000e0073\U000e007f"
	// Each asks a new server with a field as the JSON text q, and returns the
	// answer, and the field as the user was asked with it.
	type ask func(t *testing.T, q string) (st int, out map[string]any, got []string)
	askMedia := func(t *testing.T, body string, field func(MediaRequest) string) (int, map[string]any, []string) {
		e := newMediaServer(t, true)
		st, out := e.show(t, body)
		var got []string
		for _, r := range e.r.mediaPrompts() {
			got = append(got, field(r))
		}
		return st, out, got
	}
	for field, tc := range map[string]struct {
		ask ask
		bad string
	}{
		"title": {func(t *testing.T, q string) (int, map[string]any, []string) {
			return askMedia(t, mediaBody("claude-code", `, "title": `+q, "/srv/a.png"), func(r MediaRequest) string { return r.Title })
		}, "title must be at most 80 printable characters on one line"},
		"caption": {func(t *testing.T, q string) (int, map[string]any, []string) {
			return askMedia(t, `{"files": [{"path": "/srv/a.png", "caption": `+q+`}], "requester": "claude-code"}`, func(r MediaRequest) string { return r.Files[0].Caption })
		}, "files[0].caption must be at most 120 printable characters on one line"},
		"document label": {func(t *testing.T, q string) (int, map[string]any, []string) {
			e := newDocServer(t, true)
			st, out := e.ask(t, docBody("plan.md", "claude-code", `, "label": `+q))
			var got []string
			for _, r := range e.r.docPrompts() {
				got = append(got, r.Label)
			}
			return st, out, got
		}, "label must be at most 64 printable characters on one line"},
		"passthrough label": {func(t *testing.T, q string) (int, map[string]any, []string) {
			e := newPassServer(t, true)
			st, out := e.ask(t, `{"port": 3000, "requester": "claude-code", "label": `+q+"}")
			var got []string
			for _, r := range e.r.prompts() {
				got = append(got, r.Label)
			}
			return st, out, got
		}, "label must be at most 64 printable characters on one line"},
	} {
		t.Run(field, func(t *testing.T) {
			for _, v := range []string{"می\u200cخواهم", "क्\u200dष", "👩🏽\u200d💻 team", "❤\ufe0f 1\ufe0f\u20e3", wales} {
				q, _ := json.Marshal(v)
				if st, out, got := tc.ask(t, string(q)); st != 202 || len(got) != 1 || got[0] != v {
					t.Errorf("%+q: %d %v, asked with %+q", v, st, out, got)
				}
			}
			for _, v := range []string{
				"a\u200db", "می\u200c", "👩\u200d", "a\u200bb", "a\u202eb", "a\ufeffb", "a\u00adb", "a\u2028b", "a\u00a0b", "a\ue000b",
				"🏴\U000e0067\U000e007f", wales + "\U000e0078", "two\nlines", "a\x1b[2J",
			} {
				q, _ := json.Marshal(v)
				if st, out, got := tc.ask(t, string(q)); st != 400 || out["error"] != tc.bad || len(got) != 0 {
					t.Errorf("%+q: %d %v, asked with %+q", v, st, out, got)
				}
			}
		})
	}
}

// A joiner counts towards a limit, as every character does. The name of a
// project takes none.
func TestPlainTextCountsJoiners(t *testing.T) {
	const five = "م\u200cم\u200cم"
	if !plainText(five, 5) || plainText(five, 4) {
		t.Error("five characters are not counted as five")
	}
	if !plainName("shop") || plainName(five) {
		t.Error("a project's name takes a joiner")
	}
}

// Files that fail for one reason have its code, and others the general one.
func TestMediaProblemsCode(t *testing.T) {
	gone, unconfirmed := MediaProblem{Code: report.AgentMediaNotThere}, MediaProblem{Code: report.AgentPathUnconfirmed}
	for want, files := range map[report.Code][]MediaProblem{
		report.AgentMediaNotThere:   {gone, gone},
		report.AgentPathUnconfirmed: {unconfirmed},
		report.AgentNotMedia:        {gone, unconfirmed},
	} {
		if got := (&MediaProblems{Files: files}).code(); got != want {
			t.Errorf("%+v: %s, want %s", files, got, want)
		}
	}
}
