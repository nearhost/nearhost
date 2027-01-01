package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/firewall"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// A core that doesn't listen on the network gives no link and joins none, for
// the reasons it gives no pairing code.
func TestLinkRefusesWhileNotListening(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t, "nh"))
	eng := new(atomic.Pointer[engine.Engine])
	notes, _, err := openNotifications(false, eng, new(atomic.Pointer[devices.Store]), control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notes.Close)
	o := &coreOps{notes: notes}
	want := func(what string, code report.Code, says string) {
		t.Helper()
		_, made := o.NewLinkCode()
		_, joined := o.JoinLink(context.Background(), "https://nearhost.mini.example.dev/link#K7Q2MFXD")
		for name, err := range map[string]error{"NewLinkCode": made, "JoinLink": joined} {
			if m, ok := report.As(err); !ok || m.Code != code || !strings.Contains(m.Error(), says) {
				t.Errorf("%s, %s = %v, want %s saying %q", what, name, err, code, says)
			}
		}
	}
	want("starting", report.NetworkNotListening, "doesn't listen")
	eng.Store(engine.New(&config.Config{}, engine.Options{WebPort: 6327}))
	want("not networked", report.NetworkOff, "can't be linked")
	networked := &config.Config{Network: &config.Network{Domain: "lab.example.dev", Certificates: "ca"}}
	eng.Store(engine.New(networked, engine.Options{WebPort: 6327, Firewall: func() bool { return false }}))
	want("behind a firewall", report.NetworkNotListening, "waiting for the firewall rule")
	if info, err := o.LinkInfo(); err != nil || info.Linked {
		t.Errorf("LinkInfo = %+v, %v, want no link", info, err)
	}
}

// On a core that joined another, a device hears that its pushes come through
// that one, until it asks for them here too.
func TestPushOnACoreThatJoined(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t, "nh"))
	store, err := openDevices()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pair(store.NewPairCode().Code, "iPad", "192.168.77.9"); err != nil {
		t.Fatal(err)
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	id := list[0].ID
	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := link.OpenFile(path).Save(link.Peer{Core: "c", Machine: "leto", URL: "https://nearhost.lab.example.dev", Token: "s3cret", Joined: true}); err != nil {
		t.Fatal(err)
	}
	notes, _, err := openNotifications(true, new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store]), control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notes.Close)
	o := &coreOps{devices: store, notes: notes}
	if info, err := o.PushInfo(id); err != nil || info.Through != "leto" {
		t.Errorf("PushInfo = %+v, %v, want it through leto", info, err)
	}
	sub := testSubscription(t, "https://web.push.apple.com/secret")
	if m, ok := report.As(o.SubscribePush(id, sub, false)); !ok || m.Code != report.NotifyThroughLink {
		t.Errorf("SubscribePush = %v, want %s", m, report.NotifyThroughLink)
	}
	if err := o.SubscribePush(id, sub, true); err != nil {
		t.Fatal(err)
	}
	if info, err := o.PushInfo(id); err != nil || info.Through != "" || info.Endpoint != sub.Endpoint {
		t.Errorf("PushInfo once asked for = %+v, %v", info, err)
	}
	if err := o.SubscribePush(id, sub, false); err != nil {
		t.Errorf("a renewal: %v", err)
	}
}

