package cli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// linkLines are the rows about the link in doctor's text, with their fixes, and
// the row that says whose app the notifications go through.
func linkLines(out string) string {
	var got []string
	keep := false
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "      ") {
			keep = strings.Contains(line, "  Link") || strings.Contains(line, "  Push  ")
		}
		if keep {
			got = append(got, line)
		}
	}
	return strings.Join(got, "\n")
}

func wantLinkLines(t *testing.T, out string, want ...string) {
	t.Helper()
	if got := linkLines(out); got != strings.Join(want, "\n") {
		t.Errorf("link lines:\n%s\nwant:\n%s\n\nall of it:\n%s", got, strings.Join(want, "\n"), out)
	}
}

// linkAt is the time at which the tests tell how long ago things were.
var linkAt = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

func past(d time.Duration) time.Time { return linkAt.Add(-d) }

func stopLinkClock(t *testing.T) {
	was := linkNow
	linkNow = func() time.Time { return linkAt }
	t.Cleanup(func() { linkNow = was })
}

func certPEM(srv *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

// linkedWith is a link to leto that answered 12 seconds ago and is in step,
// changed by change.
func linkedWith(change func(*control.LinkInfo)) *control.LinkInfo {
	l := &control.LinkInfo{Linked: true, Machine: "leto", URL: "https://nearhost.lab.example.dev", Watch: true,
		State: string(link.Answering), LastAnswered: past(12 * time.Second), LastCalled: past(20 * time.Second), InStep: true}
	if change != nil {
		change(l)
	}
	return l
}

func silent(state link.Standing, reason link.Reason) func(*control.LinkInfo) {
	return func(l *control.LinkInfo) {
		l.State, l.Reason, l.Since, l.InStep = string(state), string(reason), past(5*time.Minute), false
	}
}

// behind is a link that lacks some of what leto shares, for this reason.
func behind(why string) func(*control.LinkInfo) {
	return func(l *control.LinkInfo) {
		l.InStep, l.BehindSince, l.BehindReason = false, past(5*time.Minute), why
	}
}

// linkStates are the states a link can be in, with what status and doctor say.
var linkStates = []struct {
	name   string
	link   *control.LinkInfo
	status string
	doctor []string
}{
	{"none, or a core older than links", nil, "", nil},
	{"in step", linkedWith(nil),
		"Link: leto (answered 12 seconds ago, notifications in step)",
		[]string{"ok    Link             Linked with leto — answered 12 seconds ago, notifications in step"}},
	{"just linked", linkedWith(func(l *control.LinkInfo) { l.InStep, l.BehindSince = false, past(10*time.Second) }),
		"Link: leto (answered 12 seconds ago, notifications not in step yet)",
		[]string{"ok    Link             Linked with leto — answered 12 seconds ago, notifications not in step yet"}},
	{"behind, cut-off", linkedWith(behind("cut-off")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: not all that it shares arrives)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: not all that it shares arrives",
			"      fix: Check the network between the two and any proxy in front of leto, as long answers are cut off or come too slowly",
		}},
	{"behind, their-state", linkedWith(behind("their-state")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: it can't read all that it shares)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: it can't read all that it shares",
			"      fix: Run `nearhost doctor` on leto. If it names no file, core.log there says why",
		}},
	{"behind, unusable", linkedWith(behind("unusable")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: this machine can't use what leto shares)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: this machine can't use what leto shares",
			"      fix: Update Nearhost here and on leto to the same release",
		}},
	{"behind, not-saved", linkedWith(behind("not-saved")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: this machine can't save what leto shares)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: this machine can't save what leto shares",
			"      fix: Run `nearhost doctor` here, and check that the disk isn't full",
		}},
	{"behind, own-state", linkedWith(behind("own-state")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: this machine can't read all that it shares itself)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: this machine can't read all that it shares itself",
			"      fix: Run `nearhost doctor` here. If it names no file, core.log here says why",
		}},
	{"behind, busy", linkedWith(behind("busy")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: more comes each time it is taken)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: more comes each time it is taken",
			"      fix: Find what sends notifications on leto without a pause, and stop it",
		}},
	{"behind, too-long", linkedWith(behind("too-long")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: its answer is longer than this machine takes)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: its answer is longer than this machine takes",
			"      fix: Check that no other server answers at the address of leto, and update Nearhost here and on leto to the same release",
		}},
	{"behind, their-size", linkedWith(behind("their-size")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: it shares more than fits in an answer, without any notifications)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: it shares more than fits in an answer, without any notifications",
			"      fix: Remove what is no longer used on leto: paired devices, senders' tokens and servers",
		}},
	{"behind, own-size", linkedWith(behind("own-size")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: this machine shares more than fits in an answer, without any notifications)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: this machine shares more than fits in an answer, without any notifications",
			"      fix: Remove what is no longer used here: paired devices, senders' tokens and servers",
		}},
	{"behind, tired", linkedWith(behind("tired")),
		"Link: leto (answered 12 seconds ago, notifications out of step for 5 minutes: not all of it can be taken)",
		[]string{
			"warn  Link             Linked with leto — answered 12 seconds ago, notifications out of step for 5 minutes: not all of it can be taken",
			"      fix: Run `nearhost doctor` here and on leto",
		}},
	{"behind, and not checked since", linkedWith(func(l *control.LinkInfo) {
		behind("cut-off")(l)
		l.LastAnswered = past(91 * time.Second)
	}),
		"Link: leto (last answered 1 minute ago, and not checked since)",
		[]string{"info  Link             Linked with leto — last answered 1 minute ago, and not checked since"}},
	{"in step, and not checked since", linkedWith(func(l *control.LinkInfo) { l.LastAnswered = past(8 * time.Hour) }),
		"Link: leto (last answered 8 hours ago, and not checked since)",
		[]string{"info  Link             Linked with leto — last answered 8 hours ago, and not checked since"}},
	{"in step, as long ago as it may be", linkedWith(func(l *control.LinkInfo) { l.LastAnswered = past(90 * time.Second) }),
		"Link: leto (answered 1 minute ago, notifications in step)",
		[]string{"ok    Link             Linked with leto — answered 1 minute ago, notifications in step"}},
	{"not checked yet", linkedWith(func(l *control.LinkInfo) {
		l.State, l.InStep, l.LastAnswered, l.LastCalled = string(link.Unchecked), false, time.Time{}, time.Time{}
	}),
		"Link: leto (not checked yet)",
		[]string{"info  Link             Linked with leto — not checked yet"}},
	{"its first check failed", linkedWith(func(l *control.LinkInfo) {
		silent(link.NotAnswering, link.Unreachable)(l)
		l.Since = linkAt
	}),
		"Link: leto (no answer for 1 second: it can't be reached)",
		[]string{
			"warn  Link             Linked with leto — no answer for 1 second: it can't be reached",
			"      fix: Check that leto is on, that Nearhost runs there and that its address leads to it from here",
		}},
	{"certificate", linkedWith(silent(link.NotAnswering, link.Certificate)),
		"Link: leto (no answer for 5 minutes: its certificate can't be verified)",
		[]string{
			"warn  Link             Linked with leto — no answer for 5 minutes: its certificate can't be verified",
			"      fix: Run `nearhost doctor` on leto. If it has a new certificate authority since the two were linked, run `nearhost unlink` here, then link them again",
		}},
	{"unlinked there", linkedWith(silent(link.NotAnswering, link.NotLinked)),
		"Link: leto (no answer for 5 minutes: it says that it isn't linked with this machine any more)",
		[]string{
			"warn  Link             Linked with leto — no answer for 5 minutes: it says that it isn't linked with this machine any more",
			"      fix: Run `nearhost unlink` here, then link the two again",
		}},
	{"another 401", linkedWith(silent(link.NotAnswering, link.NotKnown)),
		"Link: leto (no answer for 5 minutes: what answers at its address doesn't know this machine's Nearhost)",
		[]string{
			"warn  Link             Linked with leto — no answer for 5 minutes: what answers at its address doesn't know this machine's Nearhost",
			"      fix: Check that its address leads to leto, and that Nearhost there is as new as here",
		}},
	{"refused", linkedWith(silent(link.NotAnswering, link.Refused)),
		"Link: leto (no answer for 5 minutes: what answers at its address isn't its Nearhost, or can't do what it is asked)",
		[]string{
			"warn  Link             Linked with leto — no answer for 5 minutes: what answers at its address isn't its Nearhost, or can't do what it is asked",
			"      fix: Run `nearhost doctor` on leto, and check that no other server answers at its address",
		}},
	{"its file", linkedWith(silent(link.NotAnswering, link.TheirFile)),
		"Link: leto (no answer for 5 minutes: it can't use the file that holds its link)",
		[]string{
			"warn  Link             Linked with leto — no answer for 5 minutes: it can't use the file that holds its link",
			"      fix: Run `nearhost doctor` on leto, which names the file",
		}},
	{"a reason of a newer core", linkedWith(silent(link.NotAnswering, "tired")),
		"Link: leto (no answer for 5 minutes: the calls fail)",
		[]string{
			"warn  Link             Linked with leto — no answer for 5 minutes: the calls fail",
			"      fix: Run `nearhost doctor` on leto",
		}},
	{"one way", linkedWith(silent(link.OneWay, link.Unreachable)),
		"Link: leto (it called this machine 20 seconds ago, but this machine's calls to it have failed for 5 minutes: it can't be reached)",
		[]string{
			"warn  Link             Linked with leto — it called this machine 20 seconds ago, but this machine's calls to it have failed for 5 minutes: it can't be reached",
			"      fix: Check what stands in the way in that direction, such as a firewall on leto, and that its address leads to it from here",
		}},
	{"one way, by its certificate", linkedWith(silent(link.OneWay, link.Certificate)),
		"Link: leto (it called this machine 20 seconds ago, but this machine's calls to it have failed for 5 minutes: its certificate can't be verified)",
		[]string{
			"warn  Link             Linked with leto — it called this machine 20 seconds ago, but this machine's calls to it have failed for 5 minutes: its certificate can't be verified",
			"      fix: Run `nearhost doctor` on leto. If it has a new certificate authority since the two were linked, run `nearhost unlink` here, then link them again",
		}},
	{"restarting", linkedWith(silent(link.Restarting, "")),
		"Link: leto (it said 5 minutes ago that it is restarting)",
		[]string{"info  Link             Linked with leto — it said 5 minutes ago that it is restarting"}},
	{"stopped", linkedWith(silent(link.Stopped, "")),
		"Link: leto (it was stopped 5 minutes ago)",
		[]string{"info  Link             Linked with leto — it was stopped 5 minutes ago"}},
	{"not watched", linkedWith(func(l *control.LinkInfo) { l.Watch = false }),
		"Link: leto (answered 12 seconds ago, notifications in step; the watch is off)",
		[]string{"ok    Link             Linked with leto — answered 12 seconds ago, notifications in step; the watch is off"}},
	{"clocks, ahead", linkedWith(func(l *control.LinkInfo) { l.ClockAhead = 185 }),
		"Link: leto (answered 12 seconds ago, notifications in step) (warning: leto's clock is 3 minutes ahead of this machine's, so an older notification can replace a newer one)",
		[]string{
			"ok    Link             Linked with leto — answered 12 seconds ago, notifications in step",
			"warn  Link clocks      leto's clock is 3 minutes ahead of this machine's, so an older notification can replace a newer one",
			"      fix: Have both machines set their clocks from the internet",
		}},
	{"clocks, behind", linkedWith(func(l *control.LinkInfo) { l.ClockAhead = -61 }),
		"Link: leto (answered 12 seconds ago, notifications in step) (warning: leto's clock is 1 minute behind this machine's, so an older notification can replace a newer one)",
		[]string{
			"ok    Link             Linked with leto — answered 12 seconds ago, notifications in step",
			"warn  Link clocks      leto's clock is 1 minute behind this machine's, so an older notification can replace a newer one",
			"      fix: Have both machines set their clocks from the internet",
		}},
	{"push keys", linkedWith(func(l *control.LinkInfo) { l.KeysDiffer = true }),
		"Link: leto (answered 12 seconds ago, notifications in step) (warning: this machine and leto have different push keys, so neither can push to the other's devices)",
		[]string{
			"ok    Link             Linked with leto — answered 12 seconds ago, notifications in step",
			"FAIL  Link push keys   this machine and leto have different push keys, so neither can push to the other's devices",
			"      fix: Run `nearhost unlink` here, then link the two again",
		}},
	{"joined", linkedWith(func(l *control.LinkInfo) { l.Joined = true }),
		"Link: leto (answered 12 seconds ago, notifications in step)",
		[]string{
			"ok    Link             Linked with leto — answered 12 seconds ago, notifications in step",
			"ok    Push             notifications from this machine go through the app from leto",
		}},
	{"a name that isn't fit to print", linkedWith(func(l *control.LinkInfo) { l.Machine = "le\x1b[2Jto\n" }),
		"Link: le[2Jto (answered 12 seconds ago, notifications in step)",
		[]string{"ok    Link             Linked with le[2Jto — answered 12 seconds ago, notifications in step"}},
}

