package cli

import (
	"bufio"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/firewall"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/transport"
)

// A push could reach a paired device that has subscribed whenever the config
// turns networked mode on, listening or not, whether the core holds the
// devices store open or only the file is there. No push is made.
func TestNotificationsReachPairedDevicesOfANetworkedCore(t *testing.T) {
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
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path, err := config.PushPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := notify.OpenPushStore(path, time.Now).Subscribe(list[0].ID, notify.Subscription{
		Endpoint: "https://web.push.apple.com/test",
		P256dh:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
	}); err != nil {
		t.Fatal(err)
	}

	networked := &config.Config{Network: &config.Network{Domain: "lab.example.dev", Certificates: "ca"}}
	open := func(onAtStart bool) (*notifications, *atomic.Pointer[engine.Engine], *atomic.Pointer[devices.Store]) {
		t.Helper()
		eng, paired := new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store])
		notes, problem, err := openNotifications(onAtStart, eng, paired, control.NewHub())
		if err != nil || problem != nil {
			t.Fatalf("openNotifications: %v, %v", problem, err)
		}
		t.Cleanup(notes.Close)
		return notes, eng, paired
	}

	// Before there is an engine, the config read at start says.
	off, _, _ := open(false)
	if off.CanPush() {
		t.Error("CanPush with networked mode off and no engine")
	}
	result, err := off.Send(context.Background(), notify.Source{Kind: notify.FromMachine, Name: "mini"}, notify.Input{Title: "t"})
	if err != nil || result.Reason != notify.ReasonNotNetworked {
		t.Errorf("a send with networked mode off = %+v, %v, want not-networked", result, err)
	}
	notes, eng, paired := open(true)
	if !notes.CanPush() {
		t.Error("no CanPush with networked mode on in the config and no engine yet")
	}

	// Then the engine says, as the config may change. One with no page does
	// not listen, but its pushes still go out.
	eng.Store(engine.New(&config.Config{}, engine.Options{WebPort: 6327}))
	if notes.CanPush() {
		t.Error("CanPush after networked mode was turned off")
	}
	deaf := engine.New(networked, engine.Options{})
	if ns := deaf.NetworkState(); !ns.On || ns.Listening {
		t.Fatalf("NetworkState = %+v, want on and not listening", ns)
	}
	eng.Store(deaf)
	if !notes.CanPush() {
		t.Error("no CanPush on a networked core that does not listen, with only devices.json to read")
	}
	paired.Store(store)
	if !notes.CanPush() {
		t.Error("no CanPush with the store open")
	}
	if err := store.Revoke("iPad"); err != nil {
		t.Fatal(err)
	}
	if notes.CanPush() {
		t.Error("CanPush to a revoked device")
	}
}