// An app that is open on a core that joined another is told once that link has
// ended, and hears then that its pushes come through nobody.
func TestPushOnceTheLinkHasEnded(t *testing.T) {
	hub := control.NewHub()
	o := &coreOps{notes: linkedNotes(t, link.Peer{Core: "c", Machine: "leto", URL: "https://127.0.0.1:1", Token: "s3cret", Joined: true}, hub)}
	store, err := openDevices()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pair(store.NewPairCode().Code, "iPad", "192.168.77.9"); err != nil {
		t.Fatal(err)
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if info, err := o.PushInfo(list[0].ID); err != nil || info.Through != "leto" {
		t.Fatalf("PushInfo = %+v, %v, want it through leto", info, err)
	}
	runDir := testutil.TempDir(t, "nh")
	srv, err := control.Listen(control.SocketPath(runDir), infoCore{}, hub)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	client, err := control.Dial(runDir)
	if err != nil {
		t.Fatal(err)
	}
	stream, _, err := client.Events(t.Context(), hub.Seq())
	if err != nil {
		t.Fatal(err)
	}
	if told, err := o.Unlink(); err != nil || told {
		t.Fatalf("Unlink = %v, %v, want leto not told", told, err)
	}
	select {
	case e := <-stream:
		if e.Kind != control.KindConfig {
			t.Errorf("published %+v, want %s", e, control.KindConfig)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was published")
	}
	if info, err := o.PushInfo(list[0].ID); err != nil || info.Through != "" {
		t.Errorf("PushInfo = %+v, %v, want it through nobody", info, err)
	}
}

// An unlink that fails once the push key is new has dropped the subscriptions. An
// open app is told, and what it reads has it subscribe again, unless this core
// joined the other: then its pushes still come through that one.
func TestPushOnceAnUnlinkHasFailed(t *testing.T) {
	for _, joined := range []bool{false, true} {
		t.Run(fmt.Sprintf("joined %v", joined), func(t *testing.T) {
			hub := control.NewHub()
			o := &coreOps{notes: linkedNotes(t, link.Peer{Core: "c", Machine: "leto", URL: "https://127.0.0.1:1", Token: "s3cret", Joined: joined}, hub)}
			store, err := openDevices()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Pair(store.NewPairCode().Code, "iPad", "192.168.77.9"); err != nil {
				t.Fatal(err)
			}
			list, err := store.List()
			if err != nil {
				t.Fatal(err)
			}
			id, sub := list[0].ID, testSubscription(t, "https://web.push.apple.com/secret")
			if err := o.SubscribePush(id, sub, joined); err != nil {
				t.Fatal(err)
			}
			before, err := o.PushInfo(id)
			if err != nil || before.Endpoint != sub.Endpoint {
				t.Fatalf("PushInfo = %+v, %v, want it subscribed", before, err)
			}
			// What is kept of the other core's tokens can't be dropped.
			path, err := config.NotifyTokensPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
				t.Fatal(err)
			}
			seq := hub.Seq()
			if _, err := o.Unlink(); err == nil {
				t.Fatal("unlinked")
			}
			if n := hub.Seq() - seq; n != 1 {
				t.Errorf("%d envelopes were published, want one", n)
			}
			through := ""
			if joined {
				through = "leto"
			}
			info, err := o.PushInfo(id)
			if err != nil || info.Endpoint != "" || info.PublicKey == before.PublicKey || info.Through != through {
				t.Errorf("PushInfo = %+v, %v, want a new key, no endpoint and through %q", info, err, through)
			}
			err = o.SubscribePush(id, sub, false)
			if m, ok := report.As(err); joined && (!ok || m.Code != report.NotifyThroughLink) || !joined && err != nil {
				t.Errorf("SubscribePush = %v", err)
			}
		})
	}
}

// A link file that is damaged keeps an app from its settings no more than it
// must: only subscribing waits for it.
func TestDamagedLinkFile(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t, "nh"))
	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	notes, _, err := openNotifications(true, new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store]), control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notes.Close)
	o := &coreOps{notes: notes}
	if info, err := o.PushInfo("ipad"); err != nil || info.PublicKey == "" || info.Through != "" {
		t.Errorf("PushInfo = %+v, %v", info, err)
	}
	info, err := o.LinkInfo()
	if err != nil || info.Linked || !strings.Contains(info.Problem, "nearhost unlink") || strings.Contains(info.Problem, "broken") {
		t.Errorf("LinkInfo = %+v, %v, want a problem", info, err)
	}
	err = o.SubscribePush("ipad", testSubscription(t, "https://web.push.apple.com/secret"), false)
	if m, ok := report.As(err); !ok || m.Code != report.LinkFile {
		t.Errorf("SubscribePush = %v, want %s", err, report.LinkFile)
	}
}

