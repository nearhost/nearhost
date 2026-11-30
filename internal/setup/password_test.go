package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

const goodPassword = "open sesame"

// trustedServer starts a password server whose key known_hosts holds, and
// returns how ssh would describe it and its key's fingerprint.
func trustedServer(t *testing.T, opts testutil.PasswordServerOptions) (*testutil.PasswordServer, SSHHostConfig, string) {
	t.Helper()
	if opts.Password == "" {
		opts.Password = goodPassword
	}
	srv := testutil.StartPasswordServer(t, opts)
	cfg := hostCfg(t, srv.Port, "")
	if err := Trust(cfg, srv.Key.PublicKey()); err != nil {
		t.Fatal(err)
	}
	return srv, cfg, ssh.FingerprintSHA256(srv.Key.PublicKey())
}

// publicLine is a fresh key's authorized_keys line.
func publicLine(t *testing.T) string {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(newEd25519(t))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " me@leto"
}

func install(cfg SSHHostConfig, fingerprint, password, pub string) error {
	return InstallKey(context.Background(), cfg, fingerprint, []byte(password), pub)
}

func authorizedKeys(t *testing.T, srv *testutil.PasswordServer) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(srv.Home, ".ssh", "authorized_keys"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPasswordInstallsTheKeyOnce(t *testing.T) {
	for _, kbd := range []bool{false, true} {
		srv, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{KeyboardOnly: kbd})
		pub := publicLine(t)
		for range 2 {
			if err := install(cfg, fp, goodPassword, pub); err != nil {
				t.Fatalf("keyboard-interactive %v: %v", kbd, err)
			}
		}
		if got := authorizedKeys(t, srv); got != pub+"\n" {
			t.Errorf("keyboard-interactive %v: authorized_keys = %q, want the key once", kbd, got)
		}
		if got := srv.Offered(); len(got) != 2 {
			t.Errorf("keyboard-interactive %v: %d passwords offered over two installs", kbd, len(got))
		}
		if runtime.GOOS != "windows" {
			for p, want := range map[string]os.FileMode{filepath.Join(srv.Home, ".ssh"): 0o700, filepath.Join(srv.Home, ".ssh", "authorized_keys"): 0o600} {
				if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
					t.Errorf("%s: %v, want %v (%v)", p, fi.Mode().Perm(), want, err)
				}
			}
		}
	}
}

func TestPasswordKeepsTheKeysThereAre(t *testing.T) {
	srv, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{})
	dir := filepath.Join(srv.Home, ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// No newline at the end: the key must still land on a line of its own.
	if err := os.WriteFile(filepath.Join(dir, "authorized_keys"), []byte("ssh-ed25519 AAAAold other@host"), 0o600); err != nil {
		t.Fatal(err)
	}
	pub := publicLine(t)
	if err := install(cfg, fp, goodPassword, pub); err != nil {
		t.Fatal(err)
	}
	if got, want := authorizedKeys(t, srv), "ssh-ed25519 AAAAold other@host\n"+pub+"\n"; got != want && runtime.GOOS != "windows" {
		t.Errorf("authorized_keys = %q, want %q", got, want)
	}
}

func TestPasswordKeyArrivesOnStdin(t *testing.T) {
	srv, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{})
	pub := publicLine(t)
	if err := install(cfg, fp, goodPassword, pub); err != nil {
		t.Fatal(err)
	}
	cmds, stdins := srv.Commands(), srv.Stdins()
	if len(cmds) != 1 || len(stdins) != 1 {
		t.Fatalf("commands %q, stdins %q", cmds, stdins)
	}
	_, blob, _ := strings.Cut(pub, " ")
	blob, _, _ = strings.Cut(blob, " ")
	if strings.Contains(cmds[0], blob) || strings.Contains(cmds[0], goodPassword) {
		t.Errorf("the key or the password is in the command line: %q", cmds[0])
	}
	if stdins[0] != pub+"\n" {
		t.Errorf("stdin = %q, want the key line", stdins[0])
	}
}

func TestPasswordInstallCommandIsPOSIXSh(t *testing.T) {
	cmd := InstallCommand
	if !strings.HasPrefix(cmd, "sh -c '") || !strings.HasSuffix(cmd, "'") || strings.Count(cmd, "'") != 2 {
		t.Fatalf("not one sh -c with the script quoted once: %q", cmd)
	}
	for _, want := range []string{"umask 077", "mkdir -p", "grep -qxF", ">>", "chmod 700", "chmod 600", "read -r"} {
		if !strings.Contains(cmd, want) {
			t.Errorf("the command lacks %q: %s", want, cmd)
		}
	}
}