// A running core takes notifications on its agent socket, keeps them in the
// data directory as made on this install, and says at start when the history
// there couldn't be used.
func TestCoreTakesNotifications(t *testing.T) {
	u := newUpRun(t, &config.Config{Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)}})
	u.noHosts = true
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	path, err := config.NotificationsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a history"), 0o600); err != nil {
		t.Fatal(err)
	}
	home := agentHome(t)
	// By the engine's shutdown the agents' socket has gone, so a send made
	// while the core stops is refused at once.
	var answersInShutdown atomic.Bool
	u.adjust = func(b *upBackend) {
		b.agents = fakeAgents(home)
		shutdown := b.shutdown
		b.shutdown = func(eng *engine.Engine, ctx context.Context) error {
			answersInShutdown.Store(agentapi.Answers(agentSocket(home, "k3f9q2")))
			return shutdown(eng, ctx)
		}
	}
	u.start()
	u.waitFor("Serving until interrupted")
	u.waitFor("Notifications go on")
	u.waitFor(path + ".bad")

	f := transport.AgentForward{Local: agentSocket(home, "k3f9q2")}
	if out := getAgentJSON(t, f, "/v1"); out["push"] != false {
		t.Errorf("GET /v1: %v", out)
	}
	resp, err := agentClient(f).Post("http://nearhost/v1/notifications", "application/json", strings.NewReader(`{"id": "n1", "title": "Build done"}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST = %d %s", resp.StatusCode, body)
	}
	if err := u.stop(); err != nil {
		t.Fatalf("up returned %v; output:\n%s", err, u.out.String())
	}
	if answersInShutdown.Load() {
		t.Error("the agents' socket still answered during the engine's shutdown")
	}
	if n := strings.Count(u.out.String(), "Notifications go on"); n != 1 {
		t.Errorf("the history warning was printed %d times, want once:\n%s", n, u.out.String())
	}
	id, err := config.InstallID()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := notify.OpenStore(path, time.Now).Get("n1")
	if !ok || got.Title != "Build done" || got.Core != id || got.Reason != notify.ReasonNotNetworked {
		t.Errorf("kept %+v, %v, want it made on %s", got, ok, id)
	}
}

// A run that sets a bad history aside and then fails to start still says so,
// as no later run will find anything wrong.
func TestCoreThatFailsToStartSaysTheHistoryWasSetAside(t *testing.T) {
	u := newUpRun(t, &config.Config{Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)}})
	u.noHosts = true
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	path, err := config.NotificationsPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not a history"), 0o600); err != nil {
		t.Fatal(err)
	}
	b := u.backend()
	b.start = startFailing(errors.New("the start failed"))
	out, err := execute(t, newUpCmd(b), u.args()...)
	if err == nil {
		t.Fatalf("up succeeded:\n%s", out)
	}
	if n := strings.Count(out, "Notifications go on"); n != 1 {
		t.Errorf("the history warning was printed %d times, want once:\n%s", n, out)
	}
}

// Each notification streams to the clients, who find it in the history as
// they see it, with the unread count in the state. Marking it read tells
// them too.
func TestCoreStreamsNotifications(t *testing.T) {
	u := newUpRun(t, &config.Config{Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)}})
	u.noHosts = true
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	home := agentHome(t)
	u.adjust = func(b *upBackend) { b.agents = fakeAgents(home) }
	u.start()
	u.waitFor("Serving until interrupted")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := u.control()
	envs, _, err := c.Events(ctx, u.hubSeq(t))
	if err != nil {
		t.Fatal(err)
	}
	next := func(kind string) control.Envelope {
		t.Helper()
		for e := range envs {
			if e.Kind == kind {
				return e
			}
		}
		t.Fatalf("the stream ended before an envelope of kind %s", kind)
		return control.Envelope{}
	}
	wantUnread := func(n int) {
		t.Helper()
		if st, err := c.State(ctx); err != nil || st.Unread != n {
			t.Errorf("State has %d unread, %v, want %d", st.Unread, err, n)
		}
	}

	wantUnread(0)
	f := transport.AgentForward{Local: agentSocket(home, "k3f9q2")}
	resp, err := agentClient(f).Post("http://nearhost/v1/notifications", "application/json", strings.NewReader(`{"id": "n1", "title": "Build done"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	e := next(control.KindNotification)
	list, err := c.Notifications(ctx)
	if err != nil || list.Unread != 1 || len(list.Notifications) != 1 {
		t.Fatalf("Notifications = %+v, %v, want one, unread", list, err)
	}
	if n := e.Notification; n == nil || n.ID != "n1" || n.Title != "Build done" || !reflect.DeepEqual(*n, list.Notifications[0]) {
		t.Errorf("the envelope has %+v, want the record %+v", n, list.Notifications[0])
	}
	wantUnread(1)
	if err := c.MarkNotificationsRead(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if e := next(control.KindRead); !slices.Equal(e.IDs, []string{"n1"}) {
		t.Errorf("the read envelope has %q, want n1", e.IDs)
	}
	wantUnread(0)
}

// A device's pushes, from its app's first look to its revocation. The list of
// devices says how they go without telling the endpoint, and a revoked
// device leaves nothing in push.json.
func TestDevicePushes(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t, "nh"))
	store, err := openDevices()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"iPad", "iPhone"} {
		if _, err := store.Pair(store.NewPairCode().Code, name, "192.168.77.9"); err != nil {
			t.Fatal(err)
		}
	}
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	id := list[0].ID
	eng, paired := new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store])
	notes, _, err := openNotifications(true, eng, paired, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notes.Close)
	o := &coreOps{devices: store, notes: notes}

	info, err := o.PushInfo(id)
	if err != nil || !info.Available || info.PublicKey == "" || info.Endpoint != "" || info.Settings.Off == nil || info.Settings.Muted == nil ||
		!slices.Equal(info.Events, []string{"requests", "opened", "projects", "problems", "devices"}) {
		t.Fatalf("PushInfo before subscribing = %+v, %v", info, err)
	}
	if err := o.SetPushSettings(id, notify.Settings{Off: []string{"opened"}}); err != nil {
		t.Fatal(err)
	}
	pushOf := func(i int) *control.DevicePush {
		t.Helper()
		infos, err := o.Devices()
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(infos)
		if err != nil || strings.Contains(string(data), "secret") {
			t.Fatalf("Devices = %s, %v, want no endpoint", data, err)
		}
		return infos[i].Push
	}
	if p := pushOf(0); p != nil {
		t.Errorf("push of a device that never subscribed = %+v, want none", p)
	}

	const endpoint = "https://web.push.apple.com/secret"
	if err := o.SubscribePush(id, testSubscription(t, endpoint), false); err != nil {
		t.Fatal(err)
	}
	if info, err := o.PushInfo(id); err != nil || info.Endpoint != endpoint || !slices.Equal(info.Settings.Off, []string{"opened"}) {
		t.Errorf("PushInfo = %+v, %v, want its endpoint and settings", info, err)
	}
	if p := pushOf(0); p == nil || !p.Subscribed || p.Confirmed.IsZero() {
		t.Errorf("push of a subscribed device = %+v", p)
	}
	if p := pushOf(1); p != nil {
		t.Errorf("push of the other device = %+v, want none", p)
	}
	if err := o.UnsubscribePush(id); err != nil {
		t.Fatal(err)
	}
	if p := pushOf(0); p == nil || p.LastError != "" {
		t.Errorf("push of a device that unsubscribed = %+v, want no error", p)
	}
	if err := o.SubscribePush(id, testSubscription(t, endpoint), false); err != nil {
		t.Fatal(err)
	}
	if err := notes.push.Gone(id, endpoint); err != nil {
		t.Fatal(err)
	}
	if p := pushOf(0); p == nil || !strings.Contains(p.LastError, "ended") {
		t.Errorf("push of a device whose subscription ended = %+v, want why", p)
	}
	if p := pushOf(0); p == nil || p.Subscribed || p.Confirmed.IsZero() {
		t.Errorf("push of a device that unsubscribed = %+v, want it not subscribed, and when it was", p)
	}

	// The engine's answer is the service's too.
	eng.Store(engine.New(&config.Config{}, engine.Options{}))
	if info, err := o.PushInfo(id); err != nil || info.Available {
		t.Errorf("PushInfo with networked mode off = %+v, %v, want it not available", info, err)
	}
	if r, err := o.TestPush(context.Background(), id); err != nil || r.Reason != notify.ReasonNotNetworked {
		t.Errorf("TestPush with networked mode off = %+v, %v", r, err)
	}

	if err := o.RevokeDevice("iPad"); err != nil {
		t.Fatal(err)
	}
	path, err := config.PushPath()
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), id) {
		t.Errorf("push.json still has the revoked device (%v)", err)
	}

	// A write that passed the gate before the revocation, and ends after it,
	// leaves nothing either.
	for name, write := range map[string]func() error{
		"SubscribePush":   func() error { return o.SubscribePush(id, testSubscription(t, endpoint), false) },
		"SetPushSettings": func() error { return o.SetPushSettings(id, notify.Settings{Off: []string{"opened"}}) },
	} {
		if m, ok := report.As(write()); !ok || m.Code != report.NotifyDeviceNeeded {
			t.Errorf("%s of a revoked device = %v, want %s", name, m, report.NotifyDeviceNeeded)
		}
		if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), id) {
			t.Errorf("%s of a revoked device was kept (%v)", name, err)
		}
	}
}

