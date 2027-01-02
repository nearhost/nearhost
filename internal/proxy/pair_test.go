package proxy

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/caddyserver/caddy/v2"
	"howett.net/plist"
)

const netPageHost = "nearhost.lab.example.dev"

// netHome is a networked home page as the config builds it.
func netHome() *Home {
	return &Home{Version: "1.2.3", WebPort: 7443, NetworkHost: netPageHost}
}

// serveNet provisions h and sends it r.
func serveNet(t *testing.T, h *Home, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	if err := h.Provision(caddy.Context{}); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	w := httptest.NewRecorder()
	if err := h.ServeHTTP(w, r, nil); err != nil {
		t.Fatalf("ServeHTTP: %v", err)
	}
	return w
}

// netRequest is a request at the network page host from a LAN client.
func netRequest(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.Host = netPageHost + ":7443"
	r.RemoteAddr = "100.79.1.1:1"
	return r
}

func withDevice(r *http.Request, token string) *http.Request {
	r.AddCookie(&http.Cookie{Name: "__Host-nearhost-device", Value: token})
	return r
}

// pairPost is a same-origin POST of form to /pair.
func pairPost(form url.Values) *http.Request {
	r := netRequest("POST", "/pair", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://"+netPageHost+":7443")
	return r
}

func TestAuthRefusesForeignTo(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	for _, to := range []string{"https://evil.example/", "https://xlab.example.dev/", "http://app.lab.example.dev/", "//app.lab.example.dev/", "https://user@evil.example\\@app.lab.example.dev/", "https://[fe80::1%25eth0.lab.example.dev]/", "https://*.lab.example.dev/", ""} {
		r := withDevice(netRequest("GET", "/auth?"+url.Values{"to": {to}}.Encode(), nil), "good-token")
		w := serveNet(t, netHome(), r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("to=%q: %d %q, want 400", to, w.Code, w.Header().Get("Location"))
		}
	}
	for _, c := range []struct{ to, prefix, rest string }{
		{"https://app.lab.example.dev/", "https://app.lab.example.dev/.nearhost/auth?t=", "&to=%2F"},
		{"https://App.Lab.Example.Dev:8443/x?y=1", "https://App.Lab.Example.Dev:8443/.nearhost/auth?t=", "&to=%2Fx%3Fy%3D1"},
		{"https://lab.example.dev", "https://lab.example.dev/.nearhost/auth?t=", "&to=%2F"},
	} {
		r := withDevice(netRequest("GET", "/auth?"+url.Values{"to": {c.to}}.Encode(), nil), "good-token")
		w := serveNet(t, netHome(), r)
		loc := w.Header().Get("Location")
		if w.Code != http.StatusFound || !strings.HasPrefix(loc, c.prefix) || !strings.HasSuffix(loc, c.rest) {
			t.Errorf("to=%q: %d %q", c.to, w.Code, loc)
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "strict-origin" {
			t.Errorf("to=%q: headers %v", c.to, w.Header())
		}
	}
}

// /auth's redirect to the app sends the page's origin as referrer, so the
// app's framed load after the sign-in still matches the frame rule.
func TestAuthRedirectSendsOrigin(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	r := withDevice(netRequest("GET", "/auth?to=https%3A%2F%2Fapp.lab.example.dev%2F", nil), "good-token")
	w := serveNet(t, netHome(), r)
	if w.Code != http.StatusFound {
		t.Fatalf("status %d, want 302", w.Code)
	}
	if rp := w.Header().Get("Referrer-Policy"); rp != "strict-origin" {
		t.Errorf("Referrer-Policy = %q, want strict-origin", rp)
	}
}

func TestAuthWithoutDeviceGoesToPair(t *testing.T) {
	secret := freshSecret(t)
	setFakeDevices(t)
	for name, r := range map[string]*http.Request{
		"no cookie":    netRequest("GET", "/auth?to=https%3A%2F%2Fapp.lab.example.dev%2F", nil),
		"wrong device": withDevice(netRequest("GET", "/auth?to=https%3A%2F%2Fapp.lab.example.dev%2F", nil), "bad"),
	} {
		w := serveNet(t, netHome(), r)
		if w.Code != http.StatusFound || w.Header().Get("Location") != "/pair" {
			t.Errorf("%s: %d %q, want 302 /pair", name, w.Code, w.Header().Get("Location"))
		}
	}
	// The page secret alone names no device.
	r := netRequest("GET", "/auth?to=https%3A%2F%2Fapp.lab.example.dev%2F", nil)
	r.AddCookie(&http.Cookie{Name: "__Host-nearhost", Value: secret})
	w := serveNet(t, netHome(), r)
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/pair" {
		t.Errorf("page secret: %d %q, want 302 /pair", w.Code, w.Header().Get("Location"))
	}
}

func TestPairSetsDeviceCookie(t *testing.T) {
	freshSecret(t)
	f := setFakeDevices(t)
	w := serveNet(t, netHome(), pairPost(url.Values{"code": {"ABCD2345"}, "name": {"iPad"}}))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/" {
		t.Fatalf("good code: %d %q, want 303 /", w.Code, w.Header().Get("Location"))
	}
	sc := w.Header().Get("Set-Cookie")
	if !strings.HasPrefix(sc, "__Host-nearhost-device=token-b; Path=/; Secure; HttpOnly; SameSite=Lax") || !strings.Contains(sc, "Max-Age=34560000") {
		t.Errorf("Set-Cookie = %q", sc)
	}
	if len(f.pairs) != 1 || f.pairs[0] != "iPad" {
		t.Errorf("paired %v", f.pairs)
	}

	w = serveNet(t, netHome(), pairPost(url.Values{"code": {"ABCD2345"}, "name": {"iPad"}}))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "That pairing code is wrong, or has been used or has expired") || !strings.Contains(w.Body.String(), "Get a new code") || !strings.Contains(w.Body.String(), "<code>nearhost pair</code>") {
		t.Errorf("used code: %d %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Set-Cookie") != "" {
		t.Error("a bad code set a cookie")
	}

	r := pairPost(url.Values{"code": {"ABCD2345"}})
	r.Header.Set("Origin", "https://evil.example")
	if w := serveNet(t, netHome(), r); w.Code != http.StatusForbidden {
		t.Errorf("cross-origin: %d, want 403", w.Code)
	}

	f.refused = true
	f.codes["ZZZZ2345"] = true
	if w := serveNet(t, netHome(), pairPost(url.Values{"code": {"ZZZZ2345"}})); w.Code != http.StatusTooManyRequests {
		t.Errorf("refused: %d, want 429", w.Code)
	}
	if !f.codes["ZZZZ2345"] {
		t.Error("a refused client could still try a code")
	}
}

