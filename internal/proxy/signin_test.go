package proxy

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	nhapi "github.com/nearhost/nearhost/api"
	"github.com/nearhost/nearhost/internal/devices"
)

// signInRequest is a bearer POST to the sign-in route at the network host
// from the device whose token is token, asking for a link to to.
func signInRequest(token, to string) *http.Request {
	body, _ := json.Marshal(map[string]string{"to": to})
	r := withBearer(netRequest("POST", "/api/v1/sign-in", strings.NewReader(string(body))), token)
	r.Header.Set("Content-Type", "application/json")
	return r
}

// signInURL sends a sign-in request for to and returns the link it answers.
func signInURL(t *testing.T, to string) *url.URL {
	t.Helper()
	w := serveNet(t, netHome(), signInRequest("good-token", to))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", w.Code, w.Body.String())
	}
	if cc := w.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q", cc)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q", ct)
	}
	var got struct{ URL string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got.URL)
	if err != nil {
		t.Fatalf("url %q: %v", got.URL, err)
	}
	return u
}

func TestSignInForASite(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	u := signInURL(t, "https://shop.lab.example.dev/cart?x=1")
	tok := u.Query().Get("t")
	want := "https://shop.lab.example.dev/.nearhost/auth?t=" + tok + "&to=%2Fcart%3Fx%3D1"
	if tok == "" || u.String() != want {
		t.Errorf("url %q, want %q", u, want)
	}
	if id, ok := fake.RedeemAuth(tok, "shop.lab.example.dev"); !ok || id != "dev1" {
		t.Errorf("the token redeems as %q, %v; want dev1", id, ok)
	}
}

func TestSignInForThePage(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	setFakeAPI(t)
	u := signInURL(t, "https://"+netPageHost+":7443/documents/t1/plan.md")
	if u.Scheme != "https" || u.Host != netPageHost+":7443" || u.Path != "/.nearhost/auth" {
		t.Errorf("url %q", u)
	}
	if to := u.Query().Get("to"); to != "/documents/t1/plan.md" {
		t.Errorf("to %q", to)
	}
}

func TestSignInRefusesForeignTo(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	for _, to := range []string{"http://shop.lab.example.dev/", "https://evil.example/", "https://u@shop.lab.example.dev/", "https://*.lab.example.dev/", ""} {
		wantProblem(t, to, serveNet(t, netHome(), signInRequest("good-token", to)), http.StatusBadRequest, "pair.bad-target")
	}
	if len(fake.auths) != 0 {
		t.Errorf("tokens were made: %v", fake.auths)
	}
}

func TestSignInRefusesAMalformedBody(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	setFakeAPI(t)
	r := withBearer(netRequest("POST", "/api/v1/sign-in", strings.NewReader("{nope")), "good-token")
	r.Header.Set("Content-Type", "application/json")
	wantProblem(t, "malformed", serveNet(t, netHome(), r), http.StatusBadRequest, "control.bad-request")
}

func TestSignInRefusesAnUnknownField(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	setFakeAPI(t)
	r := withBearer(netRequest("POST", "/api/v1/sign-in", strings.NewReader(`{"to":"https://shop.lab.example.dev/","extra":1}`)), "good-token")
	r.Header.Set("Content-Type", "application/json")
	wantProblem(t, "unknown field", serveNet(t, netHome(), r), http.StatusBadRequest, "control.bad-request")
	if len(fake.auths) != 0 {
		t.Errorf("tokens were made: %v", fake.auths)
	}
}

func TestSignInIsPostOnly(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	fake := setFakeAPI(t)
	w := serveNet(t, netHome(), withBearer(netRequest("GET", "/api/v1/sign-in", nil), "good-token"))
	wantProblem(t, "GET", w, http.StatusMethodNotAllowed, "proxy.method-not-allowed")
	if a := w.Header().Get("Allow"); a != "POST" {
		t.Errorf("Allow %q", a)
	}
	if len(fake.called()) != 0 {
		t.Errorf("the API was called: %v", fake.called())
	}
}

