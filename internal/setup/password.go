package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/nearhost/nearhost/internal/report"
)

// InstallTimeout bounds signing in with a password and installing the key.
// Tests shorten it.
var InstallTimeout = 30 * time.Second

// installScript adds the authorized_keys line on its standard input to
// ~/.ssh/authorized_keys, unless that exact line is there already. It makes
// the directory and the file private, and puts the line on a line of its
// own when the file does not end in a newline. It is POSIX sh, and holds no
// single quote, so InstallCommand can quote it whole.
const installScript = `umask 077 && mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh" && ` +
	`f="$HOME/.ssh/authorized_keys" && touch "$f" && chmod 600 "$f" && ` +
	`IFS= read -r key && [ -n "$key" ] && ` +
	`if grep -qxF -e "$key" "$f"; then :; else ` +
	`if [ -s "$f" ] && [ -n "$(tail -c 1 "$f")" ]; then echo >> "$f"; fi && ` +
	`printf "%s\n" "$key" >> "$f"; fi`

// InstallCommand is the one command InstallKey runs on the server. It runs
// installScript through sh, whatever the account's login shell is. The key
// arrives on its standard input, never in the command line.
const InstallCommand = "sh -c '" + installScript + "'"

var (
	// errRefused ends a sign-in once the password was sent and refused.
	errRefused = errors.New("the password was refused")
	// errNoPassword ends a sign-in to a server that takes no password.
	errNoPassword = errors.New("the server takes no password")
	// errDropped ends a sign-in whose connection ended after the password
	// was sent.
	errDropped = errors.New("the server closed the connection while signing in")
	// errMoreThanPassword ends a sign-in that the password alone does not
	// finish.
	errMoreThanPassword = errors.New("the server asks for more than a password")
	// errTaken is the cause of a key install that failed after the server
	// took the password; PasswordTaken looks for it.
	errTaken = errors.New("the server took the password")
)

// Account is the account a password is for, user@host:port, which the
// count of refused passwords is kept by.
func (c SSHHostConfig) Account() string {
	return c.User + "@" + net.JoinHostPort(c.HostName, strconv.Itoa(c.Port))
}

