package cli

import (
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
)

// Pair gives a new pairing code, and the address on the network where a
// device types it.
func (o *coreOps) Pair() (control.PairInfo, error) {
	ns := o.eng.NetworkState()
	if err := pairRefusal(ns); err != nil {
		return control.PairInfo{}, err
	}
	if ns.URL != "" && o.devices == nil && o.devicesErr != nil {
		return control.PairInfo{}, report.Errorf(report.PairUnavailable, "Paired devices can't be used, so no device can pair: %s", o.devicesErr).
			Because("Nearhost couldn't open its list of paired devices when it started. Fix what the error names, then restart Nearhost.").Wrap(o.devicesErr)
	}
	if ns.URL == "" || o.devices == nil {
		return control.PairInfo{}, report.Errorf(report.PairUnavailable, "Nearhost's page isn't served, so no device can pair.")
	}
	pc := o.devices.NewPairCode()
	info := control.PairInfo{Code: pc.Code, URL: ns.URL + "/pair/" + pc.Code, Expires: pc.Expires}
	if ns.Certificates == "ca" {
		o.addProfile(&info)
	}
	return info, nil
}

// addProfile sets the profile's addresses and the root's fingerprint on
// info. It sets neither when the root can't be read, and no fingerprint when
// there is no address, so a device is not told to check one it has no profile
// for.
func (o *coreOps) addProfile(info *control.PairInfo) {
	cfg := o.eng.Config()
	if cfg == nil || cfg.Network == nil {
		return
	}
	fp, err := proxy.RootFingerprint(o.eng.StorageRoot())
	if err != nil {
		return
	}
	addrs := profileAddrs
	if o.addrs != nil {
		addrs = o.addrs
	}
	info.ProfileURLs = proxy.ProfileURLs(addrs(), cfg.Network.AllowRanges(), o.eng.HTTPPort())
	if len(info.ProfileURLs) > 0 {
		info.ProfileFingerprint = fp
	}
}

// RecheckFirewall asks the firewall watch to look for the rule now.
func (o *coreOps) RecheckFirewall() error {
	if o.firewall != nil {
		o.firewall.nudge()
	}
	return nil
}

// pairRefusal is why a core in state ns gives no pairing code, or nil when
// it may. A core that does not listen on the network gives none, as no
// device could use it. A DNS token problem leaves it listening, with the
// local CA's certificates, and a change the proxy couldn't load leaves it
// listening when it was before, so pairing goes on.
func pairRefusal(ns engine.NetworkState) error {
	if ns.Listening {
		return nil
	}
	if !ns.On && ns.Problem == "" {
		return control.ErrNetworkOff
	}
	why := ns.Problem
	if why == "" {
		why = "it doesn't listen on the network yet"
	}
	return report.Errorf(report.NetworkNotListening, "Nearhost isn't serving to the network: %s.", why).
		Step("See what networked mode needs:", "nearhost doctor")
}

// PairStatus says what became of a pairing code.
func (o *coreOps) PairStatus(code string) (control.PairState, error) {
	if o.devices == nil {
		return control.PairState{}, control.ErrNetworkOff
	}
	device, paired, expired := o.devices.PairStatus(code)
	return control.PairState{Device: device, Paired: paired, Expired: expired}, nil
}

// Devices lists the paired devices.
func (o *coreOps) Devices() ([]control.DeviceInfo, error) {
	store, err := o.deviceStore()
	if err != nil {
		return nil, err
	}
	list, err := store.List()
	if err != nil {
		return nil, err
	}
	out := deviceInfos(list)
	for i, d := range list {
		out[i].Push = o.notes.devicePush(d.ID)
	}
	return out, nil
}

// deviceStore is the core's open store, or, when it has none (its page is
// not served, or the store couldn't be opened), devices.json read as the
// CLI does with no core running.
func (o *coreOps) deviceStore() (*devices.Store, error) {
	if o.devices != nil {
		return o.devices, nil
	}
	return offlineDevices()
}

