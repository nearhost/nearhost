package documents

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestIsDocument(t *testing.T) {
	for _, n := range []string{"a.md", "A.MD", "x.markdown", "x.html", "x.HTM"} {
		if !IsDocument(n) {
			t.Errorf("IsDocument(%q) = false, want true", n)
		}
	}
	for _, n := range []string{"x.txt", "md", ".md", "x.md.bak", "/dir/.md", "dir/.HTML"} {
		if IsDocument(n) {
			t.Errorf("IsDocument(%q) = true, want false", n)
		}
	}
}

func TestBelow(t *testing.T) {
	rel, ok := Below("/r", "/r/docs/a.md")
	if !ok || rel != "docs/a.md" {
		t.Fatalf("Below = %q, %v", rel, ok)
	}
	for _, p := range []string{"/r/../etc/x.md", "/rx/a.md", "/r", "/r/.git/x", "/r/a/.env", "/r/.superpowers/b/x.html"} {
		if rel, ok := Below("/r", p); ok {
			t.Errorf("Below(/r, %q) = %q, true; want false", p, rel)
		}
	}
}

func TestChooseRoot(t *testing.T) {
	hasGit := func(dir string) bool {
		return dir == "/home/ed/app" || dir == "/home/ed/code/app" || dir == "/home/ed/.local/src/app"
	}
	tests := []struct {
		sent, doc, want string
		hidden, ok      bool
	}{
		{"/home/ed/app", "/home/ed/app/docs/p.md", "/home/ed/app", false, true},
		{"/home/ed/code/app", "/home/ed/code/app/docs/plan.md", "/home/ed/code/app", false, true},
		{"", "/home/ed/code/app/docs/plan.md", "/home/ed/code/app/docs", false, true},
		{"/home/ed/app", "/home/ed/app/.superpowers/b/x.html", "/home/ed/app/.superpowers/b", true, true},
		{"/etc", "/etc/x/p.md", "/etc/x", false, true},
		{"/home/ed", "/home/ed/n/p.md", "/home/ed/n", false, true},
		{"/home/ed", "/home/ed/p.md", "", false, false},
		{"/", "/p.md", "", false, false},
		{"/", "/tmp/p.md", "/tmp", false, true},
		{"/home", "/home/ed/app/p.md", "/home/ed/app", false, true},
		{"/home/ed/.claude/plans", "/home/ed/.claude/plans/x.md", "/home/ed/.claude/plans", true, true},
		{"", "/home/ed/.ssh/notes.md", "/home/ed/.ssh", true, true},
		{"/home/ed/.ssh", "/home/ed/.ssh/notes.md", "/home/ed/.ssh", true, true},
		{"", "/home/ed/code/.cache/x/doc.md", "/home/ed/code/.cache/x", true, true},
		{"/home/ed/.local/src/app", "/home/ed/.local/src/app/docs/plan.md", "/home/ed/.local/src/app", true, true},
		{"/home/ed/.local/src/app", "/home/ed/.local/src/app/.notes/p.md", "/home/ed/.local/src/app/.notes", true, true},
	}
	for _, tt := range tests {
		got, hidden, ok := ChooseRoot(tt.sent, tt.doc, "/home/ed", hasGit, nil)
		if ok != tt.ok || got != tt.want || hidden != tt.hidden {
			t.Errorf("ChooseRoot(%q, %q) = %q, %v, %v; want %q, %v, %v", tt.sent, tt.doc, got, hidden, ok, tt.want, tt.hidden, tt.ok)
		}
	}
}

