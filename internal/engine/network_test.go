package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

const testDomain = "lab.example.dev"

// testToken is a DNS token of a plausible shape.
const testToken = "cf_TOKEN-0123456789abcdefghij"

// networkSection is a network: section on testDomain with certificates
// from source.
func networkSection(source string) *config.Network {
	n := &config.Network{Domain: testDomain, Certificates: source}
	if source == "acme" {
		n.ACME = &config.NetworkACME{DNS: "cloudflare"}
	}
	return n
}

// proxyOps records what the engine tells the proxy: each SetNetwork, as
// "network <domain>" or "network nil", and each apply of the sites.
type proxyOps struct {
	mu   sync.Mutex
	ops  []string
	last *proxy.NetworkOptions
}

func (r *proxyOps) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.ops)
}

func (r *proxyOps) network() *proxy.NetworkOptions {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// watchProxy records the engine's SetNetwork and applies in ops; through
// passes them on to the real proxy as well.
func watchProxy(h *harness, through bool) *proxyOps {
	r := &proxyOps{}
	set, apply := h.eng.setNetwork, h.eng.applySites
	h.eng.mu.Lock()
	h.eng.setNetwork = func(n *proxy.NetworkOptions) {
		r.mu.Lock()
		if n == nil {
			r.ops = append(r.ops, "network nil")
		} else {
			r.ops = append(r.ops, "network "+n.Domain)
		}
		r.last = n
		r.mu.Unlock()
		set(n)
	}
	h.eng.mu.Unlock()
	h.eng.applySites = func(sites []proxy.Site) error {
		r.mu.Lock()
		r.ops = append(r.ops, "apply")
		r.mu.Unlock()
		if through {
			return apply(sites)
		}
		return nil
	}
	refresh := h.eng.refreshSites
	h.eng.refreshSites = func(sites []proxy.Site) error {
		r.mu.Lock()
		r.ops = append(r.ops, "refresh")
		r.mu.Unlock()
		if through {
			return refresh(sites)
		}
		return nil
	}
	return r
}

// With the network on, a name under the network domain never reaches the
// hosts file: the network's DNS resolves it. With the network off it does.
func TestEnsureHostsSkipsNetworkDomain(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprintf("network %v", on), func(t *testing.T) {
			p := localProjectRoutes("app", config.Route{Port: upstream(t, "app"), Role: config.RoleWeb, Label: "web", Hosts: []string{"api." + testDomain}})
			p.Alias = "app." + testDomain
			cfg := &config.Config{Projects: []config.Project{p}}
			if on {
				cfg.Network = networkSection("ca")
			}
			h := newHarness(t, cfg)
			mustStart(t, h, "app")
			calls := h.ensureCalls()
			if len(calls) == 0 {
				t.Fatal("EnsureHosts was not called")
			}
			last := calls[len(calls)-1]
			for _, name := range []string{"app." + testDomain, "api." + testDomain} {
				if got := slices.Contains(last, name); got == on {
					t.Errorf("EnsureHosts got %v; has %s = %v, want %v", last, name, got, !on)
				}
			}
		})
	}
}

// siteHosts are the hosts of the project's sites, in order.
func siteHosts(h *harness, project string) [][]string {
	var out [][]string
	for _, s := range h.eng.Sites() {
		if s.Project == project {
			out = append(out, s.Hosts)
		}
	}
	return out
}

// On a networked core a project is served under the network domain too, at
// a name made from its own, unless it already has a host there. The name
// is not written to the config.
func TestNetworkGeneratesAlias(t *testing.T) {
	app := localProject("My App", upstream(t, "app"))
	app.Alias = "my-app.test"
	x := localProject("x", upstream(t, "x"))
	x.Alias = "x." + testDomain
	h := newHarness(t, &config.Config{Projects: []config.Project{app, x}, Network: networkSection("ca")})
	mustStart(t, h, "My App")
	mustStart(t, h, "x")
	if got, want := siteHosts(h, "My App"), [][]string{{"my-app.test", "my-app." + testDomain}}; !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("My App hosts = %v, want %v", got, want)
	}
	if got, want := siteHosts(h, "x"), [][]string{{"x." + testDomain}}; !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("x hosts = %v, want %v", got, want)
	}
	for _, p := range h.eng.Config().Projects {
		for _, host := range p.AllHosts() {
			if host == "my-app."+testDomain {
				t.Errorf("the generated alias was written to the config: %+v", p)
			}
		}
	}
}

// A generated name another project already serves is left out, so two
// projects never claim one host.
func TestNetworkGeneratedAliasNeverClashes(t *testing.T) {
	a := localProject("a", upstream(t, "a"))
	b := localProject("b", upstream(t, "b"))
	b.Alias = "a." + testDomain
	h := newHarness(t, &config.Config{Projects: []config.Project{a, b}, Network: networkSection("ca")})
	mustStart(t, h, "a")
	mustStart(t, h, "b")
	if got, want := siteHosts(h, "a"), [][]string{{"a.test"}}; !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("a hosts = %v, want %v", got, want)
	}
}

// webRoute is a web route on port with hosts.
func webRoute(port int, hosts ...string) config.Route {
	return config.Route{Port: port, Role: config.RoleWeb, Hosts: hosts}
}