// The name is capped at 64 runes and loses its control characters; with
// nothing left it is "device".
func TestPairCleansName(t *testing.T) {
	freshSecret(t)
	f := setFakeDevices(t)
	long := strings.Repeat("é", 100)
	for _, name := range []string{"Ed's\x00 iPad\n‮", long, "\x01\x02", ""} {
		f.codes["ABCD2345"] = true
		serveNet(t, netHome(), pairPost(url.Values{"code": {"ABCD2345"}, "name": {name}}))
	}
	want := []string{"Ed's iPad", strings.Repeat("é", 64), "device", "device"}
	if len(f.pairs) != len(want) {
		t.Fatalf("paired %q", f.pairs)
	}
	for i := range want {
		if f.pairs[i] != want[i] || utf8.RuneCountInString(f.pairs[i]) > 64 {
			t.Errorf("name %d = %q, want %q", i, f.pairs[i], want[i])
		}
	}
}

func TestPairForm(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	w := serveNet(t, netHome(), netRequest("GET", "/pair", nil))
	body := w.Body.String()
	if w.Code != http.StatusOK {
		t.Fatalf("GET /pair: %d", w.Code)
	}
	for _, s := range []string{
		"Pair here, then add Nearhost to your Home Screen. It stays paired.",
		"Type the code <code>nearhost pair</code> printed.",
		`<script src="/pair.js"></script>`,
		`name="code"`,
		`name="name"`,
		`action="/pair"`,
	} {
		if !strings.Contains(body, s) {
			t.Errorf("GET /pair lacks %q", s)
		}
	}
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self';") || !strings.Contains(csp, "form-action 'self'") {
		t.Errorf("CSP = %q", csp)
	}
	if strings.Contains(body, "<script>") {
		t.Error("the form has an inline script")
	}

	w = serveNet(t, netHome(), netRequest("GET", "/pair/ABCD2345", nil))
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, `type="hidden" name="code" value="ABCD2345"`) {
		t.Errorf("GET /pair/ABCD2345: %d %s", w.Code, body)
	}
	// Opened from the Home Screen with the code in its address, the page
	// doesn't say to add it to the Home Screen.
	if body := w.Body.String(); !strings.Contains(body, `<p id="standalone" hidden>Pair here, and Nearhost on this Home Screen stays paired.</p>`) {
		t.Errorf("GET /pair/ABCD2345 has no Home Screen wording: %s", body)
	}

	w = serveNet(t, netHome(), netRequest("GET", "/pair.js", nil))
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") || !strings.Contains(w.Body.String(), "display-mode") {
		t.Errorf("GET /pair.js: %d %q", w.Code, w.Header().Get("Content-Type"))
	}

	// At localhost, and with no devices, there is nothing to pair.
	r := localhostRequest("GET", "/pair")
	if w := serveNet(t, netHome(), r); w.Code != http.StatusNotFound {
		t.Errorf("at localhost: %d, want 404", w.Code)
	}
	SetDevices(nil)
	if w := serveNet(t, netHome(), netRequest("GET", "/pair", nil)); w.Code != http.StatusNotFound {
		t.Errorf("no devices: %d, want 404", w.Code)
	}
}

