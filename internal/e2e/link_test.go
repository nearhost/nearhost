package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/testutil"
)

// pushService stands for the browsers' push services. What it is sent is
// encrypted for the device, so a journey tells pushes apart by their number.
type pushService struct {
	*httptest.Server
	mu    sync.Mutex
	paths []string
}

func newPushService(t *testing.T) *pushService {
	t.Helper()
	p := &pushService{}
	p.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		p.mu.Lock()
		p.paths = append(p.paths, r.Method+" "+r.Host+r.URL.Path)
		p.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *pushService) pushes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.paths)
}

// networked is a sandbox whose core serves the network domain given, and is
// linked with others on this machine.
type networked struct {
	*sandbox
	host string // of its page on the network
	said strings.Builder
}

func newNetworked(t *testing.T, domain string, push *pushService) *networked {
	t.Helper()
	config := "servers: []\nprojects: []\nnetwork:\n  domain: " + domain + "\n  certificates: ca\n"
	sb := newSandbox(t, config, "NEARHOST_E2E_PUSH="+push.Listener.Addr().String(), "NEARHOST_E2E_LINK_EVERY=200ms")
	sb.servePage()
	return &networked{sandbox: sb, host: "nearhost." + domain}
}

// run is nearhost, and keeps what it printed.
func (n *networked) run(args ...string) (string, int) {
	n.t.Helper()
	out, code := n.nearhost(args...)
	n.said.WriteString(out)
	return out, code
}

// listens waits until the core can be reached on the network.
func (n *networked) listens() {
	n.t.Helper()
	testutil.WaitUntil(n.t, coreWait, func() bool {
		st := n.status()
		return st.Network != nil && st.Network.Listening && st.Network.URL != ""
	}, n.host+" to listen")
}

// call asks the core's API on the network, as the app on a device does.
func (n *networked) call(method, path, token string, in, out any) {
	n.t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		n.t.Fatal(err)
	}
	r, err := http.NewRequest(method, fmt.Sprintf("https://%s:%d/api%s", n.host, n.web, path), bytes.NewReader(body))
	if err != nil {
		n.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := testutil.HTTPSClient(n.t, n.rootCert(), n.host, n.web).Do(r)
	if err != nil {
		n.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode/100 != 2 || out != nil && json.Unmarshal(answer, out) != nil {
		n.t.Fatalf("%s %s = %d %s, %v", method, path, resp.StatusCode, answer, err)
	}
}

// notifications are those that the core lists, newest first.
func (n *networked) notifications() []notify.Seen {
	n.t.Helper()
	c, err := control.Dial(filepath.Join(n.dir, "nearhost", "run"))
	if err != nil {
		n.t.Fatal(err)
	}
	list, err := c.Notifications(context.Background())
	if err != nil {
		n.t.Fatal(err)
	}
	return list.Notifications
}

// listed is notifications to print, with what became of each.
func (n *networked) listed() string {
	n.t.Helper()
	var b strings.Builder
	for _, l := range n.notifications() {
		fmt.Fprintf(&b, "  %q delivered to %d %s\n", l.Title, l.Delivered, l.Reason)
	}
	return b.String()
}

// pairDevice pairs a device with the core and has it take pushes at endpoint. It
// returns the device's token.
func (n *networked) pairDevice(name, endpoint string) string {
	n.t.Helper()
	c, err := control.Dial(filepath.Join(n.dir, "nearhost", "run"))
	if err != nil {
		n.t.Fatal(err)
	}
	pair, err := c.Pair(context.Background())
	if err != nil {
		n.t.Fatal(err)
	}
	var paired struct{ Token string }
	n.call("POST", "/v1/devices/pair", "", map[string]string{"code": pair.Code, "name": name}, &paired)
	// The core tells that it was paired, and to a device that subscribes at once
	// too, which would be a push more. That it had nobody to push to is set once
	// that is decided: the record is pending until then.
	testutil.WaitUntil(n.t, coreWait, func() bool {
		return slices.ContainsFunc(n.notifications(), func(l notify.Seen) bool {
			return l.Event == notify.EventDevices && l.Title == name+" was paired" && l.Reason == notify.ReasonNoDevices
		})
	}, "the pairing to be told")
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		n.t.Fatal(err)
	}
	n.call("PUT", "/v1/push/subscription", paired.Token, map[string]string{
		"endpoint": endpoint, "p256dh": base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		"auth": base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
	}, nil)
	return paired.Token
}