// On a networked core every web route of a project with no host under the
// network domain gets a name there: the primary its project's label, each
// other route one made from its first host. None is written to the config.
func TestNetworkGeneratesNameForEveryRoute(t *testing.T) {
	p := localProjectRoutes("storefront",
		webRoute(upstream(t, "web"), "storefront.test"),
		webRoute(upstream(t, "mail"), "mail.storefront.test"),
		webRoute(upstream(t, "vite"), "vite.storefront.test"),
	)
	h := newHarness(t, &config.Config{Projects: []config.Project{p}, Network: networkSection("ca")})
	mustStart(t, h, "storefront")
	want := [][]string{
		{"storefront.test", "storefront." + testDomain},
		{"mail.storefront.test", "mail-storefront." + testDomain},
		{"vite.storefront.test", "vite-storefront." + testDomain},
	}
	if got := siteHosts(h, "storefront"); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("hosts = %v, want %v", got, want)
	}
	for _, p := range h.eng.Config().Projects {
		for _, host := range p.AllHosts() {
			if strings.HasSuffix(host, "."+testDomain) {
				t.Errorf("a generated name was written to the config: %+v", p)
			}
		}
	}
}

// A generated name that clashes, with a published host or with a name
// generated before it, is left out for that route only.
func TestNetworkRouteNameClashLeavesOnlyThatRoute(t *testing.T) {
	shop := localProjectRoutes("shop",
		webRoute(upstream(t, "web"), "shop.test"),
		webRoute(upstream(t, "mail"), "mail.shop.test"),
		webRoute(upstream(t, "vite"), "vite.shop.test"),
		// Makes vite-shop again: the first takes it.
		webRoute(upstream(t, "vite2"), "vite-shop.test"),
	)
	other := localProject("other", upstream(t, "other"))
	other.Alias = "other.test"
	other.Routes[0].Hosts = []string{"mail-shop." + testDomain}
	h := newHarness(t, &config.Config{Projects: []config.Project{other, shop}, Network: networkSection("ca")})
	mustStart(t, h, "other")
	mustStart(t, h, "shop")
	want := [][]string{
		{"shop.test", "shop." + testDomain},
		{"mail.shop.test"},
		{"vite.shop.test", "vite-shop." + testDomain},
		{"vite-shop.test"},
	}
	if got := siteHosts(h, "shop"); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("hosts = %v, want %v", got, want)
	}
}

// A project's own network name is never given to another project's route,
// whatever the config's order and whichever of the two is running, so it
// does not move as projects start and stop.
func TestNetworkRouteNameNeverTakesAProjectsOwn(t *testing.T) {
	for _, storefrontFirst := range []bool{true, false} {
		for _, running := range []string{"both", "storefront", "mail-storefront"} {
			t.Run(fmt.Sprintf("storefront first %v, %s running", storefrontFirst, running), func(t *testing.T) {
				store := localProjectRoutes("storefront",
					webRoute(upstream(t, "web"), "storefront.test"),
					webRoute(upstream(t, "mail"), "mail.storefront.test"),
				)
				mail := localProject("mail-storefront", upstream(t, "mailapp"))
				projects := []config.Project{store, mail}
				if !storefrontFirst {
					projects = []config.Project{mail, store}
				}
				h := newHarness(t, &config.Config{Projects: projects, Network: networkSection("ca")})
				if running != "mail-storefront" {
					mustStart(t, h, "storefront")
				}
				if running != "storefront" {
					mustStart(t, h, "mail-storefront")
				}
				if running != "mail-storefront" {
					want := [][]string{{"storefront.test", "storefront." + testDomain}, {"mail.storefront.test"}}
					if got := siteHosts(h, "storefront"); !slices.EqualFunc(got, want, slices.Equal) {
						t.Errorf("storefront hosts = %v, want %v", got, want)
					}
				}
				if running != "storefront" {
					want := [][]string{{"mail-storefront.test", "mail-storefront." + testDomain}}
					if got := siteHosts(h, "mail-storefront"); !slices.EqualFunc(got, want, slices.Equal) {
						t.Errorf("mail-storefront hosts = %v, want %v", got, want)
					}
				}
			})
		}
	}
}

// routeNetworkLabel makes a label from a .test host and none from any other.
func TestRouteNetworkLabel(t *testing.T) {
	long := strings.Repeat("a", 60) + ".shop.test"
	for _, c := range []struct{ host, want string }{
		{"mail.shop.test", "mail-shop"},
		{"MAIL.Shop.TEST", "mail-shop"},
		{"*.shop.test", ""},
		{".test", ""},
		{"test", ""},
		{"mail.shop.local", ""},
		{long, strings.Repeat("a", 60) + "-shop"},
	} {
		if got := routeNetworkLabel(c.host); got != c.want {
			t.Errorf("routeNetworkLabel(%q) = %q, want %q", c.host, got, c.want)
		}
	}
	// A label over 63 characters is not a valid host, so the route gets no
	// name: a route on such a host is left without one.
	p := localProjectRoutes("shop",
		webRoute(upstream(t, "web"), "shop.test"),
		webRoute(upstream(t, "mail"), long),
	)
	h := newHarness(t, &config.Config{Projects: []config.Project{p}, Network: networkSection("ca")})
	mustStart(t, h, "shop")
	want := [][]string{{"shop.test", "shop." + testDomain}, {long}}
	if got := siteHosts(h, "shop"); !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("hosts = %v, want %v", got, want)
	}
}

