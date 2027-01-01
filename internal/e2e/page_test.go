package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/testutil"
)

// These journeys answer coding agents on Nearhost's page, with no interface
// open: the core runs in the background, as `nearhost -d` starts it, with the
// page served on a port of the sandbox's own. An agent asks over this
// machine's agent socket, as the skill's script does, and the journey answers
// on the page as a browser on this machine would, through the real proxy.
//
// The page's key is a secret. The journeys get the keyed address from the
// core, as the interface does, and never print it, nor a cookie, nor an error
// that holds them.

// servePage has the core serve Nearhost's page on a port of the sandbox's
// own, in place of none.
func (s *sandbox) servePage() {
	s.t.Helper()
	s.web = testutil.ProxyPort(s.t)
	for i, a := range s.args {
		if a == "--web-port" {
			s.args[i+1] = fmt.Sprint(s.web)
		}
	}
}

// pageBase is the address of the sandbox's page, as the core gives it.
func (s *sandbox) pageBase() string {
	return fmt.Sprintf("https://%s:%d", hostname.PageHost, s.web)
}

// browser is a client for the sandbox's page that has no cookie yet, as a
// browser that never opened the page.
func (s *sandbox) browser() *http.Client {
	s.t.Helper()
	return browserClient(s.t, s.rootCert(), s.web)
}

// signedIn is a client for the sandbox's page that has opened the keyed
// address the core gives, as `nearhost status` prints it in a terminal, and
// so holds the page's cookie.
func (s *sandbox) signedIn() *http.Client {
	s.t.Helper()
	c, err := control.Dial(filepath.Join(s.dir, "nearhost", "run"))
	if err != nil {
		s.t.Fatalf("reach the core: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepWait)
	defer cancel()
	keyed, err := c.PageKeyURL(ctx)
	if err != nil {
		s.t.Fatalf("the core gives no keyed address for its page: %v", err)
	}
	if !strings.HasPrefix(keyed, s.pageBase()+"/?") {
		// Only the part before the key is shown.
		s.t.Fatalf("the keyed address is not at %s", s.pageBase())
	}
	browser := s.browser()
	res := s.do(browser, http.MethodGet, keyed, nil, nil)
	if res.status != http.StatusOK || res.url != s.pageBase()+"/" {
		// The address it ended at may still hold the key: its path alone
		// is shown.
		at, _ := url.Parse(res.url)
		s.t.Fatalf("the keyed address answered %d at %s, want 200 at /", res.status, at.Path)
	}
	return browser
}

// pageReply is what the page answered: the status, the address it ended at
// after any redirect, and the body.
type pageReply struct {
	status int
	url    string
	body   string
	header http.Header
}

// do asks the page with method for target, which may be a full address or a
// path on the page, sending form as the body when it is not nil and header
// besides. An error that stops the request fails the test without the
// address, which may hold the page's key.
func (s *sandbox) do(c *http.Client, method, target string, form url.Values, header http.Header) pageReply {
	s.t.Helper()
	if form == nil {
		return s.doBody(c, method, target, "", "", header)
	}
	return s.doBody(c, method, target, "application/x-www-form-urlencoded", form.Encode(), header)
}

// doBody is do with a body of the given content type, none when it is "".
func (s *sandbox) doBody(c *http.Client, method, target, contentType, body string, header http.Header) pageReply {
	s.t.Helper()
	if strings.HasPrefix(target, "/") {
		target = s.pageBase() + target
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepWait)
	defer cancel()
	var in io.Reader
	if contentType != "" {
		in = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, in)
	if err != nil {
		s.t.Fatalf("a request to the page: %v", withoutURL(err))
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	res, err := c.Do(req)
	if err != nil {
		s.t.Fatalf("%s to the page: %v", method, withoutURL(err))
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatalf("read the page's answer: %v", withoutURL(err))
	}
	return pageReply{status: res.StatusCode, url: res.Request.URL.String(), body: string(b), header: res.Header}
}

// withoutURL is err without the address a *url.Error names.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

// agentSocket is the path of the agent socket the sandbox's core serves on,
// in ~/.nearhost, once it is there.
func (s *sandbox) agentSocket() string {
	s.t.Helper()
	var found string
	testutil.WaitUntil(s.t, coreWait, func() bool {
		socks, _ := filepath.Glob(filepath.Join(s.dir, ".nearhost", "*.sock"))
		if len(socks) == 1 {
			found = socks[0]
		}
		return found != ""
	}, "the agent socket")
	return found
}

// agent is a coding agent on this machine, which talks to the core over its
// agent socket as the skill's script does.
type agent struct {
	t *testing.T
	c *http.Client
}

func (s *sandbox) agent() *agent {
	s.t.Helper()
	sock := s.agentSocket()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		},
		DisableKeepAlives: true,
	}
	s.t.Cleanup(tr.CloseIdleConnections)
	return &agent{t: s.t, c: &http.Client{Transport: tr}}
}

// call makes one call of the agent API and returns its status and the JSON
// object it answered.
func (a *agent) call(ctx context.Context, method, path string, body any) (int, map[string]any, error) {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://nearhost"+path, in)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := a.c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		return res.StatusCode, nil, fmt.Errorf("the agent API answered %d with no JSON object: %w", res.StatusCode, err)
	}
	return res.StatusCode, out, nil
}

