package cli

import (
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
)

func netCfg(certs string) *config.Config {
	return &config.Config{Network: &config.Network{Domain: "lab.example.dev", Certificates: certs}}
}

func netBackend(resolved ...string) doctorBackend {
	var addrs []netip.Addr
	for _, r := range resolved {
		addrs = append(addrs, netip.MustParseAddr(r))
	}
	b := doctorBackend{
		goos:          "linux",
		selfAddrs:     func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.168.77.5")} },
		tokenPresent:  func() bool { return true },
		firewallReady: func() bool { return true },
	}
	b.env.lookup = func(context.Context, string) ([]netip.Addr, error) { return addrs, nil }
	return b
}

func byName(cs []check) map[string]check {
	m := map[string]check{}
	for _, c := range cs {
		m[c.name] = c
	}
	return m
}

func leaf(issuerCN string) func(context.Context, string, string) (*x509.Certificate, error) {
	return func(context.Context, string, string) (*x509.Certificate, error) {
		return &x509.Certificate{Issuer: pkix.Name{CommonName: issuerCN}, NotAfter: time.Date(2027, 2, 23, 0, 0, 0, 0, time.UTC)}, nil
	}
}

func TestNetworkOffHasNoRows(t *testing.T) {
	if cs := checkNetwork(context.Background(), netBackend(), &config.Config{}, control.Status{}); len(cs) != 0 {
		t.Errorf("rows %v", cs)
	}
}

func TestNetworkNoToken(t *testing.T) {
	b := netBackend("192.168.77.5")
	b.tokenPresent = func() bool { return false }
	c := byName(checkNetwork(context.Background(), b, netCfg("acme"), control.Status{}))["Network DNS token"]
	if c.level != levelFail || c.code != report.NetworkNoToken || !strings.Contains(c.fix, "nearhost network token") {
		t.Errorf("%+v", c)
	}
	// ca mode needs no token.
	if _, has := byName(checkNetwork(context.Background(), b, netCfg("ca"), control.Status{}))["Network DNS token"]; has {
		t.Error("ca mode has a token row")
	}
}

func TestNetworkName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resolved []string
		ok       bool
		detail   string
	}{
		{"self", []string{"192.168.77.5"}, true, "192.168.77.5"},
		{"elsewhere", []string{"203.0.113.9"}, false, "203.0.113.9"},
		{"nothing", nil, false, "does not resolve"},
	} {
		c := byName(checkNetwork(context.Background(), netBackend(tc.resolved...), netCfg("ca"), control.Status{}))["Network name"]
		if tc.ok != (c.level == levelOK) || !strings.Contains(c.detail, tc.detail) {
			t.Errorf("%s: %+v", tc.name, c)
		}
		if !tc.ok && (c.level != levelWarn || c.code != report.NetworkDNS || !strings.Contains(c.fix, networkDocs)) {
			t.Errorf("%s: %+v", tc.name, c)
		}
	}
	b := netBackend()
	b.env.lookup = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("timeout") }
	if c := byName(checkNetwork(context.Background(), b, netCfg("ca"), control.Status{}))["Network name"]; c.code != report.NetworkDNS {
		t.Errorf("%+v", c)
	}
}

// netBackendOutOfRange is b on a machine with no address in the allow ranges.
func netBackendOutOfRange(b doctorBackend) doctorBackend {
	b.selfAddrs = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("8.8.8.8")} }
	return b
}

