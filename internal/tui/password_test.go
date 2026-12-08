package tui

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// askFor opens the password box as the backend would, with check standing
// for sudo, and returns where its answer arrives.
func askFor(m *Model, why string, check func(context.Context, string) error) <-chan error {
	done := make(chan error, 1)
	m.Update(passwordMsg{why: why, check: check, done: done})
	return done
}

// The box asks over the screen, hides what is typed, and gives the
// password to the check; the right one closes it.
func TestPasswordBox(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	var got string
	done := askFor(m, "Nearhost needs your password to add a.test to /etc/hosts.", func(_ context.Context, pw string) error {
		got = pw
		return nil
	})
	typeText(m, "hunter2")
	wantScreen(t, m, "Password needed", "Nearhost needs your password to add a.test to /etc/hosts.", "password  •••••••", "enter continue · esc cancel")
	if s := screen(m); strings.Contains(s, "hunter2") {
		t.Fatalf("the password is on the screen:\n%s", s)
	}
	settle(m, press(m, "enter"))
	if got != "hunter2" {
		t.Errorf("checked %q", got)
	}
	if err := <-done; err != nil {
		t.Errorf("answer %v", err)
	}
	if m.password != nil {
		t.Error("the box stayed open")
	}
}

// A wrong password says so and empties the field; the third gives up.
func TestPasswordBoxWrongPasswords(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	tries := 0
	done := askFor(m, "Why.", func(context.Context, string) error {
		tries++
		return ErrWrongPassword
	})
	for i := 0; i < 2; i++ {
		typeText(m, "nope")
		settle(m, press(m, "enter"))
		wantScreen(t, m, "Sorry, try again.")
		if s := screen(m); strings.Contains(s, "•") {
			t.Errorf("the field was not emptied:\n%s", s)
		}
	}
	typeText(m, "nope")
	settle(m, press(m, "enter"))
	if err := <-done; !errors.Is(err, ErrThreeWrong) || err.Error() != "three wrong passwords; nothing was changed" {
		t.Errorf("answer %v", err)
	}
	if tries != 3 || m.password != nil {
		t.Errorf("tries %d, box %v", tries, m.password)
	}
}

// esc cancels, and so does quitting while the box is open.
func TestPasswordBoxCancels(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	done := askFor(m, "Why.", func(context.Context, string) error { return nil })
	press(m, "esc")
	if err := <-done; !errors.Is(err, ErrPasswordCancelled) {
		t.Errorf("esc: %v", err)
	}
	done = askFor(m, "Why.", func(context.Context, string) error { return nil })
	press(m, "ctrl+c")
	if err := <-done; !errors.Is(err, ErrPasswordCancelled) {
		t.Errorf("quit: %v", err)
	}
	done = askFor(m, "Why.", func(context.Context, string) error { return nil })
	if err := <-done; err == nil {
		t.Error("a request while quitting was taken")
	}
}

// The box opens above a form, which waits under it untouched.
func TestPasswordBoxAboveAForm(t *testing.T) {
	m, _, _ := projectFormModel(t)
	toPath(t, m, 0)
	done := askFor(m, "Why.", func(context.Context, string) error { return nil })
	typeText(m, "pw")
	if pf := m.form.(*projectForm); pf.path.value != "/work/here" {
		t.Errorf("typing reached the form: %q", pf.path.value)
	}
	wantScreen(t, m, "Password needed")
	settle(m, press(m, "enter"))
	<-done
	wantScreen(t, m, "Add project · path")
}

// Something other than a wrong password ends the box with that error.
func TestPasswordBoxOtherError(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	boom := errors.New("sudo: unable to resolve host")
	done := askFor(m, "Why.", func(context.Context, string) error { return boom })
	typeText(m, "pw")
	settle(m, press(m, "enter"))
	if err := <-done; !errors.Is(err, boom) {
		t.Errorf("answer %v", err)
	}
}

// lockedBuffer collects a program's output, safe to read while it writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// shown waits until the program has drawn text.
func (b *lockedBuffer) shown(t *testing.T, text string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		b.mu.Lock()
		ok := strings.Contains(b.buf.String(), text)
		b.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q never drawn", text)
		}
	}
}

