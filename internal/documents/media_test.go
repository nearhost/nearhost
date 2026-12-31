package documents

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMediaKindOf(t *testing.T) {
	for kind, exts := range map[MediaKind]string{
		KindImage: ".png .jpg .jpeg .gif .webp .avif .svg .ico .bmp",
		KindVideo: ".mp4 .m4v .mov .webm .ogv",
		KindAudio: ".mp3 .wav .ogg .oga .opus .m4a .aac .flac .weba",
	} {
		for _, ext := range strings.Fields(exts) {
			for _, p := range []string{"/a/b" + ext, "/a.txt/b" + strings.ToUpper(ext)} {
				if got, ok := MediaKindOf(p); !ok || got != kind {
					t.Errorf("MediaKindOf(%q) = %q, %v; want %q", p, got, ok, kind)
				}
			}
		}
	}
	for _, p := range []string{"/a/b.html", "/a/b.pdf", "/a/b.ts", "/a/b.js", "/a/b.css", "/a/b.woff2", "/a/b.png.exe", "/a/b", "/a.png/b", "/a/.png", ""} {
		if got, ok := MediaKindOf(p); ok || got != "" {
			t.Errorf("MediaKindOf(%q) = %q, %v; want none", p, got, ok)
		}
	}
}

// mediaFiles are image files at paths, named by their base names.
func mediaFiles(paths ...string) []MediaFile {
	var files []MediaFile
	for _, p := range paths {
		files = append(files, MediaFile{Name: p[strings.LastIndex(p, "/")+1:], Kind: KindImage, Path: p})
	}
	return files
}

func TestCollectionName(t *testing.T) {
	six := mediaFiles("/a/hero-linen.jpg", "/a/2.jpg", "/a/3.jpg", "/a/4.jpg", "/a/5.jpg", "/a/6.jpg")
	for _, tc := range []struct {
		title string
		files []MediaFile
		want  string
	}{
		{"Homepage hero options", six, "Homepage hero options"},
		{"", six[:1], "hero-linen.jpg"},
		{"", six[:2], "hero-linen.jpg and 1 more"},
		{"", six, "hero-linen.jpg and 5 more"},
	} {
		if got := (Collection{Title: tc.title, Files: tc.files}).Name(); got != tc.want {
			t.Errorf("Name() with title %q and %d files = %q, want %q", tc.title, len(tc.files), got, tc.want)
		}
	}
}

// newTestCollections returns a table whose clock moves on a second each time
// it is read.
func newTestCollections() *Collections {
	now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	return NewCollections(func() time.Time {
		now = now.Add(time.Second)
		return now
	})
}

func TestCollectionsAddReusesTheSameSet(t *testing.T) {
	tbl := newTestCollections()
	first := tbl.Add(Collection{ID: "chosen", Server: "leto", Requester: "claude", Title: "One", Files: mediaFiles("/a/1.png", "/b/1.png")})
	if len(first.ID) != len(newID()) || first.Opened.IsZero() {
		t.Fatalf("Add gave ID %q, opened %v", first.ID, first.Opened)
	}
	other := tbl.Add(Collection{Server: "leto", Requester: "claude", Files: mediaFiles("/a/9.png")})

	files := mediaFiles("/b/1.png", "/a/1.png")
	files[0].Caption = "After"
	again := tbl.Add(Collection{Server: "leto", Requester: "claude", Title: "Two", Files: files})
	if again.ID != first.ID || !again.Opened.After(other.Opened) {
		t.Errorf("the same set again: ID %q opened %v, want %q, after %v", again.ID, again.Opened, first.ID, other.Opened)
	}
	got, ok := tbl.Get(first.ID)
	if !ok || got.Title != "Two" || !slices.Equal(got.Files, files) {
		t.Errorf("the table has %+v, want the new title, captions and order", got)
	}
	if list := tbl.List(""); len(list) != 2 || list[0].ID != first.ID || list[1].ID != other.ID {
		t.Errorf("List = %+v, want the one shown again first", list)
	}

	ids := map[string]bool{first.ID: true, other.ID: true}
	for name, c := range map[string]Collection{
		"a subset":          {Server: "leto", Requester: "claude", Files: files[:1]},
		"one more":          {Server: "leto", Requester: "claude", Files: append(mediaFiles("/a/2.png"), files...)},
		"another requester": {Server: "leto", Requester: "codex", Files: files},
		"another server":    {Server: "hera", Requester: "claude", Files: files},
	} {
		if got := tbl.Add(c); ids[got.ID] {
			t.Errorf("%s got the ID of another collection", name)
		} else {
			ids[got.ID] = true
		}
	}
}

