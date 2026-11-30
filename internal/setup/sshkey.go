package setup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/nearhost/nearhost/internal/report"
)

// agentTimeout bounds asking the ssh agent for its keys.
const agentTimeout = 2 * time.Second

// SSHKey is an SSH key on this machine, as GET /v1/setup/key answers it.
type SSHKey struct {
	// Path is the private key's file, or where one would be made. It is ""
	// for a key the agent holds that is in none of the host's identity
	// files.
	Path string
	// PublicKey is the key as one authorized_keys line; "" when it does not
	// exist.
	PublicKey   string
	Fingerprint string
	Exists      bool
}

// DefaultKeyPath is where CreateKey makes a key in home.
func DefaultKeyPath(home string) string {
	return filepath.Join(home, ".ssh", "id_ed25519")
}

// OfferedKey is the key this machine's ssh would offer the host first: the
// agent's first key when SSH_AUTH_SOCK answers and holds one, or else the
// first of the host's identity files whose .pub file is there and whose
// private key has no passphrase. When there is neither it is the key
// CreateKey would make, which does not exist. When every such identity file
// has a passphrase it is the problem setup.key-has-passphrase: with no
// agent, Nearhost in the background cannot use them, so installing one
// would leave a key on the server it cannot log in with.
func OfferedKey(ctx context.Context, cfg SSHHostConfig) (SSHKey, error) {
	if key, ok := agentKey(ctx); ok {
		out := keyOf(key)
		for _, f := range cfg.IdentityFiles {
			if pub, ok := readPublicKey(f); ok && pub.Fingerprint == out.Fingerprint {
				out.Path = f
				break
			}
		}
		return out, nil
	}
	locked := ""
	for _, f := range cfg.IdentityFiles {
		pub, ok := readPublicKey(f)
		if !ok {
			continue
		}
		if hasPassphrase(f) {
			if locked == "" {
				locked = f
			}
			continue
		}
		return pub, nil
	}
	if locked != "" {
		return SSHKey{}, keyHasPassphrase(cfg, locked)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return SSHKey{}, err
	}
	return SSHKey{Path: DefaultKeyPath(home)}, nil
}

// hasPassphrase reports whether the private key at path asks for a
// passphrase. A key that cannot be read or parsed otherwise is not judged
// here: ssh may still take it.
func hasPassphrase(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	_, err = ssh.ParsePrivateKey(b)
	var missing *ssh.PassphraseMissingError
	return errors.As(err, &missing)
}

// keyHasPassphrase is the problem of the key at path, the first the host
// would be offered, having a passphrase while no ssh agent holds a key.
func keyHasPassphrase(cfg SSHHostConfig, path string) error {
	return report.Errorf(report.SetupKeyHasPassphrase, "The SSH key %s has a passphrase, so Nearhost cannot log in to %s with it.", path, cfg.SSHHost).
		Because("Nearhost runs in the background, where nobody can type the passphrase, so it can use a key with one only when an ssh agent holds it.").
		Step("Add the key to the ssh agent Nearhost uses, then try again:", "ssh-add "+path).
		Then("Or make a key without a passphrase for Nearhost to install.").
		With("path", path).With("host", cfg.SSHHost)
}

