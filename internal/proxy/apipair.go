package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/report"
)

// apiPairPath is the one route under /api that needs no credential: it
// gives one to an app that holds a pairing code.
const apiPairPath = apiPrefix + "/v1/devices/pair"

// PairRequest is the body of POST /api/v1/devices/pair.
type PairRequest struct {
	// Code is the pairing code the core showed.
	Code string `json:"code"`
	// Name is what the device is called; it is cleaned as the pair form's
	// is (see deviceName).
	Name string `json:"name"`
}

// PairResult is the body of a successful POST /api/v1/devices/pair.
type PairResult struct {
	// Token is the device's token, for Authorization: Bearer.
	Token string `json:"token"`
	// Device is the name the device was paired under.
	Device string `json:"device"`
	// Machine is this machine's name, empty when unknown.
	Machine string `json:"machine"`
}

// serveAPIPair pairs an app that is not a browser: it takes a POST with a
// JSON PairRequest from a client DeviceAuth.Allow admits, and answers a
// PairResult whose token the app sends as Authorization: Bearer. Errors are
// problems: 403 for a body that is not JSON, 429
// when the client has made too many tries, 400 for a body that is not the
// request or a code that is wrong, used or expired. A refused request spends no code. It is the caller's
// to send only requests at the network host while devices are set.
func (h *Home) serveAPIPair(w http.ResponseWriter, r *http.Request) {
	d := currentDevices()
	if d == nil {
		report.WriteProblemStatus(w, apiSignInMessage(), http.StatusUnauthorized, nil)
		return
	}
	if !isJSON(r) {
		report.WriteProblemStatus(w, report.Errorf(report.ProxyAPIWriteRefused, "The pairing was refused").
			Because("Pairing through Nearhost's API takes a JSON body."), http.StatusForbidden, nil)
		return
	}
	addr, ok := clientAddr(r)
	if !ok {
		report.WriteProblemStatus(w, apiSignInMessage(), http.StatusUnauthorized, nil)
		return
	}
	client := addr.String()
	if !d.Allow(client) {
		report.WriteProblemStatus(w, report.Errorf(report.PairTooManyTries, "Too many wrong tries to pair").
			Because("Wait a few minutes and try again."), http.StatusTooManyRequests, nil)
		return
	}
	var req PairRequest
	if err := decodeStrict(http.MaxBytesReader(w, r.Body, apiBodyBytes), &req); err != nil {
		report.WriteProblemStatus(w, report.Errorf(report.ControlBadRequest, "the body is not the JSON this route takes: %s", err).Wrap(err), http.StatusBadRequest, nil)
		return
	}
	token, err := d.Pair(req.Code, deviceName(req.Name), client)
	switch {
	case errors.Is(err, devices.ErrCodeInvalid):
		report.WriteProblemStatus(w, report.Errorf(report.PairCodeInvalid, "That pairing code is not valid").
			Because("It is wrong, has been used or has expired. Ask for a new one."), http.StatusBadRequest, nil)
		return
	case err != nil:
		emit("", "A device could not be paired: "+err.Error())
		report.WriteProblemStatus(w, report.Errorf(report.Unexpected, "Nearhost could not save the paired device").
			Because("Try again. If it keeps failing, check Nearhost's log on the machine it runs on."), http.StatusInternalServerError, nil)
		return
	}
	dev, ok := d.Device(token)
	if !ok {
		report.WriteProblemStatus(w, report.Errorf(report.Unexpected, "Nearhost could not find the paired device").
			Because("Try again. If it keeps failing, check Nearhost's log on the machine it runs on."), http.StatusInternalServerError, nil)
		return
	}
	body, err := json.Marshal(PairResult{Token: token, Device: dev.Name, Machine: h.Machine})
	if err != nil {
		report.WriteProblemStatus(w, report.Errorf(report.Unexpected, "The pairing could not be answered: %v", err), http.StatusInternalServerError, nil)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(body)
}

// decodeStrict decodes the JSON value in r into v, refusing a field v has
// not, as the schema's additionalProperties: false does.
func decodeStrict(r io.Reader, v any) error {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}
