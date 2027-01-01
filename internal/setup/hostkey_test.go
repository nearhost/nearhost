package setup

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// hostCfg is how `ssh -G` would describe the server on port, with
// known_hosts in a directory of the test's own.
func hostCfg(t *testing.T, port int, extra string) SSHHostConfig {
	t.Helper()
	kh := filepath.Join(tempHome(t), ".ssh", "known_hosts")
	out := "hostname 127.0.0.1\nport " + strconv.Itoa(port) + "\nuser dev\nhashknownhosts no\n" +
		"userknownhostsfile " + kh + " " + kh + "2\n" +
		"globalknownhostsfile " + filepath.Join(t.TempDir(), "none") + "\n" + extra
	return ParseSSHConfig(out, "box")
}

// tempHome points HOME at a directory of the test's own, so ~/.ssh is
// never the real one.
func tempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// writeKnownHosts writes known_hosts at path, in a directory it creates.
func writeKnownHosts(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func fetch(t *testing.T, cfg SSHHostConfig) ssh.PublicKey {
	t.Helper()
	key, err := FetchHostKey(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func known(t *testing.T, cfg SSHHostConfig, key ssh.PublicKey) string {
	t.Helper()
	got, err := KnownState(cfg, key)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestParseSSHConfigForHostKeys(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	cfg := ParseSSHConfig("hostname build.lan\nport 2222\nuser dev\nhashknownhosts yes\nhostkeyalias buildbox\n"+
		"userknownhostsfile ~/.ssh/known_hosts /etc/kh2\nglobalknownhostsfile /etc/ssh/ssh_known_hosts\n"+
		"identityfile ~/.ssh/id_ed25519\nidentityfile ~/.ssh/id_rsa\nproxycommand none\n", "build")
	want := SSHHostConfig{
		SSHHost: "build", HostName: "build.lan", Port: 2222, User: "dev", HostKeyAlias: "buildbox", HashKnownHosts: true,
		UserKnownHostsFiles:   []string{filepath.Join(home, ".ssh", "known_hosts"), "/etc/kh2"},
		GlobalKnownHostsFiles: []string{"/etc/ssh/ssh_known_hosts"},
		IdentityFiles:         []string{filepath.Join(home, ".ssh", "id_ed25519"), filepath.Join(home, ".ssh", "id_rsa")},
		Direct:                true,
	}
	if cfg.HostName != want.HostName || cfg.Port != want.Port || cfg.User != want.User || cfg.HostKeyAlias != want.HostKeyAlias ||
		cfg.HashKnownHosts != want.HashKnownHosts || !cfg.Direct ||
		strings.Join(cfg.UserKnownHostsFiles, "|") != strings.Join(want.UserKnownHostsFiles, "|") ||
		strings.Join(cfg.GlobalKnownHostsFiles, "|") != strings.Join(want.GlobalKnownHostsFiles, "|") ||
		strings.Join(cfg.IdentityFiles, "|") != strings.Join(want.IdentityFiles, "|") {
		t.Errorf("ParseSSHConfig = %+v\nwant %+v", cfg, want)
	}
	if got := cfg.KnownHostsEntry(); got != "buildbox" { // ssh stores a key alias bare, whatever the port
		t.Errorf("entry = %q", got)
	}

	for _, extra := range []string{"proxyjump bastion", "proxycommand nc %h %p"} {
		if ParseSSHConfig("hostname x\n"+extra+"\n", "x").Direct {
			t.Errorf("%q is direct", extra)
		}
	}
	bare := ParseSSHConfig("", "ssh://ops@10.0.0.9:2200")
	if bare.HostName != "10.0.0.9" || bare.Port != 2200 || bare.User != "ops" || !bare.Direct {
		t.Errorf("with nothing from ssh -G: %+v", bare)
	}
	if got := ParseSSHConfig("hostname mini.lan\nport 22\n", "mini").KnownHostsEntry(); got != "mini.lan" {
		t.Errorf("port 22 entry = %q", got)
	}
}

func TestHostKeyUnknownThenTrusted(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	cfg := hostCfg(t, srv.Port, "")
	key := fetch(t, cfg)
	if ssh.FingerprintSHA256(key) != ssh.FingerprintSHA256(srv.Keys[0].PublicKey()) {
		t.Fatalf("fetched %s, server shows %s", ssh.FingerprintSHA256(key), ssh.FingerprintSHA256(srv.Keys[0].PublicKey()))
	}
	if got := known(t, cfg, key); got != KnownNo {
		t.Errorf("before trust known = %q", got)
	}
	if err := Trust(cfg, key); err != nil {
		t.Fatal(err)
	}
	kh := cfg.UserKnownHostsFiles[0]
	b, err := os.ReadFile(kh)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(b)), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "[127.0.0.1]:"+strconv.Itoa(srv.Port)+" ssh-ed25519 ") {
		t.Errorf("known_hosts = %q", b)
	}
	if fi, err := os.Stat(kh); err == nil && fi.Mode().Perm() != 0o600 && !isWindows() {
		t.Errorf("known_hosts mode %v", fi.Mode().Perm())
	}
	if fi, err := os.Stat(filepath.Dir(kh)); err == nil && fi.Mode().Perm() != 0o700 && !isWindows() {
		t.Errorf("ssh dir mode %v", fi.Mode().Perm())
	}
	check, err := knownhosts.New(kh)
	if err != nil {
		t.Fatal(err)
	}
	if err := check(srv.Addr, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: srv.Port}, key); err != nil {
		t.Errorf("knownhosts refuses the trusted line: %v", err)
	}
	if got := known(t, cfg, key); got != KnownYes {
		t.Errorf("after trust known = %q", got)
	}
	// Trusting again writes nothing more.
	if err := Trust(cfg, key); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(kh); !bytes.Equal(again, b) {
		t.Errorf("a second trust changed known_hosts:\n%s", again)
	}
}

func TestHostKeyChangedIsNeverReplaced(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	cfg := hostCfg(t, srv.Port, "")
	other := testutil.StartHostKeyServer(t, false).Keys[0].PublicKey()
	kh := cfg.UserKnownHostsFiles[0]
	before := []byte("# mine\n" + knownhosts.Line([]string{cfg.KnownHostsEntry()}, other)) // no final newline
	writeKnownHosts(t, kh, before)
	key := fetch(t, cfg)
	if got := known(t, cfg, key); got != KnownChanged {
		t.Errorf("known = %q", got)
	}
	err := Trust(cfg, key)
	if codeOf(err) != report.SSHHostKeyChanged {
		t.Fatalf("Trust = %v", err)
	}
	if m, _ := report.As(err); !strings.Contains(stepsOf(m), "ssh-keygen -R "+cfg.KnownHostsEntry()) {
		t.Errorf("no ssh-keygen step: %+v", m.Fix)
	}
	if after, _ := os.ReadFile(kh); !bytes.Equal(after, before) {
		t.Errorf("known_hosts changed:\n%s", after)
	}
}

func stepsOf(m *report.Message) string {
	var b strings.Builder
	for _, s := range m.Fix {
		b.WriteString(s.Text + " " + s.Command + "\n")
	}
	return b.String()
}

func TestHostKeyTrustKeepsOtherLines(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	cfg := hostCfg(t, srv.Port, "")
	kh := cfg.UserKnownHostsFiles[0]
	other := testutil.StartHostKeyServer(t, false).Keys[0].PublicKey()
	before := knownhosts.Line([]string{"elsewhere.lan"}, other) // no final newline
	writeKnownHosts(t, kh, []byte(before))
	key := fetch(t, cfg)
	if err := Trust(cfg, key); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(kh)
	if !strings.HasPrefix(string(after), before+"\n") || strings.Count(string(after), "\n") != 2 {
		t.Errorf("known_hosts = %q", after)
	}
}

func TestHostKeyPrefersTheKnownKeyType(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, true)
	cfg := hostCfg(t, srv.Port, "")
	ecKey := srv.Keys[1].PublicKey()
	kh := cfg.UserKnownHostsFiles[0]
	writeKnownHosts(t, kh, []byte(knownhosts.Line([]string{cfg.KnownHostsEntry()}, ecKey)+"\n"))
	key := fetch(t, cfg)
	if key.Type() != ecKey.Type() {
		t.Fatalf("fetched a %s key while known_hosts holds a %s one", key.Type(), ecKey.Type())
	}
	if got := known(t, cfg, key); got != KnownYes {
		t.Errorf("known = %q", got)
	}
}

