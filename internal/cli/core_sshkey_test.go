package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/testutil"
)

const serverPassword = "open sesame"

// passwordCore is a core whose `ssh -G` sends "box" to the server on
// port, with a home of the test's own, whose path it returns, and no ssh
// agent. Its clock is *now.
func passwordCore(t *testing.T, port int, now *time.Time, extra string) (*coreOps, string) {
	t.Helper()
	t.Setenv("SSH_AUTH_SOCK", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	o, _ := serversCore(t, boxConfig(home, port, extra))
	o.now = func() time.Time { return *now }
	return o, home
}

// boxConfig is what `ssh -G box` prints for the server on port, with home's
// known_hosts and key.
func boxConfig(home string, port int, extra string) string {
	return "hostname 127.0.0.1\nport " + strconv.Itoa(port) + "\nuser dev\n" +
		"userknownhostsfile " + filepath.Join(home, ".ssh", "known_hosts") + "\n" +
		"globalknownhostsfile " + filepath.Join(home, "none") + "\n" +
		"identityfile " + filepath.Join(home, ".ssh", "id_ed25519") + "\n" + extra
}

// pointAt sends "box" to the server on port from now on.
func pointAt(o *coreOps, home string, port int, extra string) {
	env := slices.DeleteFunc(slices.Clone(o.ssh.env), func(e string) bool { return strings.HasPrefix(e, "FAKE_SSH_G_CONFIG=") })
	o.ssh.env = append(env, "FAKE_SSH_G_CONFIG="+boxConfig(home, port, extra))
}

// trustedBox is a core whose `ssh -G` sends "box" to srv, whose key it
// trusted, with a home of the test's own; and the fingerprint of the key.
func trustedBox(t *testing.T, srv *testutil.PasswordServer, now *time.Time) (*coreOps, string, string) {
	t.Helper()
	o, home := passwordCore(t, srv.Port, now, "")
	fp := ssh.FingerprintSHA256(srv.Key.PublicKey())
	if err := o.TrustHostKey(context.Background(), "box", fp); err != nil {
		t.Fatal(err)
	}
	return o, home, fp
}

func startPasswordServer(t *testing.T, opts testutil.PasswordServerOptions) *testutil.PasswordServer {
	t.Helper()
	if opts.Password == "" {
		opts.Password = serverPassword
	}
	return testutil.StartPasswordServer(t, opts)
}

func TestCoreMakesAndShowsTheKey(t *testing.T) {
	srv := startPasswordServer(t, testutil.PasswordServerOptions{})
	now := time.Now()
	o, home, _ := trustedBox(t, srv, &now)
	path := filepath.Join(home, ".ssh", "id_ed25519")

	got, err := o.SSHKey(context.Background(), "box")
	if err != nil {
		t.Fatal(err)
	}
	if got.Exists || got.Path != path || got.PublicKey != "" {
		t.Errorf("before a key is made: %+v", got)
	}
	if err := o.InstallKey(context.Background(), "box", "x", []byte(serverPassword)); codeIs(err) != report.SSHKeyInstallFailed {
		t.Errorf("InstallKey with no key = %v", err)
	}
	if len(srv.Offered()) != 0 {
		t.Error("a password was sent with no key to install")
	}
	made, err := o.CreateSSHKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !made.Exists || made.Path != path || !strings.HasPrefix(made.PublicKey, "ssh-ed25519 ") {
		t.Errorf("CreateSSHKey = %+v", made)
	}
	if got, err := o.SSHKey(context.Background(), "box"); err != nil || got != made {
		t.Errorf("SSHKey after = %+v, %v; want %+v", got, err, made)
	}
	if _, err := o.CreateSSHKey(context.Background()); codeIs(err) != report.SetupKeyExists {
		t.Errorf("a second CreateSSHKey = %v", err)
	}
	if _, err := o.SSHKey(context.Background(), "-oProxyCommand=x"); codeIs(err) != report.SetupInvalid {
		t.Errorf("an option as the host: %v", err)
	}
}

func TestCoreInstallKeyThenChecks(t *testing.T) {
	srv := startPasswordServer(t, testutil.PasswordServerOptions{})
	now := time.Now()
	o, _, fp := trustedBox(t, srv, &now)
	key, err := o.CreateSSHKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	o.ssh = sshOnlySFTP(t, o.ssh)
	pw := []byte(serverPassword)
	if err := o.InstallKey(context.Background(), "box", fp, pw); err != nil {
		t.Fatalf("InstallKey = %v", err)
	}
	if !bytes.Equal(pw, make([]byte, len(pw))) {
		t.Error("the password was not zeroed")
	}
	b, err := os.ReadFile(filepath.Join(srv.Home, ".ssh", "authorized_keys"))
	if err != nil || string(b) != key.PublicKey+"\n" {
		t.Errorf("authorized_keys = %q, %v", b, err)
	}

	// The key went in, but ssh still cannot log in: the answer is the
	// check's, saying the key is there.
	o.ssh.env = append(o.ssh.env, "FAKE_SSH_AUTH_FAIL=1")
	err = o.InstallKey(context.Background(), "box", fp, []byte(serverPassword))
	m, _ := report.As(err)
	if m == nil || m.Code != report.SSHAuthFailed {
		t.Fatalf("with the check failing: %v", err)
	}
	if !strings.Contains(m.Why, "authorized_keys") || !strings.Contains(m.Why, "AuthorizedKeysFile") {
		t.Errorf("the check's problem does not say the key was added: %q", m.Why)
	}
}

func attemptsLeft(err error) any {
	if m, ok := report.As(err); ok {
		return m.Data["attemptsLeft"]
	}
	return nil
}

func TestCorePasswordAttempts(t *testing.T) {
	srv := startPasswordServer(t, testutil.PasswordServerOptions{})
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	o, _, fp := trustedBox(t, srv, &now)
	if _, err := o.CreateSSHKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	o.ssh = sshOnlySFTP(t, o.ssh)
	try := func(pw string) error {
		return o.InstallKey(context.Background(), "box", fp, []byte(pw))
	}

	for _, left := range []int{2, 1} {
		err := try("wrong")
		if codeIs(err) != report.SSHPasswordRefused || attemptsLeft(err) != left {
			t.Fatalf("refusal with %d left = %v, data %v", left, err, attemptsLeft(err))
		}
	}
	// A password taken clears the count.
	if err := try(serverPassword); err != nil {
		t.Fatal(err)
	}
	for _, left := range []int{2, 1} {
		if err := try("wrong"); attemptsLeft(err) != left {
			t.Fatalf("after a success: %v, %v", err, attemptsLeft(err))
		}
	}
	err := try("wrong")
	m, _ := report.As(err)
	if m == nil || m.Code != report.SSHPasswordAttempts {
		t.Fatalf("the third refusal = %v", err)
	}
	if e, ok := report.Lookup(m.Code); !ok || e.Status != 429 {
		t.Errorf("status %d", e.Status)
	}
	// The answer says when the lock ends, as Retry-After.
	if d, ok := control.RetryAfterOf(err); !ok || d != 5*time.Minute {
		t.Errorf("the lock's retry after = %v, %v; want 5m", d, ok)
	}
	offered := len(srv.Offered())

	// Locked for five minutes, even with the right password, from any
	// device: nothing is sent.
	now = now.Add(4 * time.Minute)
	err = try(serverPassword)
	if codeIs(err) != report.SSHPasswordAttempts {
		t.Errorf("while locked: %v", err)
	}
	if d, ok := control.RetryAfterOf(err); !ok || d != time.Minute {
		t.Errorf("while locked, retry after = %v, %v; want 1m", d, ok)
	}
	if len(srv.Offered()) != offered {
		t.Error("a password was sent while the account was locked")
	}
	now = now.Add(time.Minute + time.Second)
	if err := try("wrong"); attemptsLeft(err) != 2 {
		t.Errorf("after the lock: %v, %v", err, attemptsLeft(err))
	}
}

func TestCorePasswordCountIsPerAccount(t *testing.T) {
	a := startPasswordServer(t, testutil.PasswordServerOptions{})
	b := startPasswordServer(t, testutil.PasswordServerOptions{})
	now := time.Now()
	o, home, fpA := trustedBox(t, a, &now)
	if _, err := o.CreateSSHKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		o.InstallKey(context.Background(), "box", fpA, []byte("wrong"))
	}
	if err := o.InstallKey(context.Background(), "box", fpA, []byte("wrong")); codeIs(err) != report.SSHPasswordAttempts {
		t.Fatalf("a locked account: %v", err)
	}
	// Another name for the same machine is the same account.
	if err := o.InstallKey(context.Background(), "other-name", fpA, []byte(serverPassword)); codeIs(err) != report.SSHPasswordAttempts {
		t.Errorf("the same machine by another name: %v", err)
	}
	// Another machine is another account.
	pointAt(o, home, b.Port, "")
	fpB := ssh.FingerprintSHA256(b.Key.PublicKey())
	if err := o.TrustHostKey(context.Background(), "box", fpB); err != nil {
		t.Fatal(err)
	}
	if err := o.InstallKey(context.Background(), "box", fpB, []byte("wrong")); attemptsLeft(err) != 2 {
		t.Errorf("another account: %v", err)
	}
}