func TestSignInIsBearerOnly(t *testing.T) {
	secret := freshSecret(t)
	fake := setFakeDevices(t)
	api := setFakeAPI(t)
	body := `{"to":"https://shop.lab.example.dev/"}`
	r := withDevice(netRequest("POST", "/api/v1/sign-in", strings.NewReader(body)), "good-token")
	r.Header.Set("Origin", "https://"+netPageHost+":7443")
	r.Header.Set("X-Nearhost-CSRF", derivedAPIToken(t, "device:dev1"))
	r.Header.Set("Content-Type", "application/json")
	wantProblem(t, "device cookie", serveNet(t, netHome(), r), http.StatusForbidden, "proxy.api-write-refused")
	page := apiWrite(t, "POST", "/api/v1/sign-in", secret, strings.NewReader(body))
	wantProblem(t, "page cookie", serveNet(t, netHome(), page), http.StatusForbidden, "proxy.api-write-refused")
	if len(fake.auths) != 0 || len(api.called()) != 0 {
		t.Errorf("tokens %v, API calls %v", fake.auths, api.called())
	}
}

func TestSignInMatchesTheSchema(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	setFakeAPI(t)
	doc, err := openapi3.NewLoader().LoadFromData(nhapi.Schema)
	if err != nil {
		t.Fatal(err)
	}
	schema := doc.Components.Schemas["SignInResult"]
	if schema == nil {
		t.Fatal("the schema has no SignInResult")
	}
	w := serveNet(t, netHome(), signInRequest("good-token", "https://shop.lab.example.dev/"))
	var v any
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, w.Body.String())
	}
	if err := schema.Value.VisitJSON(v); err != nil {
		t.Errorf("body %s does not match the schema: %v", w.Body.String(), err)
	}
}

// redeemRequest is a browser's GET of the page host's sign-in path with
// token t and path to.
func redeemRequest(tok, to string) *http.Request {
	r := netRequest("GET", "/.nearhost/auth?"+url.Values{"t": {tok}, "to": {to}}.Encode(), nil)
	r.Header.Set("Accept", "text/html")
	return r
}

func TestRedeemAtThePageSetsADeviceCookie(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	tok := fake.NewAuthToken("dev1", netPageHost)
	w := serveNet(t, netHome(), redeemRequest(tok, "/documents/x"))
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/documents/x" {
		t.Fatalf("status %d, Location %q; body %s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	hdr := w.Header()
	if hdr.Get("Cache-Control") != "no-store" || hdr.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("Cache-Control %q, Referrer-Policy %q", hdr.Get("Cache-Control"), hdr.Get("Referrer-Policy"))
	}
	var got string
	for _, c := range (&http.Response{Header: hdr}).Cookies() {
		if c.Name == "__Host-nearhost-device" {
			got = c.Value
		}
	}
	if got == "" || got == "good-token" {
		t.Fatalf("device cookie %q; Set-Cookie %q", got, hdr.Values("Set-Cookie"))
	}
	if dev, ok := fake.Device(got); !ok || dev.ID != "dev1" {
		t.Errorf("the cookie names %+v, %v; want dev1", dev, ok)
	}
	if len(fake.added) != 1 || fake.added[0] != "dev1" {
		t.Errorf("AddToken calls %v", fake.added)
	}
}

func TestRedeemIsGetOnly(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	tok := fake.NewAuthToken("dev1", netPageHost)
	r := redeemRequest(tok, "/")
	r.Method = "HEAD"
	w := serveNet(t, netHome(), r)
	if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET" {
		t.Errorf("HEAD: status %d, Allow %q", w.Code, w.Header().Get("Allow"))
	}
	if _, ok := fake.auths[tok]; !ok || len(fake.added) != 0 || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("the link was spent: AddToken calls %v", fake.added)
	}
}