func TestDoctorLinkAsksTheRunningCore(t *testing.T) {
	stopLinkClock(t)
	for _, tc := range linkStates {
		t.Run(tc.name, func(t *testing.T) {
			m := newPushMachine(t)
			// What the files say doesn't count.
			if err := link.OpenFile(m.files.link).Save(link.Peer{Core: "c", Machine: "hera", URL: "https://nearhost.hera.example.dev", Token: "s3cret"}); err != nil {
				t.Fatal(err)
			}
			m.core(t, control.Status{Link: tc.link, Network: &control.NetworkInfo{On: true}})
			wantLinkLines(t, m.run(t, m.backend(), nil), tc.doctor...)
		})
	}
}

// Status has one line, after the network's.
func TestStatusSaysHowTheLinkIs(t *testing.T) {
	stopLinkClock(t)
	for _, tc := range linkStates {
		t.Run(tc.name, func(t *testing.T) {
			st := control.Status{Info: testStatus.Info, Link: tc.link,
				Network: &control.NetworkInfo{On: true, URL: "https://nearhost.mini.example.dev", Certificates: "ca"}}
			var out strings.Builder
			if err := printStatus(&out, st, "", &report.Collector{}); err != nil {
				t.Fatal(err)
			}
			_, after, ok := strings.Cut(out.String(), "Network: https://nearhost.mini.example.dev (local CA)\n")
			if want := tc.status; !ok || strings.TrimSuffix(after, "\n") != want || strings.Count(after, "\n") > 1 {
				t.Errorf("after the network's line comes %q, want %q", after, want)
			}
		})
	}
}

