package setup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/nearhost/nearhost/internal/report"
)

// Whether known_hosts holds a host's key: KnownYes, KnownNo or
// KnownChanged, as HostKey's known field says it.
const (
	KnownYes     = "yes"
	KnownNo      = "no"
	KnownChanged = "changed"
)

// HostKeyTimeout bounds reaching a host and taking its key. Tests shorten
// it.
var HostKeyTimeout = 10 * time.Second

// SSHHostConfig is what `ssh -G` says of an SSH host, as far as reaching it
// and its host key go.
type SSHHostConfig struct {
	// SSHHost is the host as it was given to ssh.
	SSHHost  string
	HostName string
	Port     int
	User     string
	// HostKeyAlias, when set, is the name known_hosts holds the key under
	// in place of the host name.
	HostKeyAlias          string
	UserKnownHostsFiles   []string
	GlobalKnownHostsFiles []string
	HashKnownHosts        bool
	ProxyJump             string
	ProxyCommand          string
	// Direct is whether ssh reaches the host itself, with no ProxyJump or
	// ProxyCommand. Only then can its key be taken here.
	Direct        bool
	IdentityFiles []string
}

// ParseSSHConfig reads what `ssh -G -- sshHost` printed. A value it does not
// give is taken from sshHost as written (SplitSSHHost), and the port is 22.
// A leading ~ in a path is this user's home directory.
func ParseSSHConfig(out, sshHost string) SSHHostConfig {
	c := SSHHostConfig{SSHHost: sshHost}
	for _, line := range strings.Split(out, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		value = strings.TrimSpace(value)
		switch strings.ToLower(key) {
		case "hostname":
			c.HostName = value
		case "port":
			c.Port, _ = strconv.Atoi(value)
		case "user":
			c.User = value
		case "hostkeyalias":
			c.HostKeyAlias = value
		case "userknownhostsfile":
			c.UserKnownHostsFiles = expandPaths(strings.Fields(value))
		case "globalknownhostsfile":
			c.GlobalKnownHostsFiles = expandPaths(strings.Fields(value))
		case "hashknownhosts":
			c.HashKnownHosts = strings.EqualFold(value, "yes")
		case "proxyjump":
			c.ProxyJump = unlessNone(value)
		case "proxycommand":
			c.ProxyCommand = unlessNone(value)
		case "identityfile":
			c.IdentityFiles = append(c.IdentityFiles, expandPaths([]string{value})...)
		}
	}
	user, host, port := SplitSSHHost(sshHost)
	if c.HostName == "" {
		c.HostName = host
	}
	if c.User == "" {
		c.User = user
	}
	if c.Port <= 0 {
		c.Port = port
	}
	if c.Port <= 0 {
		c.Port = 22
	}
	if len(c.UserKnownHostsFiles) == 0 {
		c.UserKnownHostsFiles = expandPaths([]string{"~/.ssh/known_hosts"})
	}
	c.Direct = c.ProxyJump == "" && c.ProxyCommand == ""
	return c
}

func unlessNone(v string) string {
	if strings.EqualFold(v, "none") {
		return ""
	}
	return v
}

// expandPaths puts this user's home directory in place of a leading ~,
// which some versions of `ssh -G` leave as it is.
func expandPaths(paths []string) []string {
	home, _ := os.UserHomeDir()
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if home != "" && (p == "~" || strings.HasPrefix(p, "~/")) {
			p = filepath.Join(home, filepath.FromSlash(strings.TrimPrefix(p[1:], "/")))
		}
		out = append(out, p)
	}
	return out
}

// KnownHostsEntry is the name known_hosts holds a host's key under, which
// is what `ssh-keygen -R` takes: the key alias alone, as ssh stores it, or
// the host name, bare for port 22 and [name]:port otherwise.
func KnownHostsEntry(alias, name string, port int) string {
	if alias != "" {
		return alias
	}
	if port == 0 || port == 22 {
		return name
	}
	return fmt.Sprintf("[%s]:%d", name, port)
}

// KnownHostsEntry is the name known_hosts holds this host's key under.
func (c SSHHostConfig) KnownHostsEntry() string {
	return KnownHostsEntry(c.HostKeyAlias, c.HostName, c.Port)
}

// lookupAddress is the entry as knownhosts' callback takes it, host:port.
func (c SSHHostConfig) lookupAddress() string {
	if c.HostKeyAlias != "" {
		return net.JoinHostPort(c.HostKeyAlias, "22")
	}
	return net.JoinHostPort(c.HostName, strconv.Itoa(c.Port))
}

// needsDirect is the problem of a host that ssh reaches through another.
func (c SSHHostConfig) needsDirect() error {
	return report.Errorf(report.SetupNeedsDirect, "%s is reached through a jump host or a proxy command, so its key cannot be checked here.", c.SSHHost).
		Step("Run ssh once in a terminal to check its key and fix access:", "ssh "+c.SSHHost).
		With("host", c.SSHHost)
}

// errKeyTaken ends a handshake once the host has shown its key.
var errKeyTaken = errors.New("host key taken")

