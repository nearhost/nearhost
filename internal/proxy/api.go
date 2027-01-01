package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/report"
)

// apiPrefix is where the page serves the API: the control routes the
// network may reach, at /api/v1/….
const apiPrefix = "/api"

// apiCSP is the policy of every answer under /api/: nothing in it is a
// document, so it may load nothing and be framed by nothing.
const apiCSP = "default-src 'none'; frame-ancestors 'none'"

// apiTokenHeader is the header a write to the API carries its token in
// (see Home.apiToken). A form from another site cannot set it.
const apiTokenHeader = "X-Nearhost-CSRF"

// apiBodyBytes bounds the body of a request to the API.
const apiBodyBytes = 1 << 20

// apiRecheck is how often a request the gate has passed on is checked for
// its credential again while it runs, so that an event stream ends soon
// after its device is revoked or the page secret changes. Tests shorten it.
var apiRecheck = 3 * time.Second

// apiWatchers counts the credential watchers running (see watchCredential),
// so tests can see that none outlives its request.
var apiWatchers atomic.Int64

// apiHandler wraps what SetAPI stored, as atomic.Pointer needs a concrete
// type.
type apiHandler struct {
	h http.Handler
}

// api holds what SetAPI stored last, nil while nothing is set. It is
// package-level, as app is, because Caddy builds a new Home on every
// config load while the API outlives them all.
var api atomic.Pointer[apiHandler]

// SetAPI sets the handler for the API at /api, or clears it with nil. Home
// sends it, after the gate (see serveAPI), every request whose escaped path
// is /api or begins /api/, with the path as it came; the handler strips the
// prefix itself.
func SetAPI(h http.Handler) {
	if h == nil {
		api.Store(nil)
		return
	}
	api.Store(&apiHandler{h: h})
}

// currentAPI returns the API set now, nil while there is none.
func currentAPI() http.Handler {
	a := api.Load()
	if a == nil {
		return nil
	}
	return a.h
}

// isAPIPath reports whether the escaped path p is the API's: /api itself
// or below /api/, and not /apix or /api.js.
func isAPIPath(p string) bool {
	return p == apiPrefix || strings.HasPrefix(p, apiPrefix+"/")
}

// apiSignInMessage is the 401's message: the same for every path, so it
// says nothing of whether one exists.
func apiSignInMessage() *report.Message {
	return report.Errorf(report.ProxyAPISignIn, "Sign in to Nearhost's page first").
		Because("Open Nearhost's page on this machine, or pair this device with it, and try again.")
}

// setAPIHeaders sets in hdr what every answer of the API carries.
func setAPIHeaders(hdr http.Header) {
	hdr.Set("Content-Security-Policy", apiCSP)
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Vary", "Cookie, Authorization")
	hdr.Set("Referrer-Policy", "same-origin")
}

