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
	"runtime"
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
			c.UserKnownHostsFiles = expandPaths(splitPaths(value))
		case "globalknownhostsfile":
			c.GlobalKnownHostsFiles = expandPaths(splitPaths(value))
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

// splitPaths splits a list of files as `ssh -G` prints it: separated by
// spaces, with nothing quoted. ssh prints each file so that it starts a path
// (see startsPath), so a word that does not is the rest of a path that holds
// a space, and is joined back onto the word before it.
func splitPaths(value string) []string {
	var out []string
	for _, w := range strings.Split(value, " ") {
		if w == "" {
			continue
		}
		if len(out) > 0 && !startsPath(w) {
			out[len(out)-1] += " " + w
			continue
		}
		out = append(out, w)
	}
	return out
}

// startsPath is whether w is how a file ssh -G prints begins, whichever
// system printed it: rooted (/ or \\), with a drive (C:), under ~, or under
// __PROGRAMDATA__, which Win32-OpenSSH prints for its global files. It does
// not depend on the system it runs on, as filepath.IsAbs does: on Windows,
// /etc/ssh/ssh_known_hosts is not absolute but still starts a path.
func startsPath(w string) bool {
	switch {
	case strings.HasPrefix(w, "/"), strings.HasPrefix(w, `\`), strings.HasPrefix(w, "~"),
		strings.HasPrefix(w, "__PROGRAMDATA__"):
		return true
	case len(w) >= 2 && w[1] == ':' && ('a' <= w[0] && w[0] <= 'z' || 'A' <= w[0] && w[0] <= 'Z'):
		return true
	}
	return false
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

// unexpanded is the problem of a known_hosts path that still holds a %
// token ssh would expand, or nil. Nearhost does not expand them, so it
// neither reads nor writes such a file.
func (c SSHHostConfig) unexpanded(path string) error {
	if !strings.Contains(path, "%") {
		return nil
	}
	return report.Errorf(report.SSHConfigConflict, "The known_hosts file for %s is %s, which holds a %% token Nearhost does not expand.", c.SSHHost, path).
		Step("Check the host's key by running ssh once in a terminal:", "ssh "+c.SSHHost).
		With("host", c.SSHHost).With("path", path)
}

// needsDirect is the problem of a host that ssh reaches through another:
// Nearhost can neither check its key nor sign in to it with a password.
func (c SSHHostConfig) needsDirect() error {
	return report.Errorf(report.SetupNeedsDirect, "%s is reached through a jump host or a proxy command, so Nearhost cannot check its key or sign in to it with a password here.", c.SSHHost).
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

// heldKeys are the lines known_hosts holds for the host, as lookup gives
// them for a key that none of them can be.
func heldKeys(cfg SSHHostConfig) ([]knownhosts.KnownKey, error) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	probe, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	want, _, err := lookup(cfg, probe)
	return want, err
}

// keyID is a host key as KnownKeys and OwnHostKeys give it: its type, then
// its SHA256 fingerprint.
func keyID(key ssh.PublicKey) string {
	return key.Type() + " " + ssh.FingerprintSHA256(key)
}

// KnownKeys are the keys known_hosts holds as the host's own, each once, as
// its type and SHA256 fingerprint: "ssh-ed25519 SHA256:…". It connects to
// nothing, so it works for a host behind a jump host too. Not the host's own
// are a revoked key, the key of a certificate authority, and a key whose line
// names the host only by a pattern, which other hosts share.
func KnownKeys(cfg SSHHostConfig) ([]string, error) {
	held, err := heldKeys(cfg)
	if err != nil {
		return nil, err
	}
	// knownhosts gives neither a key's mark nor the names on its line, so the
	// files are read again.
	files := map[string][]string{}
	revoked := map[string]bool{}
	for _, f := range append(slices.Clone(cfg.UserKnownHostsFiles), cfg.GlobalKnownHostsFiles...) {
		if fi, err := os.Stat(f); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		files[f] = strings.Split(string(b), "\n")
		for _, line := range files[f] {
			if marker, _, key, _, _, err := ssh.ParseKnownHosts([]byte(line)); err == nil && marker == "revoked" {
				revoked[keyID(key)] = true
			}
		}
	}
	var out []string
	for _, k := range held {
		id := keyID(k.Key)
		// A file rewritten since lookup may no longer have the line.
		lines := files[k.Filename]
		if k.Line <= len(lines) && cfg.namedBy(lines[k.Line-1]) && !revoked[id] && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// namedBy is whether a known_hosts line with no mark names the host itself:
// hashed, or written out, and not only matched by a pattern with * or ?.
func (c SSHHostConfig) namedBy(line string) bool {
	marker, names, _, _, _, err := ssh.ParseKnownHosts([]byte(line))
	if err != nil || marker != "" {
		return false
	}
	host, port, err := net.SplitHostPort(c.lookupAddress())
	if err != nil {
		return false
	}
	return slices.ContainsFunc(names, func(name string) bool {
		// A hashed name is of one host, and lookup has matched it.
		if strings.HasPrefix(name, "|") {
			return true
		}
		// As knownhosts reads a name: with no port, it is for port 22.
		h, p, err := net.SplitHostPort(name)
		if err != nil {
			h, p = name, "22"
		}
		return h == host && p == port && !strings.ContainsAny(name, "*?")
	})
}

// HostKeyDir is where this machine's own host keys are; empty where that
// can't be told. Tests set it.
var HostKeyDir = defaultHostKeyDir()

func defaultHostKeyDir() string {
	if runtime.GOOS != "windows" {
		return "/etc/ssh"
	}
	if data := os.Getenv("ProgramData"); data != "" {
		return filepath.Join(data, "ssh")
	}
	return ""
}

// OwnHostKeys are this machine's host keys, as KnownKeys gives another's. A key that is missing or can't be read is left
// out.
func OwnHostKeys() []string {
	if HostKeyDir == "" {
		return nil
	}
	entries, err := os.ReadDir(HostKeyDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if name := e.Name(); !strings.HasPrefix(name, "ssh_host_") || !strings.HasSuffix(name, "_key.pub") {
			continue
		}
		path := filepath.Join(HostKeyDir, e.Name())
		// Only a regular file is read: anything else may never end.
		if fi, err := os.Stat(path); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if key, _, _, _, err := ssh.ParseAuthorizedKey(b); err == nil {
			out = append(out, keyID(key))
		}
	}
	return out
}

// knownKeyTypes are the types of the keys known_hosts holds for the host.
func knownKeyTypes(cfg SSHHostConfig) []string {
	want, err := heldKeys(cfg)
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
		if err := cfg.unexpanded(f); err != nil {
			return nil, false, err
		}
		if fi, err := os.Stat(f); err == nil && fi.Mode().IsRegular() {
			files = append(files, f)
		}
	}
	if len(files) == 0 {
		return nil, false, nil
	}
	check, err := knownhosts.New(files...)
	if err != nil {
		return nil, false, report.Errorf(report.SSHConfigConflict, "The known_hosts files for %s cannot be read.", cfg.SSHHost).
			Quote(err.Error()).
			Because("Nearhost reads %s, as ssh does.", strings.Join(files, ", ")).
			With("host", cfg.SSHHost).Wrap(err)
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
	return appendLine(cfg, cfg.UserKnownHostsFiles[0], line)
}

// defaultSSHDir is ~/.ssh, the one directory Trust may create.
func defaultSSHDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".ssh")
}

// appendLine adds line to the end of path, after a newline when the file
// does not end in one. The file is made private when it is created. Its
// directory is only created when it is ~/.ssh: any other must exist, since
// a path that is not there may be one ssh -G split at a space or one with a
// token, and the file would land somewhere ssh never reads.
func appendLine(cfg SSHHostConfig, path, line string) error {
	if err := cfg.unexpanded(path); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		if home := defaultSSHDir(); home == "" || filepath.Clean(dir) != filepath.Clean(home) {
			return report.Errorf(report.SSHConfigConflict, "The known_hosts file for %s is %s, whose directory does not exist.", cfg.SSHHost, path).
				Because("Nearhost only creates ~/.ssh, and the path may have been read wrongly if it holds a space.").
				Step("Check the host's key by running ssh once in a terminal:", "ssh "+cfg.SSHHost).
				With("host", cfg.SSHHost).With("path", path)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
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