// FetchHostKey reaches the host and takes the key it shows, then stops:
// it never tries to log in. It asks first for the kinds of key known_hosts
// already holds for the host, as ssh does. It gives up after
// HostKeyTimeout, or when ctx ends.
func FetchHostKey(ctx context.Context, cfg SSHHostConfig) (ssh.PublicKey, error) {
	if !cfg.Direct {
		return nil, cfg.needsDirect()
	}
	ctx, cancel := context.WithTimeout(ctx, HostKeyTimeout)
	defer cancel()
	addr := net.JoinHostPort(cfg.HostName, strconv.Itoa(cfg.Port))
	unreachable := func(err error) error {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return report.Errorf(report.SSHUnreachable, "ssh %s failed.", cfg.SSHHost).
			Quote(err.Error()).
			Step("Check the server is up and reachable, or run ssh once in a terminal:", "ssh "+cfg.SSHHost).
			With("host", cfg.SSHHost).Wrap(err)
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		if ctx.Err() == context.Canceled {
			return nil, ctx.Err()
		}
		return nil, unreachable(err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	var shown ssh.PublicKey
	user := cfg.User
	if user == "" {
		user = "nearhost"
	}
	_, _, _, err = ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:              user,
		HostKeyAlgorithms: hostKeyAlgorithms(knownKeyTypes(cfg)),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			shown = key
			return errKeyTaken
		},
	})
	if shown != nil {
		return shown, nil
	}
	if ctx.Err() == context.Canceled {
		return nil, ctx.Err()
	}
	if err == nil {
		err = errors.New("the server showed no host key")
	}
	if ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("no answer within %v: %w", HostKeyTimeout, err)
	}
	return nil, unreachable(err)
}

// knownKeyTypes are the types of the keys known_hosts holds for the host.
func knownKeyTypes(cfg SSHHostConfig) []string {
	_, probe, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	signer, err := ssh.NewSignerFromKey(probe)
	if err != nil {
		return nil
	}
	want, _, err := lookup(cfg, signer.PublicKey())
	if err != nil {
		return nil
	}
	var types []string
	for _, k := range want {
		types = append(types, k.Key.Type())
	}
	return types
}

// hostKeyAlgorithms are the host key algorithms to ask for: those for the
// key types known first, then the rest in x/crypto's own order.
func hostKeyAlgorithms(known []string) []string {
	all := ssh.SupportedAlgorithms().HostKeys
	var first, rest []string
	for _, alg := range all {
		keyType := alg
		if alg == ssh.KeyAlgoRSASHA256 || alg == ssh.KeyAlgoRSASHA512 {
			keyType = ssh.KeyAlgoRSA
		}
		if slices.Contains(known, keyType) {
			first = append(first, alg)
		} else {
			rest = append(rest, alg)
		}
	}
	return append(first, rest...)
}

// lookup checks key against the known_hosts files that exist. It returns
// the keys they hold for the host, and whether one of them is key.
func lookup(cfg SSHHostConfig, key ssh.PublicKey) ([]knownhosts.KnownKey, bool, error) {
	var files []string
	for _, f := range append(slices.Clone(cfg.UserKnownHostsFiles), cfg.GlobalKnownHostsFiles...) {
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, false, nil
	}
	check, err := knownhosts.New(files...)
	if err != nil {
		return nil, false, err
	}
	// The remote address is only read when the entry has none; it is the
	// same one here.
	remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: cfg.Port}
	err = check(cfg.lookupAddress(), remote, key)
	var keyErr *knownhosts.KeyError
	var revoked *knownhosts.RevokedError
	switch {
	case err == nil:
		return nil, true, nil
	case errors.As(err, &revoked):
		return []knownhosts.KnownKey{revoked.Revoked}, false, nil
	case errors.As(err, &keyErr):
		return keyErr.Want, false, nil
	}
	return nil, false, err
}

// KnownState says how known_hosts sees key for the host: KnownYes when it
// holds key, KnownChanged when it holds another key and not this one, and
// KnownNo when it holds none.
func KnownState(cfg SSHHostConfig, key ssh.PublicKey) (string, error) {
	want, ok, err := lookup(cfg, key)
	switch {
	case err != nil:
		return "", err
	case ok:
		return KnownYes, nil
	case len(want) > 0:
		return KnownChanged, nil
	}
	return KnownNo, nil
}

// trustMu keeps two trusts from both finding no key and both adding one.
var trustMu sync.Mutex

// Trust adds key for the host to the first of the user's known_hosts files,
// as ssh would, hashing the name when ssh hashes. It creates the file, and
// its directory, readable by this user only. It only ever appends: when the
// files hold the key already it writes nothing, and when they hold another
// key for the host it writes nothing and says ssh.host-key-changed.
func Trust(cfg SSHHostConfig, key ssh.PublicKey) error {
	if !cfg.Direct {
		return cfg.needsDirect()
	}
	trustMu.Lock()
	defer trustMu.Unlock()
	state, err := KnownState(cfg, key)
	if err != nil {
		return err
	}
	switch state {
	case KnownYes:
		return nil
	case KnownChanged:
		entry := cfg.KnownHostsEntry()
		return report.Errorf(report.SSHHostKeyChanged, "%s shows a different key from the one known_hosts holds for it.", cfg.SSHHost).
			Because("The server's key is not the one this machine saw before, and Nearhost never replaces a known key.").
			Step("If the change is expected, remove the old key, then check again:", "ssh-keygen -R "+entry).
			With("host", cfg.SSHHost)
	}
	name := cfg.KnownHostsEntry()
	if cfg.HashKnownHosts {
		name = knownhosts.HashHostname(name)
	}
	line := name + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + "\n"
	return appendLine(cfg.UserKnownHostsFiles[0], line)
}

// appendLine adds line to the end of path, after a newline when the file
// does not end in one. The file and its directory are made private when
// they are created.
func appendLine(path, line string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if fi, err := f.Stat(); err == nil && fi.Size() > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, fi.Size()-1); err != nil && err != io.EOF {
			f.Close()
			return err
		}
		if !bytes.Equal(last, []byte("\n")) {
			line = "\n" + line
		}
	}
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
