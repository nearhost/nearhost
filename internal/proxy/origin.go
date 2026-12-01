package proxy

import (
	"net/http"
	"strconv"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/report/htmlview"
)

// formCSP is the policy of the pair page: its own scripts and forms that
// post back to it alone.
const formCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; manifest-src 'self'; worker-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

// formBytes bounds the body of a form POST to the pair page, which holds a
// code and a name.
const formBytes = 64 << 10

// lockedHTML is the page that says how to get the cookie.
var lockedHTML = htmlview.Render(report.Errorf(report.ProxyLocked, "Open Nearhost's page from this machine first").
	Because("Run nearhost status here and open the page address it prints, or click the page address in nearhost. Then open this link again."), "Nearhost")

// serveLocked answers a request for a path that needs the gate and did not pass the
// gate. A GET or HEAD gets the page that says how to get the cookie, the
// same for every path, so it tells nothing of what was asked for; anything
// else gets a plain 403.
func serveLocked(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		forbid(w, r)
		return
	}
	hdr := w.Header()
	hdr.Set("Content-Type", "text/html; charset=utf-8")
	hdr.Set("Content-Length", strconv.Itoa(len(lockedHTML)))
	hdr.Set("Content-Security-Policy", homeCSP)
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("Vary", "Cookie")
	w.WriteHeader(http.StatusForbidden)
	if r.Method != http.MethodHead {
		w.Write(lockedHTML)
	}
}

// forbid answers a plain 403.
func forbid(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	refuse(w, r, report.ProxyForbidden, http.StatusForbidden)
}

// sameOrigin reports whether r, a POST, comes from the page itself: its
// Origin is the page's own, scheme, host and port, or, from a browser that
// sends no Origin, Sec-Fetch-Site says same-origin. Origin null, as a
// sandboxed document or a redirect sends, is never the page.
func sameOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	switch len(origins) {
	case 0:
		return r.Header.Get("Sec-Fetch-Site") == "same-origin"
	case 1:
		return origins[0] == "https://"+r.Host
	}
	return false
}
