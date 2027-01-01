package proxy

import (
	"net/http"
	"sync/atomic"
)

// linkPrefix is where another core, linked with this one or about to be,
// calls this one. It is link.Prefix, which this package doesn't import.
const linkPrefix = apiPrefix + "/link/v1"

// linked holds what SetLink stored last, nil while nothing is set. It is
// package-level, as api is.
var linked atomic.Pointer[apiHandler]

// SetLink sets what answers another core's calls, or clears it with nil: then
// their paths are unknown ones of the API. Home sends it every request below
// linkPrefix at the network host, whatever credential it has, so the handler
// checks that itself: none that opens the rest of the API counts there, nor
// the link's here.
func SetLink(h http.Handler) {
	if h == nil {
		linked.Store(nil)
		return
	}
	linked.Store(&apiHandler{h: h})
}

// currentLink returns what answers another core's calls now, nil while
// nothing does.
func currentLink() http.Handler {
	l := linked.Load()
	if l == nil {
		return nil
	}
	return l.h
}
