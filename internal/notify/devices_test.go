package notify

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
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

func TestCheckEndpoint(t *testing.T) {
	for _, raw := range []string{
		"https://web.push.apple.com/x",
		"https://fcm.googleapis.com/fcm/send/x",
		"https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://db5p.notify.windows.com/w/?token=x",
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
			if s.Device("phone").Sub != nil {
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

	d := OpenPushStore(path, c.now).Device("phone")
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
	want := Settings{Off: []string{"site.down"}, Muted: []Mute{{Source: leto, App: "backup"}, {Source: leto, All: true}}}
	must(t, s.SetSettings("phone", want))
	// Settings need no key, and a device may set them before it subscribes.
	if d := s.Device("phone"); d.Sub != nil || !reflect.DeepEqual(d.Settings, want) {
		t.Fatalf("device = %+v", d)
	}

	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, s.Unsubscribe("phone"))
	if d := OpenPushStore(path, c.now).Device("phone"); d.Sub != nil || !d.Confirmed.IsZero() || d.Key != "" || !reflect.DeepEqual(d.Settings, want) {
		t.Fatalf("after Unsubscribe, device = %+v", d)
	}

	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Gone("phone", newEndpoint))
	if d := OpenPushStore(path, c.now).Device("phone"); d.Sub != nil || !reflect.DeepEqual(d.Settings, want) {
		t.Fatalf("after Gone, device = %+v", d)
	}
}

func TestDeviceIsACopy(t *testing.T) {
	s, _, _ := tempPush(t)
	if d := s.Device("nobody"); d.DeviceID != "nobody" || d.Settings.Off == nil || d.Settings.Muted == nil {
		t.Fatalf("an unknown device = %+v, want its ID and empty lists", d)
	}
	set := Settings{Off: []string{"site.down"}}
	must(t, s.SetSettings("phone", set))
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	set.Off[0] = "changed by the caller"
	d := s.Device("phone")
	d.Settings.Off[0] = "changed by the caller"
	d.Sub.Endpoint = "changed by the caller"
	if d := s.Device("phone"); d.Settings.Off[0] != "site.down" || d.Sub.Endpoint != newEndpoint {
		t.Fatalf("a caller changed the store: %+v", d)
	}
}

func TestSubscriptionResult(t *testing.T) {
	s, c, path := tempPush(t)
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))

	must(t, s.Result("phone", oldEndpoint, ""))
	sent := c.t
	if d := s.Device("phone"); !d.LastPush.Equal(sent) || d.LastError != "" {
		t.Fatalf("after a push, device = %+v", d)
	}

	c.t = c.t.Add(1)
	must(t, s.Result("phone", oldEndpoint, "403 Forbidden"))
	if d := OpenPushStore(path, c.now).Device("phone"); !d.LastPush.Equal(sent) || d.LastError != "403 Forbidden" {
		t.Fatalf("after a failure, device = %+v; LastPush is the last one accepted", d)
	}

	// Confirming the same address says nothing about the error; a new one
	// starts clean.
	must(t, s.Subscribe("phone", *s.Device("phone").Sub))
	if got := s.Device("phone").LastError; got != "403 Forbidden" {
		t.Fatalf("after confirming, LastError = %q", got)
	}
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Result("phone", oldEndpoint, "a late answer for the old address"))
	if got := s.Device("phone").LastError; got != "" {
		t.Fatalf("on a new address, LastError = %q", got)
	}

	must(t, s.Result("nobody", newEndpoint, "x"))
	if d := s.Device("nobody"); d.LastError != "" {
		t.Fatalf("a result made a device: %+v", d)
	}
}

func TestGoneKeepsANewerSubscription(t *testing.T) {
	s, _, _ := tempPush(t)
	must(t, s.Subscribe("phone", browserSub(t, oldEndpoint)))
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Gone("phone", oldEndpoint))
	if d := s.Device("phone"); d.Sub == nil || d.Sub.Endpoint != newEndpoint {
		t.Fatalf("device = %+v, want the newer subscription", d)
	}
	must(t, s.Gone("nobody", newEndpoint))
}

func TestSubscribedDropsUnpaired(t *testing.T) {
	s, c, path := tempPush(t)
	must(t, s.Subscribe("phone", browserSub(t, newEndpoint)))
	must(t, s.Subscribe("tablet", browserSub(t, oldEndpoint)))
	must(t, s.Subscribe("lost", browserSub(t, "https://web.push.apple.com/lost")))
	must(t, s.SetSettings("quiet", Settings{Off: []string{"site.down"}}))

	got, err := s.Subscribed([]string{"tablet", "quiet", "phone", "never-seen"})
	must(t, err)
	var names []string
	for _, d := range got {
		names = append(names, d.DeviceID)
	}
	wantIDs(t, names, "tablet", "phone")

	data, err := os.ReadFile(path)
	must(t, err)
	if strings.Contains(string(data), "lost") {
		t.Fatal("the unpaired device is still in the file")
	}
	if d := OpenPushStore(path, c.now).Device("quiet"); len(d.Settings.Off) != 1 {
		t.Fatalf("a paired device without a subscription lost its settings: %+v", d)
	}
}

func TestBadPushFileIsAnError(t *testing.T) {
	for name, content := range map[string]string{
		"not JSON":     `{"private":"hidden-key" oh no`,
		"empty":        "",
		"wrong shape":  `["hidden-key"]`,
		"half a pair":  `{"private":"hidden-key"}`,
		"a bad device": `{"devices":{"phone":{"confirmed":"hidden-key"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, _, path := tempPush(t)
			must(t, os.MkdirAll(filepath.Dir(path), 0o700))
			must(t, os.WriteFile(path, []byte(content), 0o600))

			_, keyErr := s.PublicKey()
			_, _, pairErr := s.Keys()
			_, listErr := s.Subscribed(nil)
			for method, err := range map[string]error{
				"PublicKey":   keyErr,
				"Keys":        pairErr,
				"Subscribed":  listErr,
				"Subscribe":   s.Subscribe("phone", browserSub(t, newEndpoint)),
				"Unsubscribe": s.Unsubscribe("phone"),
				"SetSettings": s.SetSettings("phone", Settings{}),
				"Result":      s.Result("phone", newEndpoint, ""),
				"Gone":        s.Gone("phone", newEndpoint),
			} {
				if err == nil {
					t.Errorf("%s: no error", method)
				} else if !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "hidden-key") {
					t.Errorf("%s: error must name the file and not quote it: %v", method, err)
				}
			}
			if d := s.Device("phone"); d.Sub != nil {
				t.Errorf("Device = %+v, want an empty one", d)
			}
			data, err := os.ReadFile(path)
			must(t, err)
			if string(data) != content {
				t.Errorf("the file was changed to %q", data)
			}
		})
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