// The app is served at the network host to any browser: it asks the API who
// it is, and the API's own gate (see TestAPI) decides what it may read.
func TestNetworkHostServesTheApp(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	setTestApp(t)
	for name, r := range map[string]*http.Request{
		"good device":  withDevice(netRequest("GET", "/", nil), "good-token"),
		"wrong device": withDevice(netRequest("GET", "/add/project", nil), "bad"),
		"no device":    netRequest("GET", "/", nil),
	} {
		if w := serveNet(t, netHome(), r); w.Code != http.StatusOK || w.Body.String() != appIndex {
			t.Errorf("%s: %d %q, want the app's index.html", name, w.Code, w.Body.String())
		}
	}
}

func TestMobileconfigHasRootPayload(t *testing.T) {
	der := []byte{0x30, 0x82, 1, 2, 3}
	var p struct {
		PayloadType       string
		PayloadIdentifier string
		PayloadUUID       string
		PayloadVersion    int
		PayloadContent    []struct {
			PayloadType    string
			PayloadUUID    string
			PayloadContent []byte
		}
	}
	out := mobileconfig(der, "Nearhost Local CA", "leto")
	if _, err := plist.Unmarshal(out, &p); err != nil {
		t.Fatalf("parse: %v\n%s", err, out)
	}
	if p.PayloadType != "Configuration" || !strings.HasPrefix(p.PayloadIdentifier, "dev.nearhost.ca.") || p.PayloadVersion != 1 {
		t.Errorf("profile = %+v", p)
	}
	if len(p.PayloadContent) != 1 || p.PayloadContent[0].PayloadType != "com.apple.security.root" || string(p.PayloadContent[0].PayloadContent) != string(der) {
		t.Fatalf("payloads = %+v", p.PayloadContent)
	}
	if p.PayloadUUID == "" || p.PayloadUUID == p.PayloadContent[0].PayloadUUID {
		t.Errorf("UUIDs %q %q", p.PayloadUUID, p.PayloadContent[0].PayloadUUID)
	}
	var again struct{ PayloadUUID string }
	plist.Unmarshal(mobileconfig(der, "x", ""), &again)
	if again.PayloadUUID == p.PayloadUUID {
		t.Error("UUIDs are not fresh")
	}
}