// Touch moves a served collection's Opened on, at most once in touchGap, and
// changes nothing else. It serves nothing that was removed.
func TestCollectionsTouch(t *testing.T) {
	now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	tbl := NewCollections(func() time.Time { return now })
	c := tbl.Add(Collection{Server: "leto", Requester: "claude", Title: "One", Files: mediaFiles("/a/1.png")})
	for _, step := range []struct {
		after time.Duration
		moved bool
	}{{0, false}, {touchGap - 1, false}, {1, true}, {touchGap / 2, false}, {touchGap / 2, true}} {
		before, _ := tbl.Get(c.ID)
		now = now.Add(step.after)
		served, moved := tbl.Touch(c.ID)
		got, _ := tbl.Get(c.ID)
		want := before.Opened
		if step.moved {
			want = now
		}
		if !served || moved != step.moved || !got.Opened.Equal(want) {
			t.Errorf("%v later: served %v, moved %v, opened %v, want moved %v and %v", step.after, served, moved, got.Opened, step.moved, want)
		}
		if got.Title != "One" || !slices.Equal(got.Files, c.Files) {
			t.Errorf("touched: %+v, was %+v", got, c)
		}
	}
	tbl.Remove(c.ID)
	now = now.Add(touchGap)
	if served, moved := tbl.Touch(c.ID); served || moved || len(tbl.List("")) != 0 {
		t.Errorf("a removed collection: served %v, moved %v, listed %+v", served, moved, tbl.List(""))
	}
}

// Any tool can call itself RequesterUnknown, so what one shows never takes
// the place of what another did.
func TestCollectionsNeverReuseTheUnknownRequesters(t *testing.T) {
	tbl := newTestCollections()
	c := Collection{Server: "leto", Requester: RequesterUnknown, Title: "One", Files: mediaFiles("/a/1.png")}
	one := tbl.Add(c)
	c.Title = "Two"
	two := tbl.Add(c)
	if one.ID == two.ID {
		t.Fatalf("both have the ID %q", one.ID)
	}
	if got, ok := tbl.Get(one.ID); !ok || got.Title != "One" {
		t.Errorf("the first is now %+v, %v", got, ok)
	}
	if got, ok := tbl.Find("leto", RequesterUnknown, []string{"/a/1.png"}); ok {
		t.Errorf("Find = %+v, want none", got)
	}
}

func TestCollectionsFind(t *testing.T) {
	tbl := newTestCollections()
	c := tbl.Add(Collection{Server: "leto", Requester: "claude", Files: mediaFiles("/a/1.png", "/a/2.png")})
	if got, ok := tbl.Find("leto", "claude", []string{"/a/2.png", "/a/1.png"}); !ok || got.ID != c.ID {
		t.Errorf("Find in another order = %+v, %v", got, ok)
	}
	for _, tc := range []struct {
		server, requester string
		paths             []string
	}{
		{"hera", "claude", []string{"/a/1.png", "/a/2.png"}},
		{"leto", "codex", []string{"/a/1.png", "/a/2.png"}},
		{"leto", "claude", []string{"/a/1.png"}},
		{"leto", "claude", []string{"/a/1.png", "/a/1.png"}},
		{"leto", "claude", []string{"/a/1.png", "/a/2.png", "/a/3.png"}},
		{"leto", "claude", nil},
	} {
		if got, ok := tbl.Find(tc.server, tc.requester, tc.paths); ok {
			t.Errorf("Find(%q, %q, %q) = %+v, want none", tc.server, tc.requester, tc.paths, got)
		}
	}
}

