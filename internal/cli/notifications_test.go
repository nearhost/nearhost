package cli

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/notify"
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
	open := func(onAtStart bool) (*notify.Service, *atomic.Pointer[engine.Engine], *atomic.Pointer[devices.Store]) {
		t.Helper()
		eng, paired := new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store])
		notes, problem, err := openNotifications(onAtStart, eng, paired)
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
