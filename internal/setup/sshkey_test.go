package setup

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/nearhost/nearhost/internal/report"
)

// noAgent makes sure no ssh agent of the user's is asked.
func noAgent(t *testing.T) {
	t.Helper()
	t.Setenv("SSH_AUTH_SOCK", "")
}

// testAgent serves an agent holding keys on a socket of the test's own, and
// points SSH_AUTH_SOCK at it.
func testAgent(t *testing.T, keys ...ed25519.PrivateKey) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the agent is a Unix socket here")
	}
	// t.TempDir is under TMPDIR, never /tmp here. A socket's path must be
	// short, so a long one is skipped rather than moved to /tmp.
	dir := t.TempDir()
	if len(filepath.Join(dir, "a.sock")) > 100 {
		t.Skipf("the socket path under %s is too long", dir)
	}
	ring := agent.NewKeyring()
	for i, k := range keys {
		if err := ring.Add(agent.AddedKey{PrivateKey: k, Comment: "agent key " + string(rune('a'+i))}); err != nil {
			t.Fatal(err)
		}
	}
	sock := filepath.Join(dir, "a.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				agent.ServeAgent(ring, c)
			}()
		}
	}()
	t.Setenv("SSH_AUTH_SOCK", sock)
}

func newEd25519(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestCreateKeyWritesAnEd25519KeyPair(t *testing.T) {
	home := tempHome(t)
	key, err := CreateKey(home)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".ssh", "id_ed25519")
	if key.Path != path || !key.Exists || !strings.HasPrefix(key.PublicKey, "ssh-ed25519 ") || !strings.HasPrefix(key.Fingerprint, "SHA256:") {
		t.Errorf("CreateKey = %+v", key)
	}
	priv, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(priv), "-----BEGIN OPENSSH PRIVATE KEY-----") {
		t.Errorf("the private key is not in OpenSSH format:\n%.40s", priv)
	}
	signer, err := ssh.ParsePrivateKey(priv)
	if err != nil {
		t.Fatalf("the key has a passphrase or does not parse: %v", err)
	}
	if ssh.FingerprintSHA256(signer.PublicKey()) != key.Fingerprint {
		t.Error("the private key is not the public key's")
	}
	pub, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(pub)) != key.PublicKey {
		t.Errorf(".pub = %q, want %q", pub, key.PublicKey)
	}
	if runtime.GOOS != "windows" {
		for p, want := range map[string]os.FileMode{path: 0o600, path + ".pub": 0o644, filepath.Dir(path): 0o700} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
				t.Errorf("%s: mode %v, want %v (%v)", p, fi.Mode().Perm(), want, err)
			}
		}
	}

	again, err := CreateKey(home)
	if m, ok := report.As(err); !ok || m.Code != report.SetupKeyExists {
		t.Fatalf("a second CreateKey = %+v, %v; want %s", again, err, report.SetupKeyExists)
	}
	if after, _ := os.ReadFile(path); string(after) != string(priv) {
		t.Error("a refused CreateKey changed the key")
	}
}

func TestCreateKeyRefusesALonePublicKey(t *testing.T) {
	home := tempHome(t)
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519.pub"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := CreateKey(home); !isCode(err, report.SetupKeyExists) {
		t.Errorf("CreateKey over a .pub = %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".ssh", "id_ed25519")); !os.IsNotExist(err) {
		t.Errorf("a private key was written: %v", err)
	}
}

func isCode(err error, c report.Code) bool {
	m, ok := report.As(err)
	return ok && m.Code == c
}

// keyCfg is a host whose identity files are those listed, in home.
func keyCfg(home string, files ...string) SSHHostConfig {
	out := "hostname 127.0.0.1\nuser dev\n"
	for _, f := range files {
		out += "identityfile " + filepath.Join(home, ".ssh", f) + "\n"
	}
	return ParseSSHConfig(out, "box")
}

func TestOfferedKeyIsTheFirstIdentityFileWithAPublicKey(t *testing.T) {
	home := tempHome(t)
	noAgent(t)
	cfg := keyCfg(home, "id_rsa", "id_ecdsa", "id_ed25519")

	got, err := OfferedKey(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got.Exists || got.Path != filepath.Join(home, ".ssh", "id_ed25519") || got.PublicKey != "" || got.Fingerprint != "" {
		t.Errorf("with no key: %+v", got)
	}

	// id_rsa without its .pub is passed over.
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_rsa"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	made, err := CreateKey(home)
	if err != nil {
		t.Fatal(err)
	}
	got, err = OfferedKey(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got != made {
		t.Errorf("OfferedKey = %+v, want %+v", got, made)
	}
}

func TestOfferedKeyIsTheAgentsFirst(t *testing.T) {
	home := tempHome(t)
	first, second := newEd25519(t), newEd25519(t)
	testAgent(t, first, second)
	if _, err := CreateKey(home); err != nil {
		t.Fatal(err)
	}
	got, err := OfferedKey(context.Background(), keyCfg(home, "id_ed25519"))
	if err != nil {
		t.Fatal(err)
	}
	signer, _ := ssh.NewSignerFromKey(first)
	if !got.Exists || got.Fingerprint != ssh.FingerprintSHA256(signer.PublicKey()) ||
		!strings.HasPrefix(got.PublicKey, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))) {
		t.Errorf("OfferedKey = %+v, want the agent's first key", got)
	}
}