// docAsked is a document request waiting for an answer.
type docAsked struct {
	id, approveURL string
	// doc is the document's name, which the page and status show.
	doc string
}

// askToShow asks, as Claude Code, to show a document in a folder of its
// own, which waits for the user's answer.
func (a *agent) askToShow() docAsked {
	a.t.Helper()
	root := a.t.TempDir()
	const doc = "plan.md"
	if err := os.WriteFile(filepath.Join(root, doc), []byte("# The plan\n"), 0o600); err != nil {
		a.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepWait)
	defer cancel()
	status, out, err := a.call(ctx, http.MethodPost, "/v1/documents", map[string]string{
		"path": filepath.Join(root, doc), "root": root,
		"requester": "claude-code", "session": "e2e",
	})
	if err != nil {
		a.t.Fatalf("ask to show a document: %v", err)
	}
	id, _ := out["id"].(string)
	link, _ := out["approve_url"].(string)
	if status != http.StatusAccepted || id == "" {
		a.t.Fatalf("asking to show a document answered %d %v, want 202 with an id", status, out)
	}
	return docAsked{id: id, approveURL: link, doc: doc}
}

// showing is a file an agent shows: its name, what it holds and the caption.
type showing struct{ name, body, caption string }

// askToShowMedia asks, as Claude Code, to show files together under title,
// from a folder of their own, and returns the id of the request, which waits
// for the user's answer.
func (a *agent) askToShowMedia(title string, files []showing) string {
	a.t.Helper()
	root := a.t.TempDir()
	var listed []map[string]string
	for _, f := range files {
		p := filepath.Join(root, f.name)
		if err := os.WriteFile(p, []byte(f.body), 0o600); err != nil {
			a.t.Fatal(err)
		}
		listed = append(listed, map[string]string{"path": p, "caption": f.caption})
	}
	ctx, cancel := context.WithTimeout(context.Background(), stepWait)
	defer cancel()
	status, out, err := a.call(ctx, http.MethodPost, "/v1/media", map[string]any{
		"title": title, "files": listed, "requester": "claude-code", "session": "e2e",
	})
	if err != nil {
		a.t.Fatalf("ask to show media: %v", err)
	}
	id, _ := out["id"].(string)
	if status != http.StatusAccepted || id == "" {
		a.t.Fatalf("asking to show media answered %d %v, want 202 with an id", status, out)
	}
	return id
}

// state is what the agent API says of the document request id now.
func (a *agent) state(id string) string {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), stepWait)
	defer cancel()
	status, out, err := a.call(ctx, http.MethodGet, "/v1/documents/"+id, nil)
	if err != nil || status != http.StatusOK {
		a.t.Fatalf("read the document request: %d %v %v", status, out, err)
	}
	state, _ := out["state"].(string)
	return state
}

