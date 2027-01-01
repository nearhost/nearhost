package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/documents"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/grants"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/tui"
)

// localShower is a shower for files on this machine, with no engine.
func localShower(t *testing.T) *shower {
	t.Helper()
	var eng atomic.Pointer[engine.Engine]
	s := newShower(&eng)
	t.Cleanup(func() { s.pool.Close() })
	return s
}

// askedPaths are paths that an agent wrote as this machine or a server does.
func askedPaths(paths ...string) []agentapi.MediaPath {
	asked := make([]agentapi.MediaPath, len(paths))
	for i, p := range paths {
		asked[i] = agentapi.MediaPath{Path: p, Given: p}
	}
	return asked
}

// mediaProblems are the problems in err, which ResolveMedia gave.
func mediaProblems(t *testing.T, err error) []agentapi.MediaProblem {
	t.Helper()
	var bad *agentapi.MediaProblems
	if !errors.As(err, &bad) {
		t.Fatalf("error %v, want media problems", err)
	}
	return bad.Files
}

func TestResolveMediaLocal(t *testing.T) {
	s := localShower(t)
	home := realDir(t, t.TempDir())
	testutil.SetHome(t, home)
	hidden, top := filepath.Join(home, ".cache", "shots", "a.png"), filepath.Join(home, "Clip.MP4")
	writeFile(t, hidden, "png")
	writeFile(t, top, "mp4")
	got, err := s.ResolveMedia(context.Background(), config.LocalServer, askedPaths(top, hidden))
	if err != nil {
		t.Fatal(err)
	}
	want := []documents.MediaFile{
		{Name: "Clip.MP4", Kind: documents.KindVideo, Path: filepath.ToSlash(top)},
		{Name: "a.png", Kind: documents.KindImage, Path: filepath.ToSlash(hidden)},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("resolved %+v, want %+v", got, want)
	}
}

// A file reached through a symlink is judged, named and served as the file
// the link leads to.
func TestResolveMediaFollowsLinks(t *testing.T) {
	s := localShower(t)
	dir := realDir(t, t.TempDir())
	for _, name := range []string{"id_rsa", "real.jpg", ".sec\u200bret.png"} {
		writeFile(t, filepath.Join(dir, name), "x")
	}
	key, pic, secret := filepath.Join(dir, "x.png"), filepath.Join(dir, "y.png"), filepath.Join(dir, "z.png")
	testutil.Symlink(t, filepath.Join(dir, "id_rsa"), key)
	testutil.Symlink(t, filepath.Join(dir, "real.jpg"), pic)
	testutil.Symlink(t, filepath.Join(dir, ".sec\u200bret.png"), secret)

	got, err := s.ResolveMedia(context.Background(), config.LocalServer, askedPaths(pic))
	if err != nil {
		t.Fatal(err)
	}
	want := documents.MediaFile{Name: "real.jpg", Kind: documents.KindImage, Path: filepath.ToSlash(filepath.Join(dir, "real.jpg"))}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("resolved %+v, want %+v", got, want)
	}

	_, err = s.ResolveMedia(context.Background(), config.LocalServer, askedPaths(key, pic, secret))
	bad := mediaProblems(t, err)
	if len(bad) != 2 {
		t.Fatalf("problems %+v, want those of the key and the dotfile", bad)
	}
	if want := agentapi.NotMedia(key, "x.png"); bad[0] != want {
		t.Errorf("the key: %+v, want %+v", bad[0], want)
	}
	if b := bad[1]; b.Path != secret || b.Code != report.AgentNotMedia || b.Why != "z.png leads to .sec<U+200B>ret.png, which is a dotfile, which Nearhost doesn't show." {
		t.Errorf("a link to a dotfile: %+v", b)
	}
}

// Every file that can't be shown is named, in the request's order, each with
// its own reason.
func TestResolveMediaNamesEveryProblem(t *testing.T) {
	s := localShower(t)
	dir := realDir(t, t.TempDir())
	writeFile(t, filepath.Join(dir, "good.png"), "x")
	writeFile(t, filepath.Join(dir, "notes.txt"), "x")
	writeFile(t, filepath.Join(dir, ".secret.png"), "x")
	if err := os.Mkdir(filepath.Join(dir, "a.png"), 0o755); err != nil {
		t.Fatal(err)
	}
	type want struct {
		name string
		code report.Code
		why  string
	}
	wants := []want{
		{"gone.png", report.AgentMediaNotThere, "gone.png isn't there."},
		{"a.png", report.AgentNotMedia, "a.png is a folder, not a file."},
		{".secret.png", report.AgentNotMedia, ".secret.png is a dotfile, which Nearhost doesn't show."},
		{"notes.txt", report.AgentNotMedia, agentapi.NotMedia("", "notes.txt").Why},
		{"good.png/x.png", report.AgentMediaNotThere, "x.png isn't there."},
	}
	if runtime.GOOS != "windows" { // where a backslash separates folders
		writeFile(t, filepath.Join(dir, `b\c.png`), "x")
		wants = append(wants, want{`b\c.png`, report.AgentNotMedia, `b\c.png has a backslash in its name, which Nearhost can't serve.`})
	}
	paths := []string{filepath.Join(dir, "good.png")}
	for _, w := range wants {
		paths = append(paths, filepath.Join(dir, filepath.FromSlash(w.name)))
	}
	_, err := s.ResolveMedia(context.Background(), config.LocalServer, askedPaths(paths...))
	bad := mediaProblems(t, err)
	if len(bad) != len(wants) {
		t.Fatalf("%d problems, want %d: %+v", len(bad), len(wants), bad)
	}
	for i, w := range wants {
		if p := paths[i+1]; bad[i] != (agentapi.MediaProblem{Path: p, Code: w.code, Why: w.why}) {
			t.Errorf("problem %d: %+v, want %s %s %q", i, bad[i], p, w.code, w.why)
		}
	}
}