func TestOfferedKeyPassesOverAnEmptyOrAbsentAgent(t *testing.T) {
	home := tempHome(t)
	testAgent(t)
	made, err := CreateKey(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg := keyCfg(home, "id_ed25519")
	if got, err := OfferedKey(context.Background(), cfg); err != nil || got != made {
		t.Errorf("with an empty agent: %+v, %v", got, err)
	}
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(home, "no-such.sock"))
	if got, err := OfferedKey(context.Background(), cfg); err != nil || got != made {
		t.Errorf("with no agent answering: %+v, %v", got, err)
	}
}

func TestNoKeyToInstallSaysWhatIsMissing(t *testing.T) {
	home := tempHome(t)
	noAgent(t)
	cfg := keyCfg(home, "id_ed25519")
	m, ok := report.As(NoKeyToInstall(cfg))
	if !ok || m.Code != report.SSHKeyInstallFailed {
		t.Fatalf("with no key: %v", m)
	}
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	priv := filepath.Join(home, ".ssh", "id_ed25519")
	if err := os.WriteFile(priv, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	m, ok = report.As(NoKeyToInstall(cfg))
	if !ok || m.Code != report.SSHKeyInstallFailed || !strings.Contains(stepsOf(m), "ssh-keygen -y -f "+priv) {
		t.Errorf("a key with no .pub: %+v", m)
	}
}

func TestOfferedKeyLineIsBuiltFromTheKey(t *testing.T) {
	home := tempHome(t)
	noAgent(t)
	made, err := CreateKey(home)
	if err != nil {
		t.Fatal(err)
	}
	pub := made.Path + ".pub"
	if err := os.WriteFile(pub, []byte("# made by hand\n\n"+made.PublicKey+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := OfferedKey(context.Background(), keyCfg(home, "id_ed25519"))
	if err != nil {
		t.Fatal(err)
	}
	if got != made {
		t.Errorf("with a comment line first: %+v, want %+v", got, made)
	}
}

// writeKeyWithPassphrase writes an ed25519 key pair at ~/.ssh/name in home
// whose private key has a passphrase, and returns its fingerprint.
func writeKeyWithPassphrase(t *testing.T, home, name string) string {
	t.Helper()
	k := newEd25519(t)
	block, err := ssh.MarshalPrivateKeyWithPassphrase(k, "locked", []byte("passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(k)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, ".ssh", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".pub", ssh.MarshalAuthorizedKey(signer.PublicKey()), 0o644); err != nil {
		t.Fatal(err)
	}
	return ssh.FingerprintSHA256(signer.PublicKey())
}

// TestOfferedKeyPassesOverAKeyWithAPassphrase: with no agent, the core
// cannot use a key with a passphrase, so the next identity file is offered.
func TestOfferedKeyPassesOverAKeyWithAPassphrase(t *testing.T) {
	home := tempHome(t)
	noAgent(t)
	writeKeyWithPassphrase(t, home, "id_rsa")
	made, err := CreateKey(home)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OfferedKey(context.Background(), keyCfg(home, "id_rsa", "id_ed25519"))
	if err != nil || got != made {
		t.Errorf("OfferedKey = %+v, %v; want %+v", got, err, made)
	}
}

// TestOfferedKeyRefusesWhenEveryKeyHasAPassphrase: a key the core cannot
// use is never offered for installing.
func TestOfferedKeyRefusesWhenEveryKeyHasAPassphrase(t *testing.T) {
	home := tempHome(t)
	noAgent(t)
	writeKeyWithPassphrase(t, home, "id_ed25519")
	got, err := OfferedKey(context.Background(), keyCfg(home, "id_rsa", "id_ed25519"))
	m, ok := report.As(err)
	if !ok || m.Code != report.SetupKeyHasPassphrase {
		t.Fatalf("OfferedKey = %+v, %v; want %s", got, err, report.SetupKeyHasPassphrase)
	}
	if !strings.Contains(m.Why, "agent") || !strings.Contains(stepsOf(m), "ssh-add") || m.Data["path"] != filepath.Join(home, ".ssh", "id_ed25519") {
		t.Errorf("the problem does not say what to do: %+v", m)
	}
}
