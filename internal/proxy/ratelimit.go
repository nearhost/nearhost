package proxy

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// apiLimit is one sliding-window limit on the API: at most n requests in
// any window.
type apiLimit struct {
	name   string
	n      int
	window time.Duration
}

// The API's limits, each per device. A request counts against every one
// it matches.
var (
	// limitAPIAll covers every request under /api/v1.
	limitAPIAll = apiLimit{"all", 600, time.Minute}
	// limitSetup covers the SSH sign-in and key routes, which reach out
	// to other machines.
	limitSetup = apiLimit{"setup", 30, time.Minute}
	// limitInstallKey covers installing the key on a server, in addition
	// to limitSetup.
	limitInstallKey = apiLimit{"install-key", 10, 10 * time.Minute}
)

// limitsFor returns the limits that apply to a request at path.
func limitsFor(path string) []apiLimit {
	switch path {
	case apiPrefix + "/v1/setup/ssh/install-key":
		return []apiLimit{limitAPIAll, limitSetup, limitInstallKey}
	case apiPrefix + "/v1/setup/ssh/host-key",
		apiPrefix + "/v1/setup/ssh/trust",
		apiPrefix + "/v1/setup/ssh/check",
		apiPrefix + "/v1/setup/key":
		return []apiLimit{limitAPIAll, limitSetup}
	}
	return []apiLimit{limitAPIAll}
}

// requestLimiter counts requests per device in sliding windows. It is
// separate from the pairing budget, which counts failures by address.
type requestLimiter struct {
	now func() time.Time

	mu        sync.Mutex
	devices   map[string]map[string][]time.Time // device -> limit name -> request times
	lastSweep time.Time
}

func newRequestLimiter() *requestLimiter {
	return &requestLimiter{now: time.Now, devices: map[string]map[string][]time.Time{}}
}

// allow counts a request from device against limits. If any limit is
// full it counts nothing and returns how long until the request would
// pass, at least a second; otherwise it returns 0.
func (l *requestLimiter) allow(device string, limits []apiLimit) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.sweep(now)
	w := l.devices[device]
	var wait time.Duration
	for _, lim := range limits {
		ts := pruneBefore(w[lim.name], now.Add(-lim.window))
		if len(ts) >= lim.n {
			if d := ts[len(ts)-lim.n].Add(lim.window).Sub(now); d > wait {
				wait = d
			}
		}
	}
	if wait > 0 {
		return max(wait, time.Second)
	}
	if w == nil {
		w = map[string][]time.Time{}
		l.devices[device] = w
	}
	for _, lim := range limits {
		w[lim.name] = append(pruneBefore(w[lim.name], now.Add(-lim.window)), now)
	}
	return 0
}

// sweep forgets every device whose windows are all empty. It runs at most
// once a minute, with l.mu held.
func (l *requestLimiter) sweep(now time.Time) {
	if now.Sub(l.lastSweep) < time.Minute {
		return
	}
	l.lastSweep = now
	windows := map[string]time.Duration{}
	for _, lim := range []apiLimit{limitAPIAll, limitSetup, limitInstallKey} {
		windows[lim.name] = lim.window
	}
	for dev, w := range l.devices {
		for name, ts := range w {
			if ts = pruneBefore(ts, now.Add(-windows[name])); len(ts) == 0 {
				delete(w, name)
			} else {
				w[name] = ts
			}
		}
		if len(w) == 0 {
			delete(l.devices, dev)
		}
	}
}

// pruneBefore drops the times, oldest first, that are not after cutoff.
func pruneBefore(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	if i == len(ts) {
		return nil
	}
	return ts[i:]
}

// apiLimiter is the API's, shared by every Home.
var apiLimiter = newRequestLimiter()

// retryAfter formats wait as Retry-After's whole seconds, rounded up.
func retryAfter(wait time.Duration) string {
	return strconv.Itoa(int(math.Ceil(wait.Seconds())))
}

// limitAPI counts r, which has passed the gate with cred, against its
// device's limits. Over one it answers 429 setup.rate-limited with
// Retry-After and returns false. The key is the paired device's ID,
// whether it sent its bearer token or its cookie, or one key for the page
// cookie. An event stream is one request, counted once at connect.
func (h *Home) limitAPI(w http.ResponseWriter, r *http.Request, cred apiCred) bool {
	key := "page"
	if cred.HasDevice {
		key = "device:" + cred.Device.ID
	}
	wait := apiLimiter.allow(key, limitsFor(r.URL.Path))
	if wait == 0 {
		return true
	}
	w.Header().Set("Retry-After", retryAfter(wait))
	report.WriteProblemStatus(w, report.Errorf(report.SetupRateLimited, "Too many requests").
		Because("This device is asking faster than Nearhost allows. Wait a moment and try again."), http.StatusTooManyRequests, nil)
	return false
}
