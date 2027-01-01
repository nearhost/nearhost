package notify

import (
	"bytes"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/nearhost/nearhost/internal/report"
)

// browserSub is a subscription as a browser gives it: a fresh key on P-256 and
// 16 random bytes, both in URL base64 without padding.
func browserSub(t *testing.T, endpoint string) Subscription {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	rand.Read(auth)
	return Subscription{
		Endpoint: endpoint,
		Auth:     base64.RawURLEncoding.EncodeToString(auth),
		P256dh:   base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()),
	}
}

const (
	oldEndpoint = "https://web.push.apple.com/old-secret"
	newEndpoint = "https://web.push.apple.com/new-secret"
)

func tempPush(t *testing.T) (*PushStore, *clock, string) {
	t.Helper()
	c := newClock()
	path := filepath.Join(t.TempDir(), "data", "push.json")
	return OpenPushStore(path, c.now), c, path
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// held is what s holds for a device, from a file it can read.
func held(t *testing.T, s *PushStore, deviceID string) PushDevice {
	t.Helper()
	d, err := s.Device(deviceID)
	must(t, err)
	return d
}

// wantPushFile fails the test unless err is a notify.push-file report that
// names the file and says what deleting it does.
func wantPushFile(t *testing.T, err error, path string) {
	t.Helper()
	m, ok := report.As(err)
	if !ok || m.Code != report.NotifyPushFile {
		t.Fatalf("err = %v, want a %s error", err, report.NotifyPushFile)
	}
	if !strings.Contains(m.Title, path) || len(m.Fix) != 1 || !strings.Contains(m.Fix[0].Text, "turn notifications on again") {
		t.Fatalf("message %q, fix %+v: want the file named and what deleting it does", m.Title, m.Fix)
	}
}

func TestCheckEndpoint(t *testing.T) {
	for _, raw := range []string{
		"https://web.push.apple.com/x",
		"https://fcm.googleapis.com/fcm/send/x",
		"https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://db5p.notify.windows.com/w/?token=x",
		"https://WEB.Push.Apple.com/x",
	} {
		if err := CheckEndpoint(raw); err != nil {
			t.Errorf("CheckEndpoint(%q) = %v, want nil", raw, err)
		}
	}
	for _, raw := range []string{
		"",
		"http://web.push.apple.com/x",
		"https://web.push.apple.com.evil.dev/x",
		"https://evilpush.apple.com/x",
		"https://push.apple.com/x",
		"https://evil.fcm.googleapis.com/x",
		"https://web.push.apple.com:8443/x",
		"https://web.push.apple.com:443/x",
		"https://web.push.apple.com:/x",
		"https://a@web.push.apple.com/x",
		"https://127.0.0.1/x",
		"https://[fe80::1%25.push.apple.com]/x",
		"https://web.push.apple.com/" + strings.Repeat("x", 2048),
		"https://evil.dev/%zz-secret",
		// Lower-casing makes these look like a push service, but the HTTP
		// client would dial another domain.
		"https://fcm.googleapİs.com/x",
		"https://fcm.googleap%C4%B0s.com/x",
		"https://a.notify.wİndows.com/x",
		"https://a.puſh.apple.com/x",
		"https://\u212A.push.apple.com/x",
		"https://web.push.apple.com./x",
	} {
		err := CheckEndpoint(raw)
		if err == nil {
			t.Errorf("CheckEndpoint(%.60q) = nil, want an error", raw)
			continue
		}
		wantInvalid(t, err)
		if raw != "" && (strings.Contains(err.Error(), raw) || strings.Contains(err.Error(), "secret")) {
			t.Errorf("the error repeats the address: %v", err)
		}
	}
}

func TestSubscribeRefusesBadEndpoint(t *testing.T) {
	s, _, path := tempPush(t)
	wantInvalid(t, s.Subscribe("phone", browserSub(t, "https://evil.dev/x")))
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a refused subscription wrote the file: %v", err)
	}
}