// iOS replaces a profile by one with the same identifier. So each machine's CA
// has its own, for a phone to trust more than one, and keeps it. The name tells
// them apart in Settings.
func TestMobileconfigIsOnePerCA(t *testing.T) {
	type payload struct {
		PayloadIdentifier  string
		PayloadDisplayName string
		PayloadContent     []struct{ PayloadIdentifier string }
	}
	of := func(der []byte, machine string) (p payload) {
		t.Helper()
		if _, err := plist.Unmarshal(mobileconfig(der, "Nearhost Local CA", machine), &p); err != nil || len(p.PayloadContent) != 1 {
			t.Fatalf("parse: %v, %+v", err, p)
		}
		return p
	}
	leto, again, mini := of([]byte("one root"), "leto"), of([]byte("one root"), "leto"), of([]byte("another"), "mini")
	if !reflect.DeepEqual(leto, again) {
		t.Errorf("one root gives %+v, then %+v", leto, again)
	}
	if leto.PayloadIdentifier == mini.PayloadIdentifier || leto.PayloadContent[0] == mini.PayloadContent[0] {
		t.Errorf("two roots give %+v and %+v, want other identifiers", leto, mini)
	}
	if want := "dev.nearhost.ca.e13b93c6358cce40"; leto.PayloadIdentifier != want || leto.PayloadContent[0].PayloadIdentifier != want+".root" {
		t.Errorf("identifiers = %+v, want %s and that with .root", leto, want)
	}
	if got := leto.PayloadDisplayName; got != "Nearhost on leto" {
		t.Errorf("name = %q", got)
	}
	if got := of([]byte("one root"), "").PayloadDisplayName; got != "Nearhost: Nearhost Local CA" {
		t.Errorf("name without a machine's = %q", got)
	}
}

// writeRoot writes a self-signed root at storage's CA path, returning its
// DER.
func writeRoot(t *testing.T, storage string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	path := RootCertPath(storage)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return der
}

// The profile is served, without pairing, only with certificates from the
// local CA.
func TestProfileServedForLocalCA(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	storage := t.TempDir()
	der := writeRoot(t, storage)
	h := netHome()
	h.Certificates, h.StorageRoot = "ca", storage
	w := serveNet(t, h, netRequest("GET", "/profile.mobileconfig", nil))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/x-apple-aspen-config" {
		t.Fatalf("ca: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	var p struct {
		PayloadContent []struct{ PayloadContent []byte }
	}
	if _, err := plist.Unmarshal(w.Body.Bytes(), &p); err != nil || len(p.PayloadContent) != 1 || string(p.PayloadContent[0].PayloadContent) != string(der) {
		t.Errorf("profile does not hold the root: %v", err)
	}
	h = netHome()
	h.Certificates, h.StorageRoot = "acme", storage
	if w := serveNet(t, h, netRequest("GET", "/profile.mobileconfig", nil)); w.Code != http.StatusNotFound {
		t.Errorf("acme: %d, want 404", w.Code)
	}
}

// At the network host the page secret is never given or honoured: it can't
// be revoked, so only a paired device's cookie counts there.
func TestNetworkHostNeverGivesOrHonoursPageSecret(t *testing.T) {
	secret := freshSecret(t)
	setFakeDevices(t)
	docs := 0
	t.Cleanup(func() { SetDocuments(nil) })
	SetDocuments(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		docs++
		w.Write([]byte("doc"))
	}))

	// A document read by a paired device sets no page cookie.
	w := serveNet(t, netHome(), withDevice(netRequest("GET", "/d/abc123/x", nil), "good-token"))
	if w.Code != http.StatusOK || docs != 1 {
		t.Fatalf("paired device's document: %d, docs %d", w.Code, docs)
	}
	if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Errorf("document at the network host set %q", sc)
	}

	// Without a device, a document link alone reads nothing.
	for name, r := range map[string]*http.Request{
		"no cookie":    netRequest("GET", "/d/abc123/x", nil),
		"wrong device": withDevice(netRequest("GET", "/d/abc123/x", nil), "bad"),
		"page secret":  netRequest("GET", "/d/abc123/x", nil),
	} {
		if name == "page secret" {
			r.AddCookie(&http.Cookie{Name: "__Host-nearhost", Value: secret})
		}
		w := serveNet(t, netHome(), r)
		if docs != 1 || w.Code != http.StatusForbidden || len(w.Header().Values("Set-Cookie")) != 0 {
			t.Errorf("%s: %d, docs %d, Set-Cookie %q", name, w.Code, docs, w.Header().Values("Set-Cookie"))
		}
	}

	// /?k= with the right secret sets nothing.
	w = serveNet(t, netHome(), netRequest("GET", "/?k="+secret, nil))
	if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
		t.Errorf("/?k= at the network host set %q", sc)
	}
}