func TestRedeemWhenTheDeviceIsGone(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	tok := fake.NewAuthToken("gone", netPageHost)
	w := serveNet(t, netHome(), redeemRequest(tok, "/"))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "pair.link-used") {
		t.Errorf("status %d, body %s", w.Code, w.Body.String())
	}
	if len(w.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("Set-Cookie %q", w.Header().Values("Set-Cookie"))
	}
	if len(fake.fails) != 1 || fake.fails[0] != "100.79.1.1" {
		t.Errorf("fails %v", fake.fails)
	}
}

func TestRedeemKeepsABrowsersOwnDevice(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	fake.devices["other-token"] = devices.Device{Name: "Mac", ID: "dev2"}
	tok := fake.NewAuthToken("dev1", netPageHost)
	w := serveNet(t, netHome(), withDevice(redeemRequest(tok, "/documents/x"), "other-token"))
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/documents/x" {
		t.Fatalf("status %d, Location %q", w.Code, w.Header().Get("Location"))
	}
	if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Errorf("Set-Cookie %q", sc)
	}
	if len(fake.added) != 0 {
		t.Errorf("AddToken calls %v", fake.added)
	}
	if _, ok := fake.auths[tok]; !ok {
		t.Error("the token was spent")
	}
}

func TestRedeemRefusesAUsedLink(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	tok := fake.NewAuthToken("dev1", netPageHost)
	if w := serveNet(t, netHome(), redeemRequest(tok, "/")); w.Code != http.StatusFound {
		t.Fatalf("first: status %d", w.Code)
	}
	w := serveNet(t, netHome(), redeemRequest(tok, "/"))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "pair.link-used") {
		t.Errorf("second: status %d, body %s", w.Code, w.Body.String())
	}
	if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Errorf("Set-Cookie %q", sc)
	}
	if len(fake.fails) != 1 || fake.fails[0] != "100.79.1.1" {
		t.Errorf("fails %v", fake.fails)
	}
	if len(fake.added) != 1 {
		t.Errorf("AddToken calls %v", fake.added)
	}
}

func TestRedeemRefusesALinkForAnotherHost(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	tok := fake.NewAuthToken("dev1", "shop.lab.example.dev")
	w := serveNet(t, netHome(), redeemRequest(tok, "/"))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "pair.link-used") || len(w.Header().Values("Set-Cookie")) != 0 || len(fake.added) != 0 {
		t.Errorf("status %d, Set-Cookie %q, AddToken calls %v, body %s", w.Code, w.Header().Values("Set-Cookie"), fake.added, w.Body.String())
	}
	if len(fake.fails) != 1 || fake.fails[0] != "100.79.1.1" {
		t.Errorf("fails %v", fake.fails)
	}
	if _, ok := fake.auths[tok]; !ok {
		t.Error("the token was spent")
	}
}

func TestRedeemWhenRefusedByTheLimit(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	tok := fake.NewAuthToken("dev1", netPageHost)
	fake.refused = true
	w := serveNet(t, netHome(), redeemRequest(tok, "/"))
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "pair.too-many-tries") {
		t.Errorf("status %d, body %s", w.Code, w.Body.String())
	}
	if _, ok := fake.auths[tok]; !ok {
		t.Error("the token was spent")
	}
}

func TestRedeemOnlyAtTheNetworkHost(t *testing.T) {
	freshSecret(t)
	fake := setFakeDevices(t)
	tok := fake.NewAuthToken("dev1", "nearhost.localhost")
	r := pageRequest("GET", "/.nearhost/auth?"+url.Values{"t": {tok}, "to": {"/"}}.Encode())
	w := serveNet(t, netHome(), r)
	if w.Code != http.StatusNotFound || len(w.Header().Values("Set-Cookie")) != 0 {
		t.Errorf("status %d, Set-Cookie %q", w.Code, w.Header().Values("Set-Cookie"))
	}
	if _, ok := fake.auths[tok]; !ok || len(fake.added) != 0 {
		t.Errorf("the token was spent, or AddToken called: %v", fake.added)
	}
}
