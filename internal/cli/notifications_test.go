package cli

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/testutil"
	"github.com/nearhost/nearhost/internal/transport"
)

// A push could reach a device only when the engine listens on the network
// and a paired device has subscribed, whether the core holds the devices
// store open or only the file is there. No push is made.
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

	var eng atomic.Pointer[engine.Engine]
	var paired atomic.Pointer[devices.Store]
	notes, problem, err := openNotifications(&eng, &paired)
	if err != nil || problem != nil {
		t.Fatalf("openNotifications: %v, %v", problem, err)
	}
	defer notes.Close()
	if notes.CanPush() {
		t.Error("CanPush before there is an engine")
	}
	eng.Store(engine.New(&config.Config{}, engine.Options{WebPort: 6327}))
	if notes.CanPush() {
		t.Error("CanPush on a core that is not networked")
	}
	eng.Store(engine.New(&config.Config{Network: &config.Network{Domain: "lab.example.dev", Certificates: "ca"}}, engine.Options{WebPort: 6327}))
	if !notes.CanPush() {
		t.Error("no CanPush with only devices.json to read")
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
	u.adjust = func(b *upBackend) { b.agents = fakeAgents(home) }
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
	id, err := config.InstallID()
	if err != nil {
		t.Fatal(err)
	}
	got, ok := notify.OpenStore(path, time.Now).Get("n1")
	if !ok || got.Title != "Build done" || got.Core != id || got.Reason != notify.ReasonNotNetworked {
		t.Errorf("kept %+v, %v, want it made on %s", got, ok, id)
	}
}
