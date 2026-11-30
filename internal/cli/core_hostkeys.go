package cli

import (
	"context"
	"errors"
	"os/exec"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
)

// hostConfig is what `ssh -G` says of sshHost, as setup reads it.
func (o *coreOps) hostConfig(ctx context.Context, sshHost string) (setup.SSHHostConfig, error) {
	if err := setup.HostProblem(sshHost); err != nil {
		return setup.SSHHostConfig{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	out, err := o.ssh.config(ctx, sshHost)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return setup.SSHHostConfig{}, ctx.Err()
		}
		text := err.Error()
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			text = strings.TrimSpace(string(exit.Stderr))
		}
		return setup.SSHHostConfig{}, report.Errorf(report.SSHUnreachable, "ssh -G %s failed.", sshHost).
			Quote(strings.Split(text, "\n")...).With("host", sshHost).Wrap(err)
	}
	return setup.ParseSSHConfig(out, sshHost), nil
}

// HostKey reaches sshHost and returns the key it shows, and whether
// known_hosts holds it. A host reached through another has no key here.
func (o *coreOps) HostKey(ctx context.Context, sshHost string) (control.HostKey, error) {
	cfg, err := o.hostConfig(ctx, sshHost)
	if err != nil {
		return control.HostKey{}, err
	}
	out := control.HostKey{Host: cfg.HostName, Port: cfg.Port, Known: setup.KnownNo, Direct: cfg.Direct}
	if !cfg.Direct {
		return out, nil
	}
	key, err := setup.FetchHostKey(ctx, cfg)
	if err != nil {
		return control.HostKey{}, err
	}
	if out.Known, err = setup.KnownState(cfg, key); err != nil {
		return control.HostKey{}, err
	}
	out.Fingerprint, out.KeyType = ssh.FingerprintSHA256(key), key.Type()
	return out, nil
}

// TrustHostKey takes sshHost's key again and adds it to known_hosts, only
// when it is still the key with fingerprint that the user saw. A key
// known_hosts already holds another of is never replaced.
func (o *coreOps) TrustHostKey(ctx context.Context, sshHost, fingerprint string) error {
	cfg, err := o.hostConfig(ctx, sshHost)
	if err != nil {
		return err
	}
	key, err := setup.FetchHostKey(ctx, cfg)
	if err != nil {
		return err
	}
	if got := ssh.FingerprintSHA256(key); got != fingerprint {
		return report.Errorf(report.SetupFingerprintMoved, "%s now shows a different key from the one you saw, so it was not trusted.", sshHost).
			Because("The key with %s was shown; the server now shows %s.", fingerprint, got).
			Then("Look at the new key before trusting it.").
			With("host", sshHost)
	}
	return setup.Trust(cfg, key)
}