// A project with a host of its own under the network domain gets no
// generated name on any route; a route whose first host is not a .test
// name gets none either; and a core that is not networked generates none.
func TestNetworkRouteNamesWhenNot(t *testing.T) {
	t.Run("own host under the domain", func(t *testing.T) {
		p := localProjectRoutes("shop",
			webRoute(upstream(t, "web"), "shop.test"),
			webRoute(upstream(t, "mail"), "mail."+testDomain),
			webRoute(upstream(t, "vite"), "vite.shop.test"),
		)
		h := newHarness(t, &config.Config{Projects: []config.Project{p}, Network: networkSection("ca")})
		mustStart(t, h, "shop")
		want := [][]string{{"shop.test"}, {"mail." + testDomain}, {"vite.shop.test"}}
		if got := siteHosts(h, "shop"); !slices.EqualFunc(got, want, slices.Equal) {
			t.Errorf("hosts = %v, want %v", got, want)
		}
	})
	t.Run("not a .test host", func(t *testing.T) {
		p := localProjectRoutes("shop",
			webRoute(upstream(t, "web"), "shop.test"),
			webRoute(upstream(t, "mail"), "mail.shop.local", "mail.shop.test"),
		)
		h := newHarness(t, &config.Config{Projects: []config.Project{p}, Network: networkSection("ca")})
		mustStart(t, h, "shop")
		want := [][]string{{"shop.test", "shop." + testDomain}, {"mail.shop.local", "mail.shop.test"}}
		if got := siteHosts(h, "shop"); !slices.EqualFunc(got, want, slices.Equal) {
			t.Errorf("hosts = %v, want %v", got, want)
		}
	})
	t.Run("not networked", func(t *testing.T) {
		p := localProjectRoutes("shop",
			webRoute(upstream(t, "web"), "shop.test"),
			webRoute(upstream(t, "mail"), "mail.shop.test"),
		)
		h := newHarness(t, &config.Config{Projects: []config.Project{p}})
		mustStart(t, h, "shop")
		want := [][]string{{"shop.test"}, {"mail.shop.test"}}
		if got := siteHosts(h, "shop"); !slices.EqualFunc(got, want, slices.Equal) {
			t.Errorf("hosts = %v, want %v", got, want)
		}
	})
}

// The name is the source of notifications, for one, so it must not follow the
// network, as the part after the first dot does on macOS.
func TestMachineNameIsShort(t *testing.T) {
	old := machineName
	t.Cleanup(func() { machineName = old })
	h := newHarness(t, &config.Config{})
	for full, want := range map[string]string{"studio.local": "studio", "studio.home.example": "studio", "studio": "studio", "": ""} {
		machineName = func() (string, error) { return full, nil }
		if got := h.eng.MachineName(); got != want {
			t.Errorf("MachineName with the host name %q = %q, want %q", full, got, want)
		}
	}
	machineName = func() (string, error) { return "", errors.New("no name") }
	if got := h.eng.MachineName(); got != "" {
		t.Errorf("MachineName with no host name = %q", got)
	}
}

// Turning the network on in the config gives the proxy its network
// options, then applies the sites, though no project changed.
func TestApplyNetworkOnReappliesSites(t *testing.T) {
	old := machineName
	machineName = func() (string, error) { return "leto", nil }
	t.Cleanup(func() { machineName = old })
	h := newHarness(t, &config.Config{})
	ops := watchProxy(h, false)
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got, want := ops.list(), []string{"network " + testDomain, "apply"}; !slices.Equal(got, want) {
		t.Errorf("proxy saw %v, want %v", got, want)
	}
	if n := ops.network(); n == nil || n.Domain != testDomain || n.Certificates != "ca" || n.Machine != "leto" {
		t.Errorf("network options = %+v, want ca on machine leto", n)
	}
	if st := h.eng.NetworkState(); !st.On || st.Problem != "the page isn't served" {
		t.Errorf("NetworkState = %+v", st)
	}
	// The same config again changes nothing.
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got := ops.list(); len(got) != 2 {
		t.Errorf("an unchanged network was applied again: %v", got)
	}
}

// lanAddr is an IPv4 address of this machine other than loopback, or ""
// when it has none.
func lanAddr() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	return ""
}