// What the link logs goes where the core's other messages do.
func TestLinkLogsToTheCore(t *testing.T) {
	eng := engine.New(&config.Config{}, engine.Options{})
	events, stop := eng.Events().Subscribe(4)
	defer stop()
	at := new(atomic.Pointer[engine.Engine])
	at.Store(eng)
	linkLog(at)(report.Errorf(report.CAUnreadable, "No root."))
	select {
	case e := <-events:
		if e.Report == nil || e.Report.Code != report.CAUnreadable || e.Message != "No root." {
			t.Errorf("the event is %+v", e)
		}
	case <-time.After(5 * time.Second):
		t.Error("nothing was logged")
	}
}

// A running core links with another, as the first one and as the one that
// joins, and says nothing secret of it.
func TestCoreLinks(t *testing.T) {
	fakeFirewall(t)
	if _, err := netshRun(firewall.AddCommand(firewallTestExe)...); err != nil {
		t.Fatal(err)
	}
	u := newUpRun(t, &config.Config{
		Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)},
		Network:  &config.Network{Domain: "lab.example.dev", Certificates: "ca"},
	})
	u.noHosts = true
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	engines := make(chan *engine.Engine, 1)
	u.engineOf(engines)
	u.start()
	u.waitFor("Serving until interrupted")
	eng := <-engines
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := u.control()

	// mini is a core on loopback. Its server's certificate is its own root.
	other := notify.OpenPushStore(filepath.Join(t.TempDir(), "push.json"), time.Now)
	public, private, err := other.Keys()
	if err != nil {
		t.Fatal(err)
	}
	const miniToken = "s3cret-from-mini"
	var joined atomic.Pointer[map[string]string]
	var unlinked atomic.Int32
	var rootPEM []byte
	mini := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/link/v1/root":
			w.Write(rootPEM)
		case "POST /api/link/v1/join":
			var in map[string]string
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			joined.Store(&in)
			json.NewEncoder(w).Encode(map[string]any{"core": "core-mini", "machine": "mini", "token": miniToken,
				"vapid": map[string]string{"public": public, "private": private}})
		case "POST /api/link/v1/unlink":
			if r.Header.Get("Authorization") == "Bearer "+miniToken {
				unlinked.Add(1)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(mini.Close)
	rootPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: mini.Certificate().Raw})
	print := sha256.Sum256(mini.Certificate().Raw)

	if info, err := c.LinkInfo(ctx); err != nil || info.Linked {
		t.Fatalf("LinkInfo at first = %+v, %v", info, err)
	}
	_, err = c.Unlink(ctx)
	if m, ok := report.As(err); !ok || m.Code != report.LinkNone {
		t.Errorf("Unlink with no link = %v", err)
	}

	secrets := []string{miniToken, private}
	quiet := func(what string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range secrets {
			if bytes.Contains(data, []byte(s)) {
				t.Errorf("%s holds a secret: %s", what, data)
			}
		}
	}
	state := func() control.LinkInfo {
		t.Helper()
		info, err := c.LinkInfo(ctx)
		if err != nil {
			t.Fatal(err)
		}
		st, err := c.Status(ctx)
		if err != nil {
			t.Fatal(err)
		}
		quiet("GET /v1/link", info)
		quiet("status", st)
		return info
	}

	// An open app asks again each time that it is told to, and has the new answer.
	st, err := c.State(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stream, _, err := c.Events(ctx, st.Seq)
	if err != nil {
		t.Fatal(err)
	}
	var told []string
	toldOf := func(when string, want ...string) {
		t.Helper()
		// What comes before this has come once it has.
		last := "the last one of " + when
		eng.Events().Publish(engine.Event{Message: last})
		for e := range stream {
			if e.Kind == control.KindConfig {
				info, err := c.LinkInfo(ctx)
				if err != nil {
					t.Fatal(err)
				}
				status, err := c.Status(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if linked := status.Link != nil; linked != info.Linked {
					t.Errorf("%s: status has the link %v, GET /v1/link %v", when, linked, info.Linked)
				}
				told = append(told, strings.TrimSpace(fmt.Sprintf("%s %v", info.Machine, info.Joined)))
			}
			if e.Event != nil && e.Event.Message == last {
				break
			}
		}
		if !slices.Equal(told, want) {
			t.Errorf("%s: told of %q, want %q", when, told, want)
		}
	}

	// This core joins mini.
	info, err := c.JoinLink(ctx, mini.URL+"/link#K7Q2MFXD."+hex.EncodeToString(print[:]))
	if err != nil || !info.Linked || info.Machine != "mini" || info.URL != mini.URL || !info.Joined || info.LastSeen.IsZero() {
		t.Fatalf("JoinLink = %+v, %v", info, err)
	}
	toldOf("linked", "mini true")
	sent := *joined.Load()
	secrets = append(secrets, sent["token"])
	if sent["code"] != "K7Q2MFXD" || sent["core"] == "" || sent["url"] != "https://nearhost.lab.example.dev:"+strconv.Itoa(u.webPort) || !strings.Contains(sent["root"], "BEGIN CERTIFICATE") || sent["token"] == "" {
		t.Errorf("mini was sent the wrong things: url %s, core %s", sent["url"], sent["core"])
	}
	if got := state(); !got.Linked || got.Machine != "mini" {
		t.Errorf("LinkInfo = %+v, want mini", got)
	}
	if told, err := c.Unlink(ctx); err != nil || !told || unlinked.Load() != 1 {
		t.Errorf("Unlink = %v, %v, and mini was told %d times", told, err, unlinked.Load())
	}

	toldOf("unlinked", "mini true", "false")
	if _, err := c.JoinLink(ctx, mini.URL+"/link#K7Q2MFXD."+strings.Repeat("0", 64)); err == nil {
		t.Error("linked with a core of another certificate")
	}
	toldOf("after a join that failed", "mini true", "false")

	// And mini joins this core, at the network host.
	code, err := c.NewLinkCode(ctx)
	if err != nil {
		t.Fatal(err)
	}
	id := link.CodeIn(code.URL)
	if st, err := c.LinkCodeState(ctx, id); err != nil || st.Linked || st.Expired {
		t.Errorf("LinkCodeState at first = %+v, %v", st, err)
	}
	leto := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(u.webPort)))
		},
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true,
	}}
	body, _ := json.Marshal(map[string]string{"code": id, "core": "core-mini", "machine": "mini", "url": mini.URL, "root": string(rootPEM), "token": miniToken})
	resp, err := leto.Post("https://nearhost.lab.example.dev:"+strconv.Itoa(u.webPort)+link.Prefix+"/join", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var out struct {
		Machine, Token string
		VAPID          struct{ Public, Private string }
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(answer, &out) != nil || out.Token == "" || out.VAPID.Private == "" || out.VAPID.Public == public {
		t.Fatalf("POST /join = %d, for %s", resp.StatusCode, out.Machine)
	}
	secrets = append(secrets, out.Token, out.VAPID.Private, id)
	if st, err := c.LinkCodeState(ctx, id); err != nil || !st.Linked || st.Machine != "mini" {
		t.Errorf("LinkCodeState = %+v, %v, want linked with mini", st, err)
	}
	if got := state(); !got.Linked || got.Joined || got.Machine != "mini" {
		t.Errorf("LinkInfo = %+v, want mini, which joined", got)
	}
	toldOf("joined", "mini true", "false", "mini false")

	// The user is told once mini calls, and that is the only link they are told of.
	hello := func() {
		t.Helper()
		r, err := http.NewRequest("POST", "https://nearhost.lab.example.dev:"+strconv.Itoa(u.webPort)+link.Prefix+"/hello", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+out.Token)
		resp, err := leto.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("POST /hello = %d", resp.StatusCode)
		}
	}
	hello()
	hello()
	links := func() (out []notify.Seen) {
		t.Helper()
		list, err := c.Notifications(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range list.Notifications {
			if n.Event == notify.EventDevices {
				out = append(out, n)
			}
		}
		return out
	}
	testutil.WaitUntil(t, 10*time.Second, func() bool { return len(links()) > 0 }, "the link to be told of")
	own := notify.Source{Kind: notify.FromNearhost, Name: cmp.Or(eng.MachineName(), "this machine")}
	if got := links(); len(got) != 1 || got[0].Title != "mini was linked" || got[0].Link != "/machine" || got[0].Priority != notify.Normal || got[0].Source != own {
		t.Errorf("told of %+v, want that mini was linked, from %+v", got, own)
	}
	if err := u.stop(); err != nil {
		t.Fatalf("up returned %v", err)
	}
	for _, s := range secrets {
		if strings.Contains(u.out.String(), s) {
			t.Error("the output holds a secret")
		}
	}
	if path, err := config.LinkPath(); err != nil {
		t.Error(err)
	} else if _, err := os.Stat(path); err != nil {
		t.Errorf("the link is not kept: %v", err)
	}
}

// A core that doesn't know its machine's name isn't called by its address.
func TestJoinedNotificationWithoutAName(t *testing.T) {
	if got := joinedNotification("leto", "", "id").Title; got != "Another Nearhost was linked" {
		t.Errorf("the title is %q", got)
	}
}

// This machine comes first, as its own notifications name it, and the servers
// after it in the config's order, whatever ssh says of them.
func TestLinkMachines(t *testing.T) {
	servers := []config.Server{{Name: "studio", SSHHost: "ecs@mini"}, {Name: "away", SSHHost: "away"}, {Name: "hera", SSHHost: "hera"}}
	keys := func(_ context.Context, host string) ([]string, error) {
		if host == "away" {
			return nil, errors.New("ssh -G failed")
		}
		return []string{"ssh-ed25519 " + host}, nil
	}
	got, err := linkMachines(t.Context(), "leto", servers, keys)
	if err == nil {
		t.Error("nothing says that a server's keys are missing")
	}
	if len(got) != 4 || got[0].Name != "leto" || got[1].Name != "studio" || got[2].Name != "away" || got[3].Name != "hera" ||
		!slices.Equal(got[1].Keys, []string{"ssh-ed25519 ecs@mini"}) || got[2].Keys != nil || !got[2].KeysUnknown || got[1].KeysUnknown || got[3].KeysUnknown || !slices.Equal(got[3].Keys, []string{"ssh-ed25519 hera"}) {
		t.Errorf("the machines are %+v", got)
	}
	if got, err := linkMachines(t.Context(), "", nil, keys); err != nil || len(got) != 1 || got[0].Name != "this machine" {
		t.Errorf("with no name = %+v, %v, want what its notifications say", got, err)
	}
}

// linkedNotes is the service of a core whose link.json is p.
func linkedNotes(t *testing.T, p link.Peer, hub *control.Hub) *notifications {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t, "nh"))
	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := link.OpenFile(path).Save(p); err != nil {
		t.Fatal(err)
	}
	notes, _, err := openNotifications(true, new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store]), hub)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notes.Close)
	return notes
}