func TestSubscribeRefusesBadKeys(t *testing.T) {
	s, _, _ := tempPush(t)
	good := browserSub(t, newEndpoint)
	b64 := base64.RawURLEncoding.EncodeToString
	offCurve := make([]byte, 65)
	offCurve[0] = 4
	offCurve[64] = 1
	point, err := base64.RawURLEncoding.DecodeString(good.P256dh)
	must(t, err)

	for name, change := range map[string]func(*Subscription){
		"no p256dh":         func(v *Subscription) { v.P256dh = "" },
		"p256dh not base64": func(v *Subscription) { v.P256dh = "!!!" },
		"p256dh short":      func(v *Subscription) { v.P256dh = b64(point[:64]) },
		"p256dh off curve":  func(v *Subscription) { v.P256dh = b64(offCurve) },
		"p256dh compressed": func(v *Subscription) { v.P256dh = b64(append([]byte{2}, point[1:33]...)) },
		"no auth":           func(v *Subscription) { v.Auth = "" },
		"auth short":        func(v *Subscription) { v.Auth = b64(make([]byte, 15)) },
		"auth long":         func(v *Subscription) { v.Auth = b64(make([]byte, 17)) },
	} {
		t.Run(name, func(t *testing.T) {
			sub := good
			change(&sub)
			wantInvalid(t, s.Subscribe("phone", sub))
			if held(t, s, "phone").Sub != nil {
				t.Fatal("the subscription was kept")
			}
		})
	}

	// Some browsers pad, and webpush takes either alphabet.
	padded := good
	auth, err := base64.RawURLEncoding.DecodeString(good.Auth)
	must(t, err)
	padded.Auth = base64.StdEncoding.EncodeToString(auth)
	padded.P256dh = base64.URLEncoding.EncodeToString(point)
	must(t, s.Subscribe("phone", padded))
}

func TestSubscribeConfirmsAndIsKept(t *testing.T) {
	s, c, path := tempPush(t)
	sub := browserSub(t, newEndpoint)
	must(t, s.Subscribe("phone", sub))
	public, err := s.PublicKey()
	must(t, err)

	d := held(t, OpenPushStore(path, c.now), "phone")
	if d.DeviceID != "phone" || d.Sub == nil || *d.Sub != sub {
		t.Fatalf("device = %+v", d)
	}
	if !d.Confirmed.Equal(c.t) || d.Key != public {
		t.Fatalf("Confirmed = %v, Key = %q, want %v and %q", d.Confirmed, d.Key, c.t, public)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		must(t, err)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
		}
	}
}

func TestPublicKeyIsKept(t *testing.T) {
	s, c, path := tempPush(t)
	got := make([]string, 8)
	var wg sync.WaitGroup
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key, err := s.PublicKey()
			if err != nil {
				t.Error(err)
			}
			got[i] = key
		}()
	}
	wg.Wait()
	for _, key := range got {
		if key != got[0] {
			t.Fatalf("first calls returned different keys: %q and %q", got[0], key)
		}
	}

	public, private, err := OpenPushStore(path, c.now).Keys()
	must(t, err)
	if public != got[0] {
		t.Fatalf("key after reopening = %q, want %q", public, got[0])
	}
	// The pair must belong together. Neither failure prints the private key.
	raw, err := base64.RawURLEncoding.DecodeString(private)
	if err != nil {
		t.Fatal("the private key is not URL base64")
	}
	key, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		t.Fatal("the private key is not a P-256 key")
	}
	if base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()) != public {
		t.Fatal("the public key is not the private key's")
	}
}