// wait starts the agent's wait for the document request id, as the skill's
// script waits, and returns where the state it ends in is sent.
func (a *agent) wait(id string) <-chan string {
	got := make(chan string, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), coreWait)
		defer cancel()
		status, out, err := a.call(ctx, http.MethodGet, "/v1/documents/"+id+"?wait=25", nil)
		if err != nil || status != http.StatusOK {
			got <- fmt.Sprintf("no state (%d %v %v)", status, out, err)
			return
		}
		state, _ := out["state"].(string)
		got <- state
	}()
	return got
}

// pageCSRF is the token the page's script sends with a write, as the session
// gives it to a browser that holds the page's cookie.
func (s *sandbox) pageCSRF(c *http.Client) string {
	s.t.Helper()
	got := s.do(c, http.MethodGet, "/api/v1/session", nil, nil)
	var session struct {
		CSRF string `json:"csrf"`
	}
	if got.status != http.StatusOK || json.Unmarshal([]byte(got.body), &session) != nil || session.CSRF == "" {
		s.t.Fatalf("the session answered %d with no token", got.status)
	}
	return session.CSRF
}

// pageAnswer posts answer to the document request id through the page's API,
// as the app does: from the page's own origin, with the token in header
// X-Nearhost-CSRF. A token or origin that is "" is left out.
func (s *sandbox) pageAnswer(c *http.Client, id, answer, csrf, origin string) pageReply {
	s.t.Helper()
	header := http.Header{}
	if origin != "" {
		header.Set("Origin", origin)
	}
	if csrf != "" {
		header.Set("X-Nearhost-CSRF", csrf)
	}
	return s.doBody(c, http.MethodPost, "/api/v1/documents/requests/"+id+"/answer", "application/json",
		fmt.Sprintf(`{"answer":%q}`, answer), header)
}

// pageWaiting lists the ids of what waits for an answer, as the page's API says.
func (s *sandbox) pageWaiting(c *http.Client) []string {
	s.t.Helper()
	got := s.do(c, http.MethodGet, "/api/v1/status", nil, nil)
	var st control.Status
	if got.status != http.StatusOK || json.Unmarshal([]byte(got.body), &st) != nil {
		s.t.Fatalf("the status answered %d:\n%s", got.status, got.body)
	}
	var ids []string
	for _, a := range st.Approvals {
		ids = append(ids, a.ID)
	}
	return ids
}

// pageWithARequest starts the core in the background with the page served
// and the project "shop", and has an agent ask to show a document.
func pageWithARequest(t *testing.T) (*sandbox, *agent, docAsked) {
	t.Helper()
	sb := newSandbox(t, fmt.Sprintf(localShop, t.TempDir(), testutil.Upstream(t, "shop")))
	sb.servePage()
	sb.startCore()
	sb.waitProject("shop", "running")
	ag := sb.agent()
	return sb, ag, ag.askToShow()
}

