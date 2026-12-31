package e2e

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nearhost/nearhost/internal/testutil"
)

// The last journey answers an agent that asks to show media. The others go
// through the Windows prompt that asks to approve a change to the hosts file.
// The binary under test is built with the e2e tag, in
// which a stand-in takes the prompt's place and the hosts file is the
// sandbox's own: nothing asks Windows for consent and the machine's hosts
// file is never touched. The elevator around the prompt is the release's
// own, and so is the helper that writes the file, but for what a helper
// checks only when it finds itself elevated, which this build never does.
// The real prompt, and a helper that knows it is administrator, are checked
// by hand.

// shopAsking starts nearhost with the project "shop" and the hosts file
// managed, and waits for the prompt that asks to add its name.
func shopAsking(t *testing.T) (*sandbox, *terminal) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("only Windows asks through its own prompt")
	}
	sb := newSandbox(t, fmt.Sprintf(localShop, t.TempDir(), testutil.Upstream(t, "shop")))
	sb.manageHosts = true
	term := sb.start()
	// Nothing covers the first run's dialog here: the prompt is Windows'.
	skipWelcome(term)
	sb.waitAsked(1)
	if got := sb.hostsFile(); got != untouched {
		t.Fatalf("the hosts file changed before any answer:\n%s", got)
	}
	return sb, term
}

func (s *sandbox) consentPath() string { return filepath.Join(s.dir, "consent") }

// asked is the commands the stand-in for the prompt asked to approve, a
// line each.
func (s *sandbox) asked() string {
	s.t.Helper()
	b, err := os.ReadFile(s.consentPath() + ".asked")
	if err != nil && !os.IsNotExist(err) {
		s.t.Fatal(err)
	}
	return string(b)
}

// waitAsked waits until the prompt has come up n times in all, each for
// the helper that writes the sandbox's hosts file.
func (s *sandbox) waitAsked(n int) {
	s.t.Helper()
	testutil.WaitUntil(s.t, stepWait, func() bool { return strings.Count(s.asked(), "\n") >= n },
		fmt.Sprintf("prompt %d from Windows", n))
	got := s.asked()
	if strings.Count(got, "\n") != n || strings.Count(got, " hosts apply --file "+s.hostsPath()+" --input ") != n {
		s.t.Fatalf("the prompts so far, want %d for the hosts file:\n%s", n, got)
	}
}

// answer answers the prompt that is up, or the next one: "yes" approves,
// and anything else declines.
func (s *sandbox) answer(said string) {
	s.t.Helper()
	// Put in place whole, so the stand-in never reads half an answer.
	tmp := s.consentPath() + ".tmp"
	if err := os.WriteFile(tmp, []byte(said+"\n"), 0o600); err != nil {
		s.t.Fatal(err)
	}
	if err := os.Rename(tmp, s.consentPath()); err != nil {
		s.t.Fatal(err)
	}
}

// Approving the prompt adds the project's name to the hosts file, and the
// project starts.
func TestApprovingTheWindowsPromptAddsTheNameToTheHostsFile(t *testing.T) {
	sb, term := shopAsking(t)
	sb.answer("yes")
	term.waitFor("the project running with its name in the hosts file", "● shop", "hosts ok", "hosts     ● 1 name")
	if got := sb.hostsFile(); !hasShop(got) {
		t.Errorf("the hosts file: %q", got)
	}
	sb.waitAsked(1)
	if body, err := sb.get("shop.test", "/"); err != nil || !strings.HasPrefix(body, "shop:shop.test") {
		t.Errorf("the project answered %q, %v", body, err)
	}
	quit(term)
}

// Declining the prompt leaves the project stopped, saying why, and the
// hosts file as it was.
func TestDecliningTheWindowsPromptLeavesTheHostsFileAlone(t *testing.T) {
	sb, term := shopAsking(t)
	sb.answer("no")
	term.waitFor("the project stopped, with the reason", "○ shop", "hosts are not resolvable", "you declined the Windows prompt", "missing shop.test")
	if got := sb.hostsFile(); got != untouched {
		t.Errorf("the hosts file changed:\n%s", got)
	}
	sb.waitAsked(1)
	quit(term)
}

// A project left stopped by a declined prompt is started again with enter,
// as its page says, and that start asks Windows again: declined once more,
// then approved.
func TestEnterAsksWindowsAgainAfterADeclinedPrompt(t *testing.T) {
	sb, term := shopAsking(t)
	sb.answer("no")
	term.waitFor("the project stopped", "○ shop", "you declined the Windows prompt")

	term.click("○ shop")
	term.waitFor("the project's page, with what to do", "▌  ○ shop", "enter start it again and approve the Windows prompt")
	term.press(keyEnter)
	// The first refusal leaves the screen before the second can be on it.
	term.waitGone("the project to start", "○ shop")
	sb.waitAsked(2)
	sb.answer("no")
	term.waitFor("the project stopped again, with the reason", "○ shop", "you declined the Windows prompt", "enter start")
	if got := sb.hostsFile(); got != untouched {
		t.Errorf("the hosts file changed:\n%s", got)
	}

	term.press(keyEnter)
	term.waitGone("the project to start", "○ shop")
	sb.waitAsked(3)
	sb.answer("yes")
	term.waitFor("the project running", "● shop", "hosts ok")
	if got := sb.hostsFile(); !hasShop(got) {
		t.Errorf("the hosts file: %q", got)
	}
	quit(term)
}