func TestHostKeyHashedWhenSSHHashes(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	cfg := hostCfg(t, srv.Port, "hashknownhosts yes\n")
	key := fetch(t, cfg)
	if err := Trust(cfg, key); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(cfg.UserKnownHostsFiles[0])
	if !strings.HasPrefix(string(b), "|1|") || strings.Contains(string(b), "127.0.0.1") {
		t.Errorf("known_hosts = %q", b)
	}
	if got := known(t, cfg, key); got != KnownYes {
		t.Errorf("hashed line not found: known = %q", got)
	}
}

func TestHostKeyUsesTheAlias(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	cfg := hostCfg(t, srv.Port, "hostkeyalias boxkey\n")
	key := fetch(t, cfg)
	if err := Trust(cfg, key); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(cfg.UserKnownHostsFiles[0])
	if !strings.HasPrefix(string(b), "boxkey ssh-ed25519 ") || known(t, cfg, key) != KnownYes {
		t.Errorf("known_hosts = %q", b)
	}
}

func TestHostKeyNotFetchedPastAJump(t *testing.T) {
	cfg := hostCfg(t, 22, "proxyjump bastion\n")
	if _, err := FetchHostKey(context.Background(), cfg); codeOf(err) != report.SetupNeedsDirect {
		t.Errorf("FetchHostKey = %v", err)
	}
	other := testutil.StartHostKeyServer(t, false).Keys[0].PublicKey()
	if err := Trust(cfg, other); codeOf(err) != report.SetupNeedsDirect {
		t.Errorf("Trust = %v", err)
	}
	if _, err := os.Stat(cfg.UserKnownHostsFiles[0]); !os.IsNotExist(err) {
		t.Errorf("known_hosts written: %v", err)
	}
}