func TestInHiddenFolder(t *testing.T) {
	for p, want := range map[string]bool{
		`C:\Users\me\.ssh\keys`: true, "C:/Users/me/.ssh": true, "/C:/Users/me/.aws": true,
		"/home/ed/.claude/plans": true, "C:/Users/me/code/app": false, "/home/ed/code/app": false,
		"/": false,
	} {
		if got := InHiddenFolder(p); got != want {
			t.Errorf("InHiddenFolder(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestTableAddReusesTree(t *testing.T) {
	now := time.Unix(1000, 0)
	tb := NewTable(func() time.Time { now = now.Add(time.Second); return now })
	a := tb.Add("mini", "/r", "claude", "a.md")
	b := tb.Add("mini", "/r", "claude", "b.md")
	if a.ID != b.ID {
		t.Fatalf("IDs differ: %q %q", a.ID, b.ID)
	}
	if got := strings.Join(docPaths(b), ","); got != "b.md,a.md" {
		t.Fatalf("Docs = %s", got)
	}
	c := tb.Add("mini", "/r", "claude", "a.md")
	if got := strings.Join(docPaths(c), ","); got != "a.md,b.md" {
		t.Fatalf("Docs = %s", got)
	}
	d := tb.Add("apollo", "/r", "claude", "a.md")
	if d.ID == a.ID {
		t.Fatal("different server reused the ID")
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`).MatchString(a.ID) {
		t.Fatalf("bad ID %q", a.ID)
	}
	c.Docs[0].Path = "mutated"
	if g, _ := tb.Get(a.ID); g.Docs[0].Path != "a.md" {
		t.Fatal("Get returned shared state")
	}
	if g, ok := tb.Find("mini", "/r"); !ok || g.ID != a.ID || g.Requester != "claude" {
		t.Fatalf("Find = %+v, %v", g, ok)
	}
	if !tb.Remove(a.ID) || tb.Remove(a.ID) {
		t.Fatal("Remove results wrong")
	}
	if _, ok := tb.Get(a.ID); ok {
		t.Fatal("tree still present")
	}
}

func docPaths(tr Tree) []string {
	var out []string
	for _, d := range tr.Docs {
		out = append(out, d.Path)
	}
	return out
}

func TestTableListOrder(t *testing.T) {
	now := time.Unix(1000, 0)
	tb := NewTable(func() time.Time { now = now.Add(time.Second); return now })
	one := tb.Add("mini", "/one", "c", "a.md")
	two := tb.Add("mini", "/two", "c", "a.md")
	got := tb.List("")
	if len(got) != 2 || got[0].ID != two.ID || got[1].ID != one.ID {
		t.Fatalf("List = %+v", got)
	}
}

func TestTablePrune(t *testing.T) {
	tb := NewTable(time.Now)
	tb.Add("apollo", "/r", "c", "a.md")
	tb.Add("mini", "/r", "c", "a.md")
	tb.Add("local", "/r", "c", "a.md")
	if n := tb.Prune([]string{"local", "apollo"}); n != 1 {
		t.Fatalf("Prune = %d, want 1", n)
	}
	if got := tb.List("mini"); len(got) != 0 {
		t.Fatalf("List(mini) = %+v", got)
	}
	if got := tb.List("apollo"); len(got) != 1 {
		t.Fatalf("List(apollo) = %+v", got)
	}
}

func TestURLForEscapes(t *testing.T) {
	tr := Tree{ID: "abc"}
	doc := "plans/2026 plan (v2) #1?%é.md"
	got := URLFor("https://localhost:7000", tr, doc)
	const want = "https://localhost:7000/d/abc/plans/2026%20plan%20%28v2%29%20%231%3F%25%C3%A9.md"
	if got != want {
		t.Fatalf("URLFor = %q\nwant %q", got, want)
	}
	parts := strings.Split(doc, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	if got != "https://localhost:7000/d/abc/"+strings.Join(parts, "/") {
		t.Fatal("differs from PathEscape per segment")
	}
}

func TestBelowWithAVolume(t *testing.T) {
	rel, ok := Below("C:/Users/me/proj", "C:/Users/me/proj/docs/p.md")
	if !ok || rel != "docs/p.md" {
		t.Fatalf("Below = %q, %v; want docs/p.md, true", rel, ok)
	}
	if rel, ok := Below("C:/Users/me/proj", "C:/Users/me/proj/.git/p.md"); ok {
		t.Errorf("Below under .git = %q, true; want false", rel)
	}
}

func TestChooseRootWithAVolume(t *testing.T) {
	noGit := func(string) bool { return false }
	got, hidden, ok := ChooseRoot("", "C:/Users/me/notes/p.md", "C:/Users/me", noGit, nil)
	if !ok || hidden || got != "C:/Users/me/notes" {
		t.Errorf("ChooseRoot = %q, %v, %v; want C:/Users/me/notes, false, true", got, hidden, ok)
	}
	got, hidden, ok = ChooseRoot("", "C:/Users/me/.ssh/notes.md", "C:/Users/me", noGit, nil)
	if !ok || !hidden || got != "C:/Users/me/.ssh" {
		t.Errorf("ChooseRoot in .ssh = %q, %v, %v; want C:/Users/me/.ssh, true, true", got, hidden, ok)
	}
	got, _, ok = ChooseRoot("", "C:/Users/me/p.md", "C:/Users/me", noGit, nil)
	if ok || got != "" {
		t.Errorf("ChooseRoot in home = %q, %v; want empty, false", got, ok)
	}
}

// A Windows server's paths are in its SFTP's /C:/ form, where names
// compare without case, and a drive's root holds nothing on another drive.
func TestDocumentBelowFoldsCaseOnADrive(t *testing.T) {
	if rel, ok := Below("/C:/Users/ecs/proj", "/c:/users/ECS/proj/docs/PLAN.md"); !ok || rel != "docs/PLAN.md" {
		t.Errorf("Below in another case = %q, %v; want docs/PLAN.md, true", rel, ok)
	}
	if rel, ok := Below("/C:/", "/C:/x/p.md"); !ok || rel != "x/p.md" {
		t.Errorf("Below a drive's root = %q, %v; want x/p.md, true", rel, ok)
	}
	for _, c := range [][2]string{
		{"/C:/Users/ecs/proj", "/C:/Users/ecs/project2/p.md"},
		{"/C:/Users/ecs/proj", "/c:/users/ecs/proj"},
		{"/C:/", "/D:/secret/p.md"},
		{"/C:/Users/ecs/proj", "/C:/Users/ecs/proj/../../../x.md"},
		{"/C:/Users/ecs/proj", "/C:/Users/ecs/proj/.git/p.md"},
	} {
		if rel, ok := Below(c[0], c[1]); ok {
			t.Errorf("Below(%s, %s) = %q, true; want false", c[0], c[1], rel)
		}
	}
	noGit := func(string) bool { return false }
	if got, _, ok := ChooseRoot("/c:/users/ecs/notes", "/C:/Users/ecs/notes/p.md", "/C:/Users/ecs", noGit, nil); !ok || got != "/C:/users/ecs/notes" {
		t.Errorf("ChooseRoot with the folder in another case = %q, %v", got, ok)
	}
	if got, _, ok := ChooseRoot("", "/C:/Users/ecs/p.md", "/c:/users/ecs", noGit, nil); ok {
		t.Errorf("ChooseRoot in home in another case = %q, true; want false", got)
	}
	if got, _, ok := ChooseRoot("", "/C:/p.md", "/C:/Users/ecs", noGit, nil); ok {
		t.Errorf("ChooseRoot at the drive's root = %q, true; want false", got)
	}
}

// A share's path keeps its two slashes, and compares without case.
func TestPathsOnAShare(t *testing.T) {
	if got := JoinPath("//srv/share/proj", "docs/p.md"); got != "//srv/share/proj/docs/p.md" {
		t.Errorf("JoinPath = %s", got)
	}
	if rel, ok := Below("//srv/share/proj", "//SRV/share/proj/docs/p.md"); !ok || rel != "docs/p.md" {
		t.Errorf("Below = %q, %v", rel, ok)
	}
	for _, c := range [][2]string{{"//srv/share", "//srv/other/p.md"}, {"/srv/share", "//srv/share/p.md"}, {"//srv/share", "/srv/share/p.md"}, {"//srv/share/p", "//srv/share/p/.git/a.md"}} {
		if rel, ok := Below(c[0], c[1]); ok {
			t.Errorf("Below(%s, %s) = %q, want it refused", c[0], c[1], rel)
		}
	}
	noGit := func(string) bool { return false }
	git := func(string) bool { return true }
	if got, hidden, ok := ChooseRoot("//srv/share/proj", "//srv/share/proj/docs/p.md", "C:/Users/me", git, nil); !ok || hidden || got != "//srv/share/proj" {
		t.Errorf("a project on a share: %s, %v, %v", got, hidden, ok)
	}
	if got, _, ok := ChooseRoot("", "//srv/share/p.md", "C:/Users/me", noGit, nil); !ok || got != "//srv/share" {
		t.Errorf("at the share's top: %s, %v", got, ok)
	}
	if got, _, ok := ChooseRoot("//srv/users", "//srv/users/ME/p.md", "//SRV/users/me", git, nil); ok {
		t.Errorf("a home folder on a share: %s", got)
	}
}

// A folder that holds home by another path is barred as home is.
func TestChooseRootBarsHomeByAnotherPath(t *testing.T) {
	git := func(string) bool { return true }
	holds := func(dir string) bool { return dir == "/mnt/me" }
	if got, _, ok := ChooseRoot("/mnt/me", "/mnt/me/p.md", "/home/me", git, holds); ok {
		t.Errorf("home itself: %s", got)
	}
	if got, _, ok := ChooseRoot("/mnt/me", "/mnt/me/notes/p.md", "/home/me", git, holds); !ok || got != "/mnt/me/notes" {
		t.Errorf("a folder in it, with home sent: %s, %v; want the document's folder", got, ok)
	}
}

// A root of / has its .git looked for at /.git.
func TestInRoot(t *testing.T) {
	for dir, want := range map[string]string{"/": "/.git", "/a": "/a/.git", "C:": "C:/.git", "//srv/share": "//srv/share/.git"} {
		if got := JoinPath(dir, ".git"); got != want {
			t.Errorf("JoinPath(%s) = %s, want %s", dir, got, want)
		}
	}
}
