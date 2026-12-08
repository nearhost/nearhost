package proxy

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/report/htmlview"
)

// apiSignInPath is the route an app asks for its browser's sign-in links
// at.
const apiSignInPath = apiPrefix + "/v1/sign-in"

// SignInRequest is the body of POST /api/v1/sign-in.
type SignInRequest struct {
	// To is the https address under the network domain to sign the
	// browser in to: a site, or the page itself.
	To string `json:"to"`
}

// SignInResult is the body of a successful POST /api/v1/sign-in.
type SignInResult struct {
	// URL is the one-time link that signs the browser in and sends it on
	// to the address asked for.
	URL string `json:"url"`
}

// signInTarget is raw parsed, when it is an address a device may be signed
// in to: https, with no user and not opaque, at a host under the network
// domain (see underNetworkDomain).
func (h *Home) signInTarget(raw string) (*url.URL, bool) {
	to, err := url.Parse(raw)
	if err != nil || to.Scheme != "https" || to.User != nil || to.Opaque != "" || !h.underNetworkDomain(to.Hostname()) {
		return nil, false
	}
	return to, true
}

// signInLink is the one-time link that redeems token at to's host, at
// siteAuthPath, and sends the browser on to to's path and query.
func signInLink(to *url.URL, token string) string {
	return "https://" + to.Host + siteAuthPath + "?" + url.Values{"t": {token}, "to": {to.RequestURI()}}.Encode()
}

// badTargetMessage is the refusal of an address Nearhost signs no device
// in to.
func badTargetMessage() *report.Message {
	return report.Errorf(report.PairBadTarget, "Nearhost signs devices in to sites under its own domain only").
		Because("The address asked for is not one of Nearhost's sites. Open the site from its own address instead.")
}

// serveSignIn answers POST /api/v1/sign-in for an app that passed the gate
// with cred: it takes a JSON SignInRequest and answers a SignInResult whose
// link signs the app's own machine's browser in as the app's device, once,
// at the host asked for, within authLife. The host may be a site's or the
// page's network host, whose redemption (see serveRedeem) gives the browser
// a device cookie. Only a bearer token may ask: a browser has its own
// cookie. Errors are problems: 405 for another method, 403 for a cookie or
// a body that is not JSON, and 400 for a body that is not the request or an
// address not under the network domain.
func (h *Home) serveSignIn(w http.ResponseWriter, r *http.Request, cred apiCred) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		report.WriteProblemStatus(w, report.Errorf(report.ProxyMethodNotAllowed, "%s does not take %s; it takes POST", apiSignInPath, r.Method), http.StatusMethodNotAllowed, nil)
		return
	}
	if !cred.Bearer {
		report.WriteProblemStatus(w, report.Errorf(report.ProxyAPIWriteRefused, "The sign-in link was refused").
			Because("Sign-in links are for paired apps; a browser has its own cookie."), http.StatusForbidden, nil)
		return
	}
	if !isJSON(r) {
		report.WriteProblemStatus(w, report.Errorf(report.ProxyAPIWriteRefused, "The sign-in link was refused").
			Because("Asking for a sign-in link takes a JSON body."), http.StatusForbidden, nil)
		return
	}
	d := currentDevices()
	if d == nil {
		report.WriteProblemStatus(w, apiSignInMessage(), http.StatusUnauthorized, nil)
		return
	}
	var req SignInRequest
	if err := decodeStrict(http.MaxBytesReader(w, r.Body, apiBodyBytes), &req); err != nil {
		report.WriteProblemStatus(w, report.Errorf(report.ControlBadRequest, "the body is not the JSON this route takes: %s", err).Wrap(err), http.StatusBadRequest, nil)
		return
	}
	to, ok := h.signInTarget(req.To)
	if !ok {
		report.WriteProblemStatus(w, badTargetMessage(), http.StatusBadRequest, nil)
		return
	}
	token := d.NewAuthToken(cred.Device.ID, strings.ToLower(to.Hostname()))
	body, err := json.Marshal(SignInResult{URL: signInLink(to, token)})
	if err != nil {
		report.WriteProblemStatus(w, report.Errorf(report.Unexpected, "The sign-in link could not be answered: %v", err), http.StatusInternalServerError, nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// serveRedeem answers the network page host's /.nearhost/auth?t=<token>&to=<path>,
// a link from serveSignIn: a token made for this host gets the browser a
// device cookie for the token's device, with a fresh token of its own (see
// DeviceAuth.AddToken), and sends it on to its path. A browser that already
// carries a paired device's cookie keeps it and is sent on, the token left
// unspent. Any other token is refused and counted against the client, as at
// a site (see DeviceGuard.redeem). It is the caller's to send only GET at the
// network host.
func (h *Home) serveRedeem(w http.ResponseWriter, r *http.Request, d DeviceAuth) {
	hdr := w.Header()
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Referrer-Policy", "no-referrer")
	addr, ok := clientAddr(r)
	if !ok {
		forbid(w, r)
		return
	}
	client := addr.String()
	if !d.Allow(client) {
		tooManyTries(w, r)
		return
	}
	q := r.URL.Query()
	if _, ok := h.pairedDevice(r); ok {
		hdr.Set("Location", localPath(q.Get("to")))
		w.WriteHeader(http.StatusFound)
		return
	}
	id, ok := d.RedeemAuth(q.Get("t"), requestHost(r))
	if !ok {
		linkUsed(w, r, d, client)
		return
	}
	token, err := d.AddToken(id)
	if errors.Is(err, devices.ErrNoDevice) {
		// The device was revoked after the link was made.
		linkUsed(w, r, d, client)
		return
	}
	if err != nil {
		emit("", "A browser could not be signed in: "+err.Error())
		htmlview.Write(w, r, report.Errorf(report.Unexpected, "Nearhost could not sign this browser in").
			Because("Try again. If it keeps failing, check Nearhost's log on the machine it runs on."), http.StatusInternalServerError, "Nearhost")
		return
	}
	hdr.Add("Set-Cookie", pairingCookie(deviceCookie, token))
	hdr.Set("Location", localPath(q.Get("to")))
	w.WriteHeader(http.StatusFound)
}

// linkUsed refuses a sign-in link that cannot be redeemed, and counts it
// against client.
func linkUsed(w http.ResponseWriter, r *http.Request, d DeviceAuth, client string) {
	d.Fail(client)
	htmlview.Write(w, r, report.Errorf(report.PairLinkUsed, "That sign-in link has been used or has expired").
		Because("Ask for a new one from the app that opened it."), http.StatusForbidden, "Nearhost")
}
