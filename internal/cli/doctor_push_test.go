package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

const pushEndpoint = "https://web.push.apple.com/SecretEndpointOfThisDevice"

// pushMachine is a doctor backend whose notification files are in a folder of
// the test's.
type pushMachine struct {
	*coreMachine
	files pushFiles
}

func newPushMachine(t *testing.T) *pushMachine {
	t.Helper()
	dir := t.TempDir()
	return &pushMachine{coreMachine: newCoreMachine(t), files: pushFiles{
		push:    filepath.Join(dir, "push.json"),
		tokens:  filepath.Join(dir, "notify-tokens.json"),
		devices: filepath.Join(dir, "devices.json"),
		link:    filepath.Join(dir, "link.json"),
	}}
}

func (m *pushMachine) backend() doctorBackend {
	b := m.coreMachine.backend()
	b.pushFiles = func() (pushFiles, error) { return m.files, nil }
	return b
}

// pair writes the devices file, with a device of each name whose ID is its
// name.
func (m *pushMachine) pair(t *testing.T, names ...string) {
	t.Helper()
	var list []map[string]any
	for _, n := range names {
		list = append(list, map[string]any{"name": n, "id": n})
	}
	data, err := json.Marshal(map[string]any{"devices": list})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.files.devices, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// store is the push store of the files, on a clock that reads *at.
func (m *pushMachine) store(at *time.Time) *notify.PushStore {
	return notify.OpenPushStore(m.files.push, func() time.Time { return *at })
}

// subscribed is a store with each name subscribed two hours ago.
func (m *pushMachine) subscribed(t *testing.T, names ...string) (*notify.PushStore, *time.Time) {
	t.Helper()
	m.pair(t, names...)
	at := time.Now().Add(-2*time.Hour - time.Minute)
	s := m.store(&at)
	for _, n := range names {
		if err := s.Subscribe(n, testSubscription(t, pushEndpoint)); err != nil {
			t.Fatal(err)
		}
	}
	return s, &at
}

// run is doctor's text with cfg, or with a networked config when cfg is nil.
func (m *pushMachine) run(t *testing.T, b doctorBackend, cfg *config.Config) string {
	t.Helper()
	if cfg == nil {
		cfg = netCfg("ca")
	}
	saveConfig(t, configHome(t), cfg)
	out, _ := execute(t, newDoctorCmd(b), "doctor")
	return out
}

// pushLines are the rows about notifications in doctor's text, with their
// fixes.
func pushLines(out string) string {
	var got []string
	keep := false
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "      ") {
			keep = strings.Contains(line, "Push") || strings.Contains(line, "Token file")
		}
		if keep {
			got = append(got, line)
		}
	}
	return strings.Join(got, "\n")
}

func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	if got := pushLines(out); got != strings.Join(want, "\n") {
		t.Errorf("push lines:\n%s\nwant:\n%s\n\nall of it:\n%s", got, strings.Join(want, "\n"), out)
	}
}

// Push is optional, so with no device subscribed doctor says nothing of it.
func TestDoctorPushNobodySubscribed(t *testing.T) {
	for name, set := range map[string]func(*testing.T, *pushMachine){
		"no files": func(*testing.T, *pushMachine) {},
		"a paired device that never subscribed": func(t *testing.T, m *pushMachine) {
			m.pair(t, "iPhone")
			now := time.Now()
			if err := m.store(&now).SetSettings("iPhone", notify.Settings{}); err != nil {
				t.Fatal(err)
			}
		},
		"a device that turned notifications off after a push failed": func(t *testing.T, m *pushMachine) {
			s, _ := m.subscribed(t, "iPhone")
			must := func(err error) {
				if err != nil {
					t.Fatal(err)
				}
			}
			must(s.Result("iPhone", pushEndpoint, "403 Forbidden"))
			must(s.Unsubscribe("iPhone"))
		},
		"a subscribed device that is no longer paired": func(t *testing.T, m *pushMachine) {
			m.subscribed(t, "iPhone")
			m.pair(t)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newPushMachine(t)
			set(t, m)
			// Not networked either, which is no matter with no device.
			wantLines(t, m.run(t, m.backend(), &config.Config{}))
		})
	}
}

