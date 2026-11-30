package cli

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/testutil"
)

// hostKeyCore is a core whose fake `ssh -G` sends every host to the server
// on port of 127.0.0.1, with known_hosts in a directory of the test's own,
// whose path it returns.
func hostKeyCore(t *testing.T, port int, extra string) (*coreOps, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	kh := filepath.Join(home, ".ssh", "known_hosts")
	o, _ := serversCore(t, "hostname 127.0.0.1\nport "+strconv.Itoa(port)+"\nuser dev\n"+
		"userknownhostsfile "+kh+"\nglobalknownhostsfile "+filepath.Join(t.TempDir(), "none")+"\n"+extra)
	return o, kh
}

func TestCoreHostKeyThenTrust(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	o, kh := hostKeyCore(t, srv.Port, "")
	want := ssh.FingerprintSHA256(srv.Keys[0].PublicKey())

	got, err := o.HostKey(context.Background(), "box")
	if err != nil {
		t.Fatal(err)
	}
	if got.Host != "127.0.0.1" || got.Port != srv.Port || got.Fingerprint != want || got.KeyType != "ssh-ed25519" ||
		got.Known != "no" || !got.Direct {
		t.Errorf("HostKey = %+v", got)
	}
	if _, err := os.Stat(kh); !os.IsNotExist(err) {
		t.Errorf("host-key wrote known_hosts: %v", err)
	}

	if err := o.TrustHostKey(context.Background(), "box", want); err != nil {
		t.Fatal(err)
	}
	check, err := knownhosts.New(kh)
	if err != nil {
		t.Fatal(err)
	}
	if err := check("127.0.0.1:"+strconv.Itoa(srv.Port), &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: srv.Port}, srv.Keys[0].PublicKey()); err != nil {
		t.Errorf("the trusted line is not one knownhosts accepts: %v", err)
	}
	if got, err := o.HostKey(context.Background(), "box"); err != nil || got.Known != "yes" {
		t.Errorf("after trust: %+v, %v", got, err)
	}
}

func TestCoreTrustRefusesAKeyThatMoved(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	o, kh := hostKeyCore(t, srv.Port, "")
	seen := ssh.FingerprintSHA256(testutil.StartHostKeyServer(t, false).Keys[0].PublicKey())
	if err := o.TrustHostKey(context.Background(), "box", seen); codeIs(err) != report.SetupFingerprintMoved {
		t.Errorf("TrustHostKey = %v", err)
	}
	if _, err := os.Stat(kh); !os.IsNotExist(err) {
		t.Errorf("known_hosts written: %v", err)
	}
}

func TestCoreHostKeyChanged(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	o, kh := hostKeyCore(t, srv.Port, "")
	old := testutil.StartHostKeyServer(t, false).Keys[0].PublicKey()
	before := []byte(knownhosts.Line([]string{"[127.0.0.1]:" + strconv.Itoa(srv.Port)}, old) + "\n")
	if err := os.MkdirAll(filepath.Dir(kh), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kh, before, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := o.HostKey(context.Background(), "box")
	if err != nil || got.Known != "changed" {
		t.Errorf("HostKey = %+v, %v", got, err)
	}
	err = o.TrustHostKey(context.Background(), "box", ssh.FingerprintSHA256(srv.Keys[0].PublicKey()))
	if codeIs(err) != report.SSHHostKeyChanged {
		t.Errorf("TrustHostKey = %v", err)
	}
	if after, _ := os.ReadFile(kh); !bytes.Equal(after, before) {
		t.Errorf("known_hosts changed:\n%s", after)
	}
}

func TestCoreTrustHashesWhenSSHHashes(t *testing.T) {
	srv := testutil.StartHostKeyServer(t, false)
	o, kh := hostKeyCore(t, srv.Port, "hashknownhosts yes\n")
	if err := o.TrustHostKey(context.Background(), "box", ssh.FingerprintSHA256(srv.Keys[0].PublicKey())); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(kh)
	if !strings.HasPrefix(string(b), "|1|") || strings.Count(string(b), "\n") != 1 {
		t.Errorf("known_hosts = %q", b)
	}
}

func TestCoreHostKeyPastAJump(t *testing.T) {
	for _, extra := range []string{"proxyjump bastion\n", "proxycommand nc %h %p\n"} {
		o, kh := hostKeyCore(t, 22, extra)
		got, err := o.HostKey(context.Background(), "box")
		if err != nil || got.Direct || got.Fingerprint != "" || got.KeyType != "" || got.Known != "no" ||
			got.Host != "127.0.0.1" || got.Port != 22 {
			t.Errorf("%s: HostKey = %+v, %v", extra, got, err)
		}
		if err := o.TrustHostKey(context.Background(), "box", "SHA256:x"); codeIs(err) != report.SetupNeedsDirect {
			t.Errorf("%s: TrustHostKey = %v", extra, err)
		}
		if _, err := os.Stat(kh); !os.IsNotExist(err) {
			t.Errorf("known_hosts written: %v", err)
		}
	}
}

func TestCoreHostKeyOfASilentServer(t *testing.T) {
	was := setup.HostKeyTimeout
	setup.HostKeyTimeout = 300 * time.Millisecond
	t.Cleanup(func() { setup.HostKeyTimeout = was })
	o, _ := hostKeyCore(t, testutil.SilentListener(t), "")
	if _, err := o.HostKey(context.Background(), "box"); codeIs(err) != report.SSHUnreachable {
		t.Errorf("HostKey = %v", err)
	}
	setup.HostKeyTimeout = was
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if _, err := o.HostKey(ctx, "box"); !errors.Is(err, context.Canceled) {
		t.Errorf("HostKey after cancel = %v", err)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("took %v", took)
	}
}

func TestCoreHostKeyRefusesAnOption(t *testing.T) {
	o, _ := hostKeyCore(t, 22, "")
	if _, err := o.HostKey(context.Background(), "-oProxyCommand=x"); codeIs(err) != report.SetupInvalid {
		t.Errorf("HostKey = %v", err)
	}
	if err := o.TrustHostKey(context.Background(), "-oProxyCommand=x", "SHA256:x"); codeIs(err) != report.SetupInvalid {
		t.Errorf("TrustHostKey = %v", err)
	}
}