// linkCommand finds the command that `nearhost link` says to run.
var linkCommand = regexp.MustCompile(`nearhost link '(https://[^']+)'`)

// linkWith links the core with other by the commands, run as two people at two
// machines would: this one waits until the other has used its link.
func (n *networked) linkWith(other *networked) {
	t := n.t
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), coreWait)
	defer cancel()
	waiting := exec.CommandContext(ctx, nearhostBin, "link")
	waiting.Env, waiting.Dir = n.env, n.dir
	out, err := waiting.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	waiting.Stderr = waiting.Stdout
	if err := waiting.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	defer func() {
		if !ended {
			_ = waiting.Process.Kill()
			_ = waiting.Wait()
		}
	}()
	link, printed := "", ""
	lines := bufio.NewScanner(out)
	for link == "" && lines.Scan() {
		printed += lines.Text() + "\n"
		if m := linkCommand.FindStringSubmatch(lines.Text()); m != nil {
			link = m[1]
		}
	}
	if link == "" {
		t.Fatalf("nearhost link printed no link:\n%s", printed)
	}
	if out, code := other.run("link", link); code != 0 || !strings.HasPrefix(out, "Linked with ") {
		t.Fatalf("nearhost link <link>: exit %d, printed:\n%s\nits log:\n%s\nthe other's:\n%s", code, out, other.coreLog(), n.coreLog())
	}
	for lines.Scan() {
		printed += lines.Text() + "\n"
	}
	ended = true
	if err := waiting.Wait(); err != nil || !strings.Contains(printed, "\nLinked with ") {
		t.Fatalf("nearhost link: %v, printed:\n%s", err, printed)
	}
}

// notify sends an alert with the command, and waits until it was pushed to the
// one device there is.
func (n *networked) notify(title string, push *pushService) {
	n.t.Helper()
	before := len(push.pushes())
	if out, code := n.run("notify", title); code != 0 {
		n.t.Fatalf("nearhost notify %q: exit %d, printed:\n%s\nits log:\n%s", title, code, out, n.coreLog())
	}
	testutil.WaitUntil(n.t, coreWait, func() bool { return len(push.pushes()) > before }, "a push of "+title)
}

// followLink follows the core's events as an open app does. What it returns waits
// for the next one that has an app ask again, and checks that the core says then
// whether it is linked.
func (n *networked) followLink() (told func(when string, linked bool)) {
	n.t.Helper()
	c, err := control.Dial(filepath.Join(n.dir, "nearhost", "run"))
	if err != nil {
		n.t.Fatal(err)
	}
	st, err := c.State(n.t.Context())
	if err != nil {
		n.t.Fatal(err)
	}
	stream, _, err := c.Events(n.t.Context(), st.Seq)
	if err != nil {
		n.t.Fatal(err)
	}
	return func(when string, linked bool) {
		n.t.Helper()
		late := time.After(coreWait)
		for {
			select {
			case e, ok := <-stream:
				if !ok {
					n.t.Fatalf("%s: the events of %s ended", when, n.host)
				}
				if e.Kind != control.KindConfig {
					continue
				}
				if got := n.status().Link != nil; got != linked {
					n.t.Errorf("%s: %s told of a change, and says that it is linked: %v, want %v", when, n.host, got, linked)
				}
				return
			case <-late:
				n.t.Fatalf("%s: %s told its apps nothing", when, n.host)
			}
		}
	}
}