// testSubscription is one a browser could give for endpoint.
func testSubscription(t *testing.T, endpoint string) notify.Subscription {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return notify.Subscription{
		Endpoint: endpoint,
		P256dh:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(make([]byte, 16)),
	}
}

// A core forgets, as it starts, the pushes of a device revoked while none ran,
// even with networked mode off. When it can't read which devices are paired
// it forgets none.
func TestCoreForgetsRevokedDevicesAtStart(t *testing.T) {
	for _, readable := range []bool{true, false} {
		t.Run(fmt.Sprintf("readable=%v", readable), func(t *testing.T) {
			u := newUpRun(t, &config.Config{Projects: []config.Project{localProject("web", testutil.Upstream(t, "web"), true)}})
			u.noHosts = true
			t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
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
			path, err := config.PushPath()
			if err != nil {
				t.Fatal(err)
			}
			push := notify.OpenPushStore(path, time.Now)
			for _, id := range []string{list[0].ID, "revoked"} {
				if err := push.Subscribe(id, testSubscription(t, "https://web.push.apple.com/"+id)); err != nil {
					t.Fatal(err)
				}
			}
			if !readable {
				devicesPath, err := config.DevicesPath()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(devicesPath, []byte("not devices"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			u.start()
			u.waitFor("Serving until interrupted")
			if err := u.stop(); err != nil { // which waits for the pruning
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), list[0].ID) || strings.Contains(string(data), "revoked") == readable {
				t.Errorf("push.json has the paired device: %v, the revoked one: %v",
					strings.Contains(string(data), list[0].ID), strings.Contains(string(data), "revoked"))
			}
		})
	}
}

// A push file that can't be read is said to the app that asks, but doesn't
// keep the user from listing and revoking devices.
func TestDevicesWithABrokenPushFile(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t, "nh"))
	path, err := config.PushPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := openDevices()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Pair(store.NewPairCode().Code, "iPad", "192.168.77.9"); err != nil {
		t.Fatal(err)
	}
	notes, _, err := openNotifications(true, new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store]), control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notes.Close)
	o := &coreOps{devices: store, notes: notes}
	_, err = o.PushInfo("any")
	if m, ok := report.As(err); !ok || m.Code != report.NotifyPushFile {
		t.Errorf("PushInfo = %v, want %s", err, report.NotifyPushFile)
	}
	if list, err := o.Devices(); err != nil || len(list) != 1 || list[0].Push != nil {
		t.Errorf("Devices = %+v, %v, want the iPad", list, err)
	}
	if err := o.RevokeDevice("iPad"); err != nil {
		t.Errorf("RevokeDevice = %v", err)
	}
}

