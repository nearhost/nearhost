package control

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// notesFake is a Backend with a real history and push file, which records
// the device-only calls it gets.
type notesFake struct {
	anyway bool // as SubscribePush last got it
	*fakeBackend
	history *notify.Store
	push    *notify.PushStore
	from    map[string]string // the machine of the other core that made a record, by ID

	nmu sync.Mutex
	log []string
}

func newNotesFake(t *testing.T) *notesFake {
	dir := t.TempDir()
	return &notesFake{
		fakeBackend: newFake(),
		history:     notify.OpenStore(filepath.Join(dir, "notifications.json"), time.Now),
		push:        notify.OpenPushStore(filepath.Join(dir, "push.json"), time.Now),
	}
}

func (f *notesFake) record(format string, args ...any) {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	f.log = append(f.log, fmt.Sprintf(format, args...))
}

func (f *notesFake) recorded() []string {
	f.nmu.Lock()
	defer f.nmu.Unlock()
	return slices.Clone(f.log)
}

func (f *notesFake) Notifications() []notify.Seen {
	var out []notify.Seen
	for _, n := range f.history.List() {
		out = append(out, notify.Seen{Notification: n, From: f.from[n.ID]})
	}
	return out
}
func (f *notesFake) MarkNotificationsRead(ids []string) []string {
	changed, _ := f.history.MarkRead(ids)
	return changed
}
func (f *notesFake) NotificationShown(device, id string) { f.record("shown %s %s", device, id) }
func (f *notesFake) SetVisible(device string, visible bool) {
	f.record("visible %s %v", device, visible)
}
func (f *notesFake) PushInfo(device string) (PushInfo, error) {
	f.record("info %s", device)
	d, err := f.push.Device(device)
	if err != nil {
		return PushInfo{}, err
	}
	info := PushInfo{Available: true, PublicKey: "key", Settings: d.Settings, Events: notify.EventRows()}
	if d.Sub != nil {
		info.Endpoint = d.Sub.Endpoint
	}
	return info, nil
}
func (f *notesFake) SubscribePush(device string, sub notify.Subscription, anyway bool) error {
	f.record("subscribe %s", device)
	f.anyway = anyway
	if anyway {
		return f.push.SubscribeAnyway(device, sub)
	}
	return f.push.Subscribe(device, sub)
}
func (f *notesFake) UnsubscribePush(device string) error {
	f.record("unsubscribe %s", device)
	return f.push.Unsubscribe(device)
}
func (f *notesFake) SetPushSettings(device string, v notify.Settings) error {
	f.record("settings %s", device)
	return f.push.SetSettings(device, v)
}
func (f *notesFake) TestPush(_ context.Context, device string) (notify.Result, error) {
	f.record("test %s", device)
	return notify.Result{ID: "t1", Reason: notify.ReasonPushFailed}, nil
}