func TestPasswordRefused(t *testing.T) {
	for _, kbd := range []bool{false, true} {
		srv, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{KeyboardOnly: kbd})
		err := install(cfg, fp, "wrong", publicLine(t))
		if codeOf(err) != report.SSHPasswordRefused {
			t.Errorf("keyboard-interactive %v: %v", kbd, err)
		}
		if got := srv.Offered(); len(got) != 1 {
			t.Errorf("keyboard-interactive %v: one request offered %d passwords", kbd, len(got))
		}
		if _, err := os.Stat(filepath.Join(srv.Home, ".ssh")); !os.IsNotExist(err) {
			t.Errorf("a refused password still wrote: %v", err)
		}
	}
}

func TestPasswordAnswersEveryQuestion(t *testing.T) {
	_, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{KeyboardOnly: true, Questions: []string{"Password: ", "Password again: "}})
	if err := install(cfg, fp, goodPassword, publicLine(t)); err != nil {
		t.Error(err)
	}
}

func TestPasswordNotOfferedToAMovedKey(t *testing.T) {
	srv, cfg, _ := trustedServer(t, testutil.PasswordServerOptions{})
	other, err := ssh.NewSignerFromKey(newEd25519(t))
	if err != nil {
		t.Fatal(err)
	}
	err = install(cfg, ssh.FingerprintSHA256(other.PublicKey()), goodPassword, publicLine(t))
	if codeOf(err) != report.SetupFingerprintMoved {
		t.Errorf("InstallKey = %v, want %s", err, report.SetupFingerprintMoved)
	}
	if got := srv.Offered(); len(got) != 0 {
		t.Errorf("a password was offered to a key the user never saw: %d", len(got))
	}
}

func TestPasswordNotOfferedToAChangedKey(t *testing.T) {
	srv := testutil.StartPasswordServer(t, testutil.PasswordServerOptions{Password: goodPassword})
	cfg := hostCfg(t, srv.Port, "")
	other, err := ssh.NewSignerFromKey(newEd25519(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := Trust(cfg, other.PublicKey()); err != nil {
		t.Fatal(err)
	}
	// The user saw the server's key, but known_hosts holds another.
	err = install(cfg, ssh.FingerprintSHA256(srv.Key.PublicKey()), goodPassword, publicLine(t))
	if codeOf(err) != report.SSHHostKeyChanged {
		t.Errorf("InstallKey = %v, want %s", err, report.SSHHostKeyChanged)
	}
	if len(srv.Offered()) != 0 {
		t.Error("a password was offered to a changed key")
	}
}

func TestPasswordNotOfferedToAnUntrustedKey(t *testing.T) {
	srv := testutil.StartPasswordServer(t, testutil.PasswordServerOptions{Password: goodPassword})
	cfg := hostCfg(t, srv.Port, "")
	err := install(cfg, ssh.FingerprintSHA256(srv.Key.PublicKey()), goodPassword, publicLine(t))
	if codeOf(err) != report.SSHHostKeyUnknown {
		t.Errorf("InstallKey = %v, want %s", err, report.SSHHostKeyUnknown)
	}
	if len(srv.Offered()) != 0 {
		t.Error("a password was offered to a key known_hosts does not hold")
	}
}

func TestPasswordNeedsADirectHost(t *testing.T) {
	srv, _, fp := trustedServer(t, testutil.PasswordServerOptions{})
	cfg := hostCfg(t, srv.Port, "proxyjump bastion\n")
	if err := install(cfg, fp, goodPassword, publicLine(t)); codeOf(err) != report.SetupNeedsDirect {
		t.Errorf("InstallKey = %v", err)
	}
	if len(srv.Offered()) != 0 {
		t.Error("a password went past a jump host")
	}
}

func TestPasswordInstallFailureSaysHowToAddTheKey(t *testing.T) {
	_, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{FailCommand: true})
	err := install(cfg, fp, goodPassword, publicLine(t))
	m, ok := report.As(err)
	if !ok || m.Code != report.SSHKeyInstallFailed {
		t.Fatalf("InstallKey = %v", err)
	}
	if !strings.Contains(stepsOf(m), "ssh-copy-id") {
		t.Errorf("no manual step: %q", stepsOf(m))
	}
}

func TestPasswordServerTakingNoPassword(t *testing.T) {
	srv, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{NoPassword: true})
	if err := install(cfg, fp, goodPassword, publicLine(t)); codeOf(err) != report.SSHAuthFailed {
		t.Errorf("InstallKey = %v", err)
	}
	if len(srv.Offered()) != 0 {
		t.Error("offered")
	}
}