// A running, networked core makes a token on its control socket, and takes
// what is sent with it at the network host, in either format, until the token
// is removed.
func TestCoreTakesNotificationsWithAToken(t *testing.T) {
	// Windows has the core wait for its firewall rule before it listens.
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
	u.start()
	u.waitFor("Serving until interrupted")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := u.control()

	if list, err := c.NotifyTokens(ctx); err != nil || len(list) != 0 {
		t.Fatalf("NotifyTokens at first = %v, %v", list, err)
	}
	token, err := c.AddNotifyToken(ctx, "server")
	if err != nil || token == "" {
		t.Fatalf("AddNotifyToken: %v", err)
	}
	_, err = c.AddNotifyToken(ctx, "server")
	if m, ok := report.As(err); !ok || m.Code != report.NotifyTokenExists {
		t.Errorf("a second AddNotifyToken: %v", err)
	}
	if list, err := c.NotifyTokens(ctx); err != nil || len(list) != 1 || list[0].Name != "server" || list[0].Created.IsZero() || !list[0].LastUsed.IsZero() {
		t.Errorf("NotifyTokens = %+v, %v, want one never used", list, err)
	}

	const host = "nearhost.lab.example.dev"
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(u.webPort))
	// send writes a request as raw bytes, as a client that sends Latin-1
	// headers does, and returns the status.
	send := func(path, headers, body string) int {
		t.Helper()
		// The core's own CA signed the certificate; what is under test is
		// what is sent.
		conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: host, InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(20 * time.Second))
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: %s:%d\r\nConnection: close\r\nAuthorization: Bearer %s\r\n%sContent-Length: %d\r\n\r\n%s",
			path, host, u.webPort, token, headers, len(body), body)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := send("/ntfy/alerts", "Title: B\xfcro\r\n", "exit 1"); code != http.StatusOK {
		t.Errorf("POST /ntfy/alerts = %d", code)
	}
	if code := send("/api/v1/notifications", "Content-Type: application/json\r\n", `{"title": "Build done", "app": "ci"}`); code != http.StatusOK {
		t.Errorf("POST /api/v1/notifications = %d", code)
	}
	if code := send("/api/v1/push/test", "Content-Type: application/json\r\n", "{}"); code != http.StatusUnauthorized {
		t.Errorf("POST /api/v1/push/test with a sender's token = %d, want 401", code)
	}
	list, err := c.Notifications(ctx)
	if err != nil || len(list.Notifications) != 2 {
		t.Fatalf("Notifications = %+v, %v, want two", list, err)
	}
	for i, want := range []notify.Notification{{Title: "Build done", App: "ci"}, {Title: "Büro", App: "alerts", Body: "exit 1"}} {
		n := list.Notifications[i]
		if n.Title != want.Title || n.App != want.App || n.Body != want.Body || n.Source != (notify.Source{Kind: notify.FromToken, Name: "server"}) {
			t.Errorf("notification %d = %+v, want %+v from the token", i, n, want)
		}
	}
	if list, err := c.NotifyTokens(ctx); err != nil || len(list) != 1 || list[0].LastUsed.IsZero() {
		t.Errorf("NotifyTokens = %+v, %v, want it used", list, err)
	}

	if err := c.RemoveNotifyToken(ctx, "server"); err != nil {
		t.Fatal(err)
	}
	if code := send("/ntfy/alerts", "", "x"); code != http.StatusUnauthorized {
		t.Errorf("a send with a removed token = %d, want 401", code)
	}
	if m, ok := report.As(c.RemoveNotifyToken(ctx, "server")); !ok || m.Code != report.NotifyTokenUnknown {
		t.Errorf("a second RemoveNotifyToken: %v", m)
	}
	if err := u.stop(); err != nil {
		t.Fatalf("up returned %v", err)
	}
	if strings.Contains(u.out.String(), token) {
		t.Error("the output holds the token")
	}
}