// An agent's document request, with no interface open, waits for an answer
// on the page: `nearhost status` lists it with the link the agent was given,
// the page's API lists it, and Yes there opens the document and ends the
// agent's wait.
func TestAnAgentIsAnsweredFromThePage(t *testing.T) {
	sb, ag, asked := pageWithARequest(t)
	if want := sb.pageBase() + "/approve/" + asked.id; asked.approveURL != want {
		t.Errorf("the agent was given %q to answer at, want %q", asked.approveURL, want)
	}

	// Printed to a pipe, status gives the page's address with no key.
	out, code := sb.nearhost("status")
	listed := "\nWaiting for your answer:\n  Claude Code on this machine asks to show " + asked.doc + ": " + asked.approveURL + "\n"
	if code != 0 || !strings.Contains(out, listed) || !strings.Contains(out, "\nPage: "+sb.pageBase()+"\n") {
		t.Errorf("nearhost status: exit %d, printed:\n%s\nwant the request listed as %q, and the page's address", code, out, listed)
	}
	if strings.Contains(out, "k=") {
		t.Errorf("nearhost status printed the page's key to a pipe")
	}

	browser := sb.signedIn()
	// The link the agent was given is a route of the web app.
	link := sb.do(browser, http.MethodGet, asked.approveURL, nil, nil)
	if link.status != http.StatusOK || !strings.HasPrefix(link.header.Get("Content-Type"), "text/html") {
		t.Fatalf("the approval link answered %d, %s", link.status, link.header.Get("Content-Type"))
	}
	if ids := sb.pageWaiting(browser); len(ids) != 1 || ids[0] != asked.id {
		t.Fatalf("the page's API lists %v as waiting, want [%s]", ids, asked.id)
	}

	waited := ag.wait(asked.id)
	answered := sb.pageAnswer(browser, asked.id, "yes", sb.pageCSRF(browser), sb.pageBase())
	if answered.status != http.StatusNoContent {
		t.Fatalf("Yes through the page's API answered %d:\n%s", answered.status, answered.body)
	}
	select {
	case state := <-waited:
		if state != "open" {
			t.Errorf("the agent's wait ended %s, want open", state)
		}
	case <-time.After(coreWait):
		t.Fatalf("the agent's wait did not end in %s", coreWait)
	}
	// The core opened the document, in the stand-in for the browser. What
	// it opened is not printed: it may hold the page's key.
	if opened, _ := os.ReadFile(sb.openedPath()); !strings.Contains(string(opened), asked.doc) {
		t.Errorf("the core opened no address with %s in it", asked.doc)
	}

	out, code = sb.nearhost("status")
	if code != 0 || strings.Contains(out, "Waiting for your answer:") || strings.Contains(out, asked.id) {
		t.Errorf("nearhost status after Yes: exit %d, printed:\n%s", code, out)
	}
	if ids := sb.pageWaiting(browser); len(ids) != 0 {
		t.Errorf("the page's API lists %v as waiting after Yes", ids)
	}

	if out, code := sb.nearhost("stop"); code != 0 || out != "Stopped.\n" {
		t.Fatalf("nearhost stop: exit %d, printed %q", code, out)
	}
}

// appScript finds the script in the app's index.html that holds its routes.
var appScript = regexp.MustCompile(`/_app/immutable/entry/app\.[\w-]+\.js`)