// lanAtPageHost is a request at nearhost.localhost from a LAN client, as an
// unpaired device could send by naming that host in its SNI and Host.
func lanAtPageHost(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Host = "nearhost.localhost:7443"
	r.RemoteAddr = "100.79.1.1:1"
	return r
}

// A client that is not loopback gets no document, no page cookie and no
// console at nearhost.localhost or localhost, networked or not: the page
// secret is for this machine's browsers alone.
func TestPageHostRefusesClientsOffLoopback(t *testing.T) {
	secret := freshSecret(t)
	setFakeDevices(t)
	docs := 0
	t.Cleanup(func() { SetDocuments(nil) })
	SetDocuments(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		docs++
		w.Write([]byte("doc"))
	}))
	for name, h := range map[string]func() *Home{
		"networked": netHome,
		"local":     func() *Home { return &Home{Version: "1.2.3", WebPort: 7443} },
	} {
		for _, host := range []string{"nearhost.localhost:7443", "localhost:7443"} {
			r := lanAtPageHost("GET", "/d/abc123/x")
			r.Host = host
			w := serveNet(t, h(), r)
			if w.Code == http.StatusOK || len(w.Header().Values("Set-Cookie")) != 0 {
				t.Errorf("%s %s /d/: %d, Set-Cookie %q, want no document and no cookie", name, host, w.Code, w.Header().Values("Set-Cookie"))
			}
		}
		w := serveNet(t, h(), lanAtPageHost("GET", "/?k="+secret))
		if sc := w.Header().Values("Set-Cookie"); len(sc) != 0 {
			t.Errorf("%s /?k= from the LAN set %q", name, sc)
		}
	}
	if docs != 0 {
		t.Errorf("%d documents served off loopback", docs)
	}
}

// Each page decides by its own network host, not the one provisioned last:
// a config that failed to load leaves the old page serving while a newer
// Home was provisioned for another domain.
func TestHomeDecidesByItsOwnNetworkHost(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	t.Cleanup(func() { SetDocuments(nil) })
	SetDocuments(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("doc"))
	}))
	old := &Home{Version: "1.2.3", WebPort: 7443, NetworkHost: "nearhost.old.example.dev"}
	newer := &Home{Version: "1.2.3", WebPort: 7443, NetworkHost: "nearhost.new.example.dev"}
	for _, h := range []*Home{old, newer} {
		if err := h.Provision(caddy.Context{}); err != nil {
			t.Fatal(err)
		}
	}
	serve := func(h *Home, r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		if err := h.ServeHTTP(w, r, nil); err != nil {
			t.Fatal(err)
		}
		return w
	}
	at := func(host, method, target string) *http.Request {
		r := httptest.NewRequest(method, target, nil)
		r.Host = host + ":7443"
		r.RemoteAddr = "127.0.0.1:1"
		return r
	}
	for _, c := range []struct {
		h    *Home
		host string
	}{{old, "nearhost.old.example.dev"}, {newer, "nearhost.new.example.dev"}} {
		// A document at the page's network host needs a device, even from
		// this machine.
		if w := serve(c.h, at(c.host, "GET", "/d/abc123/x")); w.Code == http.StatusOK {
			t.Errorf("%s: a document without a device: %d", c.host, w.Code)
		}
		// Pairing answers at its own network host.
		if w := serve(c.h, at(c.host, "GET", "/pair")); w.Code != http.StatusOK {
			t.Errorf("%s: /pair %d, want 200", c.host, w.Code)
		}
		// /auth signs in to sites under its own domain.
		domain := strings.TrimPrefix(c.host, "nearhost.")
		r := withDevice(at(c.host, "GET", "/auth?"+url.Values{"to": {"https://app." + domain + "/"}}.Encode()), "good-token")
		if w := serve(c.h, r); w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), "https://app."+domain+"/.nearhost/auth?t=") {
			t.Errorf("%s: /auth %d %q", c.host, w.Code, w.Header().Get("Location"))
		}
	}
}

