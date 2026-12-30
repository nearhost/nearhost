package cli

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
)

// A script whose title is "token" must not take help for success.
func TestNotifyTokenAloneIsAUsageError(t *testing.T) {
	notifyMachine(t)
	out, errText, code := runNotify(t, nil, "notify", "token", "--verbose")
	if code != 1 || out != "" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errText)
	}
	wantText(t, errText, "(cli.usage)", "nearhost notify token add <name>", "nearhost notify token list",
		"nearhost notify token remove <name>")
	out, errText, code = runNotify(t, nil, "notify", "token", "--help")
	if code != 0 || errText != "" {
		t.Fatalf("--help: code %d, stderr %q", code, errText)
	}
	wantText(t, out, "Available Commands:")
}

func TestNotifyTokensWithNoCore(t *testing.T) {
	notifyMachine(t)
	out, errText, code := runNotify(t, nil, "notify", "token", "add", "homelab")
	if code != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	token := strings.TrimSuffix(out, "\n")
	if !strings.HasPrefix(token, "nhs_") || out != token+"\n" || strings.ContainsAny(token, " \n") {
		t.Fatalf("stdout = %q, want the token alone", out)
	}
	wantText(t, errText, "isn't shown again")
	if strings.Contains(errText, token) {
		t.Errorf("the advice holds the token: %q", errText)
	}

	out, errText, code = runNotify(t, nil, "notify", "token", "list")
	if code != 0 || errText != "" {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	wantText(t, out, "NAME CREATED LAST USED", "homelab just now never")
	if strings.Contains(out, "nhs_") {
		t.Errorf("list shows a token: %q", out)
	}

	_, errText, code = runNotify(t, nil, "notify", "token", "add", "homelab")
	wantText(t, errText, "already a token with that name")
	if code != 1 {
		t.Errorf("code %d", code)
	}

	out, _, code = runNotify(t, nil, "notify", "token", "remove", "homelab")
	if code != 0 || out != "Removed \"homelab\".\n" {
		t.Errorf("code %d, stdout %q", code, out)
	}
	_, errText, code = runNotify(t, nil, "notify", "token", "remove", "homelab")
	wantText(t, errText, "There is no token with that name.", "nearhost notify token list")
	if code != 1 {
		t.Errorf("code %d", code)
	}
	out, _, _ = runNotify(t, nil, "notify", "token", "list")
	wantText(t, out, "There are no tokens.")
}

// tokenCore is a running core's side of the tokens.
type tokenCore struct {
	control.UnimplementedActions
	infoCore
	mu    sync.Mutex
	names []string
}

func (c *tokenCore) AddNotifyToken(name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names = append(c.names, name)
	return "nhs_from-the-core", nil
}

func (c *tokenCore) NotifyTokens() ([]control.NotifyToken, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []control.NotifyToken
	for _, n := range c.names {
		out = append(out, control.NotifyToken{Name: n, Created: time.Now()})
	}
	return out, nil
}

func (c *tokenCore) RemoveNotifyToken(name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.names = slices.DeleteFunc(c.names, func(n string) bool { return n == name })
	return nil
}

func controlSocket(t *testing.T) string {
	t.Helper()
	runDir, err := config.RunDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return control.SocketPath(runDir)
}

func noTokenFile(t *testing.T) {
	t.Helper()
	path, err := config.NotifyTokensPath()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the token file was written: %v", err)
	}
}

func TestNotifyTokensGoThroughARunningCore(t *testing.T) {
	notifyMachine(t)
	core := &tokenCore{}
	srv, err := control.Listen(controlSocket(t), core, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	out, errText, code := runNotify(t, nil, "notify", "token", "add", "homelab")
	if code != 0 || out != "nhs_from-the-core\n" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errText)
	}
	out, _, _ = runNotify(t, nil, "notify", "token", "list")
	wantText(t, out, "homelab just now never")
	if _, errText, code := runNotify(t, nil, "notify", "token", "remove", "homelab"); code != 0 || len(core.names) != 0 {
		t.Fatalf("code %d, stderr %q", code, errText)
	}
	noTokenFile(t)
}

// A core that runs but doesn't answer must never have the file written under
// it.
func TestNotifyTokensWithACoreThatDoesNotAnswer(t *testing.T) {
	notifyMachine(t)
	l, err := net.Listen("unix", controlSocket(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	for _, args := range [][]string{{"add", "homelab"}, {"list"}, {"remove", "homelab"}} {
		out, errText, code := runNotify(t, nil, append([]string{"notify", "token"}, args...)...)
		if code != 1 || out != "" {
			t.Fatalf("%v: code %d, stdout %q", args, code, out)
		}
		wantText(t, errText, "didn't answer", "nearhost stop")
	}
	noTokenFile(t)
}

// A core that holds the lock with no control socket is starting or stuck.
func TestNotifyTokensWithALockedRunDirectory(t *testing.T) {
	notifyMachine(t)
	holdInstanceLock(t, filepath.Dir(controlSocket(t)))
	out, errText, code := runNotify(t, nil, "notify", "token", "add", "homelab")
	if code != 1 || out != "" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errText)
	}
	wantText(t, errText, "didn't answer", "nearhost stop")
	noTokenFile(t)
}

// When the lock can't be checked, a core may hold it.
func TestNotifyTokensWhenTheLockCannotBeChecked(t *testing.T) {
	notifyMachine(t)
	// The lock file can't be opened: a directory is in its place.
	if err := os.Mkdir(filepath.Join(filepath.Dir(controlSocket(t)), "nearhost.lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	out, errText, code := runNotify(t, nil, "notify", "token", "add", "homelab")
	if code != 1 || out != "" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errText)
	}
	wantText(t, errText, "didn't answer")
	noTokenFile(t)
}

func TestNotifyTokensReportOtherFailuresAsThemselves(t *testing.T) {
	notifyMachine(t)
	for _, name := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	_, want := config.RunDir()
	if want == nil {
		t.Skip("the run directory needs no home here")
	}
	_, errText, code := runNotify(t, nil, "notify", "token", "list")
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	wantText(t, errText, want.Error()[1:])
	if strings.Contains(errText, "didn't answer") {
		t.Errorf("stderr = %q", errText)
	}
}

// One limit covers the whole call, the dial too.
func TestNotifyTokensDoNotWaitOnASilentCore(t *testing.T) {
	notifyMachine(t)
	shortNotifyLimits(t, 2*time.Second, 300*time.Millisecond)
	// It takes connections and says nothing.
	l, err := net.Listen("unix", controlSocket(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	start := time.Now()
	out, errText, code := runNotify(t, nil, "notify", "token", "add", "homelab")
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("took %v", took)
	}
	if code != 1 || out != "" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errText)
	}
	wantText(t, errText, "didn't answer")
	noTokenFile(t)
}

// stuckCore dials well and then answers no call about the tokens.
type stuckCore struct {
	tokenCore
	release chan struct{}
}

func (c *stuckCore) AddNotifyToken(string) (string, error) {
	<-c.release
	return "", nil
}

func TestNotifyTokensWhenTheCoreHangsAfterTheDial(t *testing.T) {
	notifyMachine(t)
	shortNotifyLimits(t, 2*time.Second, time.Second)
	core := &stuckCore{release: make(chan struct{})}
	srv, err := control.Listen(controlSocket(t), core, control.NewHub())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(core.release); srv.Close() })
	out, errText, code := runNotify(t, nil, "notify", "token", "add", "homelab", "--verbose")
	if code != 1 || out != "" {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errText)
	}
	wantText(t, errText, "(core.lost)", "didn't answer in time", "nearhost notify token list")
	noTokenFile(t)
}