// reachable reports whether a TCP connection to addr is accepted.
func reachable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Removing the network from the config narrows the listeners at once: the
// proxy is told it is not networked and the sites are applied again, and
// the page's port stops answering on the machine's LAN address.
func TestApplyNetworkOffNarrowsListeners(t *testing.T) {
	web := testutil.ProxyPort(t)
	h := buildHarness(t, &config.Config{Network: networkSection("ca")}, func(o *Options) { o.WebPort = web })
	if err := h.eng.Start(bg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if st := h.eng.NetworkState(); !st.On || !st.Listening || st.Problem != "" || st.URL != fmt.Sprintf("https://nearhost.%s:%d", testDomain, web) {
		t.Fatalf("NetworkState = %+v", st)
	}
	lan := lanAddr()
	page := net.JoinHostPort(lan, fmt.Sprint(web))
	if lan != "" && !reachable(page) {
		t.Fatalf("the networked page is not reachable at %s", page)
	}
	ops := watchProxy(h, true)
	if err := h.eng.Apply(bg, &config.Config{}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if got, want := ops.list(), []string{"network nil", "apply"}; !slices.Equal(got, want) {
		t.Errorf("proxy saw %v, want %v", got, want)
	}
	if st := h.eng.NetworkState(); st != (NetworkState{}) {
		t.Errorf("NetworkState after off = %+v", st)
	}
	if local := net.JoinHostPort("127.0.0.1", fmt.Sprint(web)); !reachable(local) {
		t.Errorf("the page does not answer at %s after the network was turned off", local)
	}
	if lan == "" {
		t.Log("no LAN address to check the listeners from")
		return
	}
	if reachable(page) {
		t.Errorf("the page still answers at %s after the network was turned off", page)
	}
}

// certificates: acme with no DNS token falls back to the local CA, so the
// page is still served, and says why.
func TestACMEWithoutTokenIsAProblem(t *testing.T) {
	for _, c := range []struct {
		name    string
		token   func() (string, error)
		problem string
		kind    NetworkProblem
	}{
		{"missing", func() (string, error) { return "", errors.New("no token file") }, "no DNS token", NetworkNoToken},
		{"empty", func() (string, error) { return "", nil }, "no DNS token", NetworkNoToken},
		{"none asked", nil, "no DNS token", NetworkNoToken},
		{"implausible", func() (string, error) { return "not a token\n", nil }, "DNS token looks wrong", NetworkBadToken},
		{"short", func() (string, error) { return "abc", nil }, "DNS token looks wrong", NetworkBadToken},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := buildHarness(t, &config.Config{}, func(o *Options) {
				o.WebPort = testutil.ProxyPort(t)
				o.DNSToken = c.token
			})
			if err := h.eng.Start(bg); err != nil {
				t.Fatalf("Start: %v", err)
			}
			ops := watchProxy(h, false)
			if err := h.eng.Apply(bg, &config.Config{Network: networkSection("acme")}); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			st := h.eng.NetworkState()
			if st.Problem != c.problem || st.ProblemKind != c.kind || st.Certificates != "ca" || !st.On {
				t.Errorf("NetworkState = %+v, want problem %q with ca", st, c.problem)
			}
			n := ops.network()
			if n == nil || n.Certificates != "ca" || n.DNSToken != "" || !n.Listen {
				t.Errorf("network options = %+v, want ca with no token, listening", n)
			}
		})
	}
}

