package cli

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
)

const (
	// passwordAttempts is how many passwords an account may have refused
	// before it gets no more for passwordLockout.
	passwordAttempts = 3
	passwordLockout  = 5 * time.Minute
)

// SSHKey is the key this machine's ssh would offer sshHost.
func (o *coreOps) SSHKey(ctx context.Context, sshHost string) (control.SSHKey, error) {
	cfg, err := o.hostConfig(ctx, sshHost)
	if err != nil {
		return control.SSHKey{}, err
	}
	key, err := setup.OfferedKey(ctx, cfg)
	if err != nil {
		return control.SSHKey{}, err
	}
	return controlKey(key), nil
}

// CreateSSHKey makes ~/.ssh/id_ed25519 on this machine. It never replaces
// a key.
func (o *coreOps) CreateSSHKey(context.Context) (control.SSHKey, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return control.SSHKey{}, err
	}
	key, err := setup.CreateKey(home)
	if err != nil {
		return control.SSHKey{}, err
	}
	return controlKey(key), nil
}

func controlKey(k setup.SSHKey) control.SSHKey {
	return control.SSHKey{Path: k.Path, PublicKey: k.PublicKey, Fingerprint: k.Fingerprint, Exists: k.Exists}
}

// InstallKey signs in to sshHost once with password, when it shows the key
// with fingerprint that known_hosts holds, and adds the key SSHKey gives to
// the account's authorized_keys. It then checks the server as CheckServer
// does, and answers what that check finds. An account that refused
// passwordAttempts passwords gets none for passwordLockout, whoever asks.
//
// password is zeroed when InstallKey returns.
func (o *coreOps) InstallKey(ctx context.Context, sshHost, fingerprint string, password []byte) error {
	defer clear(password)
	cfg, err := o.hostConfig(ctx, sshHost)
	if err != nil {
		return err
	}
	if !cfg.Direct {
		// Refused before anything is tried.
		return setup.InstallKey(ctx, cfg, fingerprint, nil, "")
	}
	key, err := setup.OfferedKey(ctx, cfg)
	if err != nil {
		return err
	}
	if !key.Exists {
		return setup.NoKeyToInstall(cfg)
	}
	// The count is kept by the machine, not the name it is reached by:
	// the user and the host key the user trusted. A server that shows
	// another key is never sent the password, so the request's fingerprint
	// names the machine that would get it.
	try, err := o.passwords.take(ctx, cfg.User+"@"+fingerprint, cfg.Account(), o.clock())
	if err != nil {
		return err
	}
	err = setup.InstallKey(ctx, cfg, fingerprint, password, key.PublicKey)
	err = try.done(err, o.clock())
	if err != nil {
		return err
	}
	if err := o.CheckServer(ctx, sshHost); err != nil {
		// Only a refused key is the server's reading of authorized_keys;
		// any other failure answers as the check does.
		if m, ok := report.As(err); ok && m.Code == report.SSHAuthFailed {
			m.Because("The key was added to ~/.ssh/authorized_keys on the server, but ssh still could not log in with it. The server may read keys from somewhere else (AuthorizedKeysFile in its sshd_config), so another password will not help.")
		}
		return err
	}
	return nil
}

func (o *coreOps) clock() time.Time {
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

// passwordTries counts the passwords each account refused. The zero value
// is ready to use.
type passwordTries struct {
	mu       sync.Mutex
	accounts map[string]*accountTries
}

// accountTries is one account's count. Passwords for an account are tried
// one at a time, so two devices cannot try more between them.
type accountTries struct {
	// account is how the user knows the account, user@host:port.
	account string
	turn    chan struct{}
	refused int
	// lockedUntil is when the account takes passwords again, after
	// passwordAttempts were refused.
	lockedUntil time.Time
}

// take waits for the account's turn, and refuses with
// ssh.password-attempts while it is locked.
func (p *passwordTries) take(ctx context.Context, key, account string, now time.Time) (*accountTries, error) {
	p.mu.Lock()
	if p.accounts == nil {
		p.accounts = map[string]*accountTries{}
	}
	a := p.accounts[key]
	if a == nil {
		a = &accountTries{turn: make(chan struct{}, 1)}
		p.accounts[key] = a
	}
	p.mu.Unlock()
	select {
	case a.turn <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	// Only the turn's holder reads or writes the entry from here.
	a.account = account
	if !a.lockedUntil.IsZero() {
		if now.Before(a.lockedUntil) {
			until := a.lockedUntil
			a.release()
			return nil, tooManyPasswords(account, until, now)
		}
		a.lockedUntil, a.refused = time.Time{}, 0
	}
	return a, nil
}

// done counts how the try went and gives the turn back. A refused password
// is answered with the attempts left, or ssh.password-attempts once there
// are none; a password the server took clears the count.
func (a *accountTries) done(err error, now time.Time) error {
	defer a.release()
	m, _ := report.As(err)
	switch {
	case setup.PasswordTaken(err):
		a.refused = 0
	case m != nil && m.Code == report.SSHPasswordRefused:
		a.refused++
		if a.refused >= passwordAttempts {
			a.lockedUntil = now.Add(passwordLockout)
			return tooManyPasswords(a.account, a.lockedUntil, now)
		}
		m.With("attemptsLeft", passwordAttempts-a.refused)
	}
	return err
}

// release gives the turn back. Accounts stay counted once tried: an
// entry is small, and a waiter may hold it.
func (a *accountTries) release() { <-a.turn }

// tooManyPasswords is the problem of account being locked until until, as
// of now. The API answers it with Retry-After, so a client can say when in
// its own time zone; the title's time is the core's.
func tooManyPasswords(account string, until, now time.Time) error {
	return control.RetryAfter(report.Errorf(report.SSHPasswordAttempts, "Too many passwords were refused for %s, so another cannot be tried until %s.", account, until.Format("15:04")).
		Because("After %d refused passwords an account takes none for %v, whichever device asks.", passwordAttempts, passwordLockout).
		Then("Wait, then try again, or add this machine's key to the server yourself with ssh-copy-id.").
		With("account", account), until.Sub(now))
}