func TestSettingsSurviveUnsubscribeAndGone(t *testing.T) {
	s, c, path := tempPush(t)
	want := Settings{Off: []string{"problems"}, Muted: []Mute{{Source: leto, App: "backup"}, {Source: leto, All: true}}}
	must(t, s.SetSettings("phone", want))
	// Settings need no key, and a device may set them before it subscribes.
	if d := held(t, s, "phone"); d.Sub != nil || !reflect.DeepEqual(d.Settings, want) {
		t.Fatalf("device = %+v", d)
	}

	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, s.Unsubscribe("phone"))
	// Confirmed stays: it tells the device from one that never subscribed.
	if d := held(t, OpenPushStore(path, c.now), "phone"); d.Sub != nil || !d.Confirmed.Equal(c.t) || d.Key != "" || !reflect.DeepEqual(d.Settings, want) {
		t.Fatalf("after Unsubscribe, device = %+v", d)
	}

	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Gone("phone", newEndpoint))
	if d := held(t, OpenPushStore(path, c.now), "phone"); d.Sub != nil || !reflect.DeepEqual(d.Settings, want) {
		t.Fatalf("after Gone, device = %+v", d)
	}
}

func TestDeviceIsACopy(t *testing.T) {
	s, _, _ := tempPush(t)
	if d := held(t, s, "nobody"); d.DeviceID != "nobody" || d.Settings.Off == nil || d.Settings.Muted == nil {
		t.Fatalf("an unknown device = %+v, want its ID and empty lists", d)
	}
	set := Settings{Off: []string{"problems"}}
	must(t, s.SetSettings("phone", set))
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	set.Off[0] = "changed by the caller"
	d := held(t, s, "phone")
	d.Settings.Off[0] = "changed by the caller"
	d.Sub.Endpoint = "changed by the caller"
	if d := held(t, s, "phone"); d.Settings.Off[0] != "problems" || d.Sub.Endpoint != newEndpoint {
		t.Fatalf("a caller changed the store: %+v", d)
	}
}

func TestSubscriptionResult(t *testing.T) {
	s, c, path := tempPush(t)
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))

	must(t, s.Result("phone", oldEndpoint, ""))
	sent := c.t
	if d := held(t, s, "phone"); !d.LastPush.Equal(sent) || d.LastError != "" {
		t.Fatalf("after a push, device = %+v", d)
	}

	c.t = c.t.Add(1)
	must(t, s.Result("phone", oldEndpoint, "403 Forbidden"))
	if d := held(t, OpenPushStore(path, c.now), "phone"); !d.LastPush.Equal(sent) || d.LastError != "403 Forbidden" {
		t.Fatalf("after a failure, device = %+v; LastPush is the last one accepted", d)
	}

	// Confirming the same address says nothing about the error; a new one
	// starts clean.
	must(t, s.Subscribe("phone", *held(t, s, "phone").Sub))
	if got := held(t, s, "phone").LastError; got != "403 Forbidden" {
		t.Fatalf("after confirming, LastError = %q", got)
	}
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Result("phone", oldEndpoint, "a late answer for the old address"))
	if got := held(t, s, "phone").LastError; got != "" {
		t.Fatalf("on a new address, LastError = %q", got)
	}

	must(t, s.Result("nobody", newEndpoint, "x"))
	if d := held(t, s, "nobody"); d.LastError != "" {
		t.Fatalf("a result made a device: %+v", d)
	}
}

func TestGoneKeepsANewerSubscription(t *testing.T) {
	s, _, _ := tempPush(t)
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Gone("phone", oldEndpoint))
	if d := held(t, s, "phone"); d.Sub == nil || d.Sub.Endpoint != newEndpoint {
		t.Fatalf("device = %+v, want the newer subscription", d)
	}
	must(t, s.Gone("nobody", newEndpoint))
}

