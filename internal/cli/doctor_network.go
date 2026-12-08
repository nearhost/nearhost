package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
)

const (
	networkDocs = "nearhost.dev/docs/other-devices/"
	certTimeout = 3 * time.Second
)

// checkNetwork reports what networked mode needs: the DNS token (acme only),
// the name nearhost.<domain> pointing at this machine, the served certificate
// and, on Windows, the firewall rule. It returns nothing when the config does
// not turn networked mode on. st is the running core's status, or the zero
// Status when no core answered.
func checkNetwork(ctx context.Context, b doctorBackend, cfg *config.Config, st control.Status) []check {
	if cfg == nil || !cfg.NetworkOn() {
		return nil
	}
	n := cfg.Network
	page := "nearhost." + strings.ToLower(n.Domain)
	var checks []check
	if n.CertSource() == "acme" && b.tokenPresent != nil && !b.tokenPresent() {
		checks = append(checks, problem("Network DNS token", levelFail, report.NetworkNoToken,
			"no DNS token, so Nearhost cannot get a certificate for "+page,
			"run `nearhost network token` and paste a Cloudflare token with Zone → DNS → Edit"))
	}
	if c, ok := checkNetworkName(ctx, b, n.Domain, page); ok {
		checks = append(checks, c)
	}
	if info := st.Network; info != nil && info.ProblemKind == string(engine.NetworkNoPage) {
		checks = append(checks, problem("Network page", levelFail, report.NetworkNoPage,
			"Nearhost's page isn't served, so no device can pair and nothing is served to the network",
			"start Nearhost with its page: leave out `--web-port 0`, or pass `--web-port` with a port"))
	} else if c, ok := checkNetworkCert(ctx, b, n, page, st.Network); ok {
		checks = append(checks, c)
	}
	if b.goos == "windows" && b.firewallReady != nil {
		if b.firewallReady() {
			checks = append(checks, check{name: "Network firewall", detail: "open for networked mode"})
		} else {
			checks = append(checks, problem("Network firewall", levelFail, report.NetworkFirewall,
				"Windows Firewall blocks other devices from reaching Nearhost",
				"run `nearhost network firewall` in a terminal"))
		}
	}
	return checks
}

// checkNetworkName checks that nearhost.<domain> resolves to this machine.
func checkNetworkName(ctx context.Context, b doctorBackend, domain, page string) (check, bool) {
	if b.env.lookup == nil || b.selfAddrs == nil {
		return check{}, false
	}
	const name = "Network name"
	fix := "point `*." + domain + "` at this machine's LAN address in your DNS (public DNS, Pi-hole, Tailscale split DNS or your router). See " + networkDocs
	addrs, err := b.env.lookup(ctx, page)
	if err != nil || len(addrs) == 0 {
		detail := page + " does not resolve"
		if err != nil {
			detail += ": " + printable(err.Error())
		}
		return problem(name, levelWarn, report.NetworkDNS, detail, fix), true
	}
	self := b.selfAddrs()
	for _, a := range addrs {
		if slices.Contains(self, a.Unmap()) {
			return check{name: name, detail: page + " resolves to " + a.Unmap().String()}, true
		}
	}
	var got []string
	for _, a := range addrs {
		got = append(got, a.Unmap().String())
	}
	return problem(name, levelWarn, report.NetworkDNS,
		page+" resolves to "+strings.Join(got, ", ")+", which is not an address of this machine", fix), true
}