func TestHostKeySilentServerIsUnreachable(t *testing.T) {
	if HostKeyTimeout != 10*time.Second {
		t.Errorf("HostKeyTimeout = %v", HostKeyTimeout)
	}
	was := HostKeyTimeout
	HostKeyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { HostKeyTimeout = was })
	cfg := hostCfg(t, testutil.SilentListener(t), "")
	start := time.Now()
	_, err := FetchHostKey(context.Background(), cfg)
	if codeOf(err) != report.SSHUnreachable {
		t.Errorf("FetchHostKey = %v", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestHostKeyFetchEndsWithTheRequest(t *testing.T) {
	cfg := hostCfg(t, testutil.SilentListener(t), "")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := FetchHostKey(ctx, cfg)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("FetchHostKey = %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestHostKeyClosedPortIsUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	if _, err := FetchHostKey(context.Background(), hostCfg(t, port, "")); codeOf(err) != report.SSHUnreachable {
		t.Errorf("FetchHostKey = %v", err)
	}
}

func isWindows() bool { return runtime.GOOS == "windows" }

func TestHostKeySpacedPathIsNeverWrittenElsewhere(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	home := tempHome(t)
	dir := filepath.Join(home, "John Smith", ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	spaced := filepath.Join(dir, "known hosts")
	other := filepath.Join(home, "other")
	// ssh -G separates the files with spaces and quotes nothing. Each file
	// it prints is absolute, so the words that are not are joined back on.
	cfg := ParseSSHConfig("hostname 127.0.0.1\nport "+strconv.Itoa(srv.Port)+
		"\nuserknownhostsfile "+spaced+" "+other+"\nglobalknownhostsfile "+spaced+"\n", "box")
	if strings.Join(cfg.UserKnownHostsFiles, "|") != spaced+"|"+other || strings.Join(cfg.GlobalKnownHostsFiles, "|") != spaced {
		t.Fatalf("files = %q, %q", cfg.UserKnownHostsFiles, cfg.GlobalKnownHostsFiles)
	}
	if err := Trust(cfg, fetch(t, cfg)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(spaced); err != nil {
		t.Errorf("the spaced file was not written: %v", err)
	}
	for _, p := range []string{filepath.Join(home, "John"), other} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s written: %v", p, err)
		}
	}
}

func TestParseSSHConfigSplitsPathsAsAnySSHPrintsThem(t *testing.T) {
	// The forms do not depend on the system the core runs on.
	for value, want := range map[string][]string{
		"/home/ecs/.ssh/known_hosts /etc/kh2":                                      {"/home/ecs/.ssh/known_hosts", "/etc/kh2"},
		"/home/John Smith/.ssh/known hosts /etc/kh2":                               {"/home/John Smith/.ssh/known hosts", "/etc/kh2"},
		`C:\Users\ecs/.ssh/known_hosts C:\Users\ecs/.ssh/known_hosts2`:             {`C:\Users\ecs/.ssh/known_hosts`, `C:\Users\ecs/.ssh/known_hosts2`},
		`C:\Users\John Smith/.ssh/known_hosts \\server\share\kh d:/kh`:             {`C:\Users\John Smith/.ssh/known_hosts`, `\\server\share\kh`, "d:/kh"},
		"__PROGRAMDATA__/ssh/ssh_known_hosts __PROGRAMDATA__/ssh/ssh_known_hosts2": {"__PROGRAMDATA__/ssh/ssh_known_hosts", "__PROGRAMDATA__/ssh/ssh_known_hosts2"},
	} {
		got := ParseSSHConfig("globalknownhostsfile "+value+"\n", "box").GlobalKnownHostsFiles
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s: files = %q, want %q", value, got, want)
		}
	}
}

func TestHostKeyMissingDirectoryIsOnlyMadeForDotSSH(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	tempHome(t)
	elsewhere := filepath.Join(t.TempDir(), "absent", "known_hosts")
	cfg := ParseSSHConfig("hostname 127.0.0.1\nport "+strconv.Itoa(srv.Port)+"\nuserknownhostsfile "+elsewhere+"\n", "box")
	err := Trust(cfg, fetch(t, cfg))
	if codeOf(err) != report.SSHConfigConflict || !strings.Contains(err.Error(), elsewhere) {
		t.Errorf("Trust = %v", err)
	}
	if _, err := os.Stat(filepath.Dir(elsewhere)); !os.IsNotExist(err) {
		t.Errorf("directory made: %v", err)
	}
}

func TestHostKeyRefusesAnUnexpandedToken(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	home := tempHome(t)
	tokened := filepath.Join(home, ".ssh", "known_hosts.%h")
	cfg := ParseSSHConfig("hostname 127.0.0.1\nport "+strconv.Itoa(srv.Port)+"\nuserknownhostsfile "+tokened+"\n", "box")
	key := fetch(t, cfg)
	if _, err := KnownState(cfg, key); codeOf(err) != report.SSHConfigConflict {
		t.Errorf("KnownState = %v", err)
	}
	if err := Trust(cfg, key); codeOf(err) != report.SSHConfigConflict || !strings.Contains(err.Error(), tokened) {
		t.Errorf("Trust = %v", err)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("home holds %v", entries)
	}
}

func TestHostKeyUnreadableKnownHostsIsAProblem(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	cfg := hostCfg(t, srv.Port, "")
	kh := cfg.UserKnownHostsFiles[0]
	// knownhosts refuses a file with no line it can read.
	writeKnownHosts(t, kh, []byte("this is not a known_hosts line\n"))
	_, err := KnownState(cfg, fetch(t, cfg))
	if codeOf(err) != report.SSHConfigConflict || !strings.Contains(err.Error(), kh) {
		t.Errorf("KnownState = %v", err)
	}
}

// publicKey is a new host key.
func publicKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func prints(keys ...ssh.PublicKey) []string {
	var out []string
	for _, k := range keys {
		out = append(out, k.Type()+" "+ssh.FingerprintSHA256(k))
	}
	return out
}

func knownKeys(t *testing.T, cfg SSHHostConfig) []string {
	t.Helper()
	got, err := KnownKeys(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestKnownKeys(t *testing.T) {
	first, second, other := publicKey(t), publicKey(t), publicKey(t)
	line := func(host string, k ssh.PublicKey) string { return knownhosts.Line([]string{host}, k) + "\n" }
	const web = "hostkeyalias web-1.example.dev\n"
	for name, c := range map[string]struct {
		extra, known, more string
		port               int
		want               []string
	}{
		"nothing":            {port: 22},
		"another":            {port: 22, known: line("elsewhere.example.dev", other)},
		"plain":              {port: 22, known: line("127.0.0.1", first) + line("elsewhere.example.dev", other), want: prints(first)},
		"hashed":             {port: 22, known: line(knownhosts.HashHostname("127.0.0.1"), first), want: prints(first)},
		"port":               {port: 2222, known: line("[127.0.0.1]:2222", first) + line("127.0.0.1", other), want: prints(first)},
		"alias":              {port: 2222, extra: "hostkeyalias boxkey\n", known: line("boxkey", first) + line("[127.0.0.1]:2222", other), want: prints(first)},
		"proxy jump":         {port: 22, extra: "proxyjump bastion\n", known: line("127.0.0.1", first), want: prints(first)},
		"two files":          {port: 22, known: line("127.0.0.1", first), more: line("127.0.0.1", second) + line("127.0.0.1", first), want: prints(first, second)},
		"revoked":            {port: 22, known: line("127.0.0.1", first) + line("127.0.0.1", second), more: "@revoked " + line("*", first), want: prints(second)},
		"authority":          {port: 22, known: "@cert-authority " + line("127.0.0.1", other) + line("127.0.0.1", first), want: prints(first)},
		"only marked":        {port: 22, known: "@cert-authority " + line("127.0.0.1", other) + "@revoked " + line("127.0.0.1", first)},
		"wildcards only":     {port: 22, extra: web, known: line("*.example.dev", first), more: line("web-?.example.dev", second) + line("other.example.dev,*.example.dev", other)},
		"wildcard and exact": {port: 22, extra: web, known: line("*.example.dev", first) + line("web-1.example.dev", second), want: prints(second)},
		"name and wildcard":  {port: 22, extra: web, known: "web-1.example.dev,*.example.dev " + string(ssh.MarshalAuthorizedKey(first)), want: prints(first)},
		"port and wildcard":  {port: 2222, known: line("[127.0.0.*]:2222", first) + line("[127.0.0.1]:2222", second), want: prints(second)},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := hostCfg(t, c.port, c.extra)
			if c.known != "" {
				writeKnownHosts(t, cfg.UserKnownHostsFiles[0], []byte(c.known))
			}
			if c.more != "" {
				writeKnownHosts(t, cfg.UserKnownHostsFiles[1], []byte(c.more))
			}
			if got := knownKeys(t, cfg); !slices.Equal(got, c.want) {
				t.Errorf("KnownKeys = %q, want %q", got, c.want)
			}
		})
	}
}

func TestKnownKeysOpensNoConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cfg := hostCfg(t, ln.Addr().(*net.TCPAddr).Port, "")
	// With no entry for the host, little of the way would be taken.
	key := publicKey(t)
	writeKnownHosts(t, cfg.UserKnownHostsFiles[0], []byte(knownhosts.Line([]string{cfg.KnownHostsEntry()}, key)+"\n"))
	if got, want := knownKeys(t, cfg), prints(key); !slices.Equal(got, want) {
		t.Errorf("KnownKeys = %q, want %q", got, want)
	}
	if err := ln.(*net.TCPListener).SetDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if conn, err := ln.Accept(); err == nil {
		conn.Close()
		t.Error("KnownKeys connected to the host")
	}
}