// A good token goes to the proxy, and the core gets its certificates from
// ACME.
func TestACMEWithTokenGoesToTheProxy(t *testing.T) {
	h := buildHarness(t, &config.Config{}, func(o *Options) {
		o.WebPort = testutil.ProxyPort(t)
		o.DNSToken = func() (string, error) { return testToken, nil }
	})
	if err := h.eng.Start(bg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ops := watchProxy(h, false)
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("acme")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if st := h.eng.NetworkState(); st.Problem != "" || st.Certificates != "acme" {
		t.Errorf("NetworkState = %+v", st)
	}
	if n := ops.network(); n == nil || n.Certificates != "acme" || n.DNSToken != testToken {
		t.Errorf("network options = %+v", n)
	}
}

// The DNS token never shows in an error the engine publishes: an apply
// that fails with it in the text says <dns token> instead.
func TestProxyErrorsHideTheDNSToken(t *testing.T) {
	h := buildHarness(t, &config.Config{}, func(o *Options) {
		o.WebPort = testutil.ProxyPort(t)
		o.DNSToken = func() (string, error) { return testToken, nil }
	})
	if err := h.eng.Start(bg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	events, unsubscribe := h.eng.Events().Subscribe(256)
	defer unsubscribe()
	h.eng.applySites = func([]proxy.Site) error {
		return fmt.Errorf("load proxy config: cloudflare: token %s refused", testToken)
	}
	cfg := &config.Config{Network: networkSection("acme"), Projects: []config.Project{localProject("a", upstream(t, "a"))}}
	cfg.Projects[0].Enabled = false
	if err := h.eng.Apply(bg, cfg); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	err := h.eng.StartProject(bg, "a")
	if err == nil {
		t.Fatal("StartProject succeeded with the proxy failing")
	}
	if strings.Contains(err.Error(), testToken) || !strings.Contains(err.Error(), "<dns token>") {
		t.Errorf("StartProject error = %v", err)
	}
	if st := h.eng.Status("a"); strings.Contains(st.Message, testToken) {
		t.Errorf("status shows the token: %q", st.Message)
	}
	h.eng.proxyLog("", "cloudflare said no to "+testToken)
	unsubscribe()
	seen := false
	for ev := range events {
		text := ev.Message
		if ev.Report != nil {
			text += " " + ev.Report.Error()
		}
		if strings.Contains(text, testToken) {
			t.Errorf("event shows the token: %+v", ev)
		}
		if strings.Contains(text, "<dns token>") {
			seen = true
		}
	}
	if !seen {
		t.Error("no event said the apply failed")
	}
}

// Networked mode needs the page, where devices pair: without it the core
// does not listen on the network.
func TestNetworkWithoutPageHoldsListen(t *testing.T) {
	h := newHarness(t, &config.Config{})
	ops := watchProxy(h, false)
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if st := h.eng.NetworkState(); st.Problem != "the page isn't served" || st.ProblemKind != NetworkNoPage || st.URL != "" || st.Listening {
		t.Errorf("NetworkState = %+v", st)
	}
	if n := ops.network(); n == nil || n.Listen {
		t.Errorf("network options = %+v, want not listening", n)
	}
}

// Until the firewall lets the core through, it does not listen on the
// network, and says why.
func TestFirewallNotReadyHoldsListen(t *testing.T) {
	h := buildHarness(t, &config.Config{}, func(o *Options) {
		o.WebPort = testutil.ProxyPort(t)
		o.Firewall = func() bool { return false }
	})
	if err := h.eng.Start(bg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ops := watchProxy(h, false)
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if st := h.eng.NetworkState(); st.Problem != "waiting for the firewall rule" || st.ProblemKind != NetworkNoFirewall || st.Listening {
		t.Errorf("NetworkState = %+v", st)
	}
	if n := ops.network(); n == nil || n.Listen {
		t.Errorf("network options = %+v, want not listening", n)
	}
}

// The page's network address leaves out the port when it is 443.
func TestNetworkURL(t *testing.T) {
	for port, want := range map[int]string{443: "https://nearhost." + testDomain, 6327: "https://nearhost." + testDomain + ":6327"} {
		if got := networkURL(testDomain, port); got != want {
			t.Errorf("networkURL(%d) = %q, want %q", port, got, want)
		}
	}
}

// A project named nearhost is never given nearhost.<domain>, the page's
// own host on the network, whose device cookie would then reach the app.
func TestNetworkNeverGeneratesThePageHost(t *testing.T) {
	p := localProject("nearhost", upstream(t, "nh"))
	h := newHarness(t, &config.Config{Projects: []config.Project{p}, Network: networkSection("ca")})
	mustStart(t, h, "nearhost")
	if got, want := siteHosts(h, "nearhost"), [][]string{{"nearhost.test"}}; !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("nearhost hosts = %v, want %v", got, want)
	}
}

// A network that fails to come up leaves the proxy's options as they were,
// says why in NetworkState and in an event whose explanation matches what
// the proxy serves, and is tried again by the next Apply, even of the same
// config. (The proxy's own restore of its previous config is
// TestFailedMoveRestoresThePreviousConfig.)
func TestFailedNetworkStartKeepsServingAndRetries(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		why  string
	}{
		{"restored", errors.New("load proxy config: listen tcp :6327: address in use; the previous config serves again"), "serves as it did before"},
		{"not serving", fmt.Errorf("load proxy config: boom: %w", proxy.ErrNotServing), "serves nothing"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := buildHarness(t, &config.Config{}, func(o *Options) { o.WebPort = testutil.ProxyPort(t) })
			if err := h.eng.Start(bg); err != nil {
				t.Fatalf("Start: %v", err)
			}
			ops := watchProxy(h, false)
			fail := true
			h.eng.applySites = func([]proxy.Site) error {
				ops.mu.Lock()
				ops.ops = append(ops.ops, "apply")
				ops.mu.Unlock()
				if fail {
					return c.err
				}
				return nil
			}
			events, unsubscribe := h.eng.Events().Subscribe(256)
			defer unsubscribe()
			cfg := &config.Config{Network: networkSection("ca")}
			if err := h.eng.Apply(bg, cfg); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if got, want := ops.list(), []string{"network " + testDomain, "apply", "network nil"}; !slices.Equal(got, want) {
				t.Errorf("proxy saw %v, want %v", got, want)
			}
			// The core serves as it did, not networked, and says so.
			if st := h.eng.NetworkState(); !strings.HasPrefix(st.Problem, "networked mode couldn't start: ") || st.ProblemKind != NetworkApplyFailed || st.On || st.Listening || st.URL != "" || st.Certificates != "" {
				t.Errorf("NetworkState = %+v, want off with the problem", st)
			}
			unsubscribe()
			said := false
			for ev := range events {
				if ev.Report != nil && ev.Report.Code == report.NetworkApplyFailed {
					said = true
					if !strings.Contains(ev.Report.Why, c.why) {
						t.Errorf("the failure says %q, want %q", ev.Report.Why, c.why)
					}
				}
			}
			if !said {
				t.Error("no network.apply-failed event")
			}
			fail = false
			if err := h.eng.Apply(bg, cfg); err != nil {
				t.Fatalf("Apply again: %v", err)
			}
			if got, want := ops.list()[3:], []string{"network " + testDomain, "apply"}; !slices.Equal(got, want) {
				t.Errorf("the retry: proxy saw %v, want %v", got, want)
			}
			if st := h.eng.NetworkState(); st.Problem != "" || st.ProblemKind != "" || !st.On || !st.Listening {
				t.Errorf("NetworkState after the retry = %+v", st)
			}
		})
	}
}