// subscription is one a browser could give.
func subscription(t *testing.T, endpoint string) notify.Subscription {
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

func asJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// gated is a server's network routes behind the page host's real gate, with
// two paired devices.
type gated struct {
	t      *testing.T
	secret string            // the page cookie's value
	csrf   string            // the page cookie's token
	token  map[string]string // each device's token, by name
	id     map[string]string // and its ID
}

const gateHost = "nearhost.lab.example.dev"

func gate(t *testing.T, s *Server) *gated {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	g := &gated{t: t, token: map[string]string{}, id: map[string]string{}}
	store := devices.Open(filepath.Join(t.TempDir(), "devices.json"), []byte(strings.Repeat("k", 32)))
	for _, name := range []string{"iPhone", "iPad"} {
		token, err := store.Pair(store.NewPairCode().Code, name, "192.168.77.9")
		if err != nil {
			t.Fatal(err)
		}
		d, ok := store.Device(token)
		if !ok {
			t.Fatal("the paired device is not known")
		}
		g.token[name], g.id[name] = token, d.ID
	}
	proxy.SetDevices(store)
	proxy.SetAPI(s.NetworkHandler())
	t.Cleanup(func() {
		proxy.SetAPI(nil)
		proxy.SetDevices(nil)
	})
	keyed, err := proxy.PageKeyURL("https://nearhost.localhost")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(keyed)
	if err != nil {
		t.Fatal(err)
	}
	g.secret = u.Query().Get("k")
	var session proxy.Session
	code, body := g.do("", http.MethodGet, "/v1/session", "")
	if code != http.StatusOK || json.Unmarshal([]byte(body), &session) != nil {
		t.Fatalf("GET session = %d %s", code, body)
	}
	g.csrf = session.CSRF
	return g
}

// do sends a request from the device called device, by its token, or, when
// that is "", from the machine's own page, by its cookie.
func (g *gated) do(device, method, path, body string) (int, string) {
	g.t.Helper()
	r := httptest.NewRequest(method, "/api"+path, strings.NewReader(body))
	if method != http.MethodGet {
		r.Header.Set("Content-Type", "application/json")
	}
	if device != "" {
		r.Host, r.RemoteAddr = gateHost+":7443", "192.168.77.9:1"
		r.Header.Set("Authorization", "Bearer "+g.token[device])
	} else {
		r.Host, r.RemoteAddr = "nearhost.localhost:6327", "127.0.0.1:1234"
		r.AddCookie(&http.Cookie{Name: "__Host-nearhost", Value: g.secret})
		r.Header.Set("Origin", "https://"+r.Host)
		r.Header.Set("X-Nearhost-CSRF", g.csrf)
	}
	w := httptest.NewRecorder()
	if err := (&proxy.Home{WebPort: 7443, NetworkHost: gateHost}).ServeHTTP(w, r, nil); err != nil {
		g.t.Fatal(err)
	}
	return w.Code, w.Body.String()
}

// The routes about one device act on the device the gate knows, whatever the
// request says, and answer 409 to a caller that is none: the control socket
// and the machine's own page.
func TestPushRoutesActOnTheGatesDevice(t *testing.T) {
	b := newNotesFake(t)
	s, _ := serveNetwork(t, b)
	g := gate(t, s)
	hc := newClient(s.l.Addr().String()).http

	sub := asJSON(t, subscription(t, "https://web.push.apple.com/secret"))
	for _, tc := range []struct {
		method, path, body string
		code               int
		want               string // what the backend records, after which the device's ID goes
		rest               string
	}{
		{"POST", "/v1/notifications/n1/shown", "", 204, "shown", " n1"},
		{"POST", "/v1/notifications/presence", `{"visible":true}`, 204, "visible", " true"},
		{"PUT", "/v1/push/subscription", sub, 204, "subscribe", ""},
		{"GET", "/v1/push", "", 200, "info", ""},
		{"PUT", "/v1/push/settings", `{"off":["problems"],"muted":[]}`, 204, "settings", ""},
		{"POST", "/v1/push/test", "", 200, "test", ""},
		{"DELETE", "/v1/push/subscription", "", 204, "unsubscribe", ""},
	} {
		where := tc.method + " " + tc.path
		req, err := http.NewRequest(tc.method, "http://nearhost"+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		// Credentials mean nothing on the socket.
		req.Header.Set("Authorization", "Bearer "+g.token["iPhone"])
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict || !strings.Contains(string(data), `"notify.device-needed"`) {
			t.Errorf("%s on the socket = %d %s, want 409 notify.device-needed", where, resp.StatusCode, data)
		}
		if code, body := g.do("", tc.method, tc.path, tc.body); code != http.StatusConflict || !strings.Contains(body, `"notify.device-needed"`) {
			t.Errorf("%s from the page = %d %s, want 409 notify.device-needed", where, code, body)
		}
		if got := b.recorded(); len(got) != 0 {
			t.Fatalf("%s reached the backend with no device: %q", where, got)
		}

		if code, body := g.do("iPhone", tc.method, tc.path, tc.body); code != tc.code {
			t.Errorf("%s from the iPhone = %d %s, want %d", where, code, body, tc.code)
		}
		want := []string{tc.want + " " + g.id["iPhone"] + tc.rest}
		if got := b.recorded(); !slices.Equal(got, want) {
			t.Errorf("%s: the backend recorded %q, want %q", where, got, want)
		}
		b.nmu.Lock()
		b.log = nil
		b.nmu.Unlock()
	}
}

// A paired device that names another in a request's body still acts on
// itself alone.
func TestABodyCannotNameAnotherDevice(t *testing.T) {
	b := newNotesFake(t)
	s, _ := serveNetwork(t, b)
	g := gate(t, s)
	// The schema has no member for a device, so its validator, which would
	// report the bodies below, is left out: the gate and handlers are the same.
	proxy.SetAPI(networkGate(dispatch(s.netMux, networkPrefix)))
	phone, pad := g.id["iPhone"], g.id["iPad"]
	device := func(id string) notify.PushDevice {
		t.Helper()
		d, err := b.push.Device(id)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if err := b.push.Subscribe(pad, subscription(t, "https://web.push.apple.com/pad")); err != nil {
		t.Fatal(err)
	}
	if err := b.push.SetSettings(pad, notify.Settings{Off: []string{"opened"}}); err != nil {
		t.Fatal(err)
	}
	before := device(pad)

	send := func(method, path, body string, want int) {
		t.Helper()
		body = `{"device":"` + pad + `","deviceID":"` + pad + `","DeviceID":"` + pad + `","id":"` + pad + `"` + body + `}`
		if code, answer := g.do("iPhone", method, path, body); code != want {
			t.Errorf("%s %s = %d %s, want %d", method, path, code, answer, want)
		}
	}
	const endpoint = "https://web.push.apple.com/phone"
	send("POST", "/v1/notifications/n1/shown", "", 204)
	send("POST", "/v1/notifications/presence", `,"visible":true`, 204)
	sub := asJSON(t, subscription(t, endpoint))
	send("PUT", "/v1/push/subscription", ","+strings.Trim(sub, "{}"), 204)
	send("PUT", "/v1/push/settings", `,"off":["problems"],"muted":[]`, 204)
	if d := device(phone); d.Sub == nil || d.Sub.Endpoint != endpoint || !slices.Equal(d.Settings.Off, []string{"problems"}) {
		t.Errorf("the sender's own state = %+v, want what it sent", d)
	}
	send("POST", "/v1/push/test", "", 200)
	send("DELETE", "/v1/push/subscription", "", 204)
	if d := device(phone); d.Sub != nil {
		t.Errorf("the sender is still subscribed: %+v", d)
	}
	if after := device(pad); !reflect.DeepEqual(after, before) {
		t.Errorf("the other device went from %+v to %+v", before, after)
	}
	want := []string{"shown " + phone + " n1", "visible " + phone + " true", "subscribe " + phone, "settings " + phone, "test " + phone, "unsubscribe " + phone}
	if got := b.recorded(); !slices.Equal(got, want) {
		t.Errorf("the backend recorded %q, want %q", got, want)
	}
}

// A device sees its own endpoint and settings, with lists that are never
// null, and no other caller sees the endpoint.
func TestPushInfoIsTheDevicesOwn(t *testing.T) {
	b := newNotesFake(t)
	s, _ := serveNetwork(t, b)
	g := gate(t, s)
	const endpoint = "https://web.push.apple.com/secret"
	if code, body := g.do("iPhone", "PUT", "/v1/push/subscription", asJSON(t, subscription(t, endpoint))); code != 204 {
		t.Fatalf("PUT subscription = %d %s", code, body)
	}
	const rest = `,"settings":{"off":[],"muted":[]},"events":["requests","opened","projects","problems","devices"]}` + "\n"
	for name, ep := range map[string]string{"iPhone": endpoint, "iPad": ""} {
		want := `{"available":true,"publicKey":"key","endpoint":"` + ep + `"` + rest
		if code, body := g.do(name, "GET", "/v1/push", ""); code != 200 || body != want {
			t.Errorf("GET /v1/push from the %s = %d %s, want %s", name, code, body, want)
		}
	}
}

// An app says that its user wants pushes from this core too, though it joined
// another; without that the core hears that nobody asked.
func TestSubscribeAnyway(t *testing.T) {
	b := newNotesFake(t)
	s, _ := serveNetwork(t, b)
	g := gate(t, s)
	sub := strings.TrimSuffix(asJSON(t, subscription(t, "https://web.push.apple.com/secret")), "}")
	for _, tc := range []struct {
		device, body string
		anyway       bool
	}{{"iPhone", sub + "}", false}, {"iPhone", sub + `,"anyway":false}`, false}, {"iPhone", sub + `,"anyway":true}`, true}} {
		if code, body := g.do(tc.device, "PUT", "/v1/push/subscription", tc.body); code != 204 {
			t.Fatalf("PUT subscription = %d %s", code, body)
		}
		if b.anyway != tc.anyway {
			t.Errorf("anyway = %v, want %v", b.anyway, tc.anyway)
		}
	}
}

// What an app may not send is refused as notify.invalid, or as a body the
// route doesn't take, and never quoted.
func TestPushRoutesRefuseBadBodies(t *testing.T) {
	b := newNotesFake(t)
	s, _ := serveNetwork(t, b)
	g := gate(t, s)
	for _, tc := range []struct{ path, body, code string }{
		{"/v1/push/subscription", asJSON(t, subscription(t, "https://evil.dev/x")), "notify.invalid"},
		{"/v1/push/subscription", `{"endpoint":"https://web.push.apple.com/evil.dev","auth":"evil.dev","p256dh":"evil.dev"}`, "notify.invalid"},
		{"/v1/push/subscription", `{"endpoint":["evil.dev"]}`, "control.bad-request"},
		{"/v1/push/settings", `{"off":["site.down"],"muted":[]}`, "notify.invalid"},
		{"/v1/push/settings", `{"off":[],"muted":[` + strings.Repeat(`{"source":{"kind":"machine","name":"a"}},`, 5000) + `{}]}`, "control.bad-request"},
	} {
		code, body := g.do("iPhone", "PUT", tc.path, tc.body)
		if code != 400 || !strings.Contains(body, `"`+tc.code+`"`) || strings.Contains(body, "evil.dev") {
			t.Errorf("PUT %s %.60s = %d %s, want 400 %s that doesn't quote it", tc.path, tc.body, code, body, tc.code)
		}
	}
	if d, err := b.push.Device(g.id["iPhone"]); err != nil || d.Sub != nil || len(d.Settings.Muted) != 0 {
		t.Errorf("a refused body was kept: %+v, %v", d, err)
	}
}

// A presence that doesn't say whether the app is visible is refused, and
// changes nothing.
func TestPresenceNeedsVisible(t *testing.T) {
	b := newNotesFake(t)
	s, _ := serveNetwork(t, b)
	g := gate(t, s)
	// The schema's validator, which would report the bodies, is left out.
	proxy.SetAPI(networkGate(dispatch(s.netMux, networkPrefix)))
	for _, body := range []string{`{}`, `{"visible":null}`, `null`, `{"visible":"yes"}`} {
		if code, answer := g.do("iPhone", "POST", "/v1/notifications/presence", body); code != 400 || !strings.Contains(answer, `"control.bad-request"`) {
			t.Errorf("%s = %d %s, want 400 control.bad-request", body, code, answer)
		}
	}
	if got := b.recorded(); len(got) != 0 {
		t.Errorf("the backend recorded %q", got)
	}
	if code, answer := g.do("iPhone", "POST", "/v1/notifications/presence", `{"visible":false}`); code != 204 {
		t.Errorf("visible: false = %d %s, want 204", code, answer)
	}
	if got, want := b.recorded(), []string{"visible " + g.id["iPhone"] + " false"}; !slices.Equal(got, want) {
		t.Errorf("the backend recorded %q, want %q", got, want)
	}
}

// The history is listed with its unread count, and marking read tells the
// other apps which changed, once.
func TestNotificationsAreListedAndMarkedRead(t *testing.T) {
	ctx := context.Background()
	b := newNotesFake(t)
	s, ts := serveNetwork(t, b)
	c := newClient(s.l.Addr().String())
	if code, body := netDo(t, ts, http.MethodGet, "/api/v1/notifications"); code != 200 || body != `{"notifications":[],"unread":0}`+"\n" {
		t.Fatalf("GET with no history = %d %s", code, body)
	}

	now := time.Now()
	for i, id := range []string{"a", "b", "c"} {
		n := notify.Notification{ID: id, Title: "Title " + id, Priority: notify.Normal, Created: now.Add(time.Duration(i) * time.Second),
			Source: notify.Source{Kind: notify.FromMachine, Name: "leto"}, Reason: notify.ReasonNoDevices}
		if err := b.history.Add(n); err != nil {
			t.Fatal(err)
		}
	}
	envs, _, err := c.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	read := func(ids []string) {
		t.Helper()
		if err := c.MarkNotificationsRead(ctx, ids); err != nil {
			t.Fatal(err)
		}
	}
	read([]string{"b", "unknown"})
	read([]string{"b"}) // no change
	read([]string{})    // none, not all
	list, err := c.Notifications(ctx)
	if err != nil || list.Unread != 2 || len(list.Notifications) != 3 || list.Notifications[0].ID != "c" || !list.Notifications[1].Read {
		t.Fatalf("Notifications = %+v, %v, want c, b read and a, 2 unread", list, err)
	}
	read([]string{"a", "b"})
	read(nil) // all
	read(nil)
	last := s.hub.Publish(Envelope{Kind: KindConfig})

	var got [][]string
	for e := range envs {
		if e.Seq == last {
			break
		}
		if e.Kind != KindRead {
			t.Errorf("envelope %+v, want only read ones", e)
		}
		got = append(got, e.IDs)
	}
	if want := [][]string{{"b"}, {"a"}, {"c"}}; !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("read envelopes had %q, want %q", got, want)
	}

	// A body that names neither must not mark everything.
	for _, body := range []string{`{}`, `{"ids":null}`, `{"all":false}`, `{"ids":["a"],"all":true}`, `[]`, ``} {
		code, data, err := c.send(ctx, http.MethodPost, "/v1/notifications/read", []byte(body), true)
		if err != nil || code != 400 || !strings.Contains(string(data), `"control.bad-request"`) {
			t.Errorf("read %s = %d %s, %v, want 400", body, code, data, err)
		}
	}
}

// The token routes say they are not there yet.
// A notification of the other core's says which machine it is from, in the list
// and on the stream. One of this core's own says nothing of it, as before.
func TestNotificationsSayWhichCoreTheyAreFrom(t *testing.T) {
	b := newNotesFake(t)
	b.from = map[string]string{"theirs": "mini"}
	s, ts := serveNetwork(t, b)
	for _, id := range []string{"theirs", "own"} {
		n := notify.Notification{ID: id, Title: id, Priority: notify.Normal, Created: time.Now(), Source: notify.Source{Kind: notify.FromMachine, Name: "leto"}}
		if err := b.history.Add(n); err != nil {
			t.Fatal(err)
		}
	}
	_, body := netDo(t, ts, http.MethodGet, "/api/v1/notifications")
	var list struct{ Notifications []map[string]any }
	if err := json.Unmarshal([]byte(body), &list); err != nil || len(list.Notifications) != 2 {
		t.Fatalf("the list = %s, %v", body, err)
	}
	for _, n := range list.Notifications {
		from, has := n["from"]
		if n["id"] == "theirs" && from != "mini" || n["id"] == "own" && has {
			t.Errorf("listed as %v", n)
		}
	}

	envs, _, err := newClient(s.l.Addr().String()).Events(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range b.Notifications() {
		s.hub.Publish(Envelope{Kind: KindNotification, Notification: &n})
		if e := <-envs; e.Notification == nil || e.Notification.From != b.from[n.ID] || e.Notification.ID != n.ID {
			t.Errorf("published as %+v, want %+v", e.Notification, n)
		}
	}
}

func TestNotifyTokenRoutesAreUnimplemented(t *testing.T) {
	ctx := context.Background()
	c := dial(t, serve(t, newFake()))
	_, list := c.NotifyTokens(ctx)
	_, add := c.AddNotifyToken(ctx, "backup")
	for name, err := range map[string]error{"list": list, "add": add, "remove": c.RemoveNotifyToken(ctx, "backup")} {
		if m, ok := report.As(err); !ok || m.Code != report.ControlUnimplemented {
			t.Errorf("%s = %v, want %s", name, err, report.ControlUnimplemented)
		}
	}
}