// agentKey is the first key the agent at SSH_AUTH_SOCK holds, if it
// answers and holds one.
func agentKey(ctx context.Context) (*agent.Key, bool) {
	sock := os.Getenv("SSH_AUTH_SOCK")
	if sock == "" {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, agentTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	keys, err := agent.NewClient(conn).List()
	if err != nil || len(keys) == 0 {
		return nil, false
	}
	return keys[0], true
}

// keyOf is key as an SSHKey with no file.
func keyOf(key ssh.PublicKey) SSHKey {
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	if k, ok := key.(*agent.Key); ok && k.Comment != "" && !strings.ContainsAny(k.Comment, "\r\n") {
		line += " " + k.Comment
	}
	return SSHKey{PublicKey: line, Fingerprint: ssh.FingerprintSHA256(key), Exists: true}
}

// readPublicKey reads the public key beside the private key at path.
func readPublicKey(path string) (SSHKey, bool) {
	if path == "" || strings.Contains(path, "%") {
		return SSHKey{}, false
	}
	b, err := os.ReadFile(path + ".pub")
	if err != nil {
		return SSHKey{}, false
	}
	key, comment, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		return SSHKey{}, false
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	if comment = strings.TrimSpace(comment); comment != "" && !strings.ContainsAny(comment, "\r\n") {
		line += " " + comment
	}
	return SSHKey{Path: path, PublicKey: line, Fingerprint: ssh.FingerprintSHA256(key), Exists: true}, true
}

// NoKeyToInstall is the problem of there being no key OfferedKey can
// install: a private key whose .pub file is missing, or no key at all.
func NoKeyToInstall(cfg SSHHostConfig) error {
	for _, f := range cfg.IdentityFiles {
		if strings.Contains(f, "%") {
			continue
		}
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			return report.Errorf(report.SSHKeyInstallFailed, "The SSH key %s has no public key file beside it, so it cannot be installed.", f).
				Because("Installing a key adds its public key to the server's authorized_keys, and Nearhost reads that from %s.pub.", f).
				Step("Write the public key beside it, then try again:", "ssh-keygen -y -f "+f+" > "+f+".pub").
				With("path", f)
		}
	}
	return report.Errorf(report.SSHKeyInstallFailed, "There is no SSH key on this machine to install on %s.", cfg.SSHHost).
		Then("Make a key first, then sign in again.").
		With("host", cfg.SSHHost)
}

// CreateKey makes an Ed25519 key with no passphrase at ~/.ssh/id_ed25519 in
// home, in OpenSSH's format: the private key readable by this user alone,
// and the public key beside it. It never replaces a file: when either is
// there it says setup.key-exists.
func CreateKey(home string) (SSHKey, error) {
	path := DefaultKeyPath(home)
	exists := func() error {
		m := report.Errorf(report.SetupKeyExists, "There is already an SSH key at %s.", path).
			Because("Nearhost never replaces a key file.").
			With("path", path)
		if _, err := os.Lstat(path + ".pub"); os.IsNotExist(err) {
			m.Step("If it is the key to use, write its public key beside it:", "ssh-keygen -y -f "+path+" > "+path+".pub")
		}
		return m
	}
	for _, p := range []string{path, path + ".pub"} {
		if _, err := os.Lstat(p); err == nil {
			return SSHKey{}, exists()
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return SSHKey{}, err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return SSHKey{}, err
	}
	comment := keyComment()
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return SSHKey{}, err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return SSHKey{}, err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	if comment != "" {
		line += " " + comment
	}
	if err := writeNew(path, pem.EncodeToMemory(block), 0o600); err != nil {
		if errors.Is(err, os.ErrExist) {
			return SSHKey{}, exists()
		}
		return SSHKey{}, err
	}
	if err := writeNew(path+".pub", []byte(line+"\n"), 0o644); err != nil {
		os.Remove(path)
		if errors.Is(err, os.ErrExist) {
			return SSHKey{}, exists()
		}
		return SSHKey{}, err
	}
	return SSHKey{Path: path, PublicKey: line, Fingerprint: ssh.FingerprintSHA256(sshPub), Exists: true}, nil
}

// writeNew writes a file that must not be there yet, with mode whatever the
// umask says.
func writeNew(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return err
	}
	if err := os.Chmod(path, mode); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

// keyComment is user@host, as ssh-keygen writes it.
func keyComment() string {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
		if i := strings.LastIndex(name, `\`); i >= 0 {
			name = name[i+1:]
		}
	}
	host, _ := os.Hostname()
	if name == "" || host == "" {
		return ""
	}
	return name + "@" + host
}
