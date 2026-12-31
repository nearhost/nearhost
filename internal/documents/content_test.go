package documents

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clip is the 1,000 bytes of clip.mp4, and clipTime its modification time: a
// whole second, which SFTP keeps.
var (
	clip     = strings.Repeat("0123456789", 100)
	clipTime = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
)

// overBoth runs test against a tree with clip.mp4 in it, served once through
// LocalFS and once through SFTPFS.
func overBoth(t *testing.T, test func(t *testing.T, f *fixture)) {
	for _, over := range []string{"local", "sftp"} {
		t.Run(over, func(t *testing.T) {
			f := newFixture(t)
			f.writeAt(t, "clip.mp4", clip, clipTime)
			if over == "sftp" {
				fsys := volumeFS{SFTPFS(inProcessSFTP(t, f.dir))}
				f.h = NewHandler(f.table, f.media, func(context.Context, string) (FS, error) { return fsys, nil })
			}
			test(t, f)
		})
	}
}

// writeAt is write, with the file's modification time set to at.
func (f *fixture) writeAt(t *testing.T, rel, body string, at time.Time) {
	t.Helper()
	f.write(t, rel, body)
	if err := os.Chtimes(filepath.Join(f.root, filepath.FromSlash(rel)), at, at); err != nil {
		t.Fatal(err)
	}
}

// ask is do with the request headers in header, given as name and value
// pairs.
func (f *fixture) ask(t *testing.T, method, rawPath string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	return f.askWith(t, context.Background(), method, rawPath, header...)
}

// askWith is ask with ctx as the request's context, such as one that carries
// a theme.
func (f *fixture) askWith(t *testing.T, ctx context.Context, method, rawPath string, header ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/d/"+f.tree.ID+"/"+rawPath, nil).WithContext(ctx)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func TestByteRanges(t *testing.T) {
	overBoth(t, func(t *testing.T, f *fixture) {
		for _, c := range []struct {
			asked        string
			status       int
			contentRange string
			body         string
		}{
			{"bytes=0-1", http.StatusPartialContent, "bytes 0-1/1000", "01"},
			{"bytes=-10", http.StatusPartialContent, "bytes 990-999/1000", "0123456789"},
			{"bytes=990-", http.StatusPartialContent, "bytes 990-999/1000", "0123456789"},
			{"bytes=1000-", http.StatusRequestedRangeNotSatisfiable, "bytes */1000", ""},
		} {
			rec := f.ask(t, "GET", "clip.mp4", "Range", c.asked)
			if rec.Code != c.status || rec.Header().Get("Content-Range") != c.contentRange {
				t.Errorf("%s: %d, Content-Range %q; want %d, %q", c.asked, rec.Code, rec.Header().Get("Content-Range"), c.status, c.contentRange)
			}
			if c.status != http.StatusPartialContent {
				continue
			}
			if rec.Body.String() != c.body {
				t.Errorf("%s: body %q, want %q", c.asked, rec.Body.String(), c.body)
			}
			if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
				t.Errorf("%s: Accept-Ranges = %q", c.asked, got)
			}
			if got := rec.Header().Get("Content-Type"); got != "video/mp4" {
				t.Errorf("%s: Content-Type = %q", c.asked, got)
			}
		}
	})
}

func TestHeadOfAStreamedFile(t *testing.T) {
	overBoth(t, func(t *testing.T, f *fixture) {
		rec := f.ask(t, "HEAD", "clip.mp4")
		if rec.Code != 200 || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "1000" {
			t.Errorf("HEAD: %d, %d bytes, Content-Length %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length"))
		}
	})
}

func TestIfNoneMatch(t *testing.T) {
	overBoth(t, func(t *testing.T, f *fixture) {
		tag := f.ask(t, "GET", "clip.mp4").Header().Get("ETag")
		if want := fmt.Sprintf(`"%x-3e8"`, clipTime.UnixNano()); tag != want {
			t.Fatalf("ETag = %q, want %q", tag, want)
		}
		rec := f.ask(t, "GET", "clip.mp4", "If-None-Match", tag)
		if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
			t.Errorf("If-None-Match: %d, %d bytes; want 304", rec.Code, rec.Body.Len())
		}
	})
}