func TestLinkInfoSaysThatTheKeysDiffer(t *testing.T) {
	p := link.Peer{Core: "c", Machine: "mini", URL: "https://nearhost.lab.example.dev", Token: "s3cret", PushKey: "another"}
	o := &coreOps{notes: linkedNotes(t, p, control.NewHub())}
	info, err := o.LinkInfo()
	if err != nil || !info.Linked || info.Machine != "mini" || !strings.Contains(info.Problem, "different push keys") || !strings.Contains(info.Problem, "nearhost unlink") || strings.Contains(info.Problem, "s3cret") {
		t.Errorf("LinkInfo = %+v, %v", info, err)
	}
	if p.PushKey, err = o.notes.push.PublicKey(); err != nil {
		t.Fatal(err)
	}
	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := link.OpenFile(path).Save(p); err != nil {
		t.Fatal(err)
	}
	if info, err := o.LinkInfo(); err != nil || info.Problem != "" {
		t.Errorf("once they agree LinkInfo = %+v, %v", info, err)
	}
}

// A token made on the other core is listed there, and removing it says so,
// with this core running or not.
func TestRemovingTheOtherCoresToken(t *testing.T) {
	notes := linkedNotes(t, link.Peer{Core: "c", Machine: "mini", URL: "https://nearhost.lab.example.dev", Token: "s3cret"}, control.NewHub())
	if err := notes.tokens.SetPeer([]notify.TokenHash{{Name: "backup", Hash: strings.Repeat("ab", 32)}}, "digest"); err != nil {
		t.Fatal(err)
	}
	o := &coreOps{notes: notes}
	if list, err := o.NotifyTokens(); err != nil || len(list) != 0 {
		t.Errorf("NotifyTokens = %v, %v, want none", list, err)
	}
	for what, err := range map[string]error{
		"running": o.RemoveNotifyToken("backup"),
		"stopped": fileTokens{notes.tokens}.RemoveNotifyToken(t.Context(), "backup"),
	} {
		m, ok := report.As(err)
		if !ok || m.Code != report.LinkOtherToken || !strings.Contains(m.Title, "mini") || len(m.Fix) != 1 || m.Fix[0].Command != "nearhost notify token remove backup" {
			t.Errorf("%s: %v", what, err)
		}
	}
}