// checkNetworkCert reads the certificate the core serves for the page, over a
// handshake to loopback, and says where it came from.
func checkNetworkCert(ctx context.Context, b doctorBackend, n *config.Network, page string, info *control.NetworkInfo) (check, bool) {
	const name = "Network certificate"
	mode := n.CertSource()
	if info != nil && certProblem(info) {
		return problem(name, levelFail, report.NetworkCert, printable(info.Problem), certFix(mode)), true
	}
	// A DNS token problem may sit behind another, such as the firewall's:
	// the core then says it fell back to the local CA only here.
	if info != nil && mode == "acme" && info.Certificates == "ca" {
		return problem(name, levelFail, report.NetworkCert,
			"Nearhost uses the local CA, as it has no DNS token it can use", certFix(mode)), true
	}
	port := 0
	if info != nil {
		port = urlPort(info.URL)
	}
	if info == nil || port == 0 || b.servedCert == nil {
		return problem(name, levelInfo, report.DoctorNotChecked, "not checked: needs a running core that serves the page", ""), true
	}
	leaf, err := b.servedCert(ctx, net.JoinHostPort("127.0.0.1", fmt.Sprint(port)), page)
	local := err == nil && isLocalCA(leaf)
	switch {
	case mode == "ca" && err != nil:
		return problem(name, levelFail, report.NetworkCert, "could not read the certificate: "+printable(err.Error()), certFix(mode)), true
	case mode == "ca":
		from := strings.TrimSuffix(info.URL, "/") + "/profile.mobileconfig"
		// A core that reports no HTTP port is older and has no profile route
		// there, so the page's own address stays.
		addrs := b.profileAddrs
		if addrs == nil {
			addrs = b.selfAddrs
		}
		if addrs != nil && info.HTTPPort != 0 {
			if urls := proxy.ProfileURLs(addrs(), n.AllowRanges(), info.HTTPPort); len(urls) > 0 {
				from = urls[0]
			}
		}
		return check{name: name, detail: "local CA (install the profile on each device from " + from + ")"}, true
	case err != nil:
		return problem(name, levelFail, report.NetworkCert, "could not read the certificate: "+printable(err.Error()), certFix(mode)), true
	case local:
		return problem(name, levelFail, report.NetworkCert,
			"the page is served with the local CA's certificate, not one from Let's Encrypt", certFix(mode)), true
	}
	issuer := "Let's Encrypt"
	if !slices.Contains(leaf.Issuer.Organization, "Let's Encrypt") {
		issuer = printable(issuerName(leaf))
	}
	return check{name: name, detail: issuer + ", expires " + leaf.NotAfter.Format("2006-01-02")}, true
}

// certProblem reports whether info's problem is one the certificate row
// reports: no DNS token, one that looks wrong, or a change the proxy
// couldn't load. Waiting for the firewall rule is the firewall row's, and a
// page that isn't served has a row of its own. A core that gives no kind
// is older, and its problem is reported here as before.
func certProblem(info *control.NetworkInfo) bool {
	if info.Problem == "" {
		return false
	}
	switch engine.NetworkProblem(info.ProblemKind) {
	case engine.NetworkNoToken, engine.NetworkBadToken, engine.NetworkApplyFailed, "":
		return true
	}
	return false
}

func certFix(mode string) string {
	if mode == "acme" {
		return "check the DNS token with `nearhost network token`, then read the core's log for the certificate error"
	}
	return "read the core's log for the certificate error"
}

func issuerName(c *x509.Certificate) string {
	if c.Issuer.CommonName != "" {
		return c.Issuer.CommonName
	}
	return strings.Join(c.Issuer.Organization, ", ")
}

func isLocalCA(c *x509.Certificate) bool {
	return strings.HasPrefix(c.Issuer.CommonName, proxy.CAName) || slices.ContainsFunc(c.Issuer.Organization, func(o string) bool {
		return strings.HasPrefix(o, proxy.CAName)
	})
}

// urlPort is the port of an https URL, 443 when it has none, 0 when u is not
// a URL.
func urlPort(u string) int {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return 0
	}
	if s := p.Port(); s != "" {
		port, err := strconv.Atoi(s)
		if err != nil || port < 1 || port > 65535 {
			return 0
		}
		return port
	}
	return 443
}

// servedCert is the production backend's read of the leaf at addr for sni.
// The chain is not verified: only the certificate's issuer and expiry are
// read, not trusted.
func servedCert(ctx context.Context, addr, sni string) (*x509.Certificate, error) {
	ctx, cancel := context.WithTimeout(ctx, certTimeout)
	defer cancel()
	d := tls.Dialer{Config: &tls.Config{ServerName: sni, InsecureSkipVerify: true}}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, errors.New("no certificate served")
	}
	return certs[0], nil
}