// Quitting while the prompt is up does not wait for an answer: nearhost
// exits, and the hosts file is as it was.
func TestQuittingWhileWindowsAsksLeavesTheHostsFileAlone(t *testing.T) {
	sb, term := shopAsking(t)
	quit(term)
	if got := sb.hostsFile(); got != untouched {
		t.Errorf("the hosts file changed:\n%s", got)
	}
}

// An agent asks to show two images. Yes in the interface's box serves them,
// the files row counts them, and their collection opens from its row and is
// removed there, which ends its addresses.
func TestAgentShowsMedia(t *testing.T) {
	sb := newSandbox(t, fmt.Sprintf(localShop, t.TempDir(), testutil.Upstream(t, "shop")))
	sb.servePage()
	term := sb.start()
	skipWelcome(term)
	term.waitFor("the project running", "● shop")

	art := t.TempDir()
	var files []map[string]string
	for _, name := range []string{"linen.png", "slate.png"} {
		p := filepath.Join(art, name)
		if err := os.WriteFile(p, []byte("\x89PNG\r\n\x1a\n"+name), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, map[string]string{"path": p})
	}
	ag := sb.agent()
	ctx, cancel := context.WithTimeout(context.Background(), coreWait)
	defer cancel()
	status, out, err := ag.call(ctx, http.MethodPost, "/v1/media", map[string]any{
		"title": "Homepage heroes", "files": files, "requester": "claude-code", "session": "e2e",
	})
	id, _ := out["id"].(string)
	if err != nil || status != http.StatusAccepted || id == "" {
		t.Fatalf("asking to show media answered %d %v %v, want 202 with an id", status, out, err)
	}

	// The keys are drawn once the box takes them.
	term.waitFor("the request's box", "Show 2 files?", "linen.png", "slate.png", "y yes")
	term.press('y')
	term.waitGone("the box to close", "Show 2 files?")
	// filesRow waits for the sidebar's files row to end in count.
	filesRow := func(count string) {
		t.Helper()
		term.waitUntil("files "+count, func(s string) bool {
			for _, l := range strings.Split(s, "\n") {
				side, _, _ := strings.Cut(l, "│")
				if f := strings.Fields(strings.TrimLeft(side, "▌ ")); len(f) > 1 && f[0] == "files" && f[len(f)-1] == count {
					return true
				}
			}
			return false
		})
	}
	filesRow("1")

	ctx, cancel = context.WithTimeout(context.Background(), coreWait)
	defer cancel()
	status, out, err = ag.call(ctx, http.MethodGet, "/v1/media/"+id, nil)
	link, _ := out["url"].(string)
	if err != nil || status != http.StatusOK || out["state"] != "open" || link == "" {
		t.Fatalf("the media request answered %d %v %v, want open with a link", status, out, err)
	}
	browser := sb.signedIn()
	image := link + "1/linen.png"
	if got := sb.do(browser, http.MethodGet, image, nil, nil); got.status != http.StatusOK || !strings.HasSuffix(got.body, "linen.png") {
		t.Fatalf("the first image answered %d", got.status)
	}
	// What the core opened isn't printed: it may hold the page's key.
	opened := func() int {
		b, _ := os.ReadFile(sb.openedPath())
		return strings.Count(string(b), strings.TrimPrefix(link, sb.pageBase()))
	}
	testutil.WaitUntil(t, stepWait, func() bool { return opened() == 1 }, "the collection opened by Yes")

	term.click("files   ")
	term.waitFor("the files panel", "Homepage heroes · 2 files · local · Claude Code", "tab select")
	term.press(keyTab)
	term.waitFor("the collection selected", "▌ Homepage heroes", "enter open")
	term.press(keyEnter)
	term.waitFor("the collection opened from its row", "Opened Homepage heroes from local.")
	if n := opened(); n != 2 {
		t.Errorf("the collection's link was opened %d times, want 2", n)
	}

	term.press('x')
	term.waitFor("the question", "Stop serving Homepage heroes?", "y stop serving")
	term.press('y')
	term.waitGone("the question to close", "Stop serving Homepage heroes?")
	filesRow("none")
	for _, at := range []string{link, image} {
		if got := sb.do(browser, http.MethodGet, at, nil, nil); got.status != http.StatusNotFound {
			t.Errorf("%s answered %d once removed, want 404", strings.TrimPrefix(at, sb.pageBase()), got.status)
		}
	}
	quit(term)
}