// When the firewall rule appears, RecheckNetwork applies the network again
// though the config did not change, and the core listens.
func TestRecheckNetworkTurnsListenOn(t *testing.T) {
	var ready atomic.Bool
	h := buildHarness(t, &config.Config{}, func(o *Options) {
		o.WebPort = testutil.ProxyPort(t)
		o.Firewall = ready.Load
	})
	if err := h.eng.Start(bg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ops := watchProxy(h, false)
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if n := ops.network(); n == nil || n.Listen {
		t.Fatalf("network options = %+v, want not listening", n)
	}
	// Nothing changed: a recheck applies nothing.
	if err := h.eng.RecheckNetwork(bg); err != nil {
		t.Fatalf("RecheckNetwork: %v", err)
	}
	if got := ops.list(); len(got) != 2 {
		t.Errorf("an unchanged network was applied again: %v", got)
	}
	ready.Store(true)
	if err := h.eng.RecheckNetwork(bg); err != nil {
		t.Fatalf("RecheckNetwork: %v", err)
	}
	if n := ops.network(); n == nil || !n.Listen {
		t.Errorf("network options = %+v, want listening", n)
	}
	if got, want := ops.list(), []string{"network " + testDomain, "apply", "network " + testDomain, "apply"}; !slices.Equal(got, want) {
		t.Errorf("proxy saw %v, want %v", got, want)
	}
	if st := h.eng.NetworkState(); st.Problem != "" {
		t.Errorf("NetworkState = %+v", st)
	}
}

// A shut engine rechecks nothing.
func TestRecheckNetworkAfterShutdown(t *testing.T) {
	h := newHarness(t, &config.Config{})
	if err := h.eng.Shutdown(bg); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.eng.RecheckNetwork(bg); err == nil {
		t.Error("RecheckNetwork after Shutdown succeeded")
	}
}

// A failed stop leaves the core networked, and its state says so: on, at
// its address, with the problem.
func TestFailedNetworkStopKeepsTheState(t *testing.T) {
	web := testutil.ProxyPort(t)
	h := buildHarness(t, &config.Config{}, func(o *Options) { o.WebPort = web })
	if err := h.eng.Start(bg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ops := watchProxy(h, false)
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	on := h.eng.NetworkState()
	if !on.On || on.URL == "" || on.Problem != "" {
		t.Fatalf("NetworkState on = %+v", on)
	}
	h.eng.applySites = func([]proxy.Site) error {
		ops.mu.Lock()
		ops.ops = append(ops.ops, "apply")
		ops.mu.Unlock()
		return errors.New("load proxy config: boom; the previous config serves again")
	}
	if err := h.eng.Apply(bg, &config.Config{}); err != nil {
		t.Fatalf("Apply off: %v", err)
	}
	st := h.eng.NetworkState()
	if !st.On || !st.Listening || st.URL != on.URL || st.Certificates != on.Certificates || st.ProblemKind != NetworkApplyFailed || !strings.HasPrefix(st.Problem, "networked mode couldn't stop: ") {
		t.Errorf("NetworkState after a failed stop = %+v, want %+v with the problem", st, on)
	}
}

// A change to a networked core that the proxy couldn't load says it
// couldn't change, not start, and leaves the core listening when the
// previous config serves again, but not when nothing serves.
func TestFailedNetworkChangeKeepsListening(t *testing.T) {
	for _, c := range []struct {
		name      string
		err       error
		listening bool
	}{
		{"restored", errors.New("load proxy config: boom; the previous config serves again"), true},
		{"not serving", fmt.Errorf("load proxy config: boom: %w", proxy.ErrNotServing), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := buildHarness(t, &config.Config{}, func(o *Options) { o.WebPort = testutil.ProxyPort(t) })
			if err := h.eng.Start(bg); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
				t.Fatalf("Apply: %v", err)
			}
			h.eng.applySites = func([]proxy.Site) error { return c.err }
			narrower := networkSection("ca")
			narrower.Allow = []string{"192.168.77.0/24"}
			if err := h.eng.Apply(bg, &config.Config{Network: narrower}); err != nil {
				t.Fatalf("Apply narrower: %v", err)
			}
			st := h.eng.NetworkState()
			if !st.On || st.Listening != c.listening || st.ProblemKind != NetworkApplyFailed || !strings.HasPrefix(st.Problem, "networked mode couldn't change: ") {
				t.Errorf("NetworkState = %+v, want on, listening %v, couldn't change", st, c.listening)
			}
		})
	}
}

// A core that waits for the firewall rule says so first, before a DNS
// token problem, as that is what keeps devices from reaching it.
func TestFirewallProblemComesFirst(t *testing.T) {
	h := buildHarness(t, &config.Config{}, func(o *Options) {
		o.WebPort = testutil.ProxyPort(t)
		o.Firewall = func() bool { return false }
	})
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("acme")}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if st := h.eng.NetworkState(); st.ProblemKind != NetworkNoFirewall || st.Certificates != "ca" || st.Listening {
		t.Errorf("NetworkState = %+v, want waiting for the firewall rule, on the local CA", st)
	}
}

// After a failed change left the proxy serving nothing, a project that
// starts loads the previous network options again, and the core listens
// once more, though the failed change is still reported.
func TestServingAgainAfterNotServing(t *testing.T) {
	p := localProject("app", upstream(t, "app"))
	h := buildHarness(t, &config.Config{Projects: []config.Project{p}}, func(o *Options) { o.WebPort = testutil.ProxyPort(t) })
	if err := h.eng.Start(bg); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cfg := &config.Config{Projects: []config.Project{p}, Network: networkSection("ca")}
	if err := h.eng.Apply(bg, cfg); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	real := h.eng.applySites
	h.eng.applySites = func([]proxy.Site) error { return fmt.Errorf("load proxy config: boom: %w", proxy.ErrNotServing) }
	narrower := &config.Config{Projects: []config.Project{p}, Network: networkSection("ca")}
	narrower.Network.Allow = []string{"192.168.77.0/24"}
	if err := h.eng.Apply(bg, narrower); err != nil {
		t.Fatalf("Apply narrower: %v", err)
	}
	if st := h.eng.NetworkState(); st.Listening {
		t.Fatalf("NetworkState after not serving = %+v, want not listening", st)
	}
	h.eng.applySites = real
	mustStart(t, h, "app")
	if st := h.eng.NetworkState(); !st.Listening || st.ProblemKind != NetworkApplyFailed {
		t.Errorf("NetworkState after the project started = %+v, want listening, the failure still reported", st)
	}
}