// The paired IDs were read before the store is asked, so a device may have
// paired and subscribed since: one missing from them is left out and kept.
func TestSubscribedLeavesOutUnpaired(t *testing.T) {
	s, _, path := tempPush(t)
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Subscribe("tablet", browserSub(t, oldEndpoint)))
	must(t, s.Subscribe("new", browserSub(t, "https://web.push.apple.com/new")))
	must(t, s.SetSettings("quiet", Settings{Off: []string{"problems"}}))
	before, err := os.ReadFile(path)
	must(t, err)

	got, err := s.Subscribed([]string{"tablet", "quiet", "phone", "never-seen"})
	must(t, err)
	var names []string
	for _, d := range got {
		names = append(names, d.DeviceID)
	}
	wantIDs(t, names, "tablet", "phone")

	if d := held(t, s, "new"); d.Sub == nil {
		t.Fatal("the device missing from the paired ones lost its subscription")
	}
	after, err := os.ReadFile(path)
	must(t, err)
	if !bytes.Equal(before, after) {
		t.Fatal("asking for the subscribed devices changed the file")
	}
}

func TestBadPushFileIsAnError(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":     `{"private":"hidden-key" oh no`,
		"empty":        "",
		"wrong shape":  `["hidden-key"]`,
		"half a pair":  `{"private":"hidden-key"}`,
		"a bad device": `{"devices":{"phone":{"confirmed":"hidden-key"}}}`,
		"null":         " null\n",
		"a number":     "7",
	} {
		t.Run(name, func(t *testing.T) {
			s, _, path := tempPush(t)
			must(t, os.MkdirAll(filepath.Dir(path), 0o700))
			must(t, os.WriteFile(path, []byte(content), 0o600))

			_, keyErr := s.PublicKey()
			_, _, pairErr := s.Keys()
			_, listErr := s.Subscribed(nil)
			_, deviceErr := s.Device("phone")
			for method, err := range map[string]error{
				"PublicKey":   keyErr,
				"Keys":        pairErr,
				"Subscribed":  listErr,
				"Device":      deviceErr,
				"Subscribe":   s.Subscribe("phone", browserSub(t, newEndpoint)),
				"Unsubscribe": s.Unsubscribe("phone"),
				"SetSettings": s.SetSettings("phone", Settings{}),
				"Result":      s.Result("phone", newEndpoint, ""),
				"Gone":        s.Gone("phone", newEndpoint),
			} {
				t.Run(method, func(t *testing.T) {
					wantPushFile(t, err, path)
					if m, _ := report.As(err); m.Cause != nil || strings.Contains(err.Error(), "hidden-key") {
						t.Errorf("the error quotes the file: %v, cause %v", err, m.Cause)
					}
				})
			}
			data, err := os.ReadFile(path)
			must(t, err)
			if string(data) != content {
				t.Errorf("the file was changed to %q", data)
			}
		})
	}
}

func TestUnreadablePushFileIsAnError(t *testing.T) {
	// A directory is there but can't be read as a file, on every system.
	s, _, path := tempPush(t)
	must(t, os.MkdirAll(path, 0o700))
	_, err := s.Device("phone")
	wantPushFile(t, err, path)
	if m, _ := report.As(err); m.Cause == nil {
		t.Error("the error does not say why the file can't be read")
	}
}

func TestPushKeyNotKeptIsNotGivenOut(t *testing.T) {
	c := newClock()
	blocker := filepath.Join(t.TempDir(), "blocker")
	must(t, os.WriteFile(blocker, nil, 0o600))
	s := OpenPushStore(filepath.Join(blocker, "push.json"), c.now)
	if key, err := s.PublicKey(); err == nil || key != "" {
		t.Fatalf("PublicKey() = %q, %v: a key that wasn't saved would be lost at a restart", key, err)
	}
}

func TestPushFileIsMadePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes mean nothing on Windows")
	}
	s, _, path := tempPush(t)
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte("{}"), 0o600))
	must(t, os.Chmod(path, 0o644)) // whatever the umask
	_, err := s.PublicKey()
	must(t, err)
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestPushKeysThatCannotBeUsedAreAnError(t *testing.T) {
	private, public, err := webpush.GenerateVAPIDKeys()
	must(t, err)
	other, _, err := webpush.GenerateVAPIDKeys()
	must(t, err)
	sub := browserSub(t, newEndpoint)
	for name, file := range map[string]pushData{
		"not a pair":             {Public: public, Private: other},
		"private not base64":     {Public: public, Private: "!" + private},
		"private cut short":      {Public: public, Private: private[:20]},
		"public not base64":      {Public: "!" + public, Private: private},
		"subscriptions, no keys": {Devices: map[string]PushDevice{"phone": {Sub: &sub}}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, path := tempPush(t)
			content, err := json.Marshal(file)
			must(t, err)
			must(t, os.MkdirAll(filepath.Dir(path), 0o700))
			must(t, os.WriteFile(path, content, 0o600))

			_, keyErr := s.PublicKey()
			_, deviceErr := s.Device("phone")
			for method, err := range map[string]error{
				"PublicKey": keyErr,
				"Device":    deviceErr,
				"Subscribe": s.Subscribe("tablet", browserSub(t, oldEndpoint)),
			} {
				t.Run(method, func(t *testing.T) {
					wantPushFile(t, err, path)
					m, _ := report.As(err)
					for _, key := range []string{private, other} {
						if m.Cause != nil || strings.Contains(err.Error(), key[:20]) {
							t.Error("the error may hold a key") // and is not printed
						}
					}
				})
			}
			data, err := os.ReadFile(path)
			must(t, err)
			if !bytes.Equal(data, content) {
				t.Error("the file was changed") // it holds a key: not printed
			}
		})
	}
}

// openPushFile writes a push file that others can read.
func openPushFile(t *testing.T) (*PushStore, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("file modes mean nothing on Windows")
	}
	private, public, err := webpush.GenerateVAPIDKeys()
	must(t, err)
	content, err := json.Marshal(pushData{Public: public, Private: private})
	must(t, err)
	s, _, path := tempPush(t)
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, content, 0o600))
	must(t, os.Chmod(path, 0o644)) // whatever the umask
	return s, path
}