// What the other core says is read reaches the open apps as what is read here
// does.
func TestReadOnTheOtherCoreIsPublished(t *testing.T) {
	hub := control.NewHub()
	p := link.Peer{Core: "c", Machine: "mini", URL: "https://nearhost.lab.example.dev", Token: "s3cret"}
	notes := linkedNotes(t, p, hub)
	r, err := notes.Send(t.Context(), notify.Source{Kind: notify.FromMachine, Name: "leto"}, notify.Input{Title: "Disk full"})
	if err != nil {
		t.Fatal(err)
	}
	runDir := testutil.TempDir(t, "nh")
	srv, err := control.Listen(control.SocketPath(runDir), infoCore{}, hub)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	client, err := control.Dial(runDir)
	if err != nil {
		t.Fatal(err)
	}
	stream, _, err := client.Events(t.Context(), hub.Seq())
	if err != nil {
		t.Fatal(err)
	}
	if err := notes.ApplyOwn([]string{r.ID}, nil, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case e := <-stream:
		if e.Kind != control.KindRead || !slices.Equal(e.IDs, []string{r.ID}) {
			t.Errorf("published %+v", e)
		}
	case <-time.After(10 * time.Second):
		t.Error("nothing was published")
	}
}

// The list and the stream give a request of the other core's with that core's
// address, and say which machine it is from.
func TestNotificationsOfTheOtherCore(t *testing.T) {
	hub := control.NewHub()
	p := link.Peer{Core: "c", Machine: "mini", URL: "https://nearhost.mini.example.dev:6327", Token: "s3cret"}
	notes := linkedNotes(t, p, hub)
	runDir := testutil.TempDir(t, "nh")
	srv, err := control.Listen(control.SocketPath(runDir), infoCore{}, hub)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	client, err := control.Dial(runDir)
	if err != nil {
		t.Fatal(err)
	}
	stream, _, err := client.Events(t.Context(), hub.Seq())
	if err != nil {
		t.Fatal(err)
	}
	theirs := notify.Shared{Notification: notify.Notification{
		ID: "a", Title: "A request", Link: "/approve/a1", Approval: "a1", Priority: notify.High, Core: p.Core,
		Source: notify.Source{Kind: notify.FromNearhost, Name: "mini"}, Created: time.Now(),
	}}
	if err := notes.ApplyPeer(p.Core, []notify.Shared{theirs}, "digest"); err != nil {
		t.Fatal(err)
	}
	want := func(what string, n notify.Seen) {
		t.Helper()
		if n.ID != "a" || n.Link != p.URL+"/approve/a1" || n.Approval != "" || n.From != "mini" {
			t.Errorf("%s = %+v", what, n)
		}
	}
	select {
	case e := <-stream:
		if e.Kind != control.KindNotification || e.Notification == nil {
			t.Fatalf("published %+v", e)
		}
		want("published", *e.Notification)
	case <-time.After(10 * time.Second):
		t.Fatal("nothing was published")
	}
	list := (&coreOps{notes: notes}).Notifications()
	if len(list) != 1 {
		t.Fatalf("listed %+v", list)
	}
	want("listed", list[0])
}