// Files of one name in different folders are named by their whole paths, as
// the agent gave them; the others by their names.
func TestResolveMediaTellsFilesOfOneNameApart(t *testing.T) {
	s := localShower(t)
	server := &answerFS{files: fstest.MapFS{"srv/after/home.png": {}, "srv/after/x.png": {}, "C:/a/notes.txt": {}, "C:/b/notes.txt": {}}}
	onServer(t, s, server)
	asked := []agentapi.MediaPath{
		{Path: "/srv/before/home.png", Given: "/srv/./before/home.png"},
		{Path: "/srv/after/home.png", Given: "/srv/after/home.png"},
		{Path: "/srv/gone.png", Given: "/srv/gone.png"},
		{Path: "/C:/a/notes.txt", Given: `C:\a\notes.txt`},
		{Path: "/C:/b/notes.txt", Given: `C:\b\notes.txt`},
		{Path: "/srv/one/.x.png", Given: "/srv/one/.x.png"},
		{Path: "/srv/two/.x.png", Given: "/srv/two/.x.png"},
		// They read the same once made safe to print.
		{Path: "/srv/one/y z.png", Given: "/srv/one/y z.png"},
		{Path: "/srv/t\u3164wo/y  z.png", Given: "/srv/t\u3164wo/y  z.png"},
		// What doesn't show is a code, which tells these apart.
		{Path: "/srv/one/w.png", Given: "/srv/one/w.png"},
		{Path: "/srv/two/w\u200b.png", Given: "/srv/two/w\u200b.png"},
	}
	_, err := s.ResolveMedia(context.Background(), "mini", asked)
	var got []string
	for _, b := range mediaProblems(t, err) {
		why, _, _ := strings.Cut(b.Why, " Images can be")
		got = append(got, b.Path+": "+why)
	}
	want := []string{
		"/srv/./before/home.png: /srv/./before/home.png isn't there.",
		"/srv/gone.png: gone.png isn't there.",
		`C:\a\notes.txt: C:\a\notes.txt isn't an image, video or audio file Nearhost shows.`,
		`C:\b\notes.txt: C:\b\notes.txt isn't an image, video or audio file Nearhost shows.`,
		"/srv/one/.x.png: /srv/one/.x.png is a dotfile, which Nearhost doesn't show.",
		"/srv/two/.x.png: /srv/two/.x.png is a dotfile, which Nearhost doesn't show.",
		"/srv/one/y z.png: /srv/one/y z.png isn't there.",
		"/srv/t\u3164wo/y  z.png: /srv/t<U+3164>wo/y z.png isn't there.",
		"/srv/one/w.png: w.png isn't there.",
		"/srv/two/w\u200b.png: w<U+200B>.png isn't there.",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("problems\n%q\nwant\n%q", got, want)
	}

	onServer(t, s, &answerFS{files: fstest.MapFS{"a/h.png": {}, "b/h.png": {}}, openAt: fs.ErrPermission})
	_, err = s.ResolveMedia(context.Background(), "mini", askedPaths("/a/h.png", "/b/h.png"))
	if want := "Nearhost isn't allowed to read /a/h.png. Nearhost isn't allowed to read /b/h.png."; err == nil || err.Error() != want {
		t.Fatalf("unreadable: %v, want %s", err, want)
	}
}

func TestResolveMediaUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a file this user can't read")
	}
	s := localShower(t)
	p := filepath.Join(realDir(t, t.TempDir()), "a.png")
	writeFile(t, p, "x")
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	_, err := s.ResolveMedia(context.Background(), config.LocalServer, askedPaths(p))
	if bad := mediaProblems(t, err); len(bad) != 1 || bad[0].Why != "Nearhost isn't allowed to read a.png." {
		t.Fatalf("problems %+v", bad)
	}
}

func TestResolveMediaNotConnected(t *testing.T) {
	s := localShower(t)
	if _, err := s.ResolveMedia(context.Background(), "mini", askedPaths("/a.png")); !errors.Is(err, agentapi.ErrNotConnected) {
		t.Fatalf("no engine: %v", err)
	}
}

// answerFS is a server's file system in a map: each path resolves to itself,
// or to where links says. Every call takes delay, and most is the most calls
// that ran at once.
type answerFS struct {
	documents.FS
	files  fstest.MapFS // by path without the leading slash
	links  map[string]string
	err    error // what every call gives, when set
	realAt error // what RealPath gives, when set
	openAt error // what OpenAt gives, when set
	onOpen func()
	delay  time.Duration

	mu            sync.Mutex
	running, most int
}