// An agent shows a PNG, an SVG and a video together. Once the user says yes,
// over the control API, the link it is given leads a browser on this machine
// that never opened Nearhost's page to the collection's page in the app. What
// that page asks for is there: the collection in the state, and each file at
// the address the app makes for it, with the video in parts, as Safari
// plays it.
//
// No browser runs here, so this can't prove that the page draws the files,
// plays the video or keeps an SVG's script from running. It proves that the
// app built in has the page, and that the core gives what a browser needs for
// the rest. The files hold made-up bytes: Nearhost goes by their names.
func TestMediaFromAgentToPage(t *testing.T) {
	sb := newSandbox(t, fmt.Sprintf(localShop, t.TempDir(), testutil.Upstream(t, "shop")))
	sb.servePage()
	sb.startCore()
	ag := sb.agent()

	const (
		// A file opened by itself runs no script, and an SVG, which is a
		// document, is sandboxed besides and loads nothing.
		mediaPolicy = "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'"
		svgPolicy   = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:"
	)
	shown := []showing{
		{"hero.png", "\x89PNG\r\n\x1a\nnot a picture", "Option A"},
		{"logo.svg", `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`, ""},
		{"first run.mp4", "\x00\x00\x00\x18ftypisom, and no film", "The first run"},
	}
	served := []struct{ kind, contentType, policy string }{
		{"image", "image/png", mediaPolicy},
		{"image", "image/svg+xml", svgPolicy},
		{"video", "video/mp4", mediaPolicy},
	}
	asked := ag.askToShowMedia("Homepage hero options", shown)

	c, err := control.Dial(filepath.Join(sb.dir, "nearhost", "run"))
	if err != nil {
		t.Fatalf("reach the core: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), coreWait)
	defer cancel()
	id, err := c.AnswerMedia(ctx, asked, "yes")
	if err != nil || id == "" {
		t.Fatalf("Yes over the control API gave the collection %q: %v", id, err)
	}
	status, out, err := ag.call(ctx, http.MethodGet, "/v1/media/"+asked, nil)
	link, _ := out["url"].(string)
	if want := sb.pageBase() + "/d/" + id + "/"; err != nil || status != http.StatusOK || out["state"] != "open" || link != want {
		t.Fatalf("after Yes the agent reads %d %v %v, want it open at %s", status, out, err, want)
	}

	browser := sb.browser()
	if before := sb.do(browser, http.MethodGet, "/api/v1/state", nil, nil); before.status != http.StatusUnauthorized {
		t.Fatalf("the state without the cookie answered %d, want 401", before.status)
	}
	page := sb.do(browser, http.MethodGet, link, nil, nil)
	if want := sb.pageBase() + "/files/m/" + id; page.status != http.StatusOK || page.url != want || !strings.HasPrefix(page.header.Get("Content-Type"), "text/html") {
		t.Fatalf("the link answered %d, %s, at %s; want the app at %s", page.status, page.header.Get("Content-Type"), page.url, want)
	}
	// The app answers every path with its index.html, so that says nothing of
	// the page. Its routes do, in the script the index starts it with.
	script := appScript.FindString(page.body)
	if script == "" {
		t.Fatalf("the app's index.html names no script like %s:\n%s", appScript, page.body)
	}
	routes := sb.do(browser, http.MethodGet, script, nil, nil)
	if routes.status != http.StatusOK || !strings.Contains(routes.body, `"/files/m/[id]":`) {
		t.Errorf("%s answered %d, and has no route /files/m/[id]: the app built in has no page for a collection", script, routes.status)
	}
	// The browser holds the page to the policy in the header and the one in
	// the index alike.
	for where, policy := range map[string]string{"header": page.header.Get("Content-Security-Policy"), "index.html": page.body} {
		if !strings.Contains(policy, "img-src 'self'") || !strings.Contains(policy, "media-src 'self'") {
			t.Errorf("the policy in the app's %s keeps its page from loading images or video from the core", where)
		}
	}

	// The link gave the browser the cookie the app reads the state with.
	got := sb.do(browser, http.MethodGet, "/api/v1/state", nil, nil)
	// Opened stays as it is written: the app puts it in the files' addresses.
	var state struct {
		Media []struct {
			ID, Title, Opened string
			Files             []struct{ Name, Caption, Kind string }
		} `json:"media"`
	}
	if err := json.Unmarshal([]byte(got.body), &state); got.status != http.StatusOK || err != nil {
		t.Fatalf("the state answered %d: %v", got.status, err)
	}
	if len(state.Media) != 1 || state.Media[0].ID != id || state.Media[0].Title != "Homepage hero options" || len(state.Media[0].Files) != len(shown) {
		t.Fatalf("the state lists the media %+v, want the collection %s of %d files", state.Media, id, len(shown))
	}

	var video string
	for i, f := range state.Media[0].Files {
		want := served[i]
		if f.Name != shown[i].name || f.Caption != shown[i].caption || f.Kind != want.kind {
			t.Errorf("the state has file %d as %+v, want %s, %q, %s", i+1, f, shown[i].name, shown[i].caption, want.kind)
		}
		// As mediaSrc in the app's src/lib/files/model.ts makes it.
		src := fmt.Sprintf("/d/%s/%d/%s?v=%s", id, i+1, url.PathEscape(f.Name), url.QueryEscape(state.Media[0].Opened))
		file := sb.do(browser, http.MethodGet, src, nil, nil)
		if file.status != http.StatusOK || file.body != shown[i].body {
			t.Errorf("%s answered %d with %q, want %q", f.Name, file.status, file.body, shown[i].body)
		}
		checkMediaHeaders(t, f.Name, file, want.contentType, want.policy)
		if want.kind == "video" {
			video = src
		}
	}

	film := shown[2].body
	part := sb.do(browser, http.MethodGet, video, nil, http.Header{"Range": {"bytes=4-11"}})
	if part.status != http.StatusPartialContent || part.body != film[4:12] || part.header.Get("Content-Range") != fmt.Sprintf("bytes 4-11/%d", len(film)) {
		t.Errorf("bytes 4 to 11 of the video answered %d, %q with %q, want 206 and %q", part.status, part.header.Get("Content-Range"), part.body, film[4:12])
	}
	checkMediaHeaders(t, "a part of the video", part, "video/mp4", mediaPolicy)
	past := sb.do(browser, http.MethodGet, video, nil, http.Header{"Range": {"bytes=" + strconv.Itoa(len(film)) + "-"}})
	if past.status != http.StatusRequestedRangeNotSatisfiable || past.header.Get("Content-Range") != fmt.Sprintf("bytes */%d", len(film)) {
		t.Errorf("a range past the video's end answered %d, %q, want 416 with its size", past.status, past.header.Get("Content-Range"))
	}
}

// checkMediaHeaders checks the headers got, the answer for the file called
// name, came with: its type, which the browser may not guess at, the policy it
// is held to when opened by itself, and no leave for other sites to read it.
func checkMediaHeaders(t *testing.T, name string, got pageReply, contentType, policy string) {
	t.Helper()
	for header, want := range map[string]string{
		"Content-Type":            contentType,
		"Content-Security-Policy": policy,
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
		"Cache-Control":           "no-cache",
		"Accept-Ranges":           "bytes",
	} {
		if v := got.header.Values(header); len(v) != 1 || v[0] != want {
			t.Errorf("%s came with %s %q, want %q alone", name, header, v, want)
		}
	}
	if v, ok := got.header["Access-Control-Allow-Origin"]; ok {
		t.Errorf("%s came with Access-Control-Allow-Origin %q, want none", name, v)
	}
}

// A POST to an answer from another site, with the user's cookie and the
// right token, is refused, and so is one from the page without the token:
// the request still waits.
func TestThePageRefusesAForeignPost(t *testing.T) {
	sb, ag, asked := pageWithARequest(t)
	browser := sb.signedIn()
	token := sb.pageCSRF(browser)

	foreign := sb.pageAnswer(browser, asked.id, "yes", token, "https://app.test")
	if foreign.status != http.StatusForbidden {
		t.Errorf("a POST from https://app.test answered %d, want 403:\n%s", foreign.status, foreign.body)
	}
	tokenless := sb.pageAnswer(browser, asked.id, "yes", "", sb.pageBase())
	if tokenless.status != http.StatusForbidden {
		t.Errorf("a POST without the token answered %d, want 403:\n%s", tokenless.status, tokenless.body)
	}
	wrong := sb.pageAnswer(browser, asked.id, "yes", "00"+token, sb.pageBase())
	if wrong.status != http.StatusForbidden {
		t.Errorf("a POST with a wrong token answered %d, want 403:\n%s", wrong.status, wrong.body)
	}

	if state := ag.state(asked.id); state != "pending" {
		t.Errorf("the request is %s after the refused POSTs, want pending", state)
	}
	if opened, _ := os.ReadFile(sb.openedPath()); len(opened) != 0 {
		t.Errorf("the core opened an address after the refused POSTs")
	}
	if ids := sb.pageWaiting(browser); len(ids) != 1 || ids[0] != asked.id {
		t.Errorf("the page's API lists %v as waiting, want [%s]", ids, asked.id)
	}
}

// The link an agent passes on, opened in a browser that never had the page's
// cookie, gives the app and nothing of the request: the API behind it is
// closed to that browser, which can approve nothing.
func TestTheLinkWithoutTheCookie(t *testing.T) {
	sb, ag, asked := pageWithARequest(t)
	stranger := sb.browser()
	got := sb.do(stranger, http.MethodGet, asked.approveURL, nil, nil)
	for _, detail := range []string{asked.id, asked.doc, "Claude Code"} {
		if strings.Contains(got.body, detail) {
			t.Errorf("the link without the cookie shows %q:\n%s", detail, got.body)
		}
	}
	if status := sb.do(stranger, http.MethodGet, "/api/v1/status", nil, nil); status.status != http.StatusUnauthorized {
		t.Errorf("the status without the cookie answered %d, want 401:\n%s", status.status, status.body)
	}
	if session := sb.do(stranger, http.MethodGet, "/api/v1/session", nil, nil); session.status != http.StatusUnauthorized {
		t.Errorf("the session without the cookie answered %d, want 401", session.status)
	}
	// Even with a token it had no way to get, and the page's origin.
	post := sb.pageAnswer(stranger, asked.id, "yes", "guess", sb.pageBase())
	if post.status != http.StatusUnauthorized && post.status != http.StatusForbidden {
		t.Errorf("an answer without the cookie answered %d, want 401 or 403:\n%s", post.status, post.body)
	}
	if state := ag.state(asked.id); state != "pending" {
		t.Errorf("the request is %s after the link was opened, want pending", state)
	}
}

// The page's event stream, through the proxy, tells of an approval once an
// agent asks for something: it reaches the browser as it is sent, not when
// the stream ends.
func TestThePageRefreshesThroughTheProxy(t *testing.T) {
	sb := newSandbox(t, fmt.Sprintf(localShop, t.TempDir(), testutil.Upstream(t, "shop")))
	sb.servePage()
	sb.startCore()
	sb.waitProject("shop", "running")
	ag := sb.agent()
	browser := sb.signedIn()

	ctx, cancel := context.WithTimeout(context.Background(), coreWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sb.pageBase()+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := browser.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/events: %v", withoutURL(err))
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("GET /api/v1/events answered %d, %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()

	asked := ag.askToShow()
	deadline := time.Now().Add(5 * time.Second)
	for found := false; !found; {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatal("the event stream ended before the request came")
			}
			data, isData := strings.CutPrefix(l, "data: ")
			if !isData {
				continue
			}
			var e control.Envelope
			if json.Unmarshal([]byte(data), &e) == nil && e.Kind == control.KindApproval && e.Approval != nil && e.Approval.ID == asked.id {
				found = true
			}
		case <-time.After(time.Until(deadline)):
			t.Fatal("no approval envelope through the proxy within 5s of the request")
		}
	}
	if ids := sb.pageWaiting(browser); len(ids) != 1 || ids[0] != asked.id {
		t.Errorf("the page's API, refreshed, lists %v as waiting, want [%s]", ids, asked.id)
	}
}

// A document request shows in the interface's box and on the page alike.
// Answered on the page, the box closes, and the interface logs no error.
func TestTheTUIDropsWhatThePageAnswered(t *testing.T) {
	sb := newSandbox(t, fmt.Sprintf(localShop, t.TempDir(), testutil.Upstream(t, "shop")))
	sb.servePage()
	term := sb.start()
	skipWelcome(term)
	term.waitFor("the project running", "● shop")

	ag := sb.agent()
	asked := ag.askToShow()
	term.waitFor("the request's box", "Show a document", "wants to show")

	browser := sb.signedIn()
	answered := sb.pageAnswer(browser, asked.id, "yes", sb.pageCSRF(browser), sb.pageBase())
	if answered.status != http.StatusNoContent {
		t.Fatalf("Yes through the page's API answered %d:\n%s", answered.status, answered.body)
	}
	term.waitGone("the box to close", "Show a document")
	if state := ag.state(asked.id); state != "open" {
		t.Errorf("the request is %s after Yes on the page, want open", state)
	}

	term.press('l')
	term.waitFor("the full-screen log", "esc back")
	term.waitFor("the request in the log", "wants to show plan.md")
	if s := term.screen(); strings.Contains(s, "Could not") || strings.Contains(s, "already ended") || strings.Contains(s, "failed") {
		t.Errorf("the interface logged an error:\n%s", s)
	}
	term.press(keyEscape)
	term.waitGone("the full-screen log to close", "esc back")
	quit(term)
}