func TestDoctorPushWorking(t *testing.T) {
	m := newPushMachine(t)
	s, at := m.subscribed(t, "iPhone", "iPad")
	*at = time.Now().Add(-5*time.Minute - time.Second)
	// A push that failed and a later one that was accepted is working.
	if err := s.Result("iPhone", pushEndpoint, "the push service answered 500"); err != nil {
		t.Fatal(err)
	}
	if err := s.Result("iPhone", pushEndpoint, ""); err != nil {
		t.Fatal(err)
	}
	out := m.run(t, m.backend(), nil)
	wantLines(t, out,
		"ok    Push to iPhone   confirmed 2 hours ago, last push accepted 5 minutes ago",
		"ok    Push to iPad     confirmed 2 hours ago, no push accepted yet")
	if strings.Contains(out, "received") {
		t.Errorf("says received:\n%s", out)
	}
}

func TestDoctorPushFailed(t *testing.T) {
	m := newPushMachine(t)
	s, at := m.subscribed(t, "iPhone", "iPad", "Mac")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	*at = time.Now().Add(-5*time.Minute - time.Second)
	must(s.Result("iPhone", pushEndpoint, ""))
	must(s.Result("iPhone", pushEndpoint, "the push service answered 403 Forbidden"))
	must(s.Result("iPad", pushEndpoint, "couldn't reach the push service"))
	must(s.Gone("Mac", pushEndpoint))
	wantLines(t, m.run(t, m.backend(), nil),
		"warn  Push to iPhone   confirmed 2 hours ago, last push accepted 5 minutes ago, latest push failed: the push service answered 403 Forbidden",
		"      fix: Open the Nearhost app on iPhone. This warning clears with the next push that is accepted",
		"warn  Push to iPad     confirmed 2 hours ago, latest push failed: couldn't reach the push service",
		"      fix: Open the Nearhost app on iPad. This warning clears with the next push that is accepted",
		"warn  Push to Mac      confirmed 2 hours ago, latest push failed: The push service ended this device's subscription.",
		"      fix: Open the Nearhost app on Mac and turn notifications on again")
	rows, _ := doctorRows(t, m.backend())
	if got := rows["Push to iPad"]["code"]; got != string(report.NotifyPushFailed) {
		t.Errorf("code %v", got)
	}
}

// A device's name and why a push failed come from outside, and keep no
// control characters, in the text or in --json.
func TestDoctorPushCleansOutsideText(t *testing.T) {
	m := newPushMachine(t)
	name := "i\x1b[31mPhone\n"
	s, _ := m.subscribed(t, name)
	if err := s.Result(name, pushEndpoint, "no\x1b]0;title\x07\nway"); err != nil {
		t.Fatal(err)
	}
	out := m.run(t, m.backend(), nil)
	stdout, _, _ := runSplit(t, m.backend(), "doctor", "--json")
	for _, got := range []string{out, stdout} {
		for _, bad := range []string{"\x1b", "\x07", `\u001b`, `\u0007`, `Phone\n`, `\nway`, "\nway"} {
			if strings.Contains(got, bad) {
				t.Errorf("%q in:\n%s", bad, got)
			}
		}
	}
}

