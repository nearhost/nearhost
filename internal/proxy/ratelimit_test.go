package proxy

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/devices"
)

// fakeClock is a clock the test moves.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// useFakeLimiter swaps the API's limiter for one on a clock the test moves.
func useFakeLimiter(t *testing.T) *fakeClock {
	t.Helper()
	clock := &fakeClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
	old := apiLimiter
	apiLimiter = newRequestLimiter()
	apiLimiter.now = clock.now
	t.Cleanup(func() { apiLimiter = old })
	return clock
}

// rateEnv sets up paired devices dev1 ("good-token") and dev2 ("other-token").
func rateEnv(t *testing.T) *fakeClock {
	t.Helper()
	freshSecret(t)
	devs := setFakeDevices(t)
	devs.devices["other-token"] = devices.Device{Name: "phone", ID: "dev2"}
	setFakeAPI(t)
	return useFakeLimiter(t)
}

func hit(t *testing.T, token, path string) *httptest.ResponseRecorder {
	t.Helper()
	return serveNet(t, netHome(), withDevice(netRequest("GET", path, nil), token))
}

func TestRateLimitSetupRoutesPerDevice(t *testing.T) {
	rateEnv(t)
	for i := 1; i <= 30; i++ {
		if w := hit(t, "good-token", "/api/v1/setup/ssh/check"); w.Code != 200 {
			t.Fatalf("request %d: status %d", i, w.Code)
		}
	}
	w := hit(t, "good-token", "/api/v1/setup/ssh/check")
	wantProblem(t, "31st check", w, http.StatusTooManyRequests, "setup.rate-limited")
	if got := w.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After %q, want 60", got)
	}
	if w := hit(t, "other-token", "/api/v1/setup/ssh/check"); w.Code != 200 {
		t.Errorf("another device: status %d", w.Code)
	}
	// The routes share one budget.
	wantProblem(t, "setup/key", hit(t, "good-token", "/api/v1/setup/key"), http.StatusTooManyRequests, "setup.rate-limited")
}

func TestRateLimitWindowSlides(t *testing.T) {
	clock := rateEnv(t)
	for i := 0; i < 30; i++ {
		hit(t, "good-token", "/api/v1/setup/ssh/trust")
		clock.advance(time.Second)
	}
	// The first request is 30s old, so it ages out in 30s.
	w := hit(t, "good-token", "/api/v1/setup/ssh/trust")
	wantProblem(t, "full window", w, http.StatusTooManyRequests, "setup.rate-limited")
	if got := w.Header().Get("Retry-After"); got != "30" {
		t.Errorf("Retry-After %q, want 30", got)
	}
	clock.advance(30 * time.Second)
	if w := hit(t, "good-token", "/api/v1/setup/ssh/trust"); w.Code != 200 {
		t.Errorf("after the oldest aged out: status %d", w.Code)
	}
}

func TestRateLimitInstallKey(t *testing.T) {
	clock := rateEnv(t)
	for i := 1; i <= 10; i++ {
		if w := hit(t, "good-token", "/api/v1/setup/ssh/install-key"); w.Code != 200 {
			t.Fatalf("install-key %d: status %d", i, w.Code)
		}
		clock.advance(5 * time.Second) // under 30 a minute
	}
	w := hit(t, "good-token", "/api/v1/setup/ssh/install-key")
	wantProblem(t, "11th install-key", w, http.StatusTooManyRequests, "setup.rate-limited")
	secs, err := strconv.Atoi(w.Header().Get("Retry-After"))
	if err != nil || secs < 500 || secs > 600 {
		t.Errorf("Retry-After %q, want about 550", w.Header().Get("Retry-After"))
	}
	// The refused request counted nowhere: other setup routes still pass.
	if w := hit(t, "good-token", "/api/v1/setup/ssh/check"); w.Code != 200 {
		t.Errorf("check after install-key refused: status %d", w.Code)
	}
	clock.advance(10 * time.Minute)
	if w := hit(t, "good-token", "/api/v1/setup/ssh/install-key"); w.Code != 200 {
		t.Errorf("after the window: status %d", w.Code)
	}
}

func TestRateLimitGeneralBudget(t *testing.T) {
	rateEnv(t)
	for i := 1; i <= 600; i++ {
		if w := hit(t, "good-token", "/api/v1/state"); w.Code != 200 {
			t.Fatalf("GET %d: status %d", i, w.Code)
		}
	}
	wantProblem(t, "601st", hit(t, "good-token", "/api/v1/state"), http.StatusTooManyRequests, "setup.rate-limited")
	if w := hit(t, "other-token", "/api/v1/state"); w.Code != 200 {
		t.Errorf("another device: status %d", w.Code)
	}
}

func TestRateLimitFoldersAreNotSetupLimited(t *testing.T) {
	rateEnv(t)
	for i := 1; i <= 100; i++ {
		if w := hit(t, "good-token", "/api/v1/setup/folders"); w.Code != 200 {
			t.Fatalf("folders %d: status %d", i, w.Code)
		}
	}
}

func TestRateLimitPageCookieIsOneDevice(t *testing.T) {
	secret := freshSecret(t)
	setFakeAPI(t)
	useFakeLimiter(t)
	for i := 1; i <= 30; i++ {
		if w := serveHomeRequest(t, withCookie("/api/v1/setup/key", secret)); w.Code != 200 {
			t.Fatalf("request %d: status %d", i, w.Code)
		}
	}
	wantProblem(t, "31st", serveHomeRequest(t, withCookie("/api/v1/setup/key", secret)), http.StatusTooManyRequests, "setup.rate-limited")
}

func TestRateLimitUnauthenticatedDoesNotCount(t *testing.T) {
	rateEnv(t)
	for i := 0; i < 700; i++ {
		hit(t, "bad-token", "/api/v1/state")
	}
	if w := hit(t, "good-token", "/api/v1/state"); w.Code != 200 {
		t.Errorf("status %d", w.Code)
	}
}

func TestRateLimiterForgetsIdleDevices(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1000000, 0)}
	l := newRequestLimiter()
	l.now = clock.now
	for i := 0; i < 50; i++ {
		l.allow("dev"+strconv.Itoa(i), limitsFor("/api/v1/setup/ssh/install-key"))
	}
	clock.advance(11 * time.Minute)
	l.allow("late", limitsFor("/api/v1/state"))
	if len(l.devices) != 1 {
		t.Errorf("%d devices kept, want 1", len(l.devices))
	}
}