// A page with no network host serves none of pairing's paths, even with
// devices set: a core that is not networked looks as it always did.
func TestPairingNeedsANetworkHost(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	for _, path := range []string{"/pair", "/pair/ABCD2345", "/pair.js", "/auth?to=https%3A%2F%2Fapp.lab.example.dev%2F", "/profile.mobileconfig"} {
		h := &Home{Version: "1.2.3", WebPort: 7443, Certificates: "ca"}
		w := serveNet(t, h, pageRequest("GET", path))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s with no network host: %d, want 404", path, w.Code)
		}
	}
}

// The pair page says what is being paired, Nearhost on the machine named,
// and fills in the design's default device name.
// The pair form's response lets the browser send its own Origin with the
// form's POST: under no-referrer Safari sends Origin: null, which the POST's
// same-origin check refuses. The code in the path still goes to no other
// site.
func TestPairFormLetsTheBrowserSendOrigin(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	for _, path := range []string{"/pair", "/pair/ABCD2345"} {
		w := serveNet(t, netHome(), netRequest("GET", path, nil))
		if got := w.Header().Get("Referrer-Policy"); got != "same-origin" {
			t.Errorf("GET %s: Referrer-Policy = %q, want same-origin", path, got)
		}
	}
}

func TestPairFormNamesTheMachine(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	h := netHome()
	h.Machine = "leto<b>"
	for _, path := range []string{"/pair", "/pair/ABCD2345"} {
		body := serveNet(t, h, netRequest("GET", path, nil)).Body.String()
		for _, want := range []string{"Nearhost on <strong>leto&lt;b&gt;</strong>", `name="name" maxlength="64" value="Device"`} {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s lacks %q", path, want)
			}
		}
	}
	// A bad code's form says it too.
	body := serveNet(t, h, pairPost(url.Values{"code": {"WRONG234"}, "name": {"iPad"}})).Body.String()
	if !strings.Contains(body, "Nearhost on <strong>leto&lt;b&gt;</strong>") {
		t.Errorf("the bad code's form does not name the machine:\n%s", body)
	}
}

// The form's name is guessed from the browser's user agent. iPadOS's
// Safari says it is a Mac, which pair.js corrects to iPad on a touch
// screen.
func TestPairFormGuessesTheDeviceName(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	for _, c := range []struct{ ua, want string }{
		{"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1", "iPhone"},
		{"Mozilla/5.0 (iPad; CPU OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148", "iPad"},
		{"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15", "Mac"},
		{"Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Mobile Safari/537.36", "Android phone"},
		{"Mozilla/5.0 (Linux; Android 14; SM-X710) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36", "Android tablet"},
		{"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36", "Windows PC"},
		{"Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36", "Chromebook"},
		{"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0", "Linux PC"},
		{"curl/8.9.1", "Device"},
		{"", "Device"},
	} {
		r := netRequest("GET", "/pair/ABCD2345", nil)
		r.Header.Set("User-Agent", c.ua)
		body := serveNet(t, netHome(), r).Body.String()
		if want := `name="name" maxlength="64" value="` + c.want + `"`; !strings.Contains(body, want) {
			t.Errorf("%q: the form lacks %s", c.ua, want)
		}
	}
	js := serveNet(t, netHome(), netRequest("GET", "/pair.js", nil)).Body.String()
	if !strings.Contains(js, "maxTouchPoints") || !strings.Contains(js, `"Mac"`) || !strings.Contains(js, `"iPad"`) {
		t.Errorf("pair.js does not correct a touch-screen Mac to iPad:\n%s", js)
	}
}

// A bad code's form keeps the name that was typed.
func TestPairFormKeepsTheTypedNameAfterABadCode(t *testing.T) {
	freshSecret(t)
	setFakeDevices(t)
	body := serveNet(t, netHome(), pairPost(url.Values{"code": {"WRONG234"}, "name": {"Ed's <iPad>"}})).Body.String()
	if want := `value="Ed&#39;s &lt;iPad&gt;"`; !strings.Contains(body, want) {
		t.Errorf("the bad code's form lacks %s:\n%s", want, body)
	}
}