// selfAddrs are the addresses of this machine's interfaces.
func selfAddrs() []netip.Addr {
	addrs, _ := net.InterfaceAddrs()
	var out []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			out = append(out, p.Addr().Unmap())
		}
	}
	return out
}

// profileAddrs are the addresses a device could fetch the profile from, the
// machine's main network address first. See orderProfileAddrs.
func profileAddrs() []netip.Addr {
	ifaces, _ := net.Interfaces()
	var cands []ifaceAddrs
	for _, ifc := range ifaces {
		addrs, _ := ifc.Addrs()
		c := ifaceAddrs{name: ifc.Name, up: ifc.Flags&net.FlagUp != 0}
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				c.addrs = append(c.addrs, p.Addr().Unmap())
			}
		}
		cands = append(cands, c)
	}
	var primary []netip.Addr
	for _, target := range []string{"192.0.2.1:9", "[2001:db8::1]:9"} {
		// A UDP dial sends nothing; it only picks the route's source address.
		if conn, err := net.Dial("udp", target); err == nil {
			if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
				if a, ok := netip.AddrFromSlice(ua.IP); ok {
					primary = append(primary, a.Unmap())
				}
			}
			conn.Close()
		}
	}
	return orderProfileAddrs(runtime.GOOS, cands, primary)
}

// ifaceAddrs is an interface's name, whether it is up and its addresses.
type ifaceAddrs struct {
	name  string
	up    bool
	addrs []netip.Addr
}

// bridgePrefixes start the names of virtual interfaces that only containers
// and virtual machines on this machine can reach.
var bridgePrefixes = []string{"docker", "br-", "veth", "virbr", "vmnet", "vboxnet", "vethernet",
	"podman", "cni", "flannel", "lxcbr", "lxdbr"}

// darwinBridgePrefix starts the names of the bridges macOS makes for Internet
// Sharing and virtual machines, such as bridge100. It is skipped on macOS
// only: elsewhere a bridge named bridge0 can be the real network, which a
// machine bridges its ethernet into.
const darwinBridgePrefix = "bridge"

// orderProfileAddrs flattens the addresses of the interfaces that are up and
// are not virtual bridges on goos. A virtual one that holds a primary address
// (the default route's source) is kept. The primary addresses come first when
// they are among them, and each address is listed once.
func orderProfileAddrs(goos string, ifaces []ifaceAddrs, primary []netip.Addr) []netip.Addr {
	var out []netip.Addr
	for _, ifc := range ifaces {
		if !ifc.up {
			continue
		}
		name := strings.ToLower(ifc.name)
		virtual := slices.ContainsFunc(bridgePrefixes, func(p string) bool { return strings.HasPrefix(name, p) }) ||
			goos == "darwin" && strings.HasPrefix(name, darwinBridgePrefix)
		// The default route's own interface stays, whatever it is called: a
		// Mac on a Thunderbolt Bridge reaches the network through bridge0.
		if virtual && !slices.ContainsFunc(ifc.addrs, func(a netip.Addr) bool { return slices.Contains(primary, a) }) {
			continue
		}
		for _, a := range ifc.addrs {
			if !slices.Contains(out, a) { // one address on two interfaces is listed once
				out = append(out, a)
			}
		}
	}
	var first []netip.Addr
	for _, p := range primary {
		if i := slices.Index(out, p); i >= 0 && !slices.Contains(first, p) {
			first = append(first, p)
			out = slices.Delete(out, i, i+1)
		}
	}
	return append(first, out...)
}

// dnsTokenPresent reports whether a DNS token is set, in the token file or
// NEARHOST_DNS_TOKEN.
func dnsTokenPresent() bool {
	if os.Getenv("NEARHOST_DNS_TOKEN") != "" {
		return true
	}
	path, err := config.DNSTokenPath()
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && strings.TrimSpace(string(data)) != ""
}