func (f *answerFS) call(ctx context.Context) error {
	f.mu.Lock()
	f.running++
	f.most = max(f.most, f.running)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running--
		f.mu.Unlock()
	}()
	select {
	case <-time.After(f.delay):
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *answerFS) RealPath(ctx context.Context, p string) (string, error) {
	if err := f.call(ctx); err != nil {
		return "", err
	}
	if f.realAt != nil {
		return "", f.realAt
	}
	if to, ok := f.links[p]; ok {
		p = to
	}
	if _, err := f.files.Stat(strings.TrimPrefix(p, "/")); err != nil {
		return "", err
	}
	return p, nil
}

func (f *answerFS) Stat(ctx context.Context, p string) (fs.FileInfo, error) {
	if err := f.call(ctx); err != nil {
		return nil, err
	}
	return f.files.Stat(strings.TrimPrefix(p, "/"))
}

func (f *answerFS) OpenAt(ctx context.Context, _ string) (documents.File, error) {
	if err := f.call(ctx); err != nil {
		return nil, err
	}
	if f.onOpen != nil {
		f.onOpen()
	}
	return closedFile{}, f.openAt
}

// closedFile is an open file that is only ever closed.
type closedFile struct{ documents.File }

func (closedFile) Close() error { return nil }

// onServer has every server of s read through fsys.
func onServer(t *testing.T, s *shower, fsys documents.FS) {
	t.Helper()
	s.pool.Close()
	s.pool = documents.NewPool(func(context.Context, string) (documents.FS, io.Closer, error) {
		return fsys, &closer{}, nil
	}, 0)
	t.Cleanup(func() { s.pool.Close() })
}

func TestResolveMediaOnAServer(t *testing.T) {
	s := localShower(t)
	onServer(t, s, &answerFS{
		files: fstest.MapFS{"C:/Shots/a.png": {}, "srv/x/real.webm": {}, `srv/x/b\c.png`: {}, "srv/x/pipe.mp3": {Mode: fs.ModeNamedPipe}},
		links: map[string]string{"/srv/x/link.png": "/srv/x/real.webm", "/srv/x/plain.png": `/srv/x/b\c.png`},
	})
	got, err := s.ResolveMedia(context.Background(), "mini", askedPaths("/C:/Shots/a.png", "/srv/x/link.png"))
	want := []documents.MediaFile{
		{Name: "a.png", Kind: documents.KindImage, Path: "/C:/Shots/a.png"},
		{Name: "real.webm", Kind: documents.KindVideo, Path: "/srv/x/real.webm"},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("resolved %+v, %v, want %+v", got, err, want)
	}
	_, err = s.ResolveMedia(context.Background(), "mini", askedPaths(`/srv/x/b\c.png`, "/srv/x/plain.png", "/srv/x/pipe.mp3"))
	bad := mediaProblems(t, err)
	if len(bad) != 3 || !strings.Contains(bad[0].Why, "backslash") || !strings.Contains(bad[1].Why, "backslash") ||
		bad[2].Why != "pipe.mp3 isn't a regular file, so Nearhost can't show it." {
		t.Fatalf("problems %+v", bad)
	}
}

// Files on a slow server are found at once, but never more than
// mediaLookups at a time, and stay in the request's order.
func TestResolveMediaAtOnce(t *testing.T) {
	s := localShower(t)
	slow := &answerFS{files: fstest.MapFS{}, delay: 50 * time.Millisecond}
	var paths []string
	for i := range 50 {
		p := fmt.Sprintf("/srv/%02d.png", i)
		slow.files[p[1:]] = &fstest.MapFile{}
		paths = append(paths, p)
	}
	onServer(t, s, slow)
	started := time.Now()
	got, err := s.ResolveMedia(context.Background(), "mini", askedPaths(paths...))
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("took %v, want 2s at most", took)
	} else {
		t.Logf("took %v", took)
	}
	if slow.most > mediaLookups {
		t.Errorf("%d calls at once, want %d at most", slow.most, mediaLookups)
	}
	for i, f := range got {
		if f.Path != paths[i] {
			t.Fatalf("file %d is %s, want %s", i, f.Path, paths[i])
		}
	}
}

// A server that fails, or a request that ends, is the error of the request,
// and no file's problem.
func TestResolveMediaFailsWhole(t *testing.T) {
	var bad *agentapi.MediaProblems
	paths := []string{"/srv/a.png", "/srv/b.png"}

	s := localShower(t)
	broken := errors.New("the ssh session died")
	onServer(t, s, &answerFS{err: broken})
	if _, err := s.ResolveMedia(context.Background(), "mini", askedPaths(paths...)); !errors.Is(err, broken) || errors.As(err, &bad) {
		t.Errorf("a broken session: %v", err)
	}
	onServer(t, s, &answerFS{err: fmt.Errorf("%w: mini", documents.ErrNotConnected)})
	if _, err := s.ResolveMedia(context.Background(), "mini", askedPaths(paths...)); !errors.Is(err, agentapi.ErrNotConnected) || errors.As(err, &bad) {
		t.Errorf("a server that went away: %v", err)
	}
	onServer(t, s, &answerFS{delay: time.Minute})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := s.ResolveMedia(ctx, "mini", askedPaths(paths...)); !errors.Is(err, context.DeadlineExceeded) || errors.As(err, &bad) {
		t.Errorf("a request that ended: %v", err)
	}
}