// Through a real program: the backend asks with Suspender.Password, the
// password typed reaches its check, and asking again waits for the first
// box to close. A request whose context ends takes its box away.
func TestProgramAsksForAPassword(t *testing.T) {
	f := newFake(t, sampleConfig())
	in, typed := io.Pipe()
	t.Cleanup(func() { in.Close() })
	var out lockedBuffer
	p := tea.NewProgram(New(f, "/"), tea.WithInput(in), tea.WithOutput(&out), tea.WithWindowSize(100, 30), tea.WithoutSignalHandler())
	var s Suspender
	if err := s.Password(context.Background(), "Why.", nil); err != errNotRunning {
		t.Fatalf("Password before Attach = %v", err)
	}
	s.Attach(p)
	go p.Run()
	t.Cleanup(p.Kill)
	typeIn := func(text string) { go io.WriteString(typed, text) }

	checked := make(chan string, 2)
	check := func(_ context.Context, pw string) error {
		checked <- pw
		return nil
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- s.Password(context.Background(), "First reason.", check) }()
	out.shown(t, "First reason.")
	go func() { second <- s.Password(context.Background(), "Second reason.", check) }()
	typeIn("one\r")
	if err := <-first; err != nil || <-checked != "one" {
		t.Fatalf("first = %v", err)
	}
	out.shown(t, "Second reason.")
	typeIn("two\r")
	if err := <-second; err != nil || <-checked != "two" {
		t.Fatalf("second = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- s.Password(ctx, "Third reason.", check) }()
	out.shown(t, "Third reason.")
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatalf("a request whose context ended = %v", err)
	}
	p.Send(struct{}{}) // returns once the program has handled the box's removal
	typeIn("three\r")
	select {
	case pw := <-checked:
		t.Errorf("checked %q after the request ended", pw)
	case <-time.After(300 * time.Millisecond):
	}
}

// Clicks wait while the box is open.
func TestPasswordBoxTakesNoClicks(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	askFor(m, "Why.", func(context.Context, string) error { return nil })
	m.Update(tea.MouseClickMsg{X: 3, Y: bodyTop + 4, Button: tea.MouseLeft})
	if m.sel != homeKey {
		t.Errorf("a click selected %q under the box", m.sel)
	}
}

// Once the box has answered, nothing answers again before it closes: not
// esc, not the request going, not quitting. A second answer would block
// the interface on a channel nobody reads.
func TestPasswordBoxAnswersOnce(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	done := make(chan error, 1)
	m.Update(passwordMsg{why: "Why.", check: func(context.Context, string) error { return nil }, done: done})
	typeText(m, "pw")
	checked := press(m, "enter")() // the check, run; its answer not yet taken
	m.Update(checked)              // the box answers; its close is still to come
	finished := make(chan struct{})
	go func() {
		press(m, "esc")
		press(m, "enter")
		m.Update(passwordGoneMsg{done: done})
		press(m, "ctrl+c")
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("the interface blocked answering a second time")
	}
	if err := <-done; err != nil {
		t.Errorf("the answer was %v", err)
	}
}

// A password pasted with the line break it was copied with is the password
// alone.
func TestPasswordBoxPaste(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	var got string
	done := askFor(m, "Why.", func(_ context.Context, pw string) error {
		got = pw
		return nil
	})
	m.Update(tea.PasteMsg{Content: "secret\r\n"})
	settle(m, press(m, "enter"))
	<-done
	if got != "secret" {
		t.Errorf("checked %q", got)
	}
}

// The reason wraps between words, never inside a path.
func TestPasswordBoxWrapsTheReasonBetweenWords(t *testing.T) {
	m := New(newFake(t, sampleConfig()), "/work/here")
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 36})
	askFor(m, "Nearhost needs your password to add ipbar.test, website.test to /etc/hosts.", func(context.Context, string) error { return nil })
	wantScreen(t, m, "/etc/hosts.")
}

// blockedCheck is a password check that waits until it is released, and
// records whether its context ended first.
type blockedCheck struct {
	started   chan struct{}
	release   chan error
	cancelled chan struct{}
}

func newBlockedCheck() *blockedCheck {
	return &blockedCheck{started: make(chan struct{}), release: make(chan error), cancelled: make(chan struct{})}
}

