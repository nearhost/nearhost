package cli

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/report"
)

const testLink = "https://nearhost.lab.example.dev:6327/link#K7Q2MFXD"

// fakeLink is a core as the link commands see it.
type fakeLink struct {
	code    control.LinkCode
	states  []control.LinkCodeState
	asked   []string // the codes asked about
	devices []control.DeviceInfo
	info    control.LinkInfo
	joined  []string // the links joined
	told    bool
	err     error
}

func (f *fakeLink) NewLinkCode(context.Context) (control.LinkCode, error) { return f.code, f.err }
func (f *fakeLink) LinkCodeState(_ context.Context, code string) (control.LinkCodeState, error) {
	f.asked = append(f.asked, code)
	return f.states[min(len(f.asked), len(f.states))-1], nil
}
func (f *fakeLink) JoinLink(_ context.Context, url string) (control.LinkInfo, error) {
	f.joined = append(f.joined, url)
	return f.info, f.err
}
func (f *fakeLink) LinkInfo(context.Context) (control.LinkInfo, error) { return f.info, nil }
func (f *fakeLink) Unlink(context.Context) (bool, error)               { return f.told, f.err }
func (f *fakeLink) Devices(context.Context) ([]control.DeviceInfo, error) {
	return f.devices, nil
}

func runLink(t *testing.T, f *fakeLink, args ...string) (string, error) {
	t.Helper()
	old := pairPoll
	pairPoll = time.Millisecond
	t.Cleanup(func() { pairPoll = old })
	host := osHostname
	osHostname = func() (string, error) { return "mini.example.dev", nil }
	t.Cleanup(func() { osHostname = host })
	dial := func() (linkAPI, error) { return f, nil }
	if args[0] == "unlink" {
		return execute(t, newUnlinkCmd(dial), args...)
	}
	return execute(t, newLinkCmd(dial), args...)
}

func TestLinkCommandWaits(t *testing.T) {
	f := &fakeLink{
		code:   control.LinkCode{URL: testLink + ".ab12", Expires: time.Now().Add(10 * time.Minute)},
		states: []control.LinkCodeState{{}, {}, {Linked: true, Machine: "mini"}},
	}
	out, err := runLink(t, f, "link")
	if err != nil {
		t.Fatal(err)
	}
	want := "On the other machine, run:\n  nearhost link '" + testLink + ".ab12'\n" +
		"Waiting for it. The link works once and expires in 10 minutes.\nLinked with mini.\n"
	if out != want {
		t.Errorf("output:\n%s\nwant:\n%s", out, want)
	}
	if len(f.asked) != 3 || f.asked[0] != "K7Q2MFXD" {
		t.Errorf("asked about %q, want the code alone, three times", f.asked)
	}
}

func TestLinkCommandExpires(t *testing.T) {
	f := &fakeLink{code: control.LinkCode{URL: testLink, Expires: time.Now().Add(time.Minute)}, states: []control.LinkCodeState{{Expired: true}}}
	_, err := runLink(t, f, "link")
	m, ok := report.As(err)
	if !ok || m.Code != report.LinkCodeInvalid || strings.Contains(report.LogText(m), "K7Q2MFXD") {
		t.Errorf("link = %v", err)
	}
}

// A join may end after its code's time, which the core alone knows of.
func TestLinkCommandLeavesExpiryToTheCore(t *testing.T) {
	f := &fakeLink{code: control.LinkCode{URL: testLink, Expires: time.Now().Add(-time.Second)}, states: []control.LinkCodeState{{}, {Linked: true, Machine: "mini"}}}
	if out, err := runLink(t, f, "link"); err != nil || !strings.HasSuffix(out, "Linked with mini.\n") {
		t.Errorf("output %q, %v", out, err)
	}
}

func TestLinkCommandSaysThatTheOtherMachineFailed(t *testing.T) {
	f := &fakeLink{code: control.LinkCode{URL: testLink, Expires: time.Now().Add(time.Minute)}, states: []control.LinkCodeState{{}, {Failed: true, Machine: "mini"}}}
	out, err := runLink(t, f, "link")
	if err == nil || !strings.Contains(err.Error(), "failed on mini") || strings.Contains(out, "Linked with") {
		t.Errorf("output %q, %v", out, err)
	}
}

func TestLinkCommandJoins(t *testing.T) {
	subscribed := control.DeviceInfo{Name: "iPad", Push: &control.DevicePush{Subscribed: true}}
	for name, tc := range map[string]struct {
		devices []control.DeviceInfo
		dropped bool
	}{
		"no devices":          {nil, false},
		"none that subscribe": {[]control.DeviceInfo{{Name: "iPad"}, {Name: "iPhone", Push: &control.DevicePush{}}}, false},
		"one that did":        {[]control.DeviceInfo{{Name: "iPhone"}, subscribed}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeLink{devices: tc.devices, info: control.LinkInfo{Linked: true, Machine: "leto", Joined: true}}
			out, err := runLink(t, f, "link", testLink)
			if err != nil || len(f.joined) != 1 || f.joined[0] != testLink {
				t.Fatalf("joined %q, %v", f.joined, err)
			}
			want := "Linked with leto. Devices that get notifications from leto now get them from mini too.\n"
			if tc.dropped {
				want += "Devices that got them from mini's own app were turned off, so that nothing comes twice.\n"
			}
			if out != want {
				t.Errorf("output:\n%s\nwant:\n%s", out, want)
			}
		})
	}
}

func TestUnlinkCommand(t *testing.T) {
	f := &fakeLink{told: true, info: control.LinkInfo{Linked: true, Machine: "leto"}}
	out, err := runLink(t, f, "unlink")
	if err != nil || !strings.HasPrefix(out, "Unlinked from leto.") || strings.Contains(out, "nearhost unlink") {
		t.Errorf("output %q, %v", out, err)
	}
	f.told = false
	out, err = runLink(t, f, "unlink")
	if err != nil || !strings.Contains(out, "Unlinked from leto.") || !strings.Contains(out, "nearhost unlink") {
		t.Errorf("with leto down: output %q, %v, want it to say to run it there too", out, err)
	}
	f.err = report.Errorf(report.LinkNone, "Not linked.")
	if _, err := runLink(t, f, "unlink"); err == nil {
		t.Error("an error is not returned")
	}
}

func TestLinkCommandsNeedTheCore(t *testing.T) {
	dial := func() (linkAPI, error) { return nil, control.ErrNotRunning }
	for name, run := range map[string]func() (string, error){
		"link":     func() (string, error) { return execute(t, newLinkCmd(dial), "link") },
		"link url": func() (string, error) { return execute(t, newLinkCmd(dial), "link", testLink) },
		"unlink":   func() (string, error) { return execute(t, newUnlinkCmd(dial), "unlink") },
	} {
		_, err := run()
		if m, ok := report.As(err); !ok || m.Code != report.CoreNotRunning || !errors.Is(err, control.ErrNotRunning) {
			t.Errorf("%s = %v, want %s", name, err, report.CoreNotRunning)
		}
	}
}