func TestPasswordServerDroppingMidSignIn(t *testing.T) {
	_, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{Drop: true})
	err := install(cfg, fp, goodPassword, publicLine(t))
	if c := codeOf(err); c != report.SSHUnreachable {
		t.Errorf("InstallKey = %v (%s)", err, c)
	}
}

func TestPasswordSilentServerIsUnreachable(t *testing.T) {
	was := InstallTimeout
	InstallTimeout = 300 * time.Millisecond
	t.Cleanup(func() { InstallTimeout = was })
	cfg := hostCfg(t, testutil.SilentListener(t), "")
	start := time.Now()
	if err := install(cfg, "SHA256:x", goodPassword, publicLine(t)); codeOf(err) != report.SSHUnreachable {
		t.Errorf("InstallKey = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	InstallTimeout = 10 * time.Second
	if err := InstallKey(ctx, cfg, "SHA256:x", []byte(goodPassword), publicLine(t)); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled request = %v", err)
	}
}

func TestPasswordRefusesABadKeyLine(t *testing.T) {
	srv, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{})
	for _, pub := range []string{"", "not a key", publicLine(t) + "\n" + publicLine(t)} {
		if err := install(cfg, fp, goodPassword, pub); codeOf(err) != report.SSHKeyInstallFailed {
			t.Errorf("%q: %v", pub, err)
		}
	}
	if len(srv.Offered()) != 0 {
		t.Error("a password was offered for a key that cannot be installed")
	}
}

func TestPasswordSecondFactorIsNotARefusal(t *testing.T) {
	srv, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{KeyboardOnly: true, SecondRound: []string{"Verification code: "}})
	err := install(cfg, fp, goodPassword, publicLine(t))
	if codeOf(err) != report.SSHAuthFailed || PasswordTaken(err) {
		t.Errorf("a second factor after the right password = %v", err)
	}
	if got := srv.Offered(); len(got) != 1 {
		t.Errorf("%d passwords offered", len(got))
	}
	// A wrong password is refused before the second round.
	if err := install(cfg, fp, "wrong", publicLine(t)); codeOf(err) != report.SSHPasswordRefused {
		t.Errorf("a wrong password = %v", err)
	}
}

func TestPasswordPartialSuccessIsNotARefusal(t *testing.T) {
	_, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{ThenPublicKey: true})
	if err := install(cfg, fp, goodPassword, publicLine(t)); codeOf(err) != report.SSHAuthFailed {
		t.Errorf("a partial success = %v", err)
	}
	if err := install(cfg, fp, "wrong", publicLine(t)); codeOf(err) != report.SSHPasswordRefused {
		t.Errorf("a wrong password = %v", err)
	}
}

func TestPasswordNoSessionIsAFailedInstall(t *testing.T) {
	_, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{NoSessions: true})
	err := install(cfg, fp, goodPassword, publicLine(t))
	if codeOf(err) != report.SSHKeyInstallFailed || !PasswordTaken(err) {
		t.Errorf("InstallKey = %v, taken %v", err, PasswordTaken(err))
	}
}

func TestPasswordTakenOnlyWhenTheServerTookIt(t *testing.T) {
	_, cfg, fp := trustedServer(t, testutil.PasswordServerOptions{FailCommand: true})
	if err := install(cfg, fp, goodPassword, "not a key"); codeOf(err) != report.SSHKeyInstallFailed || PasswordTaken(err) {
		t.Errorf("a bad key line: %v, taken %v", err, PasswordTaken(err))
	}
	if err := install(cfg, fp, "wrong", publicLine(t)); PasswordTaken(err) {
		t.Errorf("a refused password counts as taken: %v", err)
	}
	if err := install(cfg, fp, goodPassword, publicLine(t)); !PasswordTaken(err) {
		t.Errorf("a failed install after the password: %v", err)
	}
	if !PasswordTaken(nil) {
		t.Error("a success")
	}
}