// The page secret is for this machine's browsers alone. At /api, the one
// route behind it, the cookie is refused at the network page host and from a
// client that is not loopback at nearhost.localhost, for a read and for a
// write that has the right origin, token and content type. No handler runs.
func TestAPIRefusesThePageSecretOffThisMachine(t *testing.T) {
	secret := freshSecret(t)
	setFakeDevices(t)
	fake := setFakeAPI(t)
	token := derivedAPIToken(t, "page")
	for name, newReq := range map[string]func(method, target string, body io.Reader) *http.Request{
		"network host": netRequest,
		"LAN at the page": func(method, target string, body io.Reader) *http.Request {
			return lanAtPageHostBody(method, target, body)
		},
	} {
		for _, method := range []string{"GET", "POST"} {
			var body io.Reader
			if method == "POST" {
				body = strings.NewReader("{}")
			}
			r := newReq(method, "/api/v1/state", body)
			r.AddCookie(&http.Cookie{Name: "__Host-nearhost", Value: secret})
			if method == "POST" {
				r.Header.Set("Origin", "https://"+r.Host)
				r.Header.Set("X-Nearhost-CSRF", token)
				r.Header.Set("Content-Type", "application/json")
			}
			w := serveNet(t, netHome(), r)
			wantProblem(t, name+" "+method, w, http.StatusUnauthorized, "proxy.api-sign-in")
		}
	}
	if calls := fake.called(); len(calls) != 0 {
		t.Errorf("the API was called: %v", calls)
	}
}

func lanAtPageHostBody(method, target string, body io.Reader) *http.Request {
	r := lanAtPageHost(method, target)
	if body != nil {
		r.Body = io.NopCloser(body)
		r.ContentLength = -1
	}
	return r
}

// A ProfileOnly handler serves the profile at any host and nothing else.
func TestProfileOnlyHomeServesOnlyTheProfile(t *testing.T) {
	storage := t.TempDir()
	writeRoot(t, storage)
	want := serveNet(t, &Home{Certificates: "ca", StorageRoot: storage, NetworkHost: netPageHost, Machine: "leto"}, netRequest("GET", "/profile.mobileconfig", nil))
	if want.Code != http.StatusOK {
		t.Fatalf("reference profile: %d", want.Code)
	}
	if !strings.Contains(want.Body.String(), "Nearhost on leto") {
		t.Errorf("the profile doesn't name the machine: %s", want.Body)
	}
	h := &Home{ProfileOnly: true, StorageRoot: storage, Machine: "leto"}
	for _, host := range []string{"192.168.77.5", "shop.lab.example.com"} {
		r := httptest.NewRequest("GET", "/profile.mobileconfig", nil)
		r.Host = host
		w := serveNet(t, h, r)
		if w.Code != http.StatusOK || w.Body.Len() != want.Body.Len() || !reflect.DeepEqual(w.Header(), want.Header()) {
			t.Errorf("%s: %d, %d body bytes, headers %v", host, w.Code, w.Body.Len(), w.Header())
		}
	}
	r := httptest.NewRequest("HEAD", "/profile.mobileconfig", nil)
	w := serveNet(t, h, r)
	if w.Code != http.StatusOK || w.Body.Len() != 0 || !reflect.DeepEqual(w.Header(), want.Header()) {
		t.Errorf("HEAD: %d, %d body bytes, headers %v", w.Code, w.Body.Len(), w.Header())
	}
	if w := serveNet(t, h, httptest.NewRequest("POST", "/profile.mobileconfig", nil)); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d, want 405", w.Code)
	}
	for _, path := range []string{"/pair", "/"} {
		if w := serveNet(t, h, httptest.NewRequest("GET", path, nil)); w.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, w.Code)
		}
	}
	empty := &Home{ProfileOnly: true, StorageRoot: t.TempDir()}
	if w := serveNet(t, empty, httptest.NewRequest("GET", "/profile.mobileconfig", nil)); w.Code != http.StatusNotFound {
		t.Errorf("no root: %d, want 404", w.Code)
	}
}