func TestEngineOpensLinksFollowsTheConfig(t *testing.T) {
	h := newHarness(t, &config.Config{})
	if !h.eng.OpensLinks() {
		t.Fatal("a core with no network must open links")
	}
	if err := h.eng.Apply(bg, &config.Config{Network: networkSection("ca")}); err != nil {
		t.Fatal(err)
	}
	if h.eng.OpensLinks() {
		t.Error("a networked core must open nothing")
	}
	n := networkSection("ca")
	yes := true
	n.OpenLocally = &yes
	if err := h.eng.Apply(bg, &config.Config{Network: n}); err != nil {
		t.Fatal(err)
	}
	if !h.eng.OpensLinks() {
		t.Error("open_locally must make a networked core open links")
	}
}

// The proxy is told whether the core opens links from the config's
// network.open_locally.
func TestNetworkForFollowsOpenLocally(t *testing.T) {
	yes, no := true, false
	for _, c := range []struct {
		name string
		open *bool
		want bool
	}{
		{"unset", nil, false},
		{"false", &no, false},
		{"true", &yes, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, &config.Config{})
			n := networkSection("ca")
			n.OpenLocally = c.open
			cfg := &config.Config{Network: n}
			opts, _ := h.eng.networkFor(cfg, 7443)
			if opts == nil {
				t.Fatal("no network options")
			}
			if opts.OpenLocally != c.want || opts.OpenLocally != cfg.OpensLinks() {
				t.Errorf("OpenLocally = %v, want %v", opts.OpenLocally, c.want)
			}
		})
	}
}

// startNetworkedRefused starts "app", a local project with a .test alias,
// on a networked core whose hosts file refuses with refusal. The network
// name needs no hosts entry, so the project runs, with the refusal as a
// warning.
func startNetworkedRefused(t *testing.T, refusal error) (*harness, ProjectStatus) {
	t.Helper()
	cfg := &config.Config{Projects: []config.Project{localProject("app", upstream(t, "app"))}, Network: networkSection("ca")}
	h := newHarness(t, cfg)
	h.setHostsErr(refusal)
	if err := h.eng.StartProject(bg, "app"); err != nil {
		t.Fatalf("StartProject: %v", err)
	}
	st := h.eng.Status("app")
	if st.State != StateRunning || st.WebLocalPort == 0 || len(siteHosts(h, "app")) == 0 {
		t.Fatalf("status = %+v, sites %v; want running with a site", st, h.eng.Sites())
	}
	if !strings.Contains(st.Message, `project "app"'s hosts are not resolvable`) {
		t.Errorf("message %q, want the hosts refusal", st.Message)
	}
	if st.Problem == nil || st.Problem.Level != report.Warning {
		t.Fatalf("problem %+v, want a warning", st.Problem)
	}
	// Starting a running project again does nothing: the warning says to
	// update the hosts file instead.
	for _, s := range st.Problem.Fix {
		if s.Text == RetryText || s.Text == RetryThenText {
			t.Errorf("the warning says to start the project again: %+v", st.Problem.Fix)
		}
	}
	if !slices.ContainsFunc(st.Problem.Fix, func(s report.Step) bool { return s.Command == "nearhost hosts update" }) {
		t.Errorf("fix %+v, want a step that runs nearhost hosts update", st.Problem.Fix)
	}
	// The warning says what still works.
	if want := "Its network name works; its other names resolve on this machine once the hosts file is updated."; !strings.HasSuffix(st.Problem.Why, want) {
		t.Errorf("why %q, want it to end %q", st.Problem.Why, want)
	}
	return h, st
}

// On a networked core a project whose hosts file refuses still starts: its
// network name needs no hosts entry. The refusal is its warning.
func TestNetworkedProjectStartsWhenHostsRefuse(t *testing.T) {
	_, st := startNetworkedRefused(t, errors.New("sudo: a password is required"))
	if st.Problem.Code != report.HostsNeedsUpdate {
		t.Errorf("code %s, want %s", st.Problem.Code, report.HostsNeedsUpdate)
	}
	// The update comes first, and the refusal's own alternative follows.
	fix := st.Problem.Fix
	if len(fix) != 2 || fix[0].Command != HostsUpdateCommand || !strings.HasPrefix(fix[1].Text, "Or add its hosts") {
		t.Errorf("fix %+v, want the update, then adding the hosts by hand", fix)
	}
}

// A read-only hosts file is a warning too, keeping its code and its fix.
func TestNetworkedProjectStartsWhenHostsAreReadOnly(t *testing.T) {
	refusal := report.Errorf(report.HostsReadOnly, "the hosts file is read-only").Step("Make it writable:", "sudo chmod u+w /etc/hosts")
	_, st := startNetworkedRefused(t, refusal)
	if st.Problem.Code != report.HostsReadOnly {
		t.Errorf("code %s, want %s", st.Problem.Code, report.HostsReadOnly)
	}
	want := []report.Step{
		{Text: "Update the hosts file in a terminal:", Command: "nearhost hosts update"},
		{Text: "Make it writable:", Command: "sudo chmod u+w /etc/hosts"},
	}
	if !slices.Equal(st.Problem.Fix, want) {
		t.Errorf("fix %+v, want the update, then the refusal's own fix %+v", st.Problem.Fix, want)
	}
}

// Once the hosts file is right, a recheck clears the warning and leaves
// the site as it was.
func TestRecheckHostsClearsTheWarning(t *testing.T) {
	h, before := startNetworkedRefused(t, errors.New("sudo: a password is required"))
	h.setHostsErr(nil)
	if err := h.eng.RecheckHosts(bg, "app"); err != nil {
		t.Fatalf("RecheckHosts: %v", err)
	}
	st := h.eng.Status("app")
	if st.State != StateRunning || st.Message != "" || st.Problem != nil {
		t.Fatalf("status = %+v, want running with no warning", st)
	}
	if st.WebLocalPort != before.WebLocalPort {
		t.Errorf("local port %d, was %d: the site changed", st.WebLocalPort, before.WebLocalPort)
	}
}