// serveAPI sends r, a request for a path under /api, through the gate to
// the handler SetAPI stored. Every answer carries the API's headers, set
// before anything else, so the handler's answers do too; it may add to
// them. With no handler stored the path is not found, as an unknown path
// of the API is. Otherwise it needs a credential (see apiCredential): a
// paired device's bearer token or cookie at a page host, or the page
// cookie at hostname.PageHost. Without, 401, the same for every path, except
// three at the network host that are answered before the credential is looked
// for: all below linkPrefix, which another core calls (see SetLink);
// POST /api/v1/devices/pair, which pairs an app (see serveAPIPair); and
// POST /api/v1/notifications, which takes a sender's token and no other
// credential (see serveAPISend). A sender's token opens nothing else. Only
// GET and HEAD read; any other method is a write, which needs a JSON body
// and, for a cookie, the page's own origin and its own token in
// X-Nearhost-CSRF, or gets 403. A bearer token needs neither: no browser
// sends one on its own, so a page on another site cannot make a write
// carry it. An OPTIONS is a write too, but a preflight carries no
// credentials, so it gets the 401 first; either way the answer has no CORS
// headers. GET /api/v1/session and POST /api/v1/sign-in are answered here,
// not by the handler (see serveSession and serveSignIn). The
// body is capped at apiBodyBytes; a handler that reads past the cap gets
// an *http.MaxBytesError.
//
// The handler is told the paired device through the request's context (see
// RequestDevice).
//
// The ResponseWriter is passed on as it came, so the handler's event
// stream can flush and set its write deadlines. The request's context is
// cancelled if its credential stops being valid while it runs (see
// watchCredential).
func (h *Home) serveAPI(w http.ResponseWriter, r *http.Request) {
	setAPIHeaders(w.Header())
	a := currentAPI()
	if a == nil {
		report.WriteProblemStatus(w, report.Errorf(report.ControlNoRoute, "no such route: %s", r.URL.Path), http.StatusNotFound, nil)
		return
	}
	if l := currentLink(); l != nil && strings.HasPrefix(r.URL.EscapedPath(), linkPrefix+"/") && h.atNetworkHost(r) {
		l.ServeHTTP(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.EscapedPath() == apiPairPath && h.atNetworkHost(r) && currentDevices() != nil {
		h.serveAPIPair(w, r)
		return
	}
	if r.Method == http.MethodPost && r.URL.EscapedPath() == apiSendPath && h.atNetworkHost(r) {
		serveAPISend(w, r)
		return
	}
	cred, ok := h.apiCredential(r)
	if !ok {
		report.WriteProblemStatus(w, apiSignInMessage(), http.StatusUnauthorized, nil)
		return
	}
	if !h.limitAPI(w, r, cred) {
		return
	}
	writeOK := isJSON(r) && (cred.Bearer || (sameOrigin(r) && apiTokenMatches(r, cred)))
	if r.Method != http.MethodGet && r.Method != http.MethodHead && !writeOK {
		why := "A change through Nearhost's API must come from Nearhost's page itself, with its token, as JSON."
		if cred.Bearer {
			why = "A change through Nearhost's API must be sent as JSON, with a Content-Type of application/json."
		}
		report.WriteProblemStatus(w, report.Errorf(report.ProxyAPIWriteRefused, "The change was refused").Because("%s", why), http.StatusForbidden, nil)
		return
	}
	if r.URL.EscapedPath() == apiSessionPath {
		h.serveSession(w, r, cred)
		return
	}
	if r.URL.EscapedPath() == apiSignInPath {
		h.serveSignIn(w, r, cred)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, apiBodyBytes)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := h.watchCredential(r, cancel)
	defer stop()
	if cred.HasDevice {
		ctx = context.WithValue(ctx, deviceKey{}, cred.Device)
	}
	a.ServeHTTP(w, r.WithContext(ctx))
}

// deviceKey is the context key of the paired device a request is from. Its
// type is unexported, so only the gate can set it.
type deviceKey struct{}

// RequestDevice returns the paired device that the API's gate found the
// request with ctx to be from, by its token or cookie. It returns false for a
// request with the page cookie, and for one that did not come through the
// gate, such as one on the control socket.
func RequestDevice(ctx context.Context) (devices.Device, bool) {
	d, ok := ctx.Value(deviceKey{}).(devices.Device)
	return d, ok
}

// apiCred is the credential a request to the API passed the gate with.
type apiCred struct {
	// Device is the paired device the request is from, when HasDevice.
	Device devices.Device
	// HasDevice reports whether the request is from a paired device,
	// by its bearer token or its cookie; otherwise it has the page cookie.
	HasDevice bool
	// Bearer reports whether the device sent its token in Authorization.
	Bearer bool
}

// bearerPrefix starts the one Authorization the API takes; its scheme is
// matched in any case (RFC 9110).
const bearerPrefix = "Bearer "

// bearerToken returns the bearer token r carries. It must be r's one
// Authorization header, "Bearer " (in any case) and the token with nothing
// around it.
func bearerToken(r *http.Request) (string, bool) {
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 || len(auth[0]) < len(bearerPrefix) || !strings.EqualFold(auth[0][:len(bearerPrefix)], bearerPrefix) {
		return "", false
	}
	token := auth[0][len(bearerPrefix):]
	return token, token != "" && strings.TrimSpace(token) == token
}

// apiCredential returns r's credential for the API, and false when it has
// none. A request with an Authorization header is judged by it alone, so a
// bad token is refused even beside a good cookie: it must hold a paired
// device's bearer token (see bearerToken), at a page host (see
// atPairingHost), as the device cookie must. Without one, the
// device cookie counts (see pairedDevice), or else the page cookie (see
// hasPageCookie); a device wins if r has both.
func (h *Home) apiCredential(r *http.Request) (apiCred, bool) {
	if _, ok := r.Header["Authorization"]; ok {
		token, ok := bearerToken(r)
		d := currentDevices()
		if !ok || d == nil || !h.atPairingHost(r) {
			return apiCred{}, false
		}
		dev, ok := d.Device(token)
		if !ok {
			return apiCred{}, false
		}
		return apiCred{Device: dev, HasDevice: true, Bearer: true}, true
	}
	if dev, ok := h.pairedDevice(r); ok {
		return apiCred{Device: dev, HasDevice: true}, true
	}
	return apiCred{}, hasPageCookie(r)
}

// watchCredential checks r's credential every apiRecheck while r runs and
// calls cancel, ending r's context, once it is no longer valid: a paired
// device revoked, or the page secret changed. A request passes the gate
// once, so without this an event stream would go on after its device is
// revoked. The returned stop ends the watch and returns once it has.
func (h *Home) watchCredential(r *http.Request, cancel context.CancelFunc) (stop func()) {
	quit := make(chan struct{})
	exited := make(chan struct{})
	apiWatchers.Add(1)
	go func() {
		defer close(exited)
		defer apiWatchers.Add(-1)
		t := time.NewTicker(apiRecheck)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				if _, ok := h.apiCredential(r); !ok {
					cancel()
					return
				}
			}
		}
	}()
	return func() {
		close(quit)
		<-exited
	}
}