func TestPushFileIsMadePrivateWhenRead(t *testing.T) {
	s, path := openPushFile(t)
	_, err := s.Device("phone")
	must(t, err)
	info, err := os.Stat(path)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestPushFileThatCannotBeMadePrivateIsAnError(t *testing.T) {
	s, path := openPushFile(t)
	chmod = func(string, fs.FileMode) error { return fs.ErrPermission }
	t.Cleanup(func() { chmod = os.Chmod })
	_, err := s.Device("phone")
	wantPushFile(t, err, path)
	if !errors.Is(err, fs.ErrPermission) {
		t.Error("the error does not say why")
	}
	// It is tried again.
	chmod = os.Chmod
	_, err = s.Device("phone")
	must(t, err)
}

// A device's settings come from its app, so only known rows and a bounded
// number of bounded mutes are kept. What is refused changes nothing.
func TestSetSettingsRefusesWhatItCannotKeep(t *testing.T) {
	s, _, _ := tempPush(t)
	must(t, s.SetSettings("phone", Settings{Off: EventRows()}))
	mutes := func(n int) []Mute {
		out := make([]Mute, n)
		for i := range out {
			out[i] = Mute{Source: leto, App: fmt.Sprint(i)}
		}
		return out
	}
	long := func(n int) string { return strings.Repeat("é", n) }
	for name, v := range map[string]Settings{
		"an unknown row":        {Off: []string{"requests", "site.down"}},
		"an empty row":          {Off: []string{""}},
		"too many rows":         {Off: append(EventRows(), "requests")},
		"a row twice":           {Off: []string{"requests", "requests"}},
		"too many mutes":        {Muted: mutes(maxMutes + 1)},
		"a long source name":    {Muted: []Mute{{Source: Source{Kind: FromMachine, Name: long(maxSource + 1)}, All: true}}},
		"a long app":            {Muted: []Mute{{Source: leto, App: long(maxName + 1)}}},
		"an unknown kind":       {Muted: []Mute{{Source: Source{Kind: "person", Name: "x"}, All: true}}},
		"a mute with no source": {Muted: []Mute{{}}},
	} {
		t.Run(name, func(t *testing.T) { wantInvalid(t, s.SetSettings("phone", v)) })
		if d := held(t, s, "phone"); !slices.Equal(d.Settings.Off, EventRows()) || len(d.Settings.Muted) != 0 {
			t.Errorf("%s changed the settings to %+v", name, d.Settings)
		}
	}
	for name, v := range map[string]Settings{
		"nothing":        {},
		"most mutes":     {Muted: mutes(maxMutes)},
		"longest names":  {Muted: []Mute{{Source: Source{Kind: FromToken, Name: long(maxSource)}, App: long(maxName)}}},
		"Nearhost's own": {Muted: []Mute{{Source: Source{Kind: FromNearhost}, All: true}}},
	} {
		if err := s.SetSettings("phone", v); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Forget drops everything held for a device, its settings too.
func TestForget(t *testing.T) {
	s, c, path := tempPush(t)
	for _, id := range []string{"phone", "tablet"} {
		must(t, s.Subscribe(id, browserSub(t, oldEndpoint)))
		must(t, s.SetSettings(id, Settings{Off: []string{"opened"}}))
	}
	must(t, s.Forget("phone"))
	must(t, s.Forget("unknown"))
	again := OpenPushStore(path, c.now)
	if d := held(t, again, "phone"); d.Sub != nil || !d.Confirmed.IsZero() || len(d.Settings.Off) != 0 {
		t.Errorf("the forgotten device is held as %+v", d)
	}
	if d := held(t, again, "tablet"); d.Sub == nil || len(d.Settings.Off) != 1 {
		t.Errorf("the other device is held as %+v", d)
	}
}

// A subscription its push service ended leaves why, in place of any older
// error, until the device subscribes again.
func TestGoneSaysWhy(t *testing.T) {
	s, _, _ := tempPush(t)
	for _, older := range []string{"", "403 Forbidden"} {
		must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
		if d := held(t, s, "phone"); d.LastError != "" {
			t.Fatalf("a new subscription has LastError %q", d.LastError)
		}
		must(t, s.Result("phone", oldEndpoint, older))
		must(t, s.Gone("phone", oldEndpoint))
		if d := held(t, s, "phone"); d.Sub != nil || d.LastError != "The push service ended this device's subscription." {
			t.Fatalf("after Gone, device = %+v", d)
		}
	}
}

// Prune forgets the devices that are not paired, and none when which are
// paired isn't known.
func TestPrune(t *testing.T) {
	s, c, path := tempPush(t)
	must(t, s.Prune(func() ([]string, error) { return nil, nil }))
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("pruning nothing made the file: %v", err)
	}
	for _, id := range []string{"phone", "revoked"} {
		must(t, s.Subscribe(id, browserSub(t, oldEndpoint)))
	}
	unread := errors.New("unreadable")
	if err := s.Prune(func() ([]string, error) { return nil, unread }); !errors.Is(err, unread) {
		t.Errorf("Prune = %v, want %v", err, unread)
	}
	if d := held(t, OpenPushStore(path, c.now), "revoked"); d.Sub == nil {
		t.Fatal("a device was forgotten without knowing which are paired")
	}
	must(t, s.Prune(func() ([]string, error) { return []string{"phone", "new"}, nil }))
	again := OpenPushStore(path, c.now)
	if held(t, again, "revoked").Sub != nil || held(t, again, "phone").Sub == nil {
		t.Error("Prune didn't forget just the revoked device")
	}
}

// ReadPush is for a reader that must change nothing.
func TestReadPushChangesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	if got, err := ReadPush(path); err != nil || len(got) != 0 {
		t.Errorf("no file = %v, %v", got, err)
	}
	s := OpenPushStore(path, time.Now)
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, os.Chmod(path, 0o644))
	got, err := ReadPush(path)
	if err != nil || got["phone"].Sub == nil {
		t.Errorf("ReadPush = %v, %v", got, err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Error(err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
		t.Errorf("mode changed: %v", info.Mode())
	}
	must(t, os.WriteFile(path, []byte("broken"), 0o644))
	if _, err := ReadPush(path); !errorIs(err, report.NotifyPushFile) {
		t.Errorf("broken file = %v", err)
	}
}

// Seen is asked every second, so it reads no file and waits for no lock.
func TestSeenReadsNothingAndWaitsForNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	s := OpenPushStore(path, time.Now)
	if got, err := s.Seen(); err != nil || got != nil {
		t.Errorf("before anything is read = %v, %v", got, err)
	}
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, os.WriteFile(path, []byte("broken"), 0o600))
	s.mu.Lock()
	defer s.mu.Unlock()
	got, err := s.Seen()
	if err != nil || got["phone"].Sub == nil {
		t.Errorf("Seen = %v, %v", got, err)
	}
}

