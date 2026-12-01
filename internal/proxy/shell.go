package proxy

import (
	"net/http"
	"strconv"

	"github.com/nearhost/nearhost/internal/report"
)

// The only part of the old page's shell that is left is its service worker's
// retirement: the web app has its own worker, at /service-worker.js, and
// /sw.js is retiredWorkerJS for the browsers that still have the old one.
// The manifest and icons are the app's.

// retiredWorkerJS stands in at /sw.js for the page's old worker, which a
// browser keeps and checks for updates until something replaces it. It
// takes over at once, deletes the old worker's caches and has no fetch
// handler, so every request goes to the network as if there were no
// worker. It never unregisters: the registration at / is the web app's
// too, which replaces this one when the app registers its own.
const retiredWorkerJS = `// Nearhost's page no longer has a service worker: this one retires the old one.
self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', e => {
  e.waitUntil(caches.keys().then(keys => Promise.all(
    keys.filter(k => k.startsWith('nearhost-shell-')).map(k => caches.delete(k)))));
});
`

// serveShell answers a request for /sw.js at a page host, GET and HEAD
// only, and reports whether it answered. No cookie is needed, given or
// varied on: the file is the same for everyone. While a web app is set, its
// own /sw.js wins (see serveApp).
func (h *Home) serveShell(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/sw.js" || !h.atShellHost(r) {
		return false
	}
	if a := currentApp(); a != nil {
		if _, ok := a.file(r.URL.Path); ok {
			return false
		}
	}
	hdr := w.Header()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		hdr.Set("Allow", "GET, HEAD")
		refuse(w, r, report.ProxyMethodNotAllowed, http.StatusMethodNotAllowed)
		return true
	}
	hdr.Set("Content-Type", "text/javascript; charset=utf-8")
	hdr.Set("Content-Length", strconv.Itoa(len(retiredWorkerJS)))
	// The worker must update with the core.
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write([]byte(retiredWorkerJS))
	}
	return true
}

// atShellHost reports whether r is at one of the page's hosts, where the
// shell and the web app are served: nearhost.localhost from loopback,
// localhost, or the network host.
func (h *Home) atShellHost(r *http.Request) bool {
	return atPageHost(r) || requestHost(r) == homeHost || h.atNetworkHost(r)
}