// linkLine is what status prints of the link, or "".
func (n *networked) linkLine() string {
	n.t.Helper()
	out, code := n.run("status")
	if code != 0 {
		n.t.Fatalf("nearhost status: exit %d, printed:\n%s", code, out)
	}
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "Link: ") {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// waitLink waits until status's line about the link matches want.
func (n *networked) waitLink(when, want string) {
	n.t.Helper()
	re, last := regexp.MustCompile(want), ""
	if !testutil.Eventually(coreWait, func() bool { last = n.linkLine(); return re.MatchString(last) }) {
		n.t.Fatalf("%s: status of %s says %q, want %s; its log:\n%s", when, n.host, last, want, n.coreLog())
	}
}

// wantDoctor checks the rows of doctor about the link, each by a pattern.
func (n *networked) wantDoctor(when string, want ...string) {
	n.t.Helper()
	out, _ := n.run(append([]string{"doctor"}, n.serveArgs()...)...) // the sandbox's CA isn't trusted, say
	var got []string
	for line := range strings.Lines(out) {
		if m := doctorLink.FindString(line); m != "" {
			got = append(got, strings.TrimSpace(line))
		}
	}
	ok := len(got) == len(want)
	for i := 0; ok && i < len(want); i++ {
		ok = regexp.MustCompile(want[i]).MatchString(got[i])
	}
	if !ok {
		n.t.Errorf("%s: doctor on %s says of the link %q, want %q; all of it:\n%s", when, n.host, got, want, out)
	}
}

// doctorLink matches a row of doctor about the link, and the one that says whose
// app the notifications go through.
var doctorLink = regexp.MustCompile(`^\S+ +(Link( [a-z ]+?)?|Push) {2,}`)

// Two whole cores, leto's and mini's, each with its own files, ports and local CA,
// are linked with the commands. The one device is leto's, and gets every alert
// once, also mini's while leto is dead. leto has what it missed once it is back.
func TestTwoLinkedCores(t *testing.T) {
	push := newPushService(t)
	leto, mini := newNetworked(t, "leto.example.dev", push), newNetworked(t, "mini.example.dev", push)
	pid := leto.startCore()
	mini.startCore()
	leto.listens()
	mini.listens()
	if got := leto.linkLine() + mini.linkLine(); got != "" {
		t.Errorf("before they are linked status says %q", got)
	}

	letoTold, miniTold := leto.followLink(), mini.followLink()
	leto.linkWith(mini)
	letoTold("linked", true)
	miniTold("linked", true)
	// leto, whose code was used, tells of the link once, to its own devices. It has
	// none until that is decided, so none of the pushes below is for it.
	wantLinkTold(t, leto, mini)
	const endpoint = "web.push.apple.com/the-phone"
	token := leto.pairDevice("iPhone", "https://"+endpoint)
	const fine = `^Link: \S+ \(answered (just now|\d+ seconds? ago), notifications in step\)$`
	const fineRow = `^ok +Link +Linked with \S+ — answered (just now|\d+ seconds? ago), notifications in step$`
	const through = `^ok +Push +notifications from this machine go through the app from \S+$`
	leto.waitLink("linked", fine)
	mini.waitLink("linked", fine)
	leto.wantDoctor("linked", fineRow)
	mini.wantDoctor("linked", fineRow, through)

	// mini knows the device once the two have shared it.
	testutil.WaitUntil(t, coreWait, func() bool { return mini.knows(endpoint) }, "mini to know the device")
	leto.notify("From leto", push)
	mini.notify("From mini", push)

	kill(t, pid)
	testutil.WaitUntil(t, coreWait, func() bool { _, code := leto.nearhost("status"); return code == 3 }, "leto to be gone")
	mini.waitLink("with leto dead", `^Link: \S+ \(no answer for \d+ seconds?: it can't be reached\)$`)
	mini.wantDoctor("with leto dead", `^warn +Link +Linked with \S+ — no answer for \d+ seconds?: it can't be reached$`, through)
	leto.wantDoctor("dead", `^info +Link +Linked with \S+ — how the link is can't be said, as Nearhost isn't running here$`)
	mini.notify("While leto is dead", push)

	leto.startCore()
	leto.listens()
	leto.waitLink("back", fine)
	mini.waitLink("with leto back", fine)
	leto.wantDoctor("back", fineRow)
	mini.wantDoctor("with leto back", fineRow, through)
	var titles []string
	testutil.WaitUntil(t, coreWait, func() bool {
		var list struct {
			Notifications []struct{ Title string }
		}
		leto.call("GET", "/v1/notifications", token, nil, &list)
		titles = nil
		for _, n := range list.Notifications {
			titles = append(titles, n.Title)
		}
		return slices.Contains(titles, "While leto is dead")
	}, "leto to list what it missed")
	for _, want := range []string{"From leto", "From mini"} {
		if !slices.Contains(titles, want) {
			t.Errorf("leto lists %q, without %q", titles, want)
		}
	}
	if got, want := push.pushes(), slices.Repeat([]string{"POST " + endpoint}, 3); !slices.Equal(got, want) {
		t.Errorf("the pushes are %q, want one for each alert: %q\nleto lists:\n%smini lists:\n%s", got, want, leto.listed(), mini.listed())
	}

	wantLinkTold(t, leto, mini) // and no other, with leto away and back

	letoTold = leto.followLink() // it has started again since
	secrets := append(leto.secrets(), mini.secrets()...)
	if out, code := mini.run("unlink"); code != 0 || !strings.HasPrefix(out, "Unlinked from ") || strings.Contains(out, "Warning") {
		t.Errorf("nearhost unlink: exit %d, printed:\n%s", code, out)
	}
	letoTold("unlinked", false)
	miniTold("unlinked", false) // and nothing between, with leto away and back
	for _, n := range []*networked{leto, mini} {
		if got := n.linkLine(); got != "" {
			t.Errorf("once unlinked status of %s says %q", n.host, got)
		}
		n.wantDoctor("once unlinked")
		for _, s := range secrets {
			if strings.Contains(n.said.String()+n.coreLog(), s) {
				t.Errorf("%s printed or logged a secret", n.host)
			}
		}
	}
}

// wantLinkTold waits until both cores list what first told of their link, which
// mini does as leto's, and checks that there is one.
func wantLinkTold(t *testing.T, leto, mini *networked) {
	t.Helper()
	told := func(n *networked) (of []notify.Seen) {
		for _, l := range n.notifications() {
			if l.Event == notify.EventDevices && strings.HasSuffix(l.Title, " was linked") {
				of = append(of, l)
			}
		}
		return of
	}
	testutil.WaitUntil(t, coreWait, func() bool {
		own, shared := told(leto), told(mini)
		return len(own) > 0 && own[0].Reason == notify.ReasonNoDevices && len(shared) > 0
	}, "the link to be told of")
	own, shared := told(leto), told(mini)
	if len(own) != 1 || own[0].From != "" || len(shared) != 1 || shared[0].From == "" || shared[0].ID != own[0].ID {
		t.Errorf("leto lists %+v, and mini %+v, want the one that leto sent", own, shared)
	}
}

// kill ends the process pid at once, as SIGKILL does.
func kill(t *testing.T, pid int) {
	t.Helper()
	p, err := os.FindProcess(pid)
	if err == nil {
		err = p.Kill()
	}
	if err != nil {
		t.Fatalf("kill the core: %v", err)
	}
}

// data is a file of the core's data folder.
func (n *networked) data(name string) []byte {
	n.t.Helper()
	b, err := os.ReadFile(filepath.Join(n.dir, "d", "nearhost", name))
	if err != nil {
		n.t.Fatal(err)
	}
	return b
}

// knows reports whether the core can push to the device at endpoint.
func (n *networked) knows(endpoint string) bool {
	return bytes.Contains(n.data("push.json"), []byte(endpoint))
}

// secrets are what the core keeps that nothing may print: the token it calls the
// other one with, and the key that pushes are signed with.
func (n *networked) secrets() []string {
	n.t.Helper()
	var link struct{ Token string }
	var push struct{ Private string }
	if json.Unmarshal(n.data("link.json"), &link) != nil || json.Unmarshal(n.data("push.json"), &push) != nil || link.Token == "" || push.Private == "" {
		n.t.Fatalf("%s holds no token or no push key", n.host)
	}
	return []string{link.Token, push.Private}
}
