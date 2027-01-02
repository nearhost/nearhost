package proxy

import (
	"net/http"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"

	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/report"
)

// homeModule is the Caddy handler module name registered below.
const homeModule = "nearhost_home"

// homeHost is the page's other host, beside hostname.PageHost, on the web
// port alone. The page answers there, but never gives or honours its cookie
// there (see setPageCookie).
const homeHost = "localhost"

// pageHosts lists the hosts the home page is served at on the web port:
// hostname.PageHost, its own, and homeHost.
func pageHosts() []string {
	return []string{hostname.PageHost, homeHost}
}

// homeCSP lets the page use its own inline styles and data: images and
// nothing else, so it can never make a request that leaves the machine,
// even if a later version of the page forgets.
const homeCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; manifest-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

func init() {
	caddy.RegisterModule(Home{})
}

// Home is a Caddy HTTP handler that serves Nearhost's own page, at
// https://nearhost.localhost:<web port> and https://localhost:<web port>
// and nowhere else. It is a module of its own, rather than a static
// response in the config, so the page can grow without touching routing.
// It answers every request itself and never calls the next handler.
type Home struct {
	// Version is the Nearhost version shown in the footer. Empty means dev.
	Version string `json:"version,omitempty"`
	// WebPort is the port the page is served on.
	WebPort int `json:"web_port,omitempty"`
	// NetworkHost is the page's host on the network,
	// nearhost.<domain>, while the core is networked. Empty means it
	// is not.
	NetworkHost string `json:"network_host,omitempty"`
	// Certificates is where a networked core's certificates come from,
	// "acme" or "ca". With "ca", /profile.mobileconfig serves the local
	// CA's root for a device to trust.
	Certificates string `json:"certificates,omitempty"`
	// StorageRoot is Caddy's storage directory, which holds the local CA.
	StorageRoot string `json:"storage_root,omitempty"`
	// Machine is this machine's name, shown on the pair page and in the
	// profile's name.
	Machine string `json:"machine,omitempty"`
	// KeepsLinks is set on a networked core that does not open links on its
	// own machine. It is a negative so a core that is not networked, whose
	// page is built without it, opens them.
	KeepsLinks bool `json:"keeps_links,omitempty"`
	// ProfileOnly makes the handler serve /profile.mobileconfig and nothing
	// else, at any host: the http server's route for a device that cannot
	// yet trust the https one (see profileRoute).
	ProfileOnly bool `json:"profile_only,omitempty"`
}

// CaddyModule implements caddy.Module.
func (Home) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "http.handlers." + homeModule,
		New: func() caddy.Module { return new(Home) },
	}
}

// Provision implements caddy.Provisioner. There is nothing to prepare: the
// page is the web app (see SetApp).
func (h *Home) Provision(caddy.Context) error { return nil }

// ServeHTTP implements caddyhttp.MiddlewareHandler. Paths below /d/ go to
// the documents handler SetDocuments stored, which sets its own headers; a
// successful answer there at hostname.PageHost also gives the browser the
// page cookie, as the link proves it was given a document, and so does the
// redirect of a collection's link to its page in the app. Pairing's paths,
// the API's and those that take notifications in ntfy's format (see serveNtfy)
// go to their own handlers. The web app, set by SetApp, answers
// every other GET and HEAD at the page hosts, other than the server's own
// paths, and any other method there is not allowed; with none set, the page
// hosts say the build has no app (see serveApp). /?k=<secret> gives the
// cookie for the right secret and sends the browser on to /, or to the
// approval or change named by next. The cookie is
// given and read at hostname.PageHost alone (see setPageCookie): at
// localhost, /?k= redirects and sets nothing.
func (h *Home) ServeHTTP(w http.ResponseWriter, r *http.Request, _ caddyhttp.Handler) error {
	if h.ProfileOnly {
		h.serveProfileOnly(w, r)
		return nil
	}
	if h.serveShell(w, r) {
		return nil
	}
	if isDocumentPath(r.URL.Path) {
		// From the network, a document link alone is not enough: the
		// browser must be a paired device's. Nor from a client off
		// loopback at the local hosts, where no device cookie counts.
		if h.atNetworkHost(r) || !loopbackClient(r) {
			if _, ok := h.pairedDevice(r); !ok {
				serveLocked(w, r)
				return nil
			}
		}
		serveDocument(&cookieOnSuccess{ResponseWriter: w, r: r}, r)
		return nil
	}
	if h.servePairing(w, r) {
		return nil
	}
	// Matched escaped, as the app's server paths are.
	if isAPIPath(r.URL.EscapedPath()) {
		h.serveAPI(w, r)
		return nil
	}
	if isNtfyPath(r.URL.EscapedPath()) {
		h.serveNtfy(w, r)
		return nil
	}
	a := currentApp()
	if a == nil {
		a = unbuiltApp
	}
	if h.atShellHost(r) && h.serveApp(a, w, r) {
		return nil
	}
	if r.URL.Path != "/" {
		refuse(w, r, report.ProxyNotFound, http.StatusNotFound)
		return nil
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		refuse(w, r, report.ProxyMethodNotAllowed, http.StatusMethodNotAllowed)
		return nil
	}
	hdr := w.Header()
	if q := r.URL.Query(); q.Has(pageKeyParam) {
		if secret, err := pageSecret(); err == nil && secretMatches(q.Get(pageKeyParam), secret) {
			setPageCookie(hdr, r)
		}
		// The secret leaves the address bar with the redirect, and is
		// neither sent on as a referrer nor kept in a cache.
		hdr.Set("Referrer-Policy", "no-referrer")
		hdr.Set("Cache-Control", "no-store")
		hdr.Set("Location", keyRedirect(q.Get(pageNextParam)))
		w.WriteHeader(http.StatusSeeOther)
		return nil
	}
	refuse(w, r, report.ProxyNotFound, http.StatusNotFound)
	return nil
}

// cookieOnSuccess adds the page cookie to a document's response when its
// status is 2xx, or 302 after Allow302, and to nothing else: a 404 for an
// unknown id, any other redirect or an error page gives the browser nothing.
type cookieOnSuccess struct {
	http.ResponseWriter
	// r is the request answered, which decides whether the cookie is set
	// at all (see setPageCookie).
	r *http.Request
	// redirect is set by Allow302.
	redirect bool
	wrote    bool
}

// Allow302 lets a 302 give the cookie too. The documents handler calls it for
// the link of a collection being served, which leads to the app, and for
// nothing else.
func (c *cookieOnSuccess) Allow302() { c.redirect = true }

// WriteHeader adds the cookie for a 2xx status, or an allowed 302, before
// passing it on.
func (c *cookieOnSuccess) WriteHeader(status int) {
	if !c.wrote {
		c.wrote = true
		if (status >= 200 && status < 300) || (c.redirect && status == http.StatusFound) {
			setPageCookie(c.Header(), c.r)
		}
	}
	c.ResponseWriter.WriteHeader(status)
}

// Write sends the status 200 first when none was sent, as
// http.ResponseWriter does.
func (c *cookieOnSuccess) Write(b []byte) (int, error) {
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseWriter.Write(b)
}

// Unwrap returns the response writer underneath, for
// http.ResponseController.
func (c *cookieOnSuccess) Unwrap() http.ResponseWriter { return c.ResponseWriter }

var (
	_ caddy.Provisioner           = (*Home)(nil)
	_ caddyhttp.MiddlewareHandler = (*Home)(nil)
)