// Doctor reads push.json and changes nothing: a file it can't use stays as
// it is, its mode too.
func TestDoctorPushFileBroken(t *testing.T) {
	m := newPushMachine(t)
	broken := []byte(`{"private":"SecretPrivateKey"`)
	if err := os.WriteFile(m.files.push, broken, 0o644); err != nil {
		t.Fatal(err)
	}
	out := m.run(t, m.backend(), nil)
	wantLines(t, out,
		"FAIL  Push file        Nearhost can't understand "+m.files.push+", so it is left as it is.",
		"      fix: Repair the file, or delete it: every device then has to turn notifications on again.")
	if strings.Contains(out, "SecretPrivateKey") {
		t.Errorf("quotes the file:\n%s", out)
	}
	rows, _ := doctorRows(t, m.backend())
	if got := rows["Push file"]["code"]; got != string(report.NotifyPushFile) {
		t.Errorf("code %v", got)
	}
	got, err := os.ReadFile(m.files.push)
	if err != nil || !bytes.Equal(got, broken) {
		t.Errorf("the file is now %q, %v", got, err)
	}
	if info, err := os.Stat(m.files.push); err != nil {
		t.Error(err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
		t.Errorf("the file's mode changed: %v", info.Mode())
	}
}

// With the paired devices unknown, doctor says that push was not checked, not
// nothing, core or no core. Where nobody uses push it is still quiet.
func TestDoctorPushDevicesFileBroken(t *testing.T) {
	m := newPushMachine(t)
	if err := os.WriteFile(m.files.devices, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := m.store(&now).SetSettings("iPhone", notify.Settings{}); err != nil {
		t.Fatal(err)
	}
	wantLines(t, m.run(t, m.backend(), nil))

	m.subscribed(t, "iPhone")
	if err := os.WriteFile(m.files.devices, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		out := pushLines(m.run(t, m.backend(), nil))
		if !strings.HasPrefix(out, "warn  Push             not checked: "+m.files.devices+" is not a devices file: ") ||
			!strings.HasSuffix(out, "\n      fix: Correct the file, then run `nearhost doctor` again") {
			t.Errorf("push lines:\n%s", out)
		}
		rows, _ := doctorRows(t, m.backend())
		if got := rows["Push"]["code"]; got != string(report.DoctorNotChecked) {
			t.Errorf("code %v", got)
		}
	}
	check()
	// A core that can't read it either says nothing of push.
	m.core(t, control.Status{Network: &control.NetworkInfo{On: true}})
	check()
}

// noStatusCore answers all but its status, which it is too busy to give.
type noStatusCore struct{ pushCore }

func (noStatusCore) Status() control.Status { panic(http.ErrAbortHandler) }

// A core that doesn't say how pushes go leaves them not checked.
func TestDoctorPushCoreGivesNoStatus(t *testing.T) {
	m := newPushMachine(t)
	info := thisCore(control.StartedDetached)
	srv, err := control.Listen(control.SocketPath(m.runDir), noStatusCore{pushCore{envCore: envCore{info: info, calls: &m.calls}}}, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	out := pushLines(m.run(t, m.backend(), nil))
	if !strings.HasPrefix(out, "warn  Push             not checked: ") || !strings.HasSuffix(out, "\n      fix: Run `nearhost doctor` again") {
		t.Errorf("push lines:\n%s", out)
	}
}

func TestDoctorPushNotNetworked(t *testing.T) {
	m := newPushMachine(t)
	m.subscribed(t, "iPhone")
	wantLines(t, m.run(t, m.backend(), &config.Config{}),
		"warn  Push             networked mode is off, so no device is pushed to",
		"      fix: Turn on networked mode with a network section in the config: see nearhost.dev/docs/other-devices/",
		"ok    Push to iPhone   confirmed 2 hours ago, no push accepted yet")
	rows, _ := doctorRows(t, m.backend())
	if got := rows["Push"]["code"]; got != string(report.NotifyPushOff) {
		t.Errorf("code %v", got)
	}
}

// Senders on the network get a plain 401 while the token file can't be used,
// so doctor says why, whether or not a device is subscribed.
func TestDoctorPushTokenFile(t *testing.T) {
	m := newPushMachine(t)
	tokens := notify.OpenTokens(m.files.tokens, time.Now)
	token, err := tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	wantLines(t, m.run(t, m.backend(), nil))

	broken := []byte(`{"tokens":[{"name":"ci","hash":"` + token + `"}]}`)
	if err := os.WriteFile(m.files.tokens, broken, 0o600); err != nil {
		t.Fatal(err)
	}
	out := m.run(t, m.backend(), nil)
	wantLines(t, out,
		"FAIL  Token file       Nearhost can't understand "+m.files.tokens+", so it is left as it is.",
		"      fix: Repair the file, or delete it and make each sender a new token.")
	if strings.Contains(out, token) {
		t.Errorf("shows the token:\n%s", out)
	}
	rows, _ := doctorRows(t, m.backend())
	if got := rows["Token file"]["code"]; got != string(report.NotifyTokenFile) {
		t.Errorf("code %v", got)
	}
	// A running core says nothing of the file, so it is read all the same.
	m.core(t, control.Status{})
	wantContains(t, m.run(t, m.backend(), nil), "FAIL  Token file")
}

// Neither a device's address nor its keys, nor the core's, is in what doctor
// prints.
func TestDoctorPushShowsNoSecret(t *testing.T) {
	m := newPushMachine(t)
	s, _ := m.subscribed(t, "iPhone")
	if err := s.Result("iPhone", pushEndpoint, "403 Forbidden"); err != nil {
		t.Fatal(err)
	}
	d, err := s.Device("iPhone")
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := s.Keys()
	if err != nil {
		t.Fatal(err)
	}
	out := m.run(t, m.backend(), &config.Config{})
	stdout, stderr, _ := runSplit(t, m.backend(), "doctor", "--json")
	for _, secret := range []string{"SecretEndpoint", "web.push.apple.com", d.Sub.Auth, d.Sub.P256dh, public, private} {
		if all := out + stdout + stderr; strings.Contains(all, secret[:8]) {
			t.Errorf("%q in:\n%s", secret, all)
		}
	}
}

// pushCore is a control backend that answers status with status.
type pushCore struct {
	envCore
	status control.Status
}

func (c pushCore) Status() control.Status { return c.status }

func (m *pushMachine) core(t *testing.T, status control.Status) {
	t.Helper()
	status.Info = thisCore(control.StartedDetached)
	srv, err := control.Listen(control.SocketPath(m.runDir),
		pushCore{envCore: envCore{info: status.Info, calls: &m.calls}, status: status}, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
}

// With a core running, what it says stands, not the files it may have read
// before they changed.
func TestDoctorPushAsksTheRunningCore(t *testing.T) {
	on := &control.NetworkInfo{On: true}
	confirmed := time.Now().Add(-3*time.Hour - time.Minute)
	phone := control.DevicePush{Name: "iPhone", Subscribed: true, Confirmed: confirmed}
	for _, tc := range []struct {
		name   string
		status control.Status
		want   []string
	}{
		{"working", control.Status{Network: on, Push: &control.PushStatus{Devices: []control.DevicePush{phone}}},
			[]string{"ok    Push to iPhone   confirmed 3 hours ago, no push accepted yet"}},
		{"not networked", control.Status{Push: &control.PushStatus{Devices: []control.DevicePush{phone}}},
			[]string{
				"warn  Push             networked mode is off, so no device is pushed to",
				"      fix: Turn on networked mode with a network section in the config: see nearhost.dev/docs/other-devices/",
				"ok    Push to iPhone   confirmed 3 hours ago, no push accepted yet",
			}},
		{"its file can't be read", control.Status{Network: on, Push: &control.PushStatus{Problem: "Nearhost can't read /x/push.json."}},
			[]string{
				"FAIL  Push file        Nearhost can't read /x/push.json.",
				"      fix: Repair the file, or delete it: every device then has to turn notifications on again.",
			}},
		{"nothing to say, or a core older than push", control.Status{Network: on}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newPushMachine(t)
			m.subscribed(t, "OtherDevice")
			m.core(t, tc.status)
			out := m.run(t, m.backend(), nil)
			wantLines(t, out, tc.want...)
		})
	}
}

// Status says how pushes go to the devices that have taken them, with their
// names, whether or not the core holds the devices store open. A client asks
// for it every second, so the push file is not read for it.
func TestCoreStatusSaysHowPushesGo(t *testing.T) {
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
	notes, problem, err := openNotifications(true, new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store]), control.NewHub())
	if err != nil || problem != nil {
		t.Fatalf("openNotifications: %v, %v", problem, err)
	}
	t.Cleanup(notes.Close)
	eng := engine.New(&config.Config{}, engine.Options{})
	c := &coreBackend{coreOps: &coreOps{eng: eng, devices: store, notes: notes}, ctx: context.Background()}

	if p := c.Status().Push; p != nil {
		t.Errorf("with no device subscribed = %+v", p)
	}
	if err := c.SubscribePush(list[1].ID, testSubscription(t, pushEndpoint), false); err != nil {
		t.Fatal(err)
	}
	named := func(p *control.PushStatus) {
		t.Helper()
		if p == nil || p.Problem != "" || len(p.Devices) != 1 || p.Devices[0].Name != "iPhone" ||
			!p.Devices[0].Subscribed || p.Devices[0].Confirmed.IsZero() {
			t.Errorf("status = %+v, want the iPhone, subscribed", p)
		}
	}
	named(c.Status().Push)
	path, err := config.PushPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	named(c.Status().Push)
	// With the page not served the core has no store open.
	c.devices = nil
	named(c.Status().Push)

	if err := c.RevokeDevice("iPhone"); err != nil {
		t.Fatal(err)
	}
	if p := c.Status().Push; p != nil {
		t.Errorf("after the device is revoked = %+v", p)
	}
	if p := (&coreBackend{coreOps: &coreOps{eng: eng}, ctx: context.Background()}).Status().Push; p != nil {
		t.Errorf("with no notification service = %+v", p)
	}
}

// A push file the core can't use is what status says of push.
func TestCoreStatusSaysThePushFileIsBroken(t *testing.T) {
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
	notes, problem, err := openNotifications(true, new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store]), control.NewHub())
	if err != nil || problem != nil {
		t.Fatalf("openNotifications: %v, %v", problem, err)
	}
	t.Cleanup(notes.Close)
	// As a core does once it has started, which reads the file.
	notes.forgetUnpaired()
	notes.pruning.Wait()
	c := &coreBackend{coreOps: &coreOps{eng: engine.New(&config.Config{}, engine.Options{}), notes: notes}, ctx: context.Background()}
	if p := c.Status().Push; p == nil || !strings.Contains(p.Problem, path) {
		t.Errorf("status = %+v, want the file named", p)
	}
}