// The link answers before the API does and until after it. Between the two the
// API refuses what it takes for no credential, which the other core would take
// for a link that has ended.
func TestTheLinkIsServedWheneverTheAPIIs(t *testing.T) {
	var mu sync.Mutex
	var order []string
	note := func(what string, set bool) {
		mu.Lock()
		defer mu.Unlock()
		order = append(order, fmt.Sprint(what, " ", set))
	}
	wasAPI, wasLink := setAPI, setLink
	t.Cleanup(func() { setAPI, setLink = wasAPI, wasLink })
	setAPI = func(h http.Handler) { note("api", h != nil); wasAPI(h) }
	setLink = func(h http.Handler) { note("link", h != nil); wasLink(h) }
	u := newUpRun(t, &config.Config{Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)}})
	u.noHosts = true
	u.start()
	u.waitFor("Serving until interrupted")
	u.stop()
	mu.Lock()
	defer mu.Unlock()
	if len(order) < 4 || order[0] != "link true" || order[1] != "api true" || order[2] != "api false" || slices.Index(order, "link false") < 3 {
		t.Errorf("the order was %v", order)
	}
}

// leavingMini is the core that a core of these tests is linked with. It gets
// what that one says as it leaves.
type leavingMini struct {
	left chan bool // whether each was for good
	hang atomic.Bool
}

