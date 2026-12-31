package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nearhost/nearhost/internal/testutil"
)

// A click on a row of the sidebar opens it, as moving to it with the keys
// does.
func TestAClickOpensASidebarRow(t *testing.T) {
	_, term := shop(t)
	term.waitFor("Home", "▌home", "recent ─")

	term.click("● shop")
	term.waitFor("the project's page", "▌  ● shop", "shop  https://shop.test", "enter stop")

	term.click("home ")
	term.waitFor("Home again", "▌home", "recent ─")
	quit(term)
}

// The wheel scrolls the full-screen log: up leaves the newest line and
// pauses the follow, down to the end follows again.
func TestTheWheelScrollsTheLog(t *testing.T) {
	sb, term := shop(t)
	const requests = 150 // several screens of them
	for i := range requests {
		if _, err := sb.get("shop.test", fmt.Sprintf("/page/%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	term.click("● shop")
	term.waitFor("the project's page", "shop  https://shop.test")
	term.press('l')
	last := fmt.Sprintf("/page/%d ", requests-1)
	term.waitFor("the log at its newest line", "nearhost › shop › log", "· following", last)

	// Back some way, to the middle of the log: neither end shows.
	term.wheel(last, -12)
	term.waitFor("the log scrolled back and paused", "· paused", "/page/")
	term.waitGone("both ends of the log to be off the screen", last, "/page/0 ")

	term.wheel("/page/", 200)
	term.waitFor("the log at its newest line again", "· following", last)
	term.press(keyEscape)
	term.waitFor("the project's page again", "shop  https://shop.test", "enter stop")
	quit(term)
}

// The add-project form works with the mouse alone, but for the text typed:
// a click on n add opens it, and clicks choose the server, take a
// suggested folder, answer the presets question, make a route web through
// its role's marks and save. The project is then served.
func TestAddAProjectWithTheMouse(t *testing.T) {
	// The folder by its real path, which is what a program started in it
	// is told: a Mac's temporary folder is reached through a symlink.
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(parent, "blog")
	for _, dir := range []string{folder, filepath.Join(parent, "blob")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Two ports and nothing to say which is the web app: the form asks.
	blog := testutil.Upstream(t, "blog")
	env := fmt.Sprintf("APP_PORT=%d\nVITE_PORT=5173\n", blog)
	if err := os.WriteFile(filepath.Join(folder, ".env"), []byte(env), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := newSandbox(t, fmt.Sprintf(localShop, t.TempDir(), testutil.Upstream(t, "shop")))
	sb.cwd = parent
	term := sb.start()
	term.waitFor("the welcome dialog", "Welcome to Nearhost", "s/esc skip")
	term.click("s/esc skip")
	term.waitGone("the welcome dialog to close", "Welcome to Nearhost")
	term.waitFor("the first project running", "● shop", "n add")

	term.click("n add")
	term.waitFor("the server step", "Add project · server", "1 of 7", "this machine", "enter choose")
	term.click("this machine")
	term.click("enter choose")
	term.waitFor("the path step, in the folder nearhost was started in", "Add project · path", "esc back")
	term.typeText("/b")
	term.waitFor("both folders suggested", "blob  blog")
	// A double-click on a suggestion takes it.
	x, y := term.find("blob  blog")
	term.clickAt(x+len("blob  "), y)
	term.clickAt(x+len("blob  "), y)
	term.waitFor("blog taken", "blog/▏", "enter next")
	term.click("enter next")

	// The presets question would fetch a registry from the network.
	term.waitFor("the presets question", "Add project · presets", "Don't ask again")
	term.click("Don't ask again")
	term.waitFor("Don't ask again chosen", "▸ Don't ask again", "enter answer")
	term.click("enter answer")

	term.waitFor("the routes step", "Add project · routes", "app (APP_PORT)", "vite (VITE_PORT)")
	term.click("app (APP_PORT)")
	term.waitFor("the app's route selected, its role between marks", "‹ ignore ›    –      app (APP_PORT)")
	x, y = term.find("‹ ignore ›")
	term.clickAt(x+len([]rune("‹ ignore ")), y)
	term.waitFor("the app made web by ›", "‹ web ›")
	term.click("‹ web ›")
	term.waitFor("the app ignored again by ‹", "‹ ignore ›")
	x, y = term.find("‹ ignore ›")
	term.clickAt(x+len([]rune("‹ ignore ")), y)
	term.waitFor("the app web again", "‹ web ›", "enter next")
	term.click("enter next")

	term.waitFor("the name step", "Add project · name", "name      blog", "alias     https://blog.test", "enter next")
	term.click("enter next")
	term.waitFor("the confirm step", "Add project · confirm", "7 of 7", fmt.Sprintf("%d  web", blog), "enter add")
	term.click("enter add")

	term.waitFor("the new project in the sidebar, running", "● blog", "2 running")
	term.waitGone("the form to close", "Add project")
	if body, err := sb.get("blog.test", "/"); err != nil || !strings.HasPrefix(body, "blog:blog.test") {
		t.Errorf("the added project answered %q, %v", body, err)
	}
	if cfg := sb.configFile(); !strings.Contains(cfg, "name: blog") || !strings.Contains(cfg, "path: "+folder) {
		t.Errorf("the config file does not hold the project:\n%s", cfg)
	}
	quit(term)
}

// A click on q quit asks, and a click on Leave running answers: the
// interface exits and the core goes on serving.
func TestAnswerTheQuitBoxWithTheMouse(t *testing.T) {
	sb, term := shop(t)
	term.click("q quit")
	term.waitFor("the quit box", quitQuestion, "[ Stop ]", "[ Leave running ]")
	term.click("Leave running")
	restored(term)

	sb.waitProject("shop", "running")
	if body, err := sb.get("shop.test", "/"); err != nil || !strings.HasPrefix(body, "shop:shop.test") {
		t.Errorf("the project answered %q, %v, with the interface gone", body, err)
	}
	if out, code := sb.nearhost("stop"); code != 0 || out != "Stopped.\n" {
		t.Fatalf("nearhost stop: exit %d, printed %q", code, out)
	}
}
