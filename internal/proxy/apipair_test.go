package proxy

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	nhapi "github.com/nearhost/nearhost/api"
)

// apiPairRequest is a JSON POST to the pairing route at the network host,
// with no credential.
func apiPairRequest(code, name string) *http.Request {
	body, _ := json.Marshal(map[string]string{"code": code, "name": name})
	r := netRequest("POST", "/api/v1/devices/pair", strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	return r
}

func TestAPIPairGivesAToken(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	h := netHome()
	h.Machine = "leto"
	w := serveNet(t, h, apiPairRequest("ABCD2345", "Herdr on artemis"))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q", cc)
	}
	var got struct{ Token, Device, Machine string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Token == "" || got.Device != "Herdr on artemis" || got.Machine != "leto" {
		t.Errorf("body %s", w.Body.String())
	}
	if _, ok := fake.Device(got.Token); !ok {
		t.Error("the token is not a device's")
	}
	w = serveNet(t, h, withBearer(netRequest("GET", "/api/v1/state", nil), got.Token))
	if w.Code != 200 {
		t.Errorf("GET with the token: status %d", w.Code)
	}
}

func TestAPIPairRefusesABadCode(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	setFakeAPI(t)
	wantProblem(t, "bad code", serveNet(t, netHome(), apiPairRequest("WRONG123", "x")), http.StatusBadRequest, "pair.code-invalid")
}

func TestAPIPairRefusesAUsedCode(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	setFakeAPI(t)
	if w := serveNet(t, netHome(), apiPairRequest("ABCD2345", "x")); w.Code != 200 {
		t.Fatalf("first: status %d", w.Code)
	}
	wantProblem(t, "used code", serveNet(t, netHome(), apiPairRequest("ABCD2345", "x")), http.StatusBadRequest, "pair.code-invalid")
}

func TestAPIPairNeedsJSON(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	r := netRequest("POST", "/api/v1/devices/pair", strings.NewReader(url.Values{"code": {"ABCD2345"}, "name": {"x"}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	wantProblem(t, "form body", serveNet(t, netHome(), r), http.StatusForbidden, "proxy.api-write-refused")
	if len(fake.pairs) != 0 || !fake.codes["ABCD2345"] {
		t.Error("a code was spent")
	}
}

// Only POST is the pairing route: another method at the path, such as
// revoking a device named "pair", meets the gate as any request.
func TestAPIPairIsPostOnly(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	fake := setFakeAPI(t)
	for _, m := range []string{"GET", "DELETE"} {
		wantProblem(t, m+" without a credential", serveNet(t, netHome(), netRequest(m, "/api/v1/devices/pair", nil)), http.StatusUnauthorized, "proxy.api-sign-in")
	}
	w := serveNet(t, netHome(), withBearer(netRequest("GET", "/api/v1/devices/pair", nil), "good-token"))
	if w.Code != 200 || len(fake.called()) != 1 {
		t.Errorf("GET with a bearer: status %d, calls %v", w.Code, fake.called())
	}
}

func TestAPIPairRefusesAMalformedBody(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	r := netRequest("POST", "/api/v1/devices/pair", strings.NewReader("{nope"))
	r.Header.Set("Content-Type", "application/json")
	wantProblem(t, "malformed", serveNet(t, netHome(), r), http.StatusBadRequest, "control.bad-request")
	if !fake.codes["ABCD2345"] {
		t.Error("a code was spent")
	}
}

func TestAPIPairRefusesAnUnknownField(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	r := netRequest("POST", "/api/v1/devices/pair", strings.NewReader(`{"code":"ABCD2345","name":"x","extra":1}`))
	r.Header.Set("Content-Type", "application/json")
	wantProblem(t, "unknown field", serveNet(t, netHome(), r), http.StatusBadRequest, "control.bad-request")
	if !fake.codes["ABCD2345"] {
		t.Error("a code was spent")
	}
}

func TestAPIPairWhenRefusedByTheLimit(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	fake.refused = true
	wantProblem(t, "limit", serveNet(t, netHome(), apiPairRequest("ABCD2345", "x")), http.StatusTooManyRequests, "pair.too-many-tries")
	if !fake.codes["ABCD2345"] {
		t.Error("a code was spent")
	}
}

func TestAPIPairOnlyAtTheNetworkHost(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	r := apiPairRequest("ABCD2345", "x")
	r.Host = "nearhost.localhost:7443"
	wantProblem(t, "page host", serveNet(t, netHome(), r), http.StatusUnauthorized, "proxy.api-sign-in")
	wantProblem(t, "no network host", serveNet(t, &Home{Version: "1.2.3", WebPort: 7443}, apiPairRequest("ABCD2345", "x")), http.StatusUnauthorized, "proxy.api-sign-in")
	if !fake.codes["ABCD2345"] {
		t.Error("a code was spent")
	}
}

func TestAPIPairCleansTheName(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	if w := serveNet(t, netHome(), apiPairRequest("ABCD2345", "  \u0007  ")); w.Code != http.StatusOK {
		t.Fatalf("first: status %d, body %s", w.Code, w.Body.String())
	}
	if len(fake.pairs) != 1 || fake.pairs[0] != "device" {
		t.Errorf("names %q", fake.pairs)
	}
	fake.codes["EFGH2345"] = true
	w := serveNet(t, netHome(), apiPairRequest("EFGH2345", strings.Repeat("é", 70)))
	var got struct{ Device string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("second: %v: %s", err, w.Body.String())
	}
	if n := len([]rune(got.Device)); n != 64 {
		t.Errorf("name has %d runes", n)
	}
}

func TestAPIPairMatchesTheSchema(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	setFakeAPI(t)
	doc, err := openapi3.NewLoader().LoadFromData(nhapi.Schema)
	if err != nil {
		t.Fatal(err)
	}
	schema := doc.Components.Schemas["PairResult"]
	if schema == nil {
		t.Fatal("the schema has no PairResult")
	}
	w := serveNet(t, netHome(), apiPairRequest("ABCD2345", "x"))
	var v any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, w.Body.String())
	}
	if err := schema.Value.VisitJSON(v); err != nil {
		t.Errorf("body %s does not match the schema: %v", w.Body.String(), err)
	}
}
