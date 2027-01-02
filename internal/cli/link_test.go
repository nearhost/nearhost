package cli

import (
	"context"
	"errors"
	"slices"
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
	watch   []bool // what the watch was set to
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
func (f *fakeLink) SetLinkWatch(_ context.Context, on bool) (control.LinkInfo, error) {
	f.watch = append(f.watch, on)
	return f.info, f.err
}
func (f *fakeLink) Unlink(context.Context) (bool, error) { return f.told, f.err }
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

func TestLinkCommandWatch(t *testing.T) {
	linked := control.LinkInfo{Linked: true, Machine: "leto"}
	for flag, want := range map[string]struct {
		on  bool
		out string
	}{
		"--watch=false": {false, "You are no longer told when mini can't reach leto.\n"},
		"--watch=true":  {true, "You are told when mini can't reach leto for 3 minutes.\n"},
		"--watch":       {true, "You are told when mini can't reach leto for 3 minutes.\n"},
	} {
		f := &fakeLink{info: linked}
		if out, err := runLink(t, f, "link", flag); err != nil || out != want.out || !slices.Equal(f.watch, []bool{want.on}) {
			t.Errorf("%s: output %q, %v, set to %v", flag, out, err, f.watch)
		}
	}
	// With a link, or what was meant for the flag, nothing is done.
	for _, args := range [][]string{{"link", "--watch=false", testLink}, {"link", testLink, "--watch"}, {"link", "--watch", "false"}} {
		f := &fakeLink{info: linked}
		_, err := runLink(t, f, args...)
		if m, ok := report.As(err); !ok || m.Code != report.CLIUsage || !strings.Contains(m.Title, "--watch=false") || len(f.watch)+len(f.joined) != 0 {
			t.Errorf("%q: %v, set to %v, joined %v", args, err, f.watch, f.joined)
		}
	}
	f := &fakeLink{err: report.Errorf(report.LinkNone, "Not linked.")}
	_, err := runLink(t, f, "link", "--watch=false")
	if m, ok := report.As(err); !ok || m.Code != report.LinkNone {
		t.Errorf("with no link: %v", err)
	}
	help, err := runLink(t, f, "link", "--help")
	if err != nil || !strings.Contains(help, "--watch=false") {
		t.Errorf("the help: %v\n%s", err, help)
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
	// On the core that joined, the devices use the other one's app, and opening
	// this one's is what brings its notifications to them. So it is whether or not
	// the other could be told.
	const own = "Unlinked from leto. This machine's devices get notifications again once its app is next opened on them.\n"
	const joined = "Unlinked from leto. Devices that use leto's app get only leto's notifications now. For mini's too, open mini's own app on the device, and turn on notifications there if they are off.\n"
	for _, told := range []bool{true, false} {
		for _, isJoined := range []bool{false, true} {
			want := own
			if isJoined {
				want = joined
			}
			f.told, f.info.Joined = told, isJoined
			out, err := runLink(t, f, "unlink")
			if err != nil || !strings.Contains(out, want) || strings.Contains(out, "Warning") == told || isJoined && strings.Contains(out, "once its app") {
				t.Errorf("joined %v, told %v: output %q, %v, want %q", isJoined, told, out, err, want)
			}
		}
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