func TestNetworkCertificate(t *testing.T) {
	ni := func(certs, problem string) control.Status {
		return control.Status{Network: &control.NetworkInfo{On: true, URL: "https://nearhost.lab.example.dev:8443", Certificates: certs, Problem: problem, HTTPPort: 8080}}
	}
	run := func(cfg *config.Config, st control.Status, b doctorBackend) check {
		return byName(checkNetwork(context.Background(), b, cfg, st))["Network certificate"]
	}
	b := netBackend("192.168.77.5")
	b.servedCert = leaf("R11")
	if c := run(netCfg("acme"), ni("acme", ""), b); c.level != levelOK || !strings.Contains(c.detail, "expires 2027-02-23") {
		t.Errorf("acme: %+v", c)
	}
	b.servedCert = leaf("Some Other CA")
	if c := run(netCfg("acme"), ni("acme", ""), b); c.level != levelOK || !strings.Contains(c.detail, "Some Other CA") || !strings.Contains(c.detail, "expires 2027-02-23") {
		t.Errorf("other issuer: %+v", c)
	}
	b.servedCert = leaf(proxy.CAName + " - ECC Intermediate")
	if c := run(netCfg("acme"), ni("acme", ""), b); c.level != levelFail || c.code != report.NetworkCert {
		t.Errorf("acme with local CA: %+v", c)
	}
	if c := run(netCfg("ca"), ni("ca", ""), b); c.level != levelOK || !strings.Contains(c.detail, "profile.mobileconfig") || !strings.Contains(c.detail, ":8080/profile.mobileconfig") {
		t.Errorf("ca: %+v", c)
	}
	if c := run(netCfg("ca"), ni("ca", ""), b); c.detail != "local CA (install the profile on each device from http://192.168.77.5:8080/profile.mobileconfig)" {
		t.Errorf("ca with its own http port: %q", c.detail)
	}
	older := ni("ca", "")
	older.Network.HTTPPort = 0
	if c := run(netCfg("ca"), older, b); !strings.Contains(c.detail, "https://nearhost.lab.example.dev:8443/profile.mobileconfig") {
		t.Errorf("ca on a core that reports no http port: %q", c.detail)
	}
	if c := run(netCfg("ca"), ni("ca", ""), netBackendOutOfRange(b)); !strings.Contains(c.detail, "https://nearhost.lab.example.dev:8443/profile.mobileconfig") {
		t.Errorf("ca, no address in range: %q", c.detail)
	}
	if c := run(netCfg("acme"), ni("acme", "ACME failed: bad token"), b); c.level != levelFail || !strings.Contains(c.detail, "bad token") {
		t.Errorf("problem: %+v", c)
	}
	b.servedCert = func(context.Context, string, string) (*x509.Certificate, error) { return nil, errors.New("refused") }
	if c := run(netCfg("acme"), ni("acme", ""), b); c.level != levelFail || c.code != report.NetworkCert {
		t.Errorf("handshake fails: %+v", c)
	}
	// No core: an info line, not a failure.
	if c := run(netCfg("acme"), control.Status{}, b); c.level != levelInfo || !strings.Contains(c.detail, "running core") {
		t.Errorf("no core: %+v", c)
	}
}

func TestNetworkFirewallOnWindowsOnly(t *testing.T) {
	b := netBackend("192.168.77.5")
	b.firewallReady = func() bool { return false }
	if _, has := byName(checkNetwork(context.Background(), b, netCfg("ca"), control.Status{}))["Network firewall"]; has {
		t.Error("firewall row off Windows")
	}
	b.goos = "windows"
	c := byName(checkNetwork(context.Background(), b, netCfg("ca"), control.Status{}))["Network firewall"]
	if c.level != levelFail || c.code != report.NetworkFirewall || !strings.Contains(c.fix, "nearhost network firewall") {
		t.Errorf("%+v", c)
	}
	b.firewallReady = func() bool { return true }
	if c := byName(checkNetwork(context.Background(), b, netCfg("ca"), control.Status{}))["Network firewall"]; c.level != levelOK {
		t.Errorf("%+v", c)
	}
}

// Only certificate problems make the certificate row fail: a page that
// isn't served gets its own row and fix, and waiting for the firewall rule
// is the firewall row's.
func TestNetworkProblemsGoToTheirOwnRows(t *testing.T) {
	st := func(url string, kind engine.NetworkProblem, problem string) control.Status {
		return control.Status{Network: &control.NetworkInfo{On: true, URL: url, Certificates: "acme", Problem: problem, ProblemKind: string(kind)}}
	}
	const url = "https://nearhost.lab.example.dev:8443"
	b := netBackend("192.168.77.5")
	b.servedCert = leaf("R11")
	run := func(s control.Status) map[string]check {
		return byName(checkNetwork(context.Background(), b, netCfg("acme"), s))
	}

	rows := run(st(url, engine.NetworkNoFirewall, "waiting for the firewall rule"))
	if c := rows["Network certificate"]; c.level != levelOK {
		t.Errorf("firewall: certificate row %+v, want the certificate checked", c)
	}

	// A token problem behind the firewall's still fails the certificate
	// row: the core fell back to the local CA.
	ca := st(url, engine.NetworkNoFirewall, "waiting for the firewall rule")
	ca.Network.Certificates = "ca"
	if c := run(ca)["Network certificate"]; c.level != levelFail || c.code != report.NetworkCert || !strings.Contains(c.detail, "local CA") {
		t.Errorf("firewall, on the local CA: certificate row %+v, want a failure", c)
	}

	rows = run(st("", engine.NetworkNoPage, "the page isn't served"))
	if c := rows["Network certificate"]; c.code == report.NetworkCert {
		t.Errorf("no page: certificate row %+v, want no certificate failure", c)
	}
	if c := rows["Network page"]; c.level != levelFail || c.code != report.NetworkNoPage || !strings.Contains(c.fix, "--web-port") {
		t.Errorf("no page: page row %+v", c)
	}

	for _, c := range []struct {
		kind    engine.NetworkProblem
		problem string
	}{
		{engine.NetworkNoToken, "no DNS token"},
		{engine.NetworkBadToken, "DNS token looks wrong"},
		{engine.NetworkApplyFailed, "networked mode couldn't start: boom"},
	} {
		rows := run(st(url, c.kind, c.problem))
		if row := rows["Network certificate"]; row.level != levelFail || row.code != report.NetworkCert || !strings.Contains(row.detail, c.problem) {
			t.Errorf("%s: certificate row %+v", c.kind, row)
		}
		if _, has := rows["Network page"]; has {
			t.Errorf("%s: a page row", c.kind)
		}
	}
}