func TestSeenFollowsChanges(t *testing.T) {
	s := OpenPushStore(filepath.Join(t.TempDir(), "push.json"), time.Now)
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, s.Result("phone", oldEndpoint, "403 Forbidden"))
	if got, _ := s.Seen(); got["phone"].LastError != "403 Forbidden" {
		t.Errorf("after a failed push = %+v", got["phone"])
	}
	must(t, s.Forget("phone"))
	if got, _ := s.Seen(); len(got) != 0 {
		t.Errorf("after Forget = %+v", got)
	}
}

// A file that could not be used is read again once it has changed, so that
// the problem goes when the user has put it right.
func TestSeenReadsARepairedFileAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	must(t, os.WriteFile(path, []byte("broken"), 0o600))
	s := OpenPushStore(path, time.Now)
	if _, err := s.Device("phone"); err == nil {
		t.Fatal("no error from a broken file")
	}
	for range 2 {
		if _, err := s.Seen(); !errorIs(err, report.NotifyPushFile) {
			t.Errorf("Seen of a broken file = %v", err)
		}
	}
	must(t, os.Remove(path))
	if got, err := s.Seen(); err != nil || len(got) != 0 {
		t.Errorf("Seen once it is deleted = %v, %v", got, err)
	}
}

// A repaired file put in the place of a broken one can be as long, as old and
// of the same mode, as when a backup is copied back with its time.
func TestSeenReadsAReplacedFileAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	at := time.Now().Add(-time.Hour)
	write := func(path, content string) {
		t.Helper()
		must(t, os.WriteFile(path, []byte(content), 0o600))
		must(t, os.Chtimes(path, at, at))
	}
	write(path, "[]")
	s := OpenPushStore(path, time.Now)
	if _, err := s.Device("phone"); err == nil {
		t.Fatal("no error from a broken file")
	}
	if _, err := s.Seen(); !errorIs(err, report.NotifyPushFile) {
		t.Errorf("Seen of a broken file = %v", err)
	}
	write(path+".new", "{}")
	must(t, os.Rename(path+".new", path))
	if _, err := s.Seen(); err != nil {
		t.Errorf("Seen once it is replaced = %v", err)
	}
}

// Turning notifications off in the app forgets why a push failed, also after
// the push service had already ended the subscription.
func TestUnsubscribeForgetsTheLastError(t *testing.T) {
	s := OpenPushStore(filepath.Join(t.TempDir(), "push.json"), time.Now)
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, s.Gone("phone", oldEndpoint))
	must(t, s.Unsubscribe("phone"))
	if d, err := s.Device("phone"); err != nil || d.LastError != "" || d.Confirmed.IsZero() {
		t.Errorf("after Unsubscribe = %+v, %v", d, err)
	}
}