// TestPasswordNeverEscapes runs every way installing a key can fail and
// looks for the password in everything that comes out: the error, the
// problem body, the log and the events.
func TestPasswordNeverEscapes(t *testing.T) {
	const secret = "hunter2-never-print"
	var logged bytes.Buffer
	lw := &lockedWriter{w: &logged}
	log.SetOutput(lw)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	was := setup.InstallTimeout
	t.Cleanup(func() { setup.InstallTimeout = was })

	type run struct {
		opts  testutil.PasswordServerOptions
		extra string
		prep  func(t *testing.T, o *coreOps, srv *testutil.PasswordServer, fp *string)
		times int
		// cancelAfter, when set, cancels the request after this long.
		cancelAfter time.Duration
		want        report.Code
	}
	makeKey := func(t *testing.T, o *coreOps) {
		if _, err := o.CreateSSHKey(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	runs := map[string]run{
		"refused":       {want: report.SSHPasswordRefused, times: 1},
		"too many":      {want: report.SSHPasswordAttempts, times: 4},
		"no key":        {want: report.SSHKeyInstallFailed, prep: func(*testing.T, *coreOps, *testutil.PasswordServer, *string) {}},
		"odd questions": {want: report.SSHPasswordRefused, opts: testutil.PasswordServerOptions{KeyboardOnly: true, Questions: []string{"Verification code: ", secret + "? "}}},
		"moved key": {want: report.SetupFingerprintMoved, prep: func(t *testing.T, o *coreOps, _ *testutil.PasswordServer, fp *string) {
			makeKey(t, o)
			*fp = "SHA256:somethingelse"
		}},
		"changed key": {want: report.SSHHostKeyChanged, prep: func(t *testing.T, o *coreOps, srv *testutil.PasswordServer, fp *string) {
			makeKey(t, o)
			kh := filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts")
			other := testutil.StartHostKeyServer(t, false)
			line := fmt.Sprintf("[127.0.0.1]:%d %s", srv.Port, ssh.MarshalAuthorizedKey(other.Keys[0].PublicKey()))
			if err := os.WriteFile(kh, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"unknown key": {want: report.SSHHostKeyUnknown, prep: func(t *testing.T, o *coreOps, _ *testutil.PasswordServer, _ *string) {
			makeKey(t, o)
			os.Remove(filepath.Join(os.Getenv("HOME"), ".ssh", "known_hosts"))
		}},
		"jump host":      {want: report.SetupNeedsDirect, extra: "proxyjump bastion\n"},
		"install failed": {want: report.SSHKeyInstallFailed, opts: testutil.PasswordServerOptions{FailCommand: true, Password: secret}},
		"dropped":        {want: report.SSHUnreachable, opts: testutil.PasswordServerOptions{Drop: true}},
		"no passwords":   {want: report.SSHAuthFailed, opts: testutil.PasswordServerOptions{NoPassword: true}},
		"check failed": {want: report.SSHAuthFailed, opts: testutil.PasswordServerOptions{Password: secret}, prep: func(t *testing.T, o *coreOps, _ *testutil.PasswordServer, _ *string) {
			makeKey(t, o)
			o.ssh.env = append(o.ssh.env, "FAKE_SSH_AUTH_FAIL=1")
		}},
		"silent server":   {want: report.SSHUnreachable},
		"echoing server":  {want: report.SSHKeyInstallFailed, opts: testutil.PasswordServerOptions{FailCommand: true, Password: secret, EchoPassword: true}},
		"second factor":   {want: report.SSHAuthFailed, opts: testutil.PasswordServerOptions{KeyboardOnly: true, Password: secret, SecondRound: []string{"Verification code: "}}},
		"partial success": {want: report.SSHAuthFailed, opts: testutil.PasswordServerOptions{Password: secret, ThenPublicKey: true}},
		"no session":      {want: report.SSHKeyInstallFailed, opts: testutil.PasswordServerOptions{Password: secret, NoSessions: true}},
		"cancelled":       {want: "", cancelAfter: 100 * time.Millisecond, opts: testutil.PasswordServerOptions{Password: secret, Delay: 2 * time.Second}},
	}
	for name, r := range runs {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			setup.InstallTimeout = was
			now := time.Now()
			srv := startPasswordServer(t, r.opts)
			var o *coreOps
			var home, fp string
			if r.extra != "" {
				o, home = passwordCore(t, srv.Port, &now, r.extra)
				fp = ssh.FingerprintSHA256(srv.Key.PublicKey())
			} else {
				o, home, fp = trustedBox(t, srv, &now)
			}
			if r.prep != nil {
				r.prep(t, o, srv, &fp)
			} else {
				makeKey(t, o)
			}
			if name == "silent server" {
				setup.InstallTimeout = 300 * time.Millisecond
				pointAt(o, home, testutil.SilentListener(t), "")
			}
			events, unsubscribe := o.eng.Events().Subscribe(64)
			defer unsubscribe()
			times := max(r.times, 1)
			for i := range times {
				pw := []byte(secret)
				ctx, cancel := context.WithCancel(context.Background())
				if r.cancelAfter > 0 {
					time.AfterFunc(r.cancelAfter, cancel)
				}
				err := o.InstallKey(ctx, "box", fp, pw)
				cancel()
				if err == nil {
					t.Fatalf("try %d failed to fail", i)
				}
				if i == times-1 && codeIs(err) != r.want {
					t.Errorf("the last try answered %s, want %s", codeIs(err), r.want)
				}
				if !bytes.Equal(pw, make([]byte, len(pw))) {
					t.Errorf("try %d: the password was not zeroed", i)
				}
				body, _ := json.Marshal(report.From(err))
				for what, text := range map[string]string{
					"the error":       err.Error(),
					"the error (%+v)": fmt.Sprintf("%+v", err),
					"the error (%#v)": fmt.Sprintf("%#v", err),
					"the problem":     string(body),
				} {
					if strings.Contains(text, secret) {
						t.Errorf("try %d: the password is in %s (code %s)", i, what, codeIs(err))
					}
				}
			}
			for {
				select {
				case e := <-events:
					b, _ := json.Marshal(e)
					if strings.Contains(string(b), secret) || strings.Contains(fmt.Sprintf("%+v", e), secret) {
						t.Error("the password is in an event")
					}
					continue
				default:
				}
				break
			}
			lw.mu.Lock()
			defer lw.mu.Unlock()
			if strings.Contains(logged.String(), secret) {
				t.Error("the password is in the log")
			}
		})
	}
}

// A second factor or a second method is not a refused password: it
// counts for nothing.
func TestCoreSecondPromptIsNotARefusal(t *testing.T) {
	for _, opts := range []testutil.PasswordServerOptions{
		{KeyboardOnly: true, SecondRound: []string{"Verification code: "}},
		{ThenPublicKey: true},
	} {
		srv := startPasswordServer(t, opts)
		now := time.Now()
		o, _, fp := trustedBox(t, srv, &now)
		if _, err := o.CreateSSHKey(context.Background()); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			err := o.InstallKey(context.Background(), "box", fp, []byte(serverPassword))
			m, _ := report.As(err)
			if m == nil || m.Code != report.SSHAuthFailed || !strings.Contains(m.Why, "more than a password") {
				t.Fatalf("%+v try %d: %v", opts, i, err)
			}
		}
		if err := o.InstallKey(context.Background(), "box", fp, []byte("wrong")); attemptsLeft(err) != 2 {
			t.Errorf("%+v: a wrong password after = %v, %v", opts, err, attemptsLeft(err))
		}
	}
}

// TestCoreInstallKeyBlamesAuthorizedKeysOnlyForAuthFailures: a check that
// fails after the key went in for a reason other than the key being
// refused says nothing of where the server reads keys from.
func TestCoreInstallKeyBlamesAuthorizedKeysOnlyForAuthFailures(t *testing.T) {
	srv := startPasswordServer(t, testutil.PasswordServerOptions{})
	now := time.Now()
	o, _, fp := trustedBox(t, srv, &now)
	if _, err := o.CreateSSHKey(context.Background()); err != nil {
		t.Fatal(err)
	}
	o.ssh = sshOnlySFTP(t, o.ssh)
	o.ssh.env = append(o.ssh.env, "FAKE_SSH_HOSTKEY_FAIL=1")
	err := o.InstallKey(context.Background(), "box", fp, []byte(serverPassword))
	m, _ := report.As(err)
	if m == nil || m.Code == report.SSHAuthFailed {
		t.Fatalf("with the host key failing the check: %v", err)
	}
	if strings.Contains(m.Why, "AuthorizedKeysFile") || strings.Contains(m.Why, "another password") {
		t.Errorf("a %s problem blames authorized_keys: %q", m.Code, m.Why)
	}
}

// TestCoreRefusesAKeyWithAPassphrase: the core in the background, with no
// agent, cannot use a key with a passphrase, so GET /v1/setup/key says so
// and install-key refuses it before a password is sent.
func TestCoreRefusesAKeyWithAPassphrase(t *testing.T) {
	srv := startPasswordServer(t, testutil.PasswordServerOptions{})
	now := time.Now()
	o, home, fp := trustedBox(t, srv, &now)
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(k, "locked", []byte("passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := ssh.NewSignerFromKey(k)
	path := filepath.Join(home, ".ssh", "id_ed25519")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o644); err != nil {
		t.Fatal(err)
	}
	o.ssh = sshOnlySFTP(t, o.ssh)

	if got, err := o.SSHKey(context.Background(), "box"); codeIs(err) != report.SetupKeyHasPassphrase {
		t.Errorf("SSHKey = %+v, %v; want %s", got, err, report.SetupKeyHasPassphrase)
	}
	if err := o.InstallKey(context.Background(), "box", fp, []byte(serverPassword)); codeIs(err) != report.SetupKeyHasPassphrase {
		t.Errorf("InstallKey = %v; want %s", err, report.SetupKeyHasPassphrase)
	}
	if len(srv.Offered()) != 0 {
		t.Error("a password was sent to install a key with a passphrase")
	}
	if _, err := os.Stat(filepath.Join(srv.Home, ".ssh", "authorized_keys")); !os.IsNotExist(err) {
		t.Errorf("authorized_keys was written: %v", err)
	}
}