// A player that resumes with a range of a file that has since been rewritten
// must get the whole new file, not a piece of it to splice onto the old.
func TestRangeAfterARewrite(t *testing.T) {
	overBoth(t, func(t *testing.T, f *fixture) {
		tag := f.ask(t, "GET", "clip.mp4").Header().Get("ETag")
		rec := f.ask(t, "GET", "clip.mp4", "Range", "bytes=500-", "If-Range", tag)
		if rec.Code != http.StatusPartialContent || rec.Body.String() != clip[500:] {
			t.Errorf("before the rewrite: %d, %d bytes; want 206 and 500", rec.Code, rec.Body.Len())
		}
		other := strings.Repeat("abcdefghij", 100)
		f.writeAt(t, "clip.mp4", other, clipTime.Add(time.Minute))
		rec = f.ask(t, "GET", "clip.mp4", "Range", "bytes=500-", "If-Range", tag)
		if rec.Code != 200 || rec.Body.String() != other {
			t.Errorf("after the rewrite: %d, %d bytes; want 200 and the whole new file", rec.Code, rec.Body.Len())
		}
	})
}

// A page Nearhost changes on the way out has no byte ranges of its own.
func TestRenderedDocumentsIgnoreRanges(t *testing.T) {
	overBoth(t, func(t *testing.T, f *fixture) {
		f.write(t, "plan.md", "# Plan\n")
		f.write(t, "page.html", "<!doctype html><title>x</title><p>hi</p>")
		themed := WithTheme(context.Background(), Theme{Name: "paper", CSS: []byte(themeCSS)})
		for p, ctx := range map[string]context.Context{"plan.md": context.Background(), "page.html?theme=paper": themed} {
			whole, ranged := f.askWith(t, ctx, "GET", p), f.askWith(t, ctx, "GET", p, "Range", "bytes=0-1")
			if ranged.Code != 200 || ranged.Body.String() != whole.Body.String() {
				t.Errorf("%s with a Range: %d %q, want 200 %q", p, ranged.Code, ranged.Body.String(), whole.Body.String())
			}
			for _, rec := range []*httptest.ResponseRecorder{whole, ranged} {
				if got := rec.Header().Get("ETag"); got != "" {
					t.Errorf("%s: ETag = %q, want none", p, got)
				}
			}
		}
	})
}

// Files sent as they are have ranges whatever their type, and keep their
// policy.
func TestRangesOfTextFiles(t *testing.T) {
	overBoth(t, func(t *testing.T, f *fixture) {
		f.write(t, "app.css", "body{}")
		f.write(t, "plan.md", "# Plan\n")
		for p, want := range map[string]struct{ body, ctype string }{
			"app.css":     {"bo", "text/css; charset=utf-8"},
			"plan.md?raw": {"# ", textPlain},
		} {
			rec := f.ask(t, "GET", p, "Range", "bytes=0-1")
			if rec.Code != http.StatusPartialContent || rec.Body.String() != want.body || rec.Header().Get("Content-Type") != want.ctype {
				t.Errorf("%s: %d %q %q, want 206 %q %q", p, rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"), want.body, want.ctype)
			}
			checkHeaders(t, rec, htmlCSP)
		}
	})
}

// A file read in part to choose how to send it is sent from its start.
func TestFilesReadFirstAreSentWhole(t *testing.T) {
	overBoth(t, func(t *testing.T, f *fixture) {
		big := "# Big\n" + strings.Repeat("x", markdownLimit)
		blob := "\x00\x01" + strings.Repeat("y", 1000)
		f.write(t, "huge.md", big)
		f.write(t, "blob.unknownext", blob)
		for p, want := range map[string]string{"huge.md": big, "blob.unknownext": blob} {
			rec := f.ask(t, "GET", p)
			if rec.Code != 200 || rec.Body.String() != want {
				t.Errorf("%s: %d, %d bytes; want 200 and all %d", p, rec.Code, rec.Body.Len(), len(want))
			}
			rec = f.ask(t, "GET", p, "Range", "bytes=0-1")
			if rec.Code != http.StatusPartialContent || rec.Body.String() != want[:2] {
				t.Errorf("%s: range answered %d, %d bytes; want 206 and 2", p, rec.Code, rec.Body.Len())
			}
		}
	})
}