// linkToMini links the core that u is about to start with a core on loopback.
func linkToMini(t *testing.T) *leavingMini {
	t.Helper()
	m := &leavingMini{left: make(chan bool, 4)}
	ended := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method+" "+r.URL.Path != "POST /api/link/v1/leaving" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var in map[string]bool
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in) != 1 || r.Header.Get("Authorization") != "Bearer s3cret" {
			t.Errorf("POST /leaving: %v, %v", in, err)
		}
		m.left <- in["forGood"]
		if m.hang.Load() {
			<-ended
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(func() { close(ended); srv.Close() })
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := link.OpenFile(path).Save(link.Peer{Core: "core-mini", Machine: "mini", URL: srv.URL, RootPEM: string(root), Token: "s3cret", Accepts: "x"}); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *leavingMini) want(t *testing.T, forGood bool) {
	t.Helper()
	select {
	case got := <-m.left:
		if got != forGood {
			t.Errorf("mini was told that the core left for good: %v, want %v", got, forGood)
		}
	case <-time.After(10 * time.Second):
		t.Error("mini wasn't told that the core left")
	}
	if len(m.left) != 0 {
		t.Error("mini was told twice")
	}
}

// `nearhost stop` is for good. A signal isn't, and nor is a stop that an update
// or an older client asks for.
func TestCoreSaysHowItLeaves(t *testing.T) {
	for what, tc := range map[string]struct {
		stop    func(t *testing.T, u *upRun)
		forGood bool
	}{
		"nearhost stop": {func(t *testing.T, u *upRun) {
			var out syncBuffer
			if err := executeInto(context.Background(), &out, newStopCmd(), "stop"); err != nil || out.String() != "Stopped.\n" {
				t.Errorf("stop: %v, output %q", err, out.String())
			}
		}, true},
		"a signal": {func(_ *testing.T, u *upRun) { u.cancel() }, false},
		"an update": {func(t *testing.T, u *upRun) {
			if err := u.control().Stop(context.Background()); err != nil {
				t.Error(err)
			}
		}, false},
	} {
		t.Run(what, func(t *testing.T) {
			u := newUpRun(t, &config.Config{})
			u.noHosts = true
			mini := linkToMini(t)
			u.startDaemon("--started-by", "detached")
			u.waitForLog("Nothing is being served.\n")
			tc.stop(t, u)
			if err := u.exited(); err != nil {
				t.Fatalf("daemon returned %v; log:\n%s", err, u.coreLog())
			}
			mini.want(t, tc.forGood)
		})
	}
}