// InstallKey signs in to the host once with password, and adds pub, one
// authorized_keys line, to the account's authorized_keys. It sends the
// password only when the host shows the key with fingerprint and
// known_hosts holds that key, which it checks on the connection that would
// carry the password. It tries the password once, by the password method or
// else keyboard-interactive, which has every question answered with it.
//
// On a Windows server, which the version string it sends says, the key
// goes in by a PowerShell script instead (see installCommandFor), and only
// the script's last line on standard output says it worked.
//
// A refused password is ssh.password-refused; a key that changed is
// setup.fingerprint-moved or ssh.host-key-changed, and a key known_hosts
// does not hold ssh.host-key-unknown, with no password sent. The password
// appears in nothing InstallKey returns, and is not kept.
func InstallKey(ctx context.Context, cfg SSHHostConfig, fingerprint string, password []byte, pub string) error {
	if !cfg.Direct {
		return cfg.needsDirect()
	}
	line := strings.TrimSpace(pub)
	if _, _, _, rest, err := ssh.ParseAuthorizedKey([]byte(line)); err != nil || len(rest) > 0 || strings.ContainsAny(line, "\r\n") {
		return report.Errorf(report.SSHKeyInstallFailed, "The key to install on %s is not one authorized_keys line.", cfg.SSHHost).
			With("host", cfg.SSHHost)
	}
	ctx, cancel := context.WithTimeout(ctx, InstallTimeout)
	defer cancel()
	addr := net.JoinHostPort(cfg.HostName, strconv.Itoa(cfg.Port))
	unreachable := func(err error) error {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		text := redact(err.Error(), password)
		if ctx.Err() == context.DeadlineExceeded {
			text = fmt.Sprintf("no answer within %v: %s", InstallTimeout, text)
		}
		return report.Errorf(report.SSHUnreachable, "ssh %s failed.", cfg.SSHHost).
			Quote(text).
			Step("Check the server is up and reachable, or run ssh once in a terminal:", "ssh "+cfg.SSHHost).
			With("host", cfg.SSHHost)
	}
	var d net.Dialer
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return unreachable(err)
	}
	conn := &watchedConn{Conn: raw}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	var (
		mu      sync.Mutex
		hostErr error
		sent    atomic.Bool
		// more is set when the server asks again after the password was
		// given in this same keyboard-interactive exchange: a second
		// factor, not a refusal.
		more atomic.Bool
	)
	// use gives the password, once.
	use := func() (string, bool) {
		if !sent.CompareAndSwap(false, true) {
			return "", false
		}
		return string(password), true
	}
	passwordMethod := ssh.PasswordCallback(func() (string, error) {
		pw, ok := use()
		if !ok {
			return "", errRefused
		}
		return pw, nil
	})
	keyboard := ssh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
		if len(questions) == 0 {
			return nil, nil
		}
		pw, ok := use()
		if !ok {
			// The password was given, and the server asks more before
			// saying whether it took it: a code, say.
			more.Store(true)
			return nil, errMoreThanPassword
		}
		answers := make([]string, len(questions))
		for i := range answers {
			answers[i] = pw
		}
		return answers, nil
	})
	client := &ssh.ClientConfig{
		User:              cfg.User,
		HostKeyAlgorithms: hostKeyAlgorithms(knownKeyTypes(cfg)),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			err := shownKeyProblem(cfg, fingerprint, key)
			mu.Lock()
			hostErr = err
			mu.Unlock()
			return err
		},
		AuthCallback: func(c *ssh.ClientAuthContext) (ssh.AuthMethod, error) {
			switch {
			case len(c.PartialSuccessMethods) > 0, more.Load():
				return nil, errMoreThanPassword
			case sent.Load() && conn.broken.Load():
				// The connection ended under the password: nothing said it
				// was refused.
				return nil, errDropped
			case sent.Load():
				return nil, errRefused
			case slices.Contains(c.AllowedMethods, "password") && !slices.Contains(c.TriedMethods, "password"):
				return passwordMethod, nil
			case slices.Contains(c.AllowedMethods, "keyboard-interactive") && !slices.Contains(c.TriedMethods, "keyboard-interactive"):
				return keyboard, nil
			}
			return nil, errNoPassword
		},
	}
	sc, chans, reqs, err := ssh.NewClientConn(conn, addr, client)
	mu.Lock()
	shown := hostErr
	mu.Unlock()
	switch {
	case shown != nil:
		return shown
	case err == nil:
	case errors.Is(ctx.Err(), context.Canceled):
		return ctx.Err()
	case errors.Is(err, errRefused):
		return report.Errorf(report.SSHPasswordRefused, "%s refused the password for %s.", cfg.SSHHost, cfg.Account()).
			With("host", cfg.SSHHost)
	case errors.Is(err, errNoPassword), errors.Is(err, errMoreThanPassword):
		why := "It does not take a password for this account."
		if errors.Is(err, errMoreThanPassword) {
			why = "It asks for more than a password to sign in."
		}
		return report.Errorf(report.SSHAuthFailed, "%s cannot be signed in to with a password here.", cfg.SSHHost).
			Because("%s", why).
			Step("Add this machine's key to the server yourself, from a terminal:", "ssh-copy-id "+cfg.SSHHost).
			With("host", cfg.SSHHost)
	default:
		return unreachable(err)
	}
	signedIn := ssh.NewClient(sc, chans, reqs)
	defer signedIn.Close()
	windows := windowsServer(string(signedIn.ServerVersion()))
	failed := func(err error, stderr string) error {
		m := report.Errorf(report.SSHKeyInstallFailed, "The key could not be added to authorized_keys on %s.", cfg.SSHHost).
			Because("The password was taken, but adding the key failed.").
			Wrap(errTaken)
		var quoted []string
		for _, l := range strings.Split(strings.TrimSpace(redact(stderr, password)), "\n") {
			if l = strings.TrimSpace(l); l != "" {
				quoted = append(quoted, l)
			}
		}
		if len(quoted) == 0 && err != nil {
			quoted = []string{redact(err.Error(), password)}
		}
		m.Quote(quoted...).With("host", cfg.SSHHost)
		if windows {
			// ssh-copy-id needs a POSIX shell on the server.
			return m.Step(`Add this line to C:\ProgramData\ssh\administrators_authorized_keys on the server (administrator accounts), or to %USERPROFILE%\.ssh\authorized_keys:`, line)
		}
		return m.Step("Add the key yourself, from a terminal on this machine:", "ssh-copy-id "+cfg.SSHHost).
			Step("Or add this line to ~/.ssh/authorized_keys on the server:", line)
	}
	session, err := signedIn.NewSession()
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return failed(err, "")
	}
	defer session.Close()
	var (
		// The marker is the last line, so stdout keeps its end, past
		// whatever a chatty profile prints first.
		stdout tailBuffer
		stderr limitedBuffer
	)
	if !windows {
		session.Stdin = strings.NewReader(line + "\n")
	}
	session.Stdout = &stdout
	session.Stderr = &stderr
	err = session.Run(installCommandFor(string(signedIn.ServerVersion()), line))
	if windows {
		// The exit code is not to be trusted there: the default shell
		// flattens it to 0 or 1. The marker line says the script finished.
		if lastLine(stdout.String()) == windowsKeyInstalled {
			return nil
		}
		if err == nil {
			err = errors.New("the install script did not say it had added the key")
		}
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		text := stderr.String()
		if windows {
			text = fromCLIXML(text)
		}
		return failed(err, text)
	}
	return nil
}