// urlPort is 443 for an https URL with no port, and 0 for a port out of
// range or a string that isn't a URL.
func TestURLPort(t *testing.T) {
	for u, want := range map[string]int{
		"https://nearhost.lab.example.dev":       443,
		"https://nearhost.lab.example.dev:6327":  6327,
		"https://nearhost.lab.example.dev:70000": 0,
		"https://nearhost.lab.example.dev:0":     0,
		"https://nearhost.lab.example.dev:12ab":  0,
		"nearhost.lab.example.dev":               0,
	} {
		if got := urlPort(u); got != want {
			t.Errorf("urlPort(%q) = %d, want %d", u, got, want)
		}
	}
}

func TestOrderProfileAddrs(t *testing.T) {
	a := netip.MustParseAddr
	ifaces := []ifaceAddrs{
		{name: "docker0", up: true, addrs: []netip.Addr{a("172.17.0.1")}},
		{name: "virbr0", up: true, addrs: []netip.Addr{a("192.168.122.1")}},
		{name: "vEthernet (WSL)", up: true, addrs: []netip.Addr{a("172.30.0.1")}},
		{name: "br-1234", up: true, addrs: []netip.Addr{a("172.18.0.1")}},
		{name: "podman1", up: true, addrs: []netip.Addr{a("10.88.0.1")}},
		{name: "cni0", up: true, addrs: []netip.Addr{a("10.244.0.1")}},
		{name: "flannel.1", up: true, addrs: []netip.Addr{a("10.244.1.0")}},
		{name: "lxcbr0", up: true, addrs: []netip.Addr{a("10.0.3.1")}},
		{name: "lxdbr0", up: true, addrs: []netip.Addr{a("10.60.0.1")}},
		{name: "bridge100", up: true, addrs: []netip.Addr{a("192.168.64.1")}},
		{name: "wlan0", up: false, addrs: []netip.Addr{a("10.9.9.9")}},
		{name: "tailscale0", up: true, addrs: []netip.Addr{a("100.101.102.103")}},
		{name: "eth0", up: true, addrs: []netip.Addr{a("192.168.77.5")}},
	}
	// macOS skips its bridges; elsewhere bridge100 may be the real network.
	if got := orderProfileAddrs("linux", ifaces, nil); !slices.Contains(got, a("192.168.64.1")) {
		t.Errorf("on linux a bridge named bridge100 was skipped: %v", got)
	}
	got := orderProfileAddrs("darwin", ifaces, []netip.Addr{a("192.168.77.5"), a("10.1.1.1")})
	want := []netip.Addr{a("192.168.77.5"), a("100.101.102.103")}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	if got := orderProfileAddrs("darwin", ifaces, nil); !slices.Equal(got, []netip.Addr{a("100.101.102.103"), a("192.168.77.5")}) {
		t.Errorf("no primary: %v", got)
	}
}

// An address on two interfaces is listed once, whether or not it is primary.
func TestOrderProfileAddrsListsAnAddressOnce(t *testing.T) {
	a := netip.MustParseAddr
	ifaces := []ifaceAddrs{
		{name: "en0", up: true, addrs: []netip.Addr{a("192.168.77.5"), a("100.64.0.2")}},
		{name: "en1", up: true, addrs: []netip.Addr{a("192.168.77.5"), a("10.0.0.7")}},
		{name: "utun4", up: true, addrs: []netip.Addr{a("100.64.0.2")}},
	}
	want := []netip.Addr{a("192.168.77.5"), a("100.64.0.2"), a("10.0.0.7")}
	if got := orderProfileAddrs("darwin", ifaces, nil); !slices.Equal(got, want) {
		t.Errorf("no primary: got %v, want %v", got, want)
	}
	want = []netip.Addr{a("192.168.77.5"), a("100.64.0.2"), a("10.0.0.7")}
	if got := orderProfileAddrs("darwin", ifaces, []netip.Addr{a("192.168.77.5"), a("192.168.77.5")}); !slices.Equal(got, want) {
		t.Errorf("primary: got %v, want %v", got, want)
	}
}

// The interface that holds the default route's address stays, though its name
// is a bridge's: a Mac on a Thunderbolt Bridge.
func TestOrderProfileAddrsKeepsTheInterfaceOfThePrimaryAddress(t *testing.T) {
	a := netip.MustParseAddr
	ifaces := []ifaceAddrs{
		{name: "bridge0", up: true, addrs: []netip.Addr{a("192.168.1.9")}},
		{name: "bridge100", up: true, addrs: []netip.Addr{a("192.168.64.1")}},
	}
	want := []netip.Addr{a("192.168.1.9")}
	if got := orderProfileAddrs("darwin", ifaces, []netip.Addr{a("192.168.1.9")}); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