func TestKnownKeysRefusesAnUnexpandedToken(t *testing.T) {
	cfg := ParseSSHConfig("userknownhostsfile "+filepath.Join(tempHome(t), "known_hosts.%h")+"\n", "box")
	if _, err := KnownKeys(cfg); codeOf(err) != report.SSHConfigConflict {
		t.Errorf("KnownKeys = %v", err)
	}
}

func TestOwnHostKeys(t *testing.T) {
	was := HostKeyDir
	t.Cleanup(func() { HostKeyDir = was })
	HostKeyDir = t.TempDir()
	first, second, other := publicKey(t), publicKey(t), publicKey(t)
	for name, content := range map[string][]byte{
		"ssh_host_ecdsa_key.pub":        ssh.MarshalAuthorizedKey(first),
		"ssh_host_ed25519_key.pub":      ssh.MarshalAuthorizedKey(second),
		"ssh_host_rsa_key.pub":          []byte("not a key\n"),
		"ssh_host_ed25519_key":          ssh.MarshalAuthorizedKey(other),
		"ssh_host_ed25519_key-cert.pub": ssh.MarshalAuthorizedKey(other),
		"id_ed25519.pub":                ssh.MarshalAuthorizedKey(other),
	} {
		if err := os.WriteFile(filepath.Join(HostKeyDir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// One that cannot be read as a file.
	if err := os.Mkdir(filepath.Join(HostKeyDir, "ssh_host_dsa_key.pub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, want := OwnHostKeys(), prints(first, second); !slices.Equal(got, want) {
		t.Errorf("OwnHostKeys = %q, want %q", got, want)
	}
	for _, dir := range []string{filepath.Join(HostKeyDir, "absent"), ""} {
		HostKeyDir = dir
		if got := OwnHostKeys(); len(got) != 0 {
			t.Errorf("OwnHostKeys in %q = %q", dir, got)
		}
	}
}