// What is wrong is told apart by its code, and every row but those that say that
// all is well has one that is known.
func TestDoctorLinkCodes(t *testing.T) {
	stopLinkClock(t)
	for _, tc := range []struct {
		link *control.LinkInfo
		row  string
		want report.Code
	}{
		{linkedWith(nil), "Link", ""},
		{linkedWith(silent(link.NotAnswering, link.Unreachable)), "Link", report.LinkUnreachable},
		{linkedWith(silent(link.OneWay, link.Certificate)), "Link", report.LinkCertificate},
		{linkedWith(silent(link.NotAnswering, link.NotLinked)), "Link", report.LinkNotLinked},
		{linkedWith(silent(link.NotAnswering, link.NotKnown)), "Link", report.LinkRefused},
		{linkedWith(silent(link.Stopped, "")), "Link", report.LinkOtherLeft},
		{linkedWith(silent(link.Unchecked, "")), "Link", report.DoctorNotChecked},
		{linkedWith(func(l *control.LinkInfo) { l.InStep, l.BehindSince = false, past(time.Hour) }), "Link", report.LinkBehind},
		{linkedWith(func(l *control.LinkInfo) { l.KeysDiffer = true }), "Link push keys", report.LinkKeysDiffer},
		{linkedWith(func(l *control.LinkInfo) { l.ClockAhead = 90 }), "Link clocks", report.LinkClocksDiffer},
	} {
		m := newPushMachine(t)
		m.core(t, control.Status{Link: tc.link})
		saveConfig(t, configHome(t), netCfg("ca"))
		rows, _ := doctorRows(t, m.backend())
		if row, ok := rows[tc.row]; !ok || tc.want == "" && row["code"] != nil || tc.want != "" && row["code"] != string(tc.want) {
			t.Errorf("%s %s: the row %s is %v, want the code %q", tc.link.State, tc.link.Reason, tc.row, row, tc.want)
		}
	}
}