// deviceInfos is list as the control API gives it.
func deviceInfos(list []devices.Device) []control.DeviceInfo {
	out := make([]control.DeviceInfo, 0, len(list))
	for _, d := range list {
		out = append(out, control.DeviceInfo{Name: d.Name, Paired: d.Paired, LastSeen: d.LastSeen, LastAddr: d.LastAddr})
	}
	return out
}

// RevokeDevice unpairs a device, and drops what is held for its pushes.
func (o *coreOps) RevokeDevice(name string) error {
	store, err := o.deviceStore()
	if err != nil {
		return err
	}
	list, err := store.List() // for the ID, which goes with the device
	if err != nil {
		return err
	}
	err = store.Revoke(name)
	if errors.Is(err, devices.ErrNoDevice) {
		return control.ErrDeviceUnknown
	}
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(list, func(d devices.Device) bool { return d.Name == name }); i >= 0 && o.notes != nil {
		// The device is unpaired all the same, and so takes no more pushes.
		// The next push to the others tries to forget it again.
		_ = o.notes.push.Forget(list[i].ID)
	}
	return nil
}

// networkInfo is how the core serves to the network, for status; nil when
// it does not.
func (o *coreOps) networkInfo() *control.NetworkInfo {
	if o.eng == nil {
		return nil
	}
	ns := o.eng.NetworkState()
	if !ns.On && ns.Problem == "" {
		return nil
	}
	return &control.NetworkInfo{On: ns.On, Listening: ns.Listening, URL: ns.URL, Certificates: ns.Certificates, Problem: ns.Problem, ProblemKind: string(ns.ProblemKind), HTTPPort: o.eng.HTTPPort()}
}

// networkSiteURLs returns the address of each project on the network, for
// status: its primary route's (see networkSiteURL). It reads the sites
// once, and not at all while the core does not serve to the network, so
// status does no extra work then.
func networkSiteURLs(ns engine.NetworkState, sites func() []proxy.Site, httpsPort int) func(p config.Project) string {
	if !ns.On || ns.URL == "" {
		return func(config.Project) string { return "" }
	}
	list := sites()
	return func(p config.Project) string {
		web := p.Web()
		if len(web) == 0 {
			return ""
		}
		return networkSiteURL(ns, list, p.Name, web[0].Port, httpsPort)
	}
}

// networkSiteURL is the address on the network of a project's web route on
// port: the first of the hosts of the project's site on that port under the
// network domain, on the https port, where sites are served (the page's
// own port is the web port). It is "" when the core does not serve to the
// network or the route has no host there.
func networkSiteURL(ns engine.NetworkState, sites []proxy.Site, project string, port, httpsPort int) string {
	if !ns.On || ns.URL == "" {
		return ""
	}
	page, err := url.Parse(ns.URL)
	if err != nil {
		return ""
	}
	domain := strings.TrimPrefix(page.Hostname(), "nearhost.")
	for _, s := range sites {
		if s.Project != project || s.Port != port || engine.IsPassthroughSite(s) {
			continue
		}
		for _, h := range s.Hosts {
			h = strings.ToLower(h)
			if h == domain || strings.HasSuffix(h, "."+domain) {
				return siteURL(h, httpsPort)
			}
		}
	}
	return ""
}

// projectSite is where p runs and the addresses of its web routes, the
// primary first. A route's address is siteURL of its main name, as Status
// gives for the primary; its network address comes from the proxy's site
// of the project on the same port.
func projectSite(p config.Project, sites []proxy.Site, ns engine.NetworkState, httpsPort int) control.Site {
	out := control.Site{Routes: []control.SiteRoute{}}
	if p.Server != config.LocalServer {
		out.Server = p.Server
	}
	for _, w := range p.Web() {
		if len(w.Hosts) == 0 || w.Hosts[0] == "" {
			continue
		}
		r := control.SiteRoute{Host: w.Hosts[0], Port: w.Port, URL: siteURL(w.Hosts[0], httpsPort)}
		// The proxy's site for this route, found by its port: the sites
		// are those started, which a config just applied may not match
		// in order.
		r.NetworkURL = networkSiteURL(ns, sites, p.Name, w.Port, httpsPort)
		out.Routes = append(out.Routes, r)
	}
	return out
}