// A file on this machine that the served address would answer as missing, by
// the handler's own check, is refused when it is asked for.
func TestResolveMediaRefusesWhatTheHandlerWould(t *testing.T) {
	const p = "/C:/j/a.png"
	gone := &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	const junction, isntThere = "a.png is reached through a junction or a mounted folder, which Nearhost can't serve from. Give the path it leads to.", "a.png isn't there."
	there, none := fstest.MapFS{"C:/j/a.png": {}}, fstest.MapFS{}
	deleted := &answerFS{files: fstest.MapFS{"C:/j/a.png": {}}, openAt: gone}
	deleted.onOpen = func() { delete(deleted.files, "C:/j/a.png") }
	for _, tc := range []struct {
		name  string
		fsys  *answerFS
		local bool
		want  agentapi.MediaProblem
	}{
		// filepath.EvalSymlinks stops with a bare ENOTDIR at a junction or a
		// volume mounted in a folder, which os.Stat follows.
		{"a junction", &answerFS{files: there, realAt: syscall.ENOTDIR}, true, agentapi.MediaProblem{Path: p, Code: report.AgentNotMedia, Why: junction}},
		{"a path through a file", &answerFS{files: none, realAt: syscall.ENOTDIR}, true, agentapi.MediaProblem{Path: p, Code: report.AgentMediaNotThere, Why: isntThere}},
		{"opened as another path", &answerFS{files: there, openAt: gone}, true, agentapi.MediaProblem{Path: p, Code: report.AgentNotMedia, Why: junction}},
		{"deleted before it is opened", deleted, true, agentapi.MediaProblem{Path: p, Code: report.AgentMediaNotThere, Why: isntThere}},
		{"on a server, not the file at its path", &answerFS{files: there, openAt: gone}, false, agentapi.MediaProblem{Path: p, Code: report.AgentNotMedia, Why: "Nearhost couldn't read a.png."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := findMedia(context.Background(), tc.fsys, tc.local, askedPaths(p))
			if bad := mediaProblems(t, err); len(bad) != 1 || bad[0] != tc.want {
				t.Fatalf("problems %+v, want %+v", bad, tc.want)
			}
		})
	}
}

// A file on a server that is still being written can be read, so it is no
// problem of the request.
func TestResolveMediaStillBeingWritten(t *testing.T) {
	fsys := &answerFS{files: fstest.MapFS{"a.mp4": {}}, openAt: &fs.PathError{Op: "open", Path: "/a.mp4", Err: documents.ErrChanging}}
	if files, err := findMedia(context.Background(), fsys, false, askedPaths("/a.mp4")); err != nil || len(files) != 1 {
		t.Fatalf("%v, %v", files, err)
	}
}

// mediaCollection is a collection of the files at paths on server.
func mediaCollection(server, requester, title string, paths ...string) documents.Collection {
	c := documents.Collection{Server: server, Requester: requester, Title: title}
	for _, p := range paths {
		c.Files = append(c.Files, documents.MediaFile{Name: path.Base(p), Kind: documents.KindImage, Path: p})
	}
	return c
}

func TestShowMediaOpensThePageOnce(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		name    string
		network *config.Network
		opens   bool
	}{
		{"opens links", nil, true},
		{"networked", &config.Network{Domain: "lab.example.dev"}, false},
		{"networked, open_locally", &config.Network{Domain: "lab.example.dev", OpenLocally: &yes}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := localShower(t)
			var opened []string
			s.open = func(url string) error {
				opened = append(opened, url)
				return nil
			}
			c := mediaCollection("mini", "claude-code", "Heroes", "/a.png", "/b.png")
			if _, _, _, err := s.ShowMedia(context.Background(), c); !errors.Is(err, agentapi.ErrNoPage) || len(s.media.List("")) != 0 {
				t.Fatalf("with no engine: %v", err)
			}
			e := engine.New(&config.Config{Servers: mini, Network: tc.network}, engine.Options{HTTPSPort: 8443, WebPort: 6327})
			s.eng.Store(e)
			base, err := e.PageURL()
			if err != nil {
				t.Fatal(err)
			}
			id, url, didOpen, err := s.ShowMedia(context.Background(), c)
			if err != nil || url != base+"/d/"+id+"/" || didOpen != tc.opens {
				t.Fatalf("ShowMedia = %q, %q, %v, %v", id, url, didOpen, err)
			}
			if want := map[bool][]string{true: {url}, false: nil}[tc.opens]; !slices.Equal(opened, want) {
				t.Errorf("opened %v, want %v", opened, want)
			}
			if !s.ServingMedia(id) || s.ServingMedia("other") {
				t.Error("ServingMedia is wrong")
			}
			if got, ok := s.ServedMedia("mini", "claude-code", []string{"/b.png", "/a.png"}); !ok || got != id {
				t.Errorf("ServedMedia = %q, %v", got, ok)
			}
			if _, ok := s.ServedMedia("mini", "claude-code", []string{"/a.png"}); ok {
				t.Error("part of a collection counts as served")
			}
		})
	}
}

func TestAnUnknownToolsMediaIsNeverServedAlready(t *testing.T) {
	s := localShower(t)
	s.media.Add(mediaCollection("mini", documents.RequesterUnknown, "", "/a.png"))
	if id, ok := s.ServedMedia("mini", documents.RequesterUnknown, []string{"/a.png"}); ok {
		t.Errorf("ServedMedia = %q", id)
	}
}