// lastLine is the last line of s that is not blank, trimmed.
func lastLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// watchedConn notes when reading from the connection fails, so a password
// the server never answered is not taken for one it refused.
type watchedConn struct {
	net.Conn
	broken atomic.Bool
}

func (c *watchedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.broken.Store(true)
	}
	return n, err
}

// PasswordTaken is whether err, from InstallKey, came after the server
// took the password.
func PasswordTaken(err error) bool {
	return err == nil || errors.Is(err, errTaken)
}

// shownKeyProblem is why the key the host shows must not be sent a
// password, or nil when known_hosts holds it and it is the key with
// fingerprint, which the user saw.
func shownKeyProblem(cfg SSHHostConfig, fingerprint string, key ssh.PublicKey) error {
	state, err := KnownState(cfg, key)
	if err != nil {
		return err
	}
	got := ssh.FingerprintSHA256(key)
	switch {
	case state == KnownChanged:
		return report.Errorf(report.SSHHostKeyChanged, "%s shows a different key from the one known_hosts holds for it, so no password was sent.", cfg.SSHHost).
			Because("The server's key is not the one this machine saw before, and Nearhost never replaces a known key.").
			Step("If the change is expected, remove the old key, then check again:", "ssh-keygen -R "+cfg.KnownHostsEntry()).
			With("host", cfg.SSHHost)
	case got != fingerprint:
		return report.Errorf(report.SetupFingerprintMoved, "%s now shows a different key from the one you saw, so no password was sent.", cfg.SSHHost).
			Because("The key with %s was shown; the server now shows %s.", fingerprint, got).
			Then("Look at the new key before trusting it.").
			With("host", cfg.SSHHost)
	case state != KnownYes:
		return report.Errorf(report.SSHHostKeyUnknown, "%s's key is not in known_hosts yet, so no password was sent.", cfg.SSHHost).
			Then("Trust the server's key first.").
			With("host", cfg.SSHHost)
	}
	return nil
}

// redact puts [password] in place of the password wherever it is in s, so
// a server that echoes it never has it shown.
func redact(s string, password []byte) string {
	if len(password) == 0 {
		return s
	}
	return string(bytes.ReplaceAll([]byte(s), password, []byte("[password]")))
}

// limitedBuffer keeps the first 4 KiB written to it.
type limitedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if room := 4096 - l.b.Len(); room > 0 {
		l.b.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// tailBuffer keeps the last 4 KiB written to it.
type tailBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - 4096; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