// What goes into the table and what comes out share no memory with it, so a
// caller can't change what is served.
func TestCollectionsAreCopies(t *testing.T) {
	tbl := newTestCollections()
	files := mediaFiles("/a/1.png")
	c := tbl.Add(Collection{Server: "leto", Requester: "claude", Files: files})
	got, _ := tbl.Get(c.ID)
	found, _ := tbl.Find("leto", "claude", []string{"/a/1.png"})
	for _, fs := range [][]MediaFile{files, c.Files, got.Files, found.Files, tbl.List("")[0].Files} {
		fs[0].Path = "/etc/passwd"
	}
	if got, _ := tbl.Get(c.ID); got.Files[0].Path != "/a/1.png" {
		t.Errorf("the table's file is now %q", got.Files[0].Path)
	}
}

func TestCollectionsRemoveAndPrune(t *testing.T) {
	tbl := newTestCollections()
	add := func(server string) string {
		return tbl.Add(Collection{Server: server, Requester: "claude", Files: mediaFiles("/a/1.png")}).ID
	}
	leto, hera, apollo := add("leto"), add("hera"), add("apollo")
	if list := tbl.List("hera"); len(list) != 1 || list[0].ID != hera {
		t.Errorf(`List("hera") = %+v`, list)
	}
	if !tbl.Remove(leto) || tbl.Remove(leto) || tbl.Remove("unknown") {
		t.Error("Remove must report whether the collection was served")
	}
	if n := tbl.Prune([]string{"leto", "apollo"}); n != 1 {
		t.Errorf("Prune removed %d, want 1", n)
	}
	if list := tbl.List(""); len(list) != 1 || list[0].ID != apollo {
		t.Errorf("after Remove and Prune: %+v, want only apollo's", list)
	}
	if _, ok := tbl.Get(leto); ok {
		t.Error("a removed collection is still served")
	}
}

// Agents show the same set and others at once, while requests read the table
// and change what they got.
func TestCollectionsAtOnce(t *testing.T) {
	tbl := newTestCollections()
	same := func() Collection {
		return Collection{Server: "leto", Requester: "claude", Files: mediaFiles("/a/1.png", "/a/2.png")}
	}
	id := tbl.Add(same()).ID
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for n := range 50 {
				if got := tbl.Add(same()); got.ID != id {
					t.Errorf("the same set got ID %q, want %q", got.ID, id)
				}
				own := tbl.Add(Collection{Server: "hera", Requester: "claude", Files: mediaFiles(fmt.Sprintf("/%d/%d.png", i, n))})
				got, ok := tbl.Get(id)
				if !ok || len(got.Files) != 2 || got.Files[0].Path != "/a/1.png" {
					t.Errorf("Get = %+v, %v", got, ok)
					return
				}
				got.Files[0].Path = "/etc/passwd"
				for _, c := range tbl.List("") {
					c.Files[0].Path = "/etc/passwd"
				}
				if n%2 == 0 {
					tbl.Remove(own.ID)
				} else {
					tbl.Prune([]string{"leto"})
				}
				if _, ok := tbl.Get(own.ID); ok {
					t.Error("a removed collection is still served")
				}
			}
		})
	}
	wg.Wait()
	if list := tbl.List(""); len(list) != 1 || list[0].ID != id {
		t.Errorf("left: %+v, want the shared one", list)
	}
}

func TestMediaURL(t *testing.T) {
	if got := MediaURL("https://nearhost.localhost:6327", "abc"); got != "https://nearhost.localhost:6327/d/abc/" {
		t.Errorf("MediaURL = %q", got)
	}
}