// While the hosts file still refuses, the recheck returns the refusal and
// the warning stays.
func TestRecheckHostsKeepsTheWarningWhileRefused(t *testing.T) {
	h, before := startNetworkedRefused(t, errors.New("sudo: a password is required"))
	if err := h.eng.RecheckHosts(bg, "app"); err == nil || !strings.Contains(err.Error(), "a password is required") {
		t.Fatalf("RecheckHosts = %v, want the refusal", err)
	}
	st := h.eng.Status("app")
	if st.State != StateRunning || st.Message != before.Message || st.Problem == nil || st.Problem.Level != report.Warning {
		t.Fatalf("status = %+v, want the warning kept", st)
	}
}

// A recheck is for a running project only.
func TestRecheckHostsRefusesAProjectNotRunning(t *testing.T) {
	h := newHarness(t, &config.Config{Projects: []config.Project{localProject("app", upstream(t, "app"))}, Network: networkSection("ca")})
	if err := h.eng.RecheckHosts(bg, "app"); err == nil {
		t.Error("RecheckHosts of a stopped project returned nil")
	}
	if err := h.eng.RecheckHosts(bg, "nope"); err == nil {
		t.Error("RecheckHosts of an unknown project returned nil")
	}
}

// On a networked core too, a start interrupted while its hosts update waits
// (as sudo does for a password) stops: it does not run with the refusal as
// a warning.
func TestStoppingInterruptsANetworkedHostsUpdateThatWaits(t *testing.T) {
	for _, how := range []string{"StopProject", "Shutdown"} {
		t.Run(how, func(t *testing.T) {
			cfg := &config.Config{Projects: []config.Project{localProject("app", upstream(t, "app"))}, Network: networkSection("ca")}
			entered := make(chan struct{}, 4)
			h := buildHarness(t, cfg, func(o *Options) {
				o.EnsureHosts = func(ctx context.Context, _ []string) error {
					entered <- struct{}{}
					<-ctx.Done()
					return ctx.Err()
				}
			})
			if err := h.eng.Start(bg); err != nil {
				t.Fatal(err)
			}
			started := make(chan error, 1)
			go func() { started <- h.eng.StartProject(bg, "app") }()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("the hosts update never began")
			}
			done := make(chan error, 1)
			go func() {
				if how == "Shutdown" {
					done <- h.eng.Shutdown(bg)
					return
				}
				done <- h.eng.StopProject(bg, "app")
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("%s hung behind a hosts update that was waiting", how)
			}
			select {
			case err := <-started:
				if err == nil {
					t.Fatal("the interrupted start must report an error")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the start never returned")
			}
			if st := h.eng.Status("app"); st.State != StateStopped || st.Message != "" || st.Problem != nil {
				t.Fatalf("status = %+v, want stopped with no warning", st)
			}
			if len(h.eng.Sites()) != 0 {
				t.Fatalf("Sites = %+v", h.eng.Sites())
			}
		})
	}
}

// A recheck that ends while a stop waits for the project never clears the
// warning: that would announce the project running just before it stops.
func TestRecheckHostsLeavesAStoppingProjectsWarning(t *testing.T) {
	var refuse, hold atomic.Bool
	refuse.Store(true)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	cfg := &config.Config{Projects: []config.Project{localProject("app", upstream(t, "app"))}, Network: networkSection("ca")}
	h := buildHarness(t, cfg, func(o *Options) {
		o.EnsureHosts = func(ctx context.Context, _ []string) error {
			if hold.Load() {
				entered <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			if refuse.Load() {
				return errors.New("sudo: a password is required")
			}
			return nil
		}
	})
	if err := h.eng.Start(bg); err != nil {
		t.Fatal(err)
	}
	mustStart(t, h, "app")
	if st := h.eng.Status("app"); st.State != StateRunning || !IsHostsWarning(st.Problem) {
		t.Fatalf("status = %+v, want running with the hosts warning", st)
	}
	refuse.Store(false)
	hold.Store(true)
	rechecked := make(chan error, 1)
	go func() { rechecked <- h.eng.RecheckHosts(bg, "app") }()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the recheck never asked for the hosts")
	}
	// A stop begins, and waits for the project's op, which this test holds.
	h.eng.mu.Lock()
	run := h.eng.runs["app"]
	h.eng.mu.Unlock()
	run.op.Lock()
	stopped := make(chan error, 1)
	go func() { stopped <- h.eng.StopProject(bg, "app") }()
	testutil.WaitUntil(t, 10*time.Second, func() bool {
		h.eng.mu.Lock()
		defer h.eng.mu.Unlock()
		return run.stopping
	}, "the stop to begin")
	close(release)
	if err := <-rechecked; err != nil {
		t.Errorf("RecheckHosts: %v", err)
	}
	st := h.eng.Status("app")
	run.op.Unlock()
	if !IsHostsWarning(st.Problem) {
		t.Errorf("status while stopping = %+v, want the warning kept", st)
	}
	if err := <-stopped; err != nil {
		t.Fatalf("StopProject: %v", err)
	}
	if st := h.eng.Status("app"); st.State != StateStopped {
		t.Fatalf("status = %+v, want stopped", st)
	}
}
