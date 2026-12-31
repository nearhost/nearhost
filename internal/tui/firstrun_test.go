package tui

import (
	"errors"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/hosts"
)

// started is a model whose engine has started, with the CA trusted or not.
func started(t *testing.T, trusted bool) (*Model, *fakeBackend) {
	t.Helper()
	f := newFake(t, sampleConfig())
	f.trusted = trusted
	m := sized(f)
	m.Update(startedMsg{})
	m.Update(machineMsg{caTrusted: trusted, hostsState: "2 names"})
	return m, f
}

// withGOOS makes the interface word its copy as on os until the test ends.
func withGOOS(t *testing.T, os string) {
	t.Helper()
	old := goos
	goos = os
	t.Cleanup(func() { goos = old })
}

func TestFirstRunIsShownWhenTheCAIsUntrusted(t *testing.T) {
	withGOOS(t, "linux")
	m, _ := started(t, false)
	wantScreen(t, m, "Welcome to Nearhost", "Two things ask for your password:",
		"• now: trusting the local certificate authority,", "so browsers accept HTTPS from Nearhost's web server",
		"• later: adding names to "+hosts.DefaultPath, "enter trust now · s/esc skip")
	// The main screen's keys wait.
	press(m, "n")
	if _, ok := m.form.(*firstRunForm); !ok {
		t.Errorf("n opened %T over the first-run screen", m.form)
	}
}

// Windows asks for no password: UAC and the certificate warning ask the
// user to approve each step.
func TestFirstRunAsksForApprovalOnWindows(t *testing.T) {
	withGOOS(t, "windows")
	m, _ := started(t, false)
	wantScreen(t, m, "Two things ask for your approval:", "• later: adding names to "+hosts.DefaultPath)
	if got := approvePrompt(); got != "approve the Windows prompt" {
		t.Errorf("approvePrompt() = %q", got)
	}
}

func TestFirstRunIsNotShownWhenTheCAIsTrusted(t *testing.T) {
	m, _ := started(t, true)
	if m.form != nil {
		t.Errorf("form %T with the CA trusted", m.form)
	}
}

func TestFirstRunTrusts(t *testing.T) {
	m, f := started(t, false)
	f.edit.trustErr = errors.New("the password was refused")
	settle(m, press(m, "enter"))
	wantScreen(t, m, "The password was refused", "enter try again · s/esc skip")
	f.edit.trustErr = nil
	cmd := press(m, "enter")
	wantScreen(t, m, "◐ Trusting the local certificate authority…")
	_, next := m.Update(cmd())
	_, next = m.Update(next())
	if m.form != nil || f.edit.trusts != 2 || m.sel != homeKey {
		t.Fatalf("form %T, trusts %d, selected %q", m.form, f.edit.trusts, m.sel)
	}
	wantScreen(t, m, "The local CA is now trusted.")
	run(m, next) // Home reads the machine again
	wantScreen(t, m, "local CA  ● trusted")
}

func TestFirstRunSkipsForTheSession(t *testing.T) {
	m, _ := started(t, false)
	settle(m, press(m, "s"))
	if m.form != nil {
		t.Fatalf("form %T after skipping", m.form)
	}
	m.Update(machineMsg{caTrusted: false})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if m.form != nil {
		t.Error("the first-run screen came back in the same session")
	}
	wantScreen(t, m, "local CA  ! not trusted. Run nearhost trust")
}

// The screen closes with the key that skips it, so a key typed straight after
// reaches the main screen.
func TestAKeyTypedRightAfterSkippingIsNotLost(t *testing.T) {
	for _, skip := range []string{"s", "esc"} {
		m, _ := started(t, false)
		cmd := press(m, skip)
		if m.form != nil {
			t.Fatalf("form %T straight after %s", m.form, skip)
		}
		press(m, "?")
		settle(m, cmd)
		if !m.showHelp {
			t.Errorf("the ? typed right after %s was lost", skip)
		}
	}
}

func TestTrustSuccessSetsTheFlagAtOnceAndAnOlderReadCannotUndoIt(t *testing.T) {
	m, _ := started(t, false)
	before := time.Now().Add(-time.Second)
	m.Update(caTrustedMsg{})
	if !m.caTrusted {
		t.Fatal("the flag stayed false after the trust step succeeded")
	}
	// A read that began before the bundle was rewritten arrives late.
	m.Update(machineMsg{readAt: before, caTrusted: false})
	if !m.caTrusted {
		t.Fatal("a read that began before the trust step flipped the flag back")
	}
	// A read that began afterwards is believed: the system store may not be
	// the one that took the CA.
	m.Update(machineMsg{readAt: time.Now().Add(time.Second), caTrusted: false})
	if m.caTrusted {
		t.Fatal("a later read that says not trusted was ignored")
	}
}

func TestFirstRunEscSkipsLikeS(t *testing.T) {
	m, _ := started(t, false)
	wantScreen(t, m, "enter trust now · s/esc skip")
	settle(m, press(m, "esc"))
	if m.form != nil {
		t.Fatalf("form %T after esc", m.form)
	}
	m.Update(machineMsg{caTrusted: false})
	if m.form != nil {
		t.Error("the first-run screen came back in the same session")
	}
}