// A device that turns notifications off takes back that it wanted them here
// anyway. One whose push service ended the subscription hasn't.
func TestUnsubscribeForgetsAnyway(t *testing.T) {
	s, _, _ := tempPush(t)
	must(t, s.SubscribeAnyway("phone", browserSub(t, oldEndpoint)))
	must(t, s.Gone("phone", oldEndpoint))
	if !held(t, s, "phone").Anyway {
		t.Error("Gone forgot it")
	}
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, s.Unsubscribe("phone"))
	if held(t, s, "phone").Anyway {
		t.Error("Unsubscribe kept it")
	}
	// With nothing else left to forget.
	must(t, s.SubscribeAnyway("tablet", browserSub(t, oldEndpoint)))
	must(t, s.change("tablet", func(d *PushDevice) bool { d.unsubscribe(); return true }))
	must(t, s.Unsubscribe("tablet"))
	if held(t, s, "tablet").Anyway {
		t.Error("Unsubscribe kept it without a subscription")
	}
}

// errorIs reports whether err is a message with code.
func errorIs(err error, code report.Code) bool {
	m, ok := report.As(err)
	return ok && m.Code == code
}

// Another core's pair replaces this one's, and every subscription made for it
// goes, while the devices' choices stay.
func TestAdoptKeys(t *testing.T) {
	s, c, path := tempPush(t)
	other, _, _ := tempPush(t)
	public, private, err := other.Keys()
	must(t, err)
	must(t, s.SubscribeAnyway("ipad", browserSub(t, "https://web.push.apple.com/a")))
	must(t, s.SetSettings("ipad", Settings{Off: []string{EventOpened}}))
	if d := held(t, s, "ipad"); !d.Anyway {
		t.Error("Anyway is not kept")
	}
	must(t, s.AdoptKeys(public, private))
	for _, s := range []*PushStore{s, OpenPushStore(path, c.now)} {
		if got, gotPrivate, err := s.Keys(); err != nil || got != public || gotPrivate != private {
			t.Errorf("Keys = %q, %v, want the other's", got, err)
		}
		d := held(t, s, "ipad")
		if d.Sub != nil || d.Key != "" || d.Anyway || !slices.Equal(d.Settings.Off, []string{EventOpened}) || d.Confirmed.IsZero() {
			t.Errorf("the device is %+v, want it without its subscription, with its choices", d)
		}
	}

	_, another, err := webpush.GenerateVAPIDKeys()
	must(t, err)
	for name, pair := range map[string][2]string{
		"no keys": {"", ""}, "no private key": {public, ""}, "not keys": {"x", "s3cret"}, "not a pair": {another, private},
	} {
		err := s.AdoptKeys(pair[0], pair[1])
		if err == nil || pair[1] != "" && strings.Contains(err.Error(), pair[1]) {
			t.Errorf("%s: AdoptKeys = %v", name, err)
		}
	}
	if got, _, err := s.Keys(); err != nil || got != public {
		t.Errorf("a refused pair changed the keys: %v", err)
	}
}

func TestRenewKeys(t *testing.T) {
	s, c, path := tempPush(t)
	must(t, s.Subscribe("ipad", browserSub(t, "https://web.push.apple.com/a")))
	public, private, err := s.Keys()
	must(t, err)
	must(t, s.RenewKeys())
	for _, s := range []*PushStore{s, OpenPushStore(path, c.now)} {
		if got, gotPrivate, err := s.Keys(); err != nil || got == "" || got == public || gotPrivate == private {
			t.Errorf("Keys = %q, %v, want a new pair", got, err)
		}
		if d := held(t, s, "ipad"); d.Sub != nil {
			t.Error("the subscription to the old key is kept")
		}
	}
}

// Neither writes over a file that can't be understood.
func TestNewKeysLeaveABadPushFile(t *testing.T) {
	other, _, _ := tempPush(t)
	public, private, err := other.Keys()
	must(t, err)
	s, _, path := tempPush(t)
	must(t, os.MkdirAll(filepath.Dir(path), 0o700))
	must(t, os.WriteFile(path, []byte("{broken"), 0o600))
	wantPushFile(t, s.AdoptKeys(public, private), path)
	wantPushFile(t, s.RenewKeys(), path)
	if data, err := os.ReadFile(path); err != nil || string(data) != "{broken" {
		t.Errorf("the file is now %q, %v", data, err)
	}
}