// The other core hangs, and the core stops all the same.
func TestCoreLeavesOneThatHangs(t *testing.T) {
	u := newUpRun(t, &config.Config{})
	u.noHosts = true
	mini := linkToMini(t)
	u.startDaemon("--started-by", "detached")
	u.waitForLog("Nothing is being served.\n")
	mini.hang.Store(true)
	done := u.done
	began := time.Now()
	u.cancel()
	err := <-done
	took := time.Since(began)
	done <- err // for exited
	if err := u.exited(); err != nil {
		t.Fatalf("daemon returned %v; log:\n%s", err, u.coreLog())
	}
	// One call to mini is cut short after a second. A call with the time that
	// calls otherwise have would take 5.
	if took > 4*time.Second {
		t.Errorf("the shutdown took %v", took)
	}
	mini.want(t, false)
}

func TestLinkWatchIsKept(t *testing.T) {
	p := link.Peer{Core: "c", Machine: "mini", URL: "https://nearhost.lab.example.dev", Token: "s3cret"}
	o := &coreOps{notes: linkedNotes(t, p, control.NewHub())}
	if info, err := o.LinkInfo(); err != nil || !info.Watch {
		t.Errorf("LinkInfo at first = %+v, %v, want it watched", info, err)
	}
	for _, on := range []bool{false, true} {
		if info, err := o.SetLinkWatch(on); err != nil || info.Watch != on || !info.Linked {
			t.Errorf("SetLinkWatch(%v) = %+v, %v", on, info, err)
		}
		if info, err := o.LinkInfo(); err != nil || info.Watch != on {
			t.Errorf("LinkInfo after SetLinkWatch(%v) = %+v, %v", on, info, err)
		}
	}
	if _, err := o.Unlink(); err != nil {
		t.Fatal(err)
	}
	if info, err := o.LinkInfo(); err != nil || info.Watch {
		t.Errorf("LinkInfo with no link = %+v, %v", info, err)
	}
	_, err := o.SetLinkWatch(false)
	if m, ok := report.As(err); !ok || m.Code != report.LinkNone {
		t.Errorf("SetLinkWatch with no link = %v", err)
	}
}

// The other core answers, but knows of no link.
func TestLinkInfoSaysThatTheOtherCoreHasNoLink(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		report.WriteProblem(w, report.Errorf(report.LinkNotLinked, "Not linked."), nil)
	}))
	t.Cleanup(srv.Close)
	root := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	p := link.Peer{Core: "c", Machine: "mini", URL: srv.URL, RootPEM: string(root), Token: "s3cret"}
	o := &coreOps{notes: linkedNotes(t, p, control.NewHub())}
	o.notes.link.Start(func(context.Context) ([]link.Machine, error) { return []link.Machine{{Name: "leto"}}, nil })
	var info control.LinkInfo
	testutil.WaitUntil(t, 10*time.Second, func() bool {
		var err error
		info, err = o.LinkInfo()
		return err == nil && info.Problem != ""
	}, "a problem")
	if !info.Linked || !strings.Contains(info.Problem, "mini") || !strings.Contains(info.Problem, "isn't linked with leto any more") || !strings.Contains(info.Problem, "nearhost unlink") || strings.Contains(info.Problem, srv.URL) {
		t.Errorf("LinkInfo = %+v", info)
	}
}