func (c *blockedCheck) check(ctx context.Context, _ string) error {
	close(c.started)
	select {
	case err := <-c.release:
		return err
	case <-ctx.Done():
		close(c.cancelled)
		return <-c.release
	}
}

// enterBlocked types a password, presses enter and returns the channel the
// blocked check's message arrives on once it is released.
func enterBlocked(t *testing.T, m *Model, c *blockedCheck) <-chan tea.Msg {
	t.Helper()
	typeText(m, "hunter2")
	cmd := press(m, "enter")
	out := make(chan tea.Msg, 1)
	go func() { out <- cmd() }()
	<-c.started
	return out
}

// esc during the check closes the box, ends the check's context, and the
// requester gets the cancelled answer once.
func TestPasswordBoxEscCancelsTheCheck(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	c := newBlockedCheck()
	done := askFor(m, "Why.", c.check)
	late := enterBlocked(t, m, c)
	wantScreen(t, m, "Checking…", "esc cancel")
	settle(m, press(m, "esc"))
	if err := <-done; !errors.Is(err, ErrPasswordCancelled) {
		t.Errorf("answer %v", err)
	}
	<-c.cancelled
	if m.password != nil {
		t.Error("the box stayed open")
	}
	c.release <- nil
	m.Update(<-late)
	select {
	case err := <-done:
		t.Errorf("a second answer: %v", err)
	default:
	}
	if m.password != nil {
		t.Error("a late success reopened the box")
	}
}

// A late failure of the abandoned check shows nothing, and a box opened
// since is not touched by it.
func TestPasswordBoxLateResultIgnored(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	c := newBlockedCheck()
	askFor(m, "Why.", c.check)
	late := enterBlocked(t, m, c)
	settle(m, press(m, "esc"))
	next := askFor(m, "Again.", func(context.Context, string) error { return nil })
	typeText(m, "pw")
	c.release <- ErrWrongPassword
	m.Update(<-late)
	if s := screen(m); strings.Contains(s, "Sorry") || strings.Contains(s, "Checking") || !strings.Contains(s, "Again.") {
		t.Errorf("the late failure showed:\n%s", s)
	}
	if s := screen(m); !strings.Contains(s, "•") {
		t.Errorf("the new box lost its typed text:\n%s", s)
	}
	settle(m, press(m, "enter"))
	if err := <-next; err != nil {
		t.Errorf("the retry answered %v", err)
	}
}

// esc while the window is too small does nothing, as before.
func TestPasswordBoxEscIgnoredWhenSmall(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	c := newBlockedCheck()
	done := askFor(m, "Why.", c.check)
	late := enterBlocked(t, m, c)
	m.Update(tea.WindowSizeMsg{Width: 10, Height: 3})
	press(m, "esc")
	if m.password == nil {
		t.Error("esc closed the box in a small window")
	}
	c.release <- nil
	m.Update(<-late)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if err := <-done; err != nil {
		t.Errorf("answer %v", err)
	}
}

// A click on a cell of the field puts the cursor there.
func TestClickPasswordFieldMovesCursor(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	var got string
	askFor(m, "Why.", func(_ context.Context, pw string) error {
		got = pw
		return nil
	})
	typeText(m, "secret")
	x, y := find(t, m, "••••••")
	run(m, click(m, x+2, y))
	typeText(m, "X")
	settle(m, press(m, "enter"))
	if got != "seXcret" {
		t.Errorf("checked %q, want seXcret", got)
	}
}

// A click past the end of the typed password puts the cursor at the end.
func TestClickPastTheEndOfThePasswordPutsTheCursorAtTheEnd(t *testing.T) {
	m := sized(newFake(t, sampleConfig()))
	var got string
	askFor(m, "Why.", func(_ context.Context, pw string) error {
		got = pw
		return nil
	})
	typeText(m, "ab")
	press(m, "home")
	x, y := find(t, m, "••")
	run(m, click(m, x+2, y)) // the cursor's cell, after the dots
	typeText(m, "c")
	settle(m, press(m, "enter"))
	if got != "abc" {
		t.Errorf("checked %q, want abc", got)
	}
}