func TestOpenMedia(t *testing.T) {
	s := localShower(t)
	s.eng.Store(engine.New(&config.Config{}, engine.Options{HTTPSPort: 8443, WebPort: 6327}))
	var opened []string
	s.open = func(url string) error {
		opened = append(opened, url)
		return nil
	}
	c := s.media.Add(mediaCollection("mini", "claude-code", "", "/a.png"))
	if err := s.openCollection(c.ID); err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://nearhost.localhost:6327/d/" + c.ID + "/"}; !slices.Equal(opened, want) {
		t.Errorf("opened %v, want %v", opened, want)
	}
	s.media.Remove(c.ID)
	if err := s.openCollection(c.ID); err == nil || err.Error() != "those files aren't served any more" {
		t.Errorf("a removed collection: %v", err)
	}

	n, nothing := networkedShower(t)
	c = n.media.Add(mediaCollection("mini", "claude-code", "", "/a.png"))
	var m *report.Message
	if err := n.openCollection(c.ID); !errors.As(err, &m) || m.Code != report.DocumentsOpenInApp || len(*nothing) != 0 {
		t.Errorf("on a core that opens nothing: %v, opened %v", err, *nothing)
	}
}

// mediaAgents is a run of the agents with grants and a page, reviewed by a
// queue that streams to the returned hub, and with nothing opened.
func mediaAgents(t *testing.T, cfg *config.Config) (*agents, *coreOps, *control.Hub) {
	t.Helper()
	home := agentHome(t)
	opts := engine.Options{RunDir: filepath.Join(home, "run"), HTTPSPort: 8443, WebPort: 6327}
	a, note := serveAgents(withGrants(fakeAgents(home), home), &opts, nil, "", 8443, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	t.Cleanup(a.close)
	eng := engine.New(cfg, opts)
	a.attach(eng)
	a.docs.open = func(string) error { return nil }
	hub := control.NewHub()
	a.follow(hub)
	queue := newApprovals(hub, time.Now)
	t.Cleanup(queue.close)
	a.review(queue)
	return a, &coreOps{eng: eng, agents: a, approvals: queue}, hub
}

// postMedia asks the agent API on sock to show the files at paths as
// requester, with token when it is not empty.
func postMedia(t *testing.T, sock, requester, token, title string, paths ...string) (int, map[string]any) {
	t.Helper()
	files := []map[string]string{}
	for _, p := range paths {
		files = append(files, map[string]string{"path": p})
	}
	req := map[string]any{"files": files, "title": title, "requester": requester, "session": "s1"}
	if token != "" {
		req["token"] = token
	}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	return postJSON(t, sock, "/v1/media", string(body))
}

// alwaysAllowed asks to show p, answers Always allow, and returns the token
// the agent is given and the collection.
func alwaysAllowed(t *testing.T, a *agents, o *coreOps, p string) (token, collection string) {
	t.Helper()
	status, out := postMedia(t, a.sock, "claude-code", "", "", p)
	id, _ := out["id"].(string)
	if status != 202 || id == "" {
		t.Fatalf("ask: %d %v", status, out)
	}
	collection, err := o.AnswerMedia(context.Background(), id, "always")
	if err != nil {
		t.Fatal(err)
	}
	out = getJSON(t, a.sock, "/v1/media/"+id)
	token, _ = out["token"].(string)
	if token == "" || out["state"] != "open" {
		t.Fatalf("after Always allow: %v", out)
	}
	return token, collection
}

func TestMediaIsACapability(t *testing.T) {
	a, _, _ := mediaAgents(t, &config.Config{})
	if out := getJSON(t, a.sock, "/v1"); !slices.Contains(out["capabilities"].([]any), any("media")) {
		t.Fatalf("GET /v1: %v", out)
	}
}

// Always allow for media covers any media of that agent on that machine, and
// no document; one for documents covers no media. Each is listed and revoked
// alone.
func TestMediaAndDocumentGrantsStayApart(t *testing.T) {
	a, o, _ := mediaAgents(t, &config.Config{})
	repo, other := gitRepo(t), realDir(t, t.TempDir())
	doc := filepath.Join(repo, "docs", "p.md")
	one, two := filepath.Join(repo, "a.png"), filepath.Join(other, "b.mp4")
	writeFile(t, one, "x")
	writeFile(t, two, "x")
	media, _ := alwaysAllowed(t, a, o, one)

	if status, out := postMedia(t, a.sock, "claude-code", media, "", two); status != 201 {
		t.Fatalf("other media with the media token: %d %v", status, out)
	}
	if status, out := postDoc(t, a.sock, doc, repo, media); status != 401 {
		t.Errorf("a document with the media token: %d %v", status, out)
	}
	if status, out := postMedia(t, a.sock, "codex", media, "", two); status != 401 {
		t.Errorf("another agent with the token: %d %v", status, out)
	}
	docs, err := a.grants.Allow(config.LocalServer, "claude-code", grants.KindDocuments, filepath.ToSlash(realDir(t, repo)))
	if err != nil {
		t.Fatal(err)
	}
	if status, out := postMedia(t, a.sock, "claude-code", docs, "", one); status != 401 {
		t.Errorf("media with the documents token: %d %v", status, out)
	}

	kinds := func() (kinds []string) {
		for _, g := range o.State().Grants {
			kinds = append(kinds, g.Kind)
		}
		return kinds
	}
	if got := kinds(); !slices.Equal(got, []string{grants.KindDocuments, grants.KindMedia}) {
		t.Fatalf("grants %v", got)
	}
	if err := o.RevokeGrant(config.LocalServer, "claude-code", grants.KindMedia); err != nil {
		t.Fatal(err)
	}
	if got := kinds(); !slices.Equal(got, []string{grants.KindDocuments}) {
		t.Fatalf("after revoking media: %v", got)
	}
	if status, out := postMedia(t, a.sock, "claude-code", media, "", two); status != 401 {
		t.Errorf("a revoked media token: %d %v", status, out)
	}
	if status, out := postDoc(t, a.sock, doc, repo, docs); status != 201 {
		t.Errorf("the documents token after revoking media: %d %v", status, out)
	}
}

// A core with a network gives an agent the network address of what it asks
// and of what is shown.
func TestMediaNetworkAddresses(t *testing.T) {
	httpsPort, httpPort := testutil.ProxyPorts(t)
	web := testutil.ProxyPort(t)
	home := agentHome(t)
	opts := engine.Options{
		RunDir: testutil.TempDir(t, "nh-run-"), StorageRoot: testutil.TempDir(t, "nh-caddy-"),
		HTTPSPort: httpsPort, HTTPPort: httpPort, WebPort: web,
		EnsureHosts: func(context.Context, []string) error { return nil },
	}
	a, note := serveAgents(withGrants(fakeAgents(home), home), &opts, nil, "", httpsPort, agentEnv{})
	if a == nil {
		t.Fatal(note)
	}
	defer a.close()
	a.docs.open = func(url string) error {
		t.Errorf("opened %s", url)
		return nil
	}
	eng := engine.New(&config.Config{Network: &config.Network{Domain: "lab.example.dev", Certificates: "ca"}}, opts)
	if err := eng.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer eng.Shutdown(context.Background())
	a.attach(eng)
	queue := newApprovals(control.NewHub(), time.Now)
	defer queue.close()
	a.review(queue)
	base := fmt.Sprintf("https://nearhost.lab.example.dev:%d", web)

	p := filepath.Join(realDir(t, t.TempDir()), "a.png")
	writeFile(t, p, "x")
	status, out := postMedia(t, a.sock, "claude-code", "", "", p)
	id, _ := out["id"].(string)
	if status != 202 || out["approve_url"] != base+"/approve/"+id {
		t.Fatalf("ask: %d %v", status, out)
	}
	served, err := a.answerMedia(context.Background(), id, tui.AnswerYes)
	if err != nil {
		t.Fatal(err)
	}
	out = getJSON(t, a.sock, "/v1/media/"+id)
	if want := base + "/d/" + served + "/"; out["url"] != want || out["opened"] != false {
		t.Fatalf("shown: %v, want %s", out, want)
	}
}

func TestMediaState(t *testing.T) {
	a, o, _ := mediaAgents(t, &config.Config{})
	fsys := &answerFS{err: errors.New("the state read a server")}
	onServer(t, a.docs, fsys)
	data, err := json.Marshal(o.State())
	if err != nil || !strings.Contains(string(data), `"media":[]`) {
		t.Fatalf("with none: %s, %v", data, err)
	}
	now := time.Now()
	a.docs.media = documents.NewCollections(func() time.Time {
		now = now.Add(time.Second)
		return now
	})
	first := a.docs.media.Add(mediaCollection("mini", "claude-code", "One", "/1.png"))
	second := a.docs.media.Add(mediaCollection(config.LocalServer, "codex", "Two", "/2.png"))
	ids := func() (ids []string) {
		for _, c := range o.State().Media {
			ids = append(ids, c.ID)
		}
		return ids
	}
	if got := ids(); !slices.Equal(got, []string{second.ID, first.ID}) {
		t.Fatalf("media %v, want the newest first", got)
	}
	a.docs.media.Add(mediaCollection("mini", "claude-code", "One again", "/1.png"))
	if got := ids(); !slices.Equal(got, []string{first.ID, second.ID}) {
		t.Fatalf("media %v after a repeat, want it first", got)
	}
	if fsys.most != 0 {
		t.Error("the state read a server's files")
	}
}

// publishedTo counts the envelopes published to hub from now on.
func publishedTo(t *testing.T, hub *control.Hub) func() int {
	t.Helper()
	from := hub.Seq()
	return func() int { return int(hub.Seq() - from) }
}

// Removing a collection stops serving it and tells the clients, once.
func TestRemoveMedia(t *testing.T) {
	a, o, hub := mediaAgents(t, &config.Config{})
	c := a.docs.media.Add(mediaCollection("mini", "claude-code", "", "/a.png"))
	published := publishedTo(t, hub)
	if err := o.RemoveMedia("unknown"); err != nil || published() != 0 {
		t.Fatalf("an unknown one: %v, %d published", err, published())
	}
	if err := o.RemoveMedia(c.ID); err != nil {
		t.Fatal(err)
	}
	if a.docs.ServingMedia(c.ID) || published() != 1 {
		t.Fatalf("still served, or %d published, want 1", published())
	}
	if err := o.RemoveMedia(c.ID); err != nil || published() != 1 {
		t.Fatalf("again: %v, %d published", err, published())
	}
	tr := a.docs.table.Add("mini", "/code", "claude-code", "a.md")
	if err := o.RemoveDocuments(tr.ID); err != nil || published() != 1 {
		t.Fatalf("a document: %v, %d published", err, published())
	}

	var none *agents
	if none.media("") != nil || none.openMedia("x") == nil || none.removeMedia("x") == nil {
		t.Error("media without agents")
	}
	if _, err := none.answerMedia(context.Background(), "x", tui.AnswerYes); err == nil {
		t.Error("answered without agents")
	}
}

// An agent that writes its files again and shows them within the reopen
// window has the clients fetch a collection that says it was opened anew, with
// no second tab. However often it does, they are told once a second at most.
func TestMediaShownAgainTellsTheClients(t *testing.T) {
	a, o, hub := mediaAgents(t, &config.Config{})
	var passed atomic.Int64 // on the table's clock
	start := time.Now()
	a.docs.media = documents.NewCollections(func() time.Time { return start.Add(time.Duration(passed.Load())) })
	opened := 0
	a.docs.open = func(string) error { opened++; return nil }
	p := filepath.Join(realDir(t, t.TempDir()), "a.png")
	writeFile(t, p, "png")
	token, id := alwaysAllowed(t, a, o, p)
	show := func() map[string]any {
		t.Helper()
		status, out := postMedia(t, a.sock, "claude-code", token, "", p)
		if status != 201 {
			t.Fatalf("shown with the grant: %d %v", status, out)
		}
		return out
	}
	first := show() // one opened by a Yes answers no repeat
	before, _ := a.docs.media.Get(id)
	tabs, published := opened, publishedTo(t, hub)
	for i, want := range []int{0, 1, 2} {
		for range 5 {
			if again := show(); again["url"] != first["url"] {
				t.Fatalf("again: %v, first %v", again, first)
			}
		}
		after, ok := a.docs.media.Get(id)
		if !ok || !after.Opened.Equal(before.Opened.Add(time.Duration(want)*time.Second)) || published() != want || opened != tabs {
			t.Fatalf("second %d: opened %v, first %v; %d published, want %d; %d tabs, want %d", i, after.Opened, before.Opened, published(), want, opened, tabs)
		}
		passed.Add(int64(time.Second))
	}

	if err := o.RemoveMedia(id); err != nil {
		t.Fatal(err)
	}
	if n := published(); a.docs.ReshowMedia(id) || published() != n || len(a.media("")) != 0 {
		t.Fatal("a removed collection was shown again")
	}
}

// The collections of a server that leaves the config go with it, and the
// client its files were read through; those of others stay.
func TestPruneRemovesMedia(t *testing.T) {
	a, _, hub := mediaAgents(t, &config.Config{})
	dropped := fakePool(t, a.docs)
	if _, err := a.docs.pool.Open(context.Background(), "mini"); err != nil {
		t.Fatal(err)
	}
	gone := a.docs.media.Add(mediaCollection("mini", "claude-code", "", "/a.png"))
	kept := a.docs.media.Add(mediaCollection("apollo", "claude-code", "", "/a.png"))
	local := a.docs.media.Add(mediaCollection(config.LocalServer, "claude-code", "", "/a.png"))
	published := publishedTo(t, hub)

	a.serverGone("other") // a disconnect ends no collection
	a.prune("", &config.Config{Servers: []config.Server{{Name: "apollo"}, {Name: "mini"}}})
	if len(a.media("")) != 3 || published() != 0 || dropped.n.Load() != 0 {
		t.Fatalf("media %+v, %d published, %d clients dropped", a.media(""), published(), dropped.n.Load())
	}
	// Renamed: mini is studio now.
	a.prune("", &config.Config{Servers: []config.Server{{Name: "apollo"}, {Name: "studio"}}})
	if a.docs.ServingMedia(gone.ID) || !a.docs.ServingMedia(kept.ID) || !a.docs.ServingMedia(local.ID) {
		t.Errorf("media left: %+v", a.media(""))
	}
	if dropped.n.Load() != 1 || published() != 1 {
		t.Errorf("%d clients dropped, %d published, want 1 of each", dropped.n.Load(), published())
	}
}

// A server removed while its request waits shows nothing when the user then
// allows it, and Always allow saves no grant for it.
func TestMediaOfARemovedServerIsntShown(t *testing.T) {
	for _, answer := range []string{"yes", "always"} {
		t.Run(answer, func(t *testing.T) {
			a, o, _ := mediaAgents(t, &config.Config{Servers: mini})
			var opened []string
			a.docs.open = func(url string) error {
				opened = append(opened, url)
				return nil
			}
			c := mediaCollection("mini", "claude-code", "Heroes", "/a.png")
			if _, _, _, err := a.docs.ShowMedia(context.Background(), c); err != nil {
				t.Fatalf("while it is there: %v", err)
			}
			opened = nil

			onServer(t, a.docs, &answerFS{files: fstest.MapFS{"b.png": {}}})
			mini, ok := a.forward("mini")
			if !ok {
				t.Fatal("no forward for mini")
			}
			status, out := postAgentJSON(t, mini, "/v1/media", `{"files": [{"path": "/b.png"}], "requester": "claude-code", "session": "s1"}`)
			id, _ := out["id"].(string)
			if status != 202 || id == "" {
				t.Fatalf("ask: %d %v", status, out)
			}
			gone := &config.Config{}
			if err := o.eng.Apply(context.Background(), gone); err != nil {
				t.Fatal(err)
			}
			a.prune("", gone)
			collection, err := o.AnswerMedia(context.Background(), id, answer)
			if err == nil || collection != "" || !strings.Contains(err.Error(), "mini was removed from Nearhost") {
				t.Fatalf("answered %q, %v", collection, err)
			}
			if len(a.media("")) != 0 || len(opened) != 0 {
				t.Errorf("serving %+v, opened %v", a.media(""), opened)
			}
			if st := o.State(); len(st.Grants) != 0 || len(st.Approvals) != 0 {
				t.Errorf("grants %+v, approvals %+v", st.Grants, st.Approvals)
			}
		})
	}
}

func TestDisconnectKeepsTheMedia(t *testing.T) {
	a, _, _ := mediaAgents(t, &config.Config{Servers: mini})
	c := a.docs.media.Add(mediaCollection("mini", "claude-code", "", "/a.png"))
	a.serverGone("mini")
	if !a.docs.ServingMedia(c.ID) {
		t.Fatal("a disconnect stopped serving the collection")
	}
}

// The whole way through a core: an agent asks to show a picture and a video,
// the app answers, the agent's link leads to the app, a player gets the part
// of the video it asks for, and nothing is served once the app removes it.
func TestAnAgentShowsMedia(t *testing.T) {
	engines := make(chan *engine.Engine, 1)
	opened := make(chan string, 2)
	u, sock := agentUp(t, func(u *upRun) {
		u.adjust = func(b *upBackend) {
			giveEngine(engines)(b)
			b.agents.open = func(url string) error {
				opened <- url
				return nil
			}
		}
	})
	eng := <-engines
	base, err := eng.PageURL()
	if err != nil {
		t.Fatal(err)
	}
	dir := realDir(t, t.TempDir())
	pic, clip := filepath.Join(dir, "hero linen.png"), filepath.Join(dir, "clip.mp4")
	writeFile(t, pic, "a picture")
	writeFile(t, clip, "0123456789")
	writeFile(t, filepath.Join(dir, "other.png"), "not listed")
	status, out := postMedia(t, sock, "claude-code", "", "Heroes", pic, clip)
	id, _ := out["id"].(string)
	if status != 202 || id == "" {
		t.Fatalf("ask: %d %v", status, out)
	}

	c := pageBrowser(t, eng.WebPort())
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// get asks the page for path, for the bytes in ranges when it is set.
	get := func(path, ranges string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ranges != "" {
			req.Header.Set("Range", ranges)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(data)
	}
	keyed, err := proxy.PageKeyURL(base)
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitUntil(t, 10*time.Second, func() bool {
		resp, err := c.Get(keyed)
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode < 400
	}, "the page to take its key")
	var session proxy.Session
	if _, body := get("/api/v1/session", ""); json.Unmarshal([]byte(body), &session) != nil || session.CSRF == "" {
		t.Fatalf("the session has no token: %s", body)
	}
	post := func(path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", base)
		req.Header.Set("X-Nearhost-CSRF", session.CSRF)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(data)
	}

	status, body := post("/api/v1/media/requests/"+id+"/answer", `{"answer":"yes"}`)
	var answered struct{ Collection string }
	if err := json.Unmarshal([]byte(body), &answered); status != 200 || err != nil || answered.Collection == "" {
		t.Fatalf("the answer: %d %s", status, body)
	}
	link := "/d/" + answered.Collection + "/"
	out = getJSON(t, sock, "/v1/media/"+id+"?wait=1")
	if out["state"] != "open" || out["url"] != base+link || out["opened"] != true {
		t.Fatalf("the agent was told %v", out)
	}
	select {
	case got := <-opened:
		if got != base+link || len(opened) != 0 {
			t.Errorf("opened %s and %d more, want %s once", got, len(opened), base+link)
		}
	case <-time.After(5 * time.Second):
		t.Error("the collection was not opened")
	}
	_, body = get("/api/v1/state", "")
	var st control.State
	if err := json.Unmarshal([]byte(body), &st); err != nil || len(st.Media) != 1 || st.Media[0].ID != answered.Collection || len(st.Approvals) != 0 {
		t.Fatalf("state media %+v, %v", st.Media, err)
	}

	if resp, _ := get(link, ""); resp.StatusCode != 302 || resp.Header.Get("Location") != "/files/m/"+answered.Collection {
		t.Errorf("the link: %d to %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if resp, body := get(link+"1/hero%20linen.png", ""); resp.StatusCode != 200 || body != "a picture" {
		t.Errorf("the picture: %d %q", resp.StatusCode, body)
	}
	if resp, body := get(link+"2/clip.mp4", "bytes=2-4"); resp.StatusCode != 206 || body != "234" ||
		resp.Header.Get("Content-Range") != "bytes 2-4/10" || resp.Header.Get("Content-Type") != "video/mp4" {
		t.Errorf("part of the video: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp, _ := get(link+"3/other.png", ""); resp.StatusCode != 404 {
		t.Errorf("a file that wasn't listed: %d", resp.StatusCode)
	}

	if status, body := post("/api/v1/media/"+answered.Collection+"/remove", ""); status != 204 {
		t.Fatalf("remove: %d %s", status, body)
	}
	if resp, _ := get(link+"1/hero%20linen.png", ""); resp.StatusCode != 404 {
		t.Errorf("after the removal: %d", resp.StatusCode)
	}
	if err := u.stop(); err != nil {
		t.Fatalf("up returned %v; output:\n%s", err, u.out.String())
	}
}
