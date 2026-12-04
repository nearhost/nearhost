package proxy

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

func TestProfileURLs(t *testing.T) {
	allow := []string{"192.168.77.0/24", "100.64.0.0/10", "fd7a:115c:a1e0::/48"}
	addrs := []netip.Addr{}
	for _, s := range []string{"127.0.0.1", "172.17.0.1", "fe80::1", "fd7a:115c:a1e0::5", "192.168.77.5", "100.101.102.103"} {
		addrs = append(addrs, netip.MustParseAddr(s))
	}
	want := []string{"http://192.168.77.5/profile.mobileconfig", "http://100.101.102.103/profile.mobileconfig", "http://[fd7a:115c:a1e0::5]/profile.mobileconfig"}
	if got := ProfileURLs(addrs, allow, 80); !slices.Equal(got, want) {
		t.Errorf("port 80: %q, want %q", got, want)
	}
	if got := ProfileURLs(addrs, allow, 0); !slices.Equal(got, want) {
		t.Errorf("port 0: %q, want %q", got, want)
	}
	var withPort []string
	for _, w := range []string{"http://192.168.77.5:9080/profile.mobileconfig", "http://100.101.102.103:9080/profile.mobileconfig", "http://[fd7a:115c:a1e0::5]:9080/profile.mobileconfig"} {
		withPort = append(withPort, w)
	}
	if got := ProfileURLs(addrs, allow, 9080); !slices.Equal(got, withPort) {
		t.Errorf("port 9080: %q, want %q", got, withPort)
	}
	if got := ProfileURLs(addrs[:3], allow, 80); got != nil {
		t.Errorf("none in range: %q, want nil", got)
	}
}

func TestRootFingerprint(t *testing.T) {
	storage := t.TempDir()
	der := writeRoot(t, storage)
	got, err := RootFingerprint(storage)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	var parts []string
	for _, b := range sum {
		parts = append(parts, fmt.Sprintf("%02X", b))
	}
	if want := strings.Join(parts, " "); got != want || len(got) != 95 {
		t.Errorf("fingerprint %q (%d), want %q", got, len(got), want)
	}
	if _, err := RootFingerprint(t.TempDir()); err == nil {
		t.Error("a missing root gave no error")
	}
}