// The devices here that the other core can't push to are known, and named.
func TestDoctorLinkNamesTheDevicesOfAnotherKey(t *testing.T) {
	stopLinkClock(t)
	m := newPushMachine(t)
	m.core(t, control.Status{
		Network: &control.NetworkInfo{On: true},
		Link:    linkedWith(func(l *control.LinkInfo) { l.KeysDiffer = true }),
		Push: &control.PushStatus{Devices: []control.DevicePush{
			{Name: "iPhone", Subscribed: true, Confirmed: time.Now()}, {Name: "Mac", LastError: "gone"}, {Name: "iPad", Subscribed: true, Confirmed: time.Now()},
		}},
	})
	wantLinkLines(t, m.run(t, m.backend(), nil),
		"ok    Link             Linked with leto — answered 12 seconds ago, notifications in step",
		"FAIL  Link push keys   this machine and leto have different push keys, so neither can push to the other's devices: here, iPhone and iPad",
		"      fix: Run `nearhost unlink` here, then link the two again")
}

// With no core running link.json says with whom, and no more can be known. Doctor
// leaves the file as it is, and calls nobody.
func TestDoctorLinkWithoutACore(t *testing.T) {
	var called atomic.Int32
	leto := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called.Add(1) }))
	t.Cleanup(leto.Close)
	m := newPushMachine(t)
	wantLinkLines(t, m.run(t, m.backend(), nil))
	if _, err := os.Stat(m.files.link); err == nil {
		t.Error("doctor made link.json")
	}

	save := func(p link.Peer) {
		t.Helper()
		p.Core, p.Machine, p.URL, p.Token = "c", "leto", leto.URL, "s3cret"
		if err := link.OpenFile(m.files.link).Save(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(m.files.link, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	save(link.Peer{})
	before, err := os.Stat(m.files.link)
	if err != nil {
		t.Fatal(err)
	}
	wantLinkLines(t, m.run(t, m.backend(), nil),
		"info  Link             Linked with leto — how the link is can't be said, as Nearhost isn't running here",
		"      fix: Start it with nearhost -d, then run nearhost doctor again")
	if after, err := os.Stat(m.files.link); err != nil || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("doctor changed link.json: %v, %v", after, err)
	}
	save(link.Peer{Joined: true, Unwatched: true})
	wantLinkLines(t, m.run(t, m.backend(), nil),
		"info  Link             Linked with leto — how the link is can't be said, as Nearhost isn't running here; the watch is off",
		"      fix: Start it with nearhost -d, then run nearhost doctor again",
		"ok    Push             notifications from this machine go through the app from leto")
	if n := called.Load(); n != 0 {
		t.Errorf("doctor called leto %d times", n)
	}
}

// A link file that can't be used is a failure that names it, whether the core or
// doctor found that. The core itself names no path, as devices get its status.
func TestDoctorLinkFile(t *testing.T) {
	for _, running := range []bool{false, true} {
		m := newPushMachine(t)
		if err := os.WriteFile(m.files.link, []byte(`{"token":"s3cret"`), 0o600); err != nil {
			t.Fatal(err)
		}
		if running {
			m.core(t, control.Status{Link: &control.LinkInfo{Problem: "Nearhost on mini can't read the file."}})
		}
		out := m.run(t, m.backend(), nil)
		wantLinkLines(t, out,
			"FAIL  Link file        Nearhost could not read or understand "+m.files.link+", which holds the link to another core.",
			"      fix: Repair the file.",
			"           Or end the link, then link the two cores again:",
			"             nearhost unlink")
		if strings.Contains(out, "s3cret") {
			t.Errorf("running %v: doctor prints the token", running)
		}
		rows, _ := doctorRows(t, m.backend())
		if rows["Link file"]["code"] != string(report.LinkFile) {
			t.Errorf("running %v: the row is %v", running, rows["Link file"])
		}
	}
	var out strings.Builder
	st := control.Status{Info: testStatus.Info, Link: &control.LinkInfo{Problem: "Nearhost on mini can't read the file."}}
	if err := printStatus(&out, st, "", &report.Collector{}); err != nil || !strings.HasSuffix(out.String(), "Link: not known (Nearhost here can't read or understand the file that holds the link to another core. Run `nearhost doctor` here, which names the file to repair, or `nearhost unlink` and then link the two again.)\n") {
		t.Errorf("status prints %v\n%s", err, out.String())
	}
}

// A core that has no link to speak of says nothing, and has no file made.
func TestCoreStatusWithoutALink(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", testutil.TempDir(t, "nh"))
	t.Setenv("XDG_CONFIG_HOME", testutil.TempDir(t, "nh"))
	notes, _, err := openNotifications(true, new(atomic.Pointer[engine.Engine]), new(atomic.Pointer[devices.Store]), control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(notes.Close)
	eng := engine.New(&config.Config{}, engine.Options{})
	c := &coreBackend{coreOps: &coreOps{eng: eng, notes: notes}, ctx: context.Background()}
	data, err := json.Marshal(c.Status())
	if err != nil || strings.Contains(string(data), `"link"`) {
		t.Errorf("status = %s, %v", data, err)
	}
	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("link.json was made")
	}
	if l := (&coreBackend{coreOps: &coreOps{eng: eng}, ctx: context.Background()}).Status().Link; l != nil {
		t.Errorf("with no notification service = %+v", l)
	}
}

// Status has what GET /v1/link gives, and neither holds what only this machine's
// owner may see: paired devices get it.
func TestCoreStatusSaysHowTheLinkIs(t *testing.T) {
	const secret = "s3cret-answer-of-leto"
	leto := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		report.WriteProblem(w, report.Errorf(report.LinkFile, "%s", secret).Because("%s", secret), nil)
	}))
	t.Cleanup(leto.Close)
	p := link.Peer{Core: "core-leto", Machine: "leto", URL: leto.URL, RootPEM: certPEM(leto), Token: "s3cret-token", Accepts: "s3cret-hash", PushKey: "s3cret-key", Joined: true}
	notes := linkedNotes(t, p, control.NewHub())
	c := &coreBackend{coreOps: &coreOps{eng: engine.New(&config.Config{}, engine.Options{}), notes: notes}, ctx: context.Background()}
	check := func(when string, state link.Standing, reason link.Reason, problem ...string) {
		t.Helper()
		var l *control.LinkInfo
		testutil.WaitUntil(t, 10*time.Second, func() bool {
			l = c.Status().Link
			return l != nil && l.State == string(state) && l.Reason == string(reason)
		}, when)
		info, err := c.LinkInfo()
		if err != nil {
			t.Fatal(err)
		}
		if info.Since.Equal(l.Since) {
			info.Since = l.Since
		}
		if info != *l {
			t.Errorf("%s: GET /v1/link gives %+v, and status %+v", when, info, *l)
		}
		for _, want := range problem {
			if !strings.Contains(l.Problem, want) {
				t.Errorf("%s: the problem is %q, want it to hold %q", when, l.Problem, want)
			}
		}
		data, err := json.Marshal(c.Status())
		if err != nil {
			t.Fatal(err)
		}
		path, _ := config.LinkPath()
		for _, s := range []string{"s3cret", path, "BEGIN CERTIFICATE", "link.json"} {
			if strings.Contains(string(data), s) {
				t.Errorf("%s: status holds %q: %s", when, s, data)
			}
		}
	}
	check("before it starts", link.Unchecked, "", "different push keys")
	notes.link.Start(func(context.Context) ([]link.Machine, error) { return []link.Machine{{Name: "mini"}}, nil })
	check("once it has called", link.NotAnswering, link.TheirFile,
		"The Nearhost on leto doesn't answer: it can't use the file that holds its link. Run `nearhost doctor` on leto", "mini and leto have different push keys")

	path, err := config.LinkPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"token":"s3cret"`), 0o600); err != nil {
		t.Fatal(err)
	}
	l := c.Status().Link
	if l == nil || l.Linked || !strings.HasPrefix(l.Problem, "Nearhost on mini can't read") || strings.Contains(l.Problem, path) || strings.Contains(l.Problem, "s3cret") {
		t.Errorf("with a broken file status = %+v", l)
	}
}

// LinkInfo.Problem is read on a phone too, where no machine is this one: it names
// the machines. What status and doctor print is read on this one.
func TestLinkProblemNamesTheMachines(t *testing.T) {
	stopLinkClock(t)
	local := regexp.MustCompile(`(?i)\b(here|this machine|this one|this nearhost|this core)\b`)
	check := func(name, problem string, faulty bool) {
		t.Helper()
		if (problem != "") != faulty {
			t.Errorf("%s: the problem is %q", name, problem)
		}
		if m := local.FindString(problem); m != "" {
			t.Errorf("%s: %q says %q", name, problem, m)
		}
		if faulty && !strings.Contains(problem, "mini") && !strings.Contains(problem, "leto") {
			t.Errorf("%s: %q names no machine", name, problem)
		}
	}
	seen := map[string]bool{}
	for _, tc := range linkStates {
		if tc.link == nil {
			continue
		}
		faulty := false
		for _, line := range tc.doctor {
			faulty = faulty || strings.HasPrefix(line, "warn") || strings.HasPrefix(line, "FAIL")
		}
		check(tc.name, linkProblem(*tc.link, "mini"), faulty)
		seen[tc.link.Reason], seen[tc.link.BehindReason] = true, true
	}
	check("the file", linkFileProblem("mini"), true)
	// Every reason, both ways: a one-way link has words of its own.
	for _, why := range []link.Reason{link.Unreachable, link.Certificate, link.Refused, link.NotLinked, link.NotKnown, link.TheirFile} {
		if !seen[string(why)] {
			t.Errorf("no state above has the reason %q", why)
		}
		check("one way, "+string(why), linkProblem(*linkedWith(silent(link.OneWay, why)), "mini"), true)
	}
	for _, why := range []link.Lag{link.CutOff, link.TheirState, link.Unusable, link.NotSaved, link.OwnState, link.Busy, link.TooLong, link.TheirSize, link.OwnSize} {
		if !seen[string(why)] {
			t.Errorf("no state above is behind by %q", why)
		}
	}
	for _, tc := range []struct {
		change func(*control.LinkInfo)
		want   string
	}{
		{silent(link.OneWay, link.NotLinked), "Calls from mini to leto fail, though leto's reach mini: it says that it isn't linked with mini any more. Run `nearhost unlink` on mini, then link the two again."},
		{func(l *control.LinkInfo) { l.ClockAhead = 90 }, "The clock of leto is ahead of mini's, so an older notification can replace a newer one. Have both machines set their clocks from the internet."},
		{behind("own-state"), "The Nearhost on mini doesn't have all that leto shares: mini can't read all that it shares itself. Run `nearhost doctor` on mini. If it names no file, core.log on mini says why."},
	} {
		if got := linkProblem(*linkedWith(tc.change), "mini"); got != tc.want {
			t.Errorf("the problem is %q, want %q", got, tc.want)
		}
	}
}

// What leto's address gives for what leto shares, and the words that it leads to.
func TestLinkWordsForWhatAnswers(t *testing.T) {
	const proxy = "not all that it shares arrives|check the network between the two and any proxy in front of leto, as long answers are cut off or come too slowly"
	for what, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"a proxy's 502": {http.StatusBadGateway, "<h1>s3cret</h1>", proxy},
		"a proxy's 504": {http.StatusGatewayTimeout, `{"title":"s3cret"}`, proxy},
		"a proxy's 413": {http.StatusRequestEntityTooLarge, "", proxy},
		"a page":        {http.StatusOK, "<h1>s3cret</h1>", proxy},
		"too long": {http.StatusOK, strings.Repeat("s3cret", 8<<20/6+1),
			"its answer is longer than this machine takes|check that no other server answers at the address of leto, and update Nearhost here and on leto to the same release"},
		"leto's own words": {http.StatusInternalServerError, `{"code":"notify.push-file","title":"No.","level":"error"}`,
			"it can't read all that it shares|run `nearhost doctor` on leto. If it names no file, core.log there says why"},
	} {
		t.Run(what, func(t *testing.T) {
			leto := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/state") {
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
					return
				}
				io.WriteString(w, `{"digest":"another","core":"core-leto"}`)
			}))
			t.Cleanup(leto.Close)
			p := link.Peer{Core: "core-leto", Machine: "leto", URL: leto.URL, RootPEM: certPEM(leto), Token: "s3cret-token"}
			c := &coreOps{notes: linkedNotes(t, p, control.NewHub())}
			c.notes.link.Start(func(context.Context) ([]link.Machine, error) { return []link.Machine{{Name: "mini"}}, nil })
			var l control.LinkInfo
			testutil.WaitUntil(t, 10*time.Second, func() bool {
				var err error
				l, err = c.LinkInfo()
				return err == nil && !l.BehindSince.IsZero()
			}, "mini to be behind")
			w := linkSays(l, l.BehindSince.Add(behindAfter+time.Second), linkHere)[0]
			_, why, _ := strings.Cut(w.detail, "out of step for 1 minute: ")
			if got := why + "|" + w.fix; got != tc.want {
				t.Errorf("it is said %q, want %q", got, tc.want)
			}
		})
	}
}

// What a linked core shares includes its devices, so a file of them that can't be
// read is named, though none of them takes pushes.
func TestDoctorNamesTheDevicesFileOfALinkedCore(t *testing.T) {
	m := newPushMachine(t)
	if err := os.WriteFile(m.files.devices, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := "warn  Push             not checked: " + m.files.devices + " is not a devices file: "
	if out := m.run(t, m.backend(), nil); strings.Contains(out, want) {
		t.Errorf("with no link doctor says:\n%s", out)
	}
	if err := link.OpenFile(m.files.link).Save(link.Peer{Core: "c", Machine: "leto", URL: "https://nearhost.lab.example.dev", Token: "s3cret"}); err != nil {
		t.Fatal(err)
	}
	if out := m.run(t, m.backend(), nil); strings.Count(out, want) != 1 {
		t.Errorf("with no core doctor doesn't name the file:\n%s", out)
	}
	m.core(t, control.Status{Link: linkedWith(nil), Push: &control.PushStatus{Problem: "broken too", Devices: []control.DevicePush{}}})
	if out := m.run(t, m.backend(), nil); strings.Count(out, want) != 1 || !strings.Contains(out, "FAIL  Push file ") {
		t.Errorf("with a core doctor doesn't name both files:\n%s", out)
	}
}