// apiSessionPath is the one path under /api the gate answers itself.
const apiSessionPath = apiPrefix + "/v1/session"

// Session is the body of GET /api/v1/session: what the app needs to know
// about itself, including the token its writes carry.
type Session struct {
	// CSRF is this sign-in's API token, for X-Nearhost-CSRF: each device
	// has its own, and the page cookie another.
	CSRF string `json:"csrf"`
	// Device is the name of the paired device making the request, empty
	// for the page cookie.
	Device string `json:"device"`
	// Networked reports whether the core is in networked mode.
	Networked bool `json:"networked"`
	// Machine is this machine's name, empty when unknown.
	Machine string `json:"machine"`
	// OpensLinks reports whether the core opens what agents show in a
	// browser on its own machine. A networked core does not, unless
	// network.open_locally is set: the app shows those things instead.
	OpensLinks bool `json:"opensLinks"`
}

// serveSession answers GET and HEAD with the Session of r, which has
// passed the gate with cred; any other method is a 405 naming those two.
func (h *Home) serveSession(w http.ResponseWriter, r *http.Request, cred apiCred) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		report.WriteProblemStatus(w, report.Errorf(report.ProxyMethodNotAllowed, "%s does not take %s; it takes GET, HEAD", apiSessionPath, r.Method), http.StatusMethodNotAllowed, nil)
		return
	}
	token, err := apiToken(cred)
	if err != nil {
		report.WriteProblemStatus(w, report.Errorf(report.Unexpected, "The session could not be read: %v", err), http.StatusInternalServerError, nil)
		return
	}
	s := Session{CSRF: token, Networked: h.NetworkHost != "", Machine: h.Machine, OpensLinks: !h.KeepsLinks}
	if cred.HasDevice {
		s.Device = cred.Device.Name
	}
	body, err := json.Marshal(s)
	if err != nil {
		report.WriteProblemStatus(w, report.Errorf(report.Unexpected, "The session could not be read: %v", err), http.StatusInternalServerError, nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		w.Write(body)
	}
}

// apiTokenLabel starts what an API token is the HMAC of; the NUL ends it,
// so no subject can run into it.
const apiTokenLabel = "nearhost api token\x00"

// apiToken returns the token a write to the API with cred must carry:
// hex(HMAC-SHA256(page secret, "nearhost api token\x00" + subject)), where
// the subject is "device:" and the paired device's ID, or "page" for the
// page cookie. Each device has its own token, and pairing it again, which
// gives it a new ID, changes it. A bearer write needs none, but its
// session still names its device's.
func apiToken(cred apiCred) (string, error) {
	subject := "page"
	if cred.HasDevice {
		subject = "device:" + cred.Device.ID
	}
	secret, err := pageSecret()
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(apiTokenLabel + subject))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// apiTokenMatches reports whether r carries the API token of its
// credential cred (see apiToken), once, in X-Nearhost-CSRF, compared in
// constant time.
func apiTokenMatches(r *http.Request, cred apiCred) bool {
	got := r.Header.Values(apiTokenHeader)
	if len(got) != 1 {
		return false
	}
	want, err := apiToken(cred)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got[0]), []byte(want)) == 1
}

// isJSON reports whether r's one Content-Type is application/json, in any
// case and with any parameters. No form a page on another site can send
// without asking first is.
func isJSON(r *http.Request) bool {
	ct := r.Header.Values("Content-Type")
	if len(ct) != 1 {
		return false
	}
	t, _, err := mime.ParseMediaType(ct[0])
	return err == nil && t == "application/json"
}
