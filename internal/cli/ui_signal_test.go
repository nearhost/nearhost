package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/tui"
)

// signalRun runs bare `nearhost` with its interface in a real program
// without a terminal, and with stop signals the test sends.
type signalRun struct {
	// sigs carries the stop signals the interface listens for.
	sigs chan os.Signal
	// core is the core the interface starts, which counts the shutdowns
	// the interface asked for.
	core *steeredCore
	// program receives the program once it is made.
	program chan *tea.Program
	// passwordOpened is closed once the program has taken the message
	// that opens the password box.
	passwordOpened chan struct{}
	// ended receives what the run returned.
	ended chan error
	// root runs the interface's steps as root.
	root asRoot
}

// startSignalRun starts bare `nearhost`, which starts its core, and returns
// once its program is made. The program is killed when the test ends,
// should it still run.
func startSignalRun(t *testing.T) (*signalRun, *tea.Program) {
	t.Helper()
	cfgPath := configHome(t)
	r := &signalRun{
		sigs:           make(chan os.Signal, 2),
		core:           newSteeredCore(t, cfgPath),
		program:        make(chan *tea.Program, 1),
		passwordOpened: make(chan struct{}),
		ended:          make(chan error, 1),
	}
	// Started for the interface, as a core spawned for it says.
	r.core.info.StartedBy = control.StartedTUI
	ran := false
	b := fakeUI(t, true, &ran)
	b.stops = func() (<-chan os.Signal, func()) { return r.sigs, func() {} }
	b.detach = r.core.detach(func([]string) { r.core.serve() })
	b.rootMade = func(root asRoot) { r.root = root }
	var opened sync.Once
	b.run = func(m tea.Model, attach func(*tea.Program)) error {
		p := uiProgram(m, tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithWindowSize(100, 30),
			tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
				if msg != nil && reflect.TypeOf(msg).String() == "tui.passwordMsg" {
					opened.Do(func() { close(r.passwordOpened) })
				}
				return msg
			}))
		attach(p)
		r.program <- p
		_, err := p.Run()
		return err
	}
	go func() {
		_, err := runRoot(t, uiRoot(b), "--config", cfgPath, "--https-port", "8443", "--http-port", "8080")
		r.ended <- err
	}()
	select {
	case p := <-r.program:
		t.Cleanup(func() {
			p.Kill()
			<-r.ended
		})
		return r, p
	case err := <-r.ended:
		t.Fatalf("the interface did not run: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the interface did not run")
	}
	return nil, nil
}

// waitQuit fails the test unless the run ends within a few seconds, without
// an error, after asking for one shutdown.
func (r *signalRun) waitQuit(t *testing.T, why string) {
	t.Helper()
	select {
	case err := <-r.ended:
		r.ended <- err // for the cleanup
		if err != nil {
			t.Fatalf("the interface ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the interface did not quit on %s", why)
	}
	if n := r.shutdowns(); n != 1 {
		t.Errorf("the interface asked for %d shutdowns, want 1", n)
	}
}

// shutdowns is how many times the interface asked the core to stop.
func (r *signalRun) shutdowns() int {
	n := 0
	for _, a := range r.core.asked() {
		if a == "Stop" {
			n++
		}
	}
	return n
}

// A closed terminal sends a hangup. The interface quits as it does on
// Ctrl-C, which never asks: it stops the core it started, then ends.
func TestTheInterfaceQuitsOnAHangup(t *testing.T) {
	r, _ := startSignalRun(t)
	r.sigs <- syscall.SIGHUP
	r.waitQuit(t, "a hangup")
	if r.stoppedForGood() {
		t.Error("a hangup, which a reboot sends too, stopped the core for good")
	}
}

// stoppedForGood is whether the core was asked to stop for good.
func (r *signalRun) stoppedForGood() bool {
	r.core.mirrorCore.mu.Lock()
	defer r.core.mirrorCore.mu.Unlock()
	return r.core.forGood
}

// The user's own Ctrl-C comes as a key, and stops the core for good.
func TestTheInterfaceStopsTheCoreForGood(t *testing.T) {
	r, p := startSignalRun(t)
	p.Send(ctrlC)
	r.waitQuit(t, "ctrl-C")
	if !r.stoppedForGood() {
		t.Error("the user quit, and the core wasn't stopped for good")
	}
}

// The password box takes every key but Ctrl-C. A hangup with it open still
// quits, and answers the box as cancelled.
func TestTheInterfaceQuitsOnAHangupWithThePasswordBoxOpen(t *testing.T) {
	r, p := startSignalRun(t)
	var s tui.Suspender
	s.Attach(p)
	asked := make(chan error, 1)
	go func() {
		asked <- s.Password(context.Background(), "Nearhost needs your password.", func(context.Context, string) error { return nil })
	}()
	select {
	case <-r.passwordOpened:
	case <-time.After(10 * time.Second):
		t.Fatal("the password box did not open")
	}
	r.sigs <- syscall.SIGHUP
	r.waitQuit(t, "a hangup with the password box open")
	select {
	case err := <-asked:
		if !errors.Is(err, tui.ErrPasswordCancelled) {
			t.Errorf("the password box answered %v, want it cancelled", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the password box was not answered")
	}
}

// lend lends the terminal to a step, as sudo's password prompt has it, and
// returns once the step runs. The step ends, and the interface takes the
// terminal back, when release is called; lent then receives its result.
func (r *signalRun) lend(t *testing.T) (release func(), lent <-chan error) {
	t.Helper()
	running, end, result := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		result <- r.root.suspend(context.Background(), func(io.Reader, io.Writer) error {
			close(running)
			<-end
			return nil
		})
	}()
	select {
	case <-running:
	case err := <-result:
		t.Fatalf("the step did not run: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the step did not run")
	}
	return func() { close(end) }, result
}

// waitTaken waits until the interface has taken every signal sent, and a
// moment more for it to act on the last.
func (r *signalRun) waitTaken(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(r.sigs) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the interface did not take the signal")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
}

// Ctrl-C at sudo's password prompt in the terminal interrupts nearhost too,
// as sudo shares its process group. It ends the prompt only: the interface
// comes back. A hangup meanwhile quits once the prompt has ended.
func TestAnInterruptWhileTheTerminalIsLentEndsOnlyTheStep(t *testing.T) {
	r, _ := startSignalRun(t)
	release, lent := r.lend(t)
	r.sigs <- os.Interrupt
	r.waitTaken(t)
	release()
	if err := <-lent; err != nil {
		t.Fatalf("the step returned %v", err)
	}
	select {
	case err := <-r.ended:
		r.ended <- err // for the cleanup
		t.Fatalf("the interface quit on Ctrl-C at the step: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if n := r.shutdowns(); n != 0 {
		t.Fatalf("the interface asked for %d shutdowns on Ctrl-C at the step", n)
	}

	release, lent = r.lend(t)
	r.sigs <- syscall.SIGHUP
	r.waitTaken(t)
	if n := r.shutdowns(); n != 0 {
		t.Fatalf("the interface asked for %d shutdowns while the step ran", n)
	}
	release()
	if err := <-lent; err != nil {
		t.Fatalf("the step returned %v", err)
	}
	r.waitQuit(t, "a hangup while the terminal was lent")
}
