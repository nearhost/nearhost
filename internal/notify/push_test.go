package notify

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// pushSecret stands for the part of an endpoint that must not be shown.
const pushSecret = "secret-device-token"

type pushed struct {
	header http.Header
	body   []byte
}

// pushServer is a push service and a browser subscribed to it.
type pushServer struct {
	*httptest.Server
	sub    Subscription
	key    *ecdh.PrivateKey // the subscription's own
	auth   []byte
	public string // the key pushes are signed with

	mu     sync.Mutex
	got    []pushed
	status int
	reply  string
}

func newPushServer(t *testing.T) *pushServer {
	t.Helper()
	s := &pushServer{status: http.StatusCreated, auth: make([]byte, 16)}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.got = append(s.got, pushed{r.Header.Clone(), body})
		w.WriteHeader(s.status)
		io.WriteString(w, s.reply)
	}))
	t.Cleanup(s.Close)
	var err error
	s.key, err = ecdh.P256().GenerateKey(rand.Reader)
	must(t, err)
	rand.Read(s.auth)
	s.sub = Subscription{
		Endpoint: s.URL + "/push/" + pushSecret,
		Auth:     base64.RawURLEncoding.EncodeToString(s.auth),
		P256dh:   base64.RawURLEncoding.EncodeToString(s.key.PublicKey().Bytes()),
	}
	return s
}

func (s *pushServer) requests() []pushed {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got
}

// only is the one request the server got.
func (s *pushServer) only(t *testing.T) pushed {
	t.Helper()
	got := s.requests()
	if len(got) != 1 {
		t.Fatalf("the server got %d requests, want 1", len(got))
	}
	return got[0]
}

// pusher sends to s as the core would, but to an address that is no browser's.
func (s *pushServer) pusher(t *testing.T) *Pusher {
	t.Helper()
	private, public, err := webpush.GenerateVAPIDKeys()
	must(t, err)
	s.public = public
	client := NewPushClient()
	client.Transport = s.Client().Transport
	return &Pusher{
		Client: client,
		Keys:   func() (string, string, error) { return public, private, nil },
		Now:    newClock().now,
		check:  func(string) error { return nil },
	}
}

// push sends n and fails the test unless it was taken.
func (s *pushServer) push(t *testing.T, n Notification) pushed {
	t.Helper()
	outcome, err := s.pusher(t).Push(context.Background(), s.sub, n)
	if outcome != Took || err != nil {
		t.Fatalf("Push = %d, %s; want Took", outcome, shown(err))
	}
	return s.only(t)
}

// decryptPush reads an aes128gcm push body as the browser does, by RFC 8291.
func decryptPush(t *testing.T, s *pushServer, body []byte) []byte {
	t.Helper()
	if len(body) < 21 || len(body) < 21+int(body[20]) {
		t.Fatalf("the body is %d bytes, too short for its header", len(body))
	}
	salt, sender, sealed := body[:16], body[21:21+int(body[20])], body[21+int(body[20]):]
	senderKey, err := ecdh.P256().NewPublicKey(sender)
	must(t, err)
	shared, err := s.key.ECDH(senderKey)
	must(t, err)
	info := "WebPush: info\x00" + string(s.key.PublicKey().Bytes()) + string(sender)
	ikm, err := hkdf.Key(sha256.New, shared, s.auth, info, 32)
	must(t, err)
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	must(t, err)
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	must(t, err)
	block, err := aes.NewCipher(cek)
	must(t, err)
	gcm, err := cipher.NewGCM(block)
	must(t, err)
	plain, err := gcm.Open(nil, nonce, sealed, nil)
	must(t, err)
	// The last record ends in 2 and then zeros.
	plain = []byte(strings.TrimRight(string(plain), "\x00"))
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		t.Fatal("the record has no last-record delimiter")
	}
	return plain[:len(plain)-1]
}

func payloadOf(t *testing.T, s *pushServer, p pushed) (Payload, []byte) {
	t.Helper()
	data := decryptPush(t, s, p.body)
	var out Payload
	must(t, json.Unmarshal(data, &out))
	return out, data
}

func TestPushCarriesThePayload(t *testing.T) {
	s := newPushServer(t)
	n := Notification{
		ID: "id-1", Title: "Build failed", Body: "exit 1\nsee the log", Link: "https://app.test/log?a=1&b=2",
		Priority: High, App: "ci", Key: "build", Source: leto, Core: "core-1", Approval: "approval-1",
		Created: time.Date(2026, 12, 30, 11, 59, 0, 0, time.UTC),
	}
	got, data := payloadOf(t, s, s.push(t, n))
	want := Payload{
		V: 1, ID: n.ID, Title: n.Title, Body: n.Body, Link: n.Link, Priority: High, App: "ci", Key: "build",
		Source: leto, Core: "core-1", Approval: "approval-1", Created: n.Created,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("payload = %+v, want %+v", got, want)
	}
	// The service worker reads these names.
	var names map[string]any
	must(t, json.Unmarshal(data, &names))
	for _, name := range []string{"v", "id", "title", "body", "link", "priority", "app", "key", "source", "core", "approval", "created"} {
		if _, ok := names[name]; !ok {
			t.Errorf("the payload has no %q", name)
		}
	}
	if _, ok := names["cut"]; ok {
		t.Error("a whole body is marked cut")
	}
}

func TestPushCutsTheBody(t *testing.T) {
	s := newPushServer(t)
	body := strings.Repeat("é\n", 2000)
	got, data := payloadOf(t, s, s.push(t, Notification{ID: "1", Title: "t", Body: body, Link: "/log", Priority: Normal}))
	// As much of the body as fits: the next character takes a few bytes at most.
	if len(data) > 3800 || len(data) < 3795 {
		t.Errorf("the payload is %d bytes, want just under 3800", len(data))
	}
	if !utf8.Valid(data) {
		t.Error("the payload is not UTF-8")
	}
	kept, ok := strings.CutSuffix(got.Body, "…")
	if !ok || !strings.HasPrefix(body, kept) || !got.Cut {
		t.Errorf("body of %d bytes, cut %t: want the start of the record's, then …", len(got.Body), got.Cut)
	}
	if got.Link != "/log" {
		t.Errorf("link = %q, want it kept", got.Link)
	}
}

// A link can't be cut, so one that leaves no room is left out rather than the
// whole push lost.
func TestPushDropsALinkTooLongToCarry(t *testing.T) {
	s := newPushServer(t)
	for _, body := range []string{"", "short", strings.Repeat("b", 4000)} {
		n := Notification{ID: "1", Title: "t", Body: body, Link: "https://app.test/?" + strings.Repeat("&", 2000), Priority: Normal}
		outcome, err := s.pusher(t).Push(context.Background(), s.sub, n)
		if outcome != Took || err != nil {
			t.Fatalf("Push = %d, %s; want Took", outcome, shown(err))
		}
		got, data := payloadOf(t, s, s.requests()[len(s.requests())-1])
		if got.Link != "" || got.Title != "t" || len(data) > 3800 {
			t.Errorf("payload of %d bytes with a link of %d, want the link left out", len(data), len(got.Link))
		}
		if len(body) < 100 && got.Body != body {
			t.Errorf("body = %q, want %q whole", got.Body, body)
		}
		if !got.Cut {
			t.Errorf("body of %d bytes: not marked cut though the link was left out", len(body))
		}
	}
}

// Only the body and the link can give way, so what is too large without them
// is not sent.
func TestPushTooLarge(t *testing.T) {
	s := newPushServer(t)
	for _, body := range []string{"", strings.Repeat("b", 4000)} {
		n := Notification{ID: "1", Title: "t", Body: body, Link: "/log", App: strings.Repeat("a", 4000), Priority: Normal}
		outcome, err := s.pusher(t).Push(context.Background(), s.sub, n)
		if outcome != Refused || err == nil || !strings.Contains(err.Error(), "too large to push") {
			t.Fatalf("Push = %d, %s; want Refused as too large", outcome, shown(err))
		}
		wantSafe(t, err)
	}
	if n := len(s.requests()); n != 0 {
		t.Errorf("the server got %d requests, want none", n)
	}
}

func TestPushHeaders(t *testing.T) {
	now := newClock().now()
	for _, test := range []struct {
		priority     Priority
		expires      time.Time
		urgency, ttl string
	}{
		{High, time.Time{}, "high", "86400"},
		{Normal, time.Time{}, "normal", "86400"},
		{Low, time.Time{}, "normal", "86400"},
		{Normal, now.Add(90*time.Minute + 500*time.Millisecond), "normal", "5400"},
		{Normal, now.Add(48 * time.Hour), "normal", "86400"},
	} {
		s := newPushServer(t)
		got := s.push(t, Notification{ID: "1", Title: "t", Priority: test.priority, Expires: test.expires})
		if u, ttl := got.header.Get("Urgency"), got.header.Get("TTL"); u != test.urgency || ttl != test.ttl {
			t.Errorf("%s: Urgency %q, TTL %q; want %q, %q", test.priority, u, ttl, test.urgency, test.ttl)
		}
		if topic := got.header.Get("Topic"); topic != "" {
			t.Errorf("Topic = %q, want none", topic)
		}
		checkVAPID(t, got.header.Get("Authorization"), s)
	}
}

// checkVAPID fails the test unless header is a token for s's origin from
// Nearhost, signed with the key it names.
func checkVAPID(t *testing.T, header string, s *pushServer) {
	t.Helper()
	token, key, ok := strings.Cut(strings.TrimPrefix(header, "vapid t="), ", k=")
	parts := strings.Split(token, ".")
	if !ok || len(parts) != 3 || key != s.public {
		t.Fatal("Authorization is not a VAPID token with the push key")
	}
	claims, err := base64.RawURLEncoding.DecodeString(parts[1])
	must(t, err)
	var got struct {
		Sub, Aud string
		Exp      int64
	}
	must(t, json.Unmarshal(claims, &got))
	if got.Sub != "https://nearhost.dev" || got.Aud != s.URL {
		t.Errorf("sub %q, aud %q; want https://nearhost.dev, %q", got.Sub, got.Aud, s.URL)
	}
	if left := time.Until(time.Unix(got.Exp, 0)); left <= 0 || left > 24*time.Hour {
		t.Errorf("the token lasts %v, want up to a day", left)
	}
	point, err := base64.RawURLEncoding.DecodeString(key)
	must(t, err)
	public := &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(point[1:33]), Y: new(big.Int).SetBytes(point[33:])}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	must(t, err)
	hash := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(public, hash[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("the token is not signed with the push key")
	}
}

func TestPushWithoutAClock(t *testing.T) {
	s := newPushServer(t)
	p := s.pusher(t)
	p.Now = nil
	outcome, err := p.Push(context.Background(), s.sub, Notification{ID: "1", Title: "t", Expires: time.Now().Add(time.Hour)})
	if outcome != Took || err != nil {
		t.Fatalf("Push = %d, %s; want Took", outcome, shown(err))
	}
	if ttl, _ := strconv.Atoi(s.only(t).header.Get("TTL")); ttl < 3500 || ttl > 3600 {
		t.Errorf("TTL = %d, want about an hour", ttl)
	}
}

func TestPushAfterExpiry(t *testing.T) {
	now := newClock().now()
	for _, expires := range []time.Time{now, now.Add(-time.Hour)} {
		s := newPushServer(t)
		outcome, err := s.pusher(t).Push(context.Background(), s.sub, Notification{ID: "1", Title: "t", Expires: expires})
		if outcome != Refused || err == nil || len(s.requests()) != 0 {
			t.Errorf("expired %v ago: Push = %d, %s with %d requests; want Refused and none", now.Sub(expires), outcome, shown(err), len(s.requests()))
		}
	}
}

// shown is err for a failure message, unless it holds the endpoint's secret.
func shown(err error) string {
	if err == nil {
		return "no error"
	}
	if strings.Contains(visible(safetext.Line(err.Error())), pushSecret[:8]) {
		return "an error holding the secret"
	}
	return strconv.Quote(err.Error())
}

// wantSafe fails the test unless err is fit to show: it has no part of the
// endpoint's secret, and is one short line. It doesn't print what it refuses.
func wantSafe(t *testing.T, err error) {
	t.Helper()
	switch text := err.Error(); {
	case strings.Contains(visible(safetext.Line(text)), pushSecret[:8]):
		t.Error("the error holds the endpoint's secret")
	case strings.ContainsFunc(text, unicode.IsControl) || !utf8.ValidString(text):
		t.Errorf("the error has control characters or bad UTF-8: %s", shown(err))
	case len(text) > 300:
		t.Errorf("the error is %d bytes: %s", len(text), shown(err))
	}
}

func TestPushOutcomes(t *testing.T) {
	for status, want := range map[int]Outcome{
		200: Took, 201: Took, 202: Took, 404: Gone, 410: Gone, 429: Retry, 500: Retry, 503: Retry, 400: Refused, 403: Refused,
	} {
		s := newPushServer(t)
		s.status, s.reply = status, "BadJwtToken"
		outcome, err := s.pusher(t).Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
		if outcome != want {
			t.Errorf("status %d: outcome %d, want %d", status, outcome, want)
		}
		if want == Took {
			if err != nil {
				t.Errorf("status %d: %s", status, shown(err))
			}
			continue
		}
		if err == nil {
			t.Errorf("status %d: no error", status)
			continue
		}
		wantSafe(t, err)
		if text := err.Error(); !strings.Contains(text, strconv.Itoa(status)) || !strings.Contains(text, "BadJwtToken") {
			t.Errorf("status %d: error %s, want the status and the reply", status, shown(err))
		}
	}
}

func TestPushQuotesLittleOfTheReply(t *testing.T) {
	for name, test := range map[string]struct{ reply, want string }{
		"long":           {strings.Repeat("a", 199) + strings.Repeat("é", 4000), strings.Repeat("a", 199)},
		"escapes":        {"no\x1b]52;c;x\a\r\nreason\xff", "no]52;c;x  reason"},
		"whole endpoint": {"no such subscription: ENDPOINT", ""},
		"token alone":    {"unknown token " + pushSecret, ""},
		"token late":     {strings.Repeat("a", 190) + pushSecret, ""},
		"control within": {"unknown secr\x01et-device-token", ""},
		"joiner within":  {"unknown secr\u200det-device-token", ""},
		"truncated":      {"unknown token " + pushSecret[:8] + "...", ""},
		"empty":          {"", ""},
	} {
		s := newPushServer(t)
		s.status, s.reply = 400, strings.ReplaceAll(test.reply, "ENDPOINT", s.sub.Endpoint)
		_, err := s.pusher(t).Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		wantSafe(t, err)
		want := "the push service answered 400 Bad Request"
		if test.want != "" {
			want += ": " + test.want
		}
		if err.Error() != want {
			t.Errorf("%s: error %s, want %q", name, shown(err), want)
		}
	}
}

// A push service's address can hold its secret in the query, as Microsoft's do.
func TestPushHidesASecretInTheQuery(t *testing.T) {
	s := newPushServer(t)
	s.sub.Endpoint = s.URL + "/w/?token=" + pushSecret + "%2b"
	for _, reply := range []string{pushSecret + "%2b is unknown", pushSecret + "+ is unknown"} {
		s.status, s.reply = 403, reply
		_, err := s.pusher(t).Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
		if err == nil {
			t.Fatal("no error")
		}
		wantSafe(t, err)
	}
}

func TestPushThatCantConnect(t *testing.T) {
	s := newPushServer(t)
	p := s.pusher(t)
	s.Close()
	outcome, err := p.Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
	if outcome != Retry || err == nil {
		t.Fatalf("Push = %d, %s; want Retry", outcome, shown(err))
	}
	wantSafe(t, err)
}

// A service's redirect or reply that the client can't read is quoted in the
// client's own error, which must not be passed on.
func TestPushDoesNotQuoteAReplyItCantRead(t *testing.T) {
	const unreadable = "the push service couldn't be reached or gave a reply Nearhost can't read"
	badLocation := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "://"+pushSecret)
			w.WriteHeader(status)
		}
	}
	raw := func(reply string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			io.WriteString(conn, reply)
		}
	}
	for name, test := range map[string]struct {
		handler http.HandlerFunc
		outcome Outcome
		want    string
	}{
		"302, bad Location":  {badLocation(302), Refused, "the push service answered 302 Found"},
		"307, bad Location":  {badLocation(307), Refused, "the push service answered 307 Temporary Redirect"},
		"malformed response": {raw(pushSecret + "\r\n\r\n"), Retry, unreadable},
		"malformed status":   {raw("HTTP/1.1 " + pushSecret + "\r\n\r\n"), Retry, unreadable},
		"malformed header":   {raw("HTTP/1.1 201 Created\r\n" + pushSecret + "\r\n\r\n"), Retry, unreadable},
	} {
		s := newPushServer(t)
		s.Config.Handler = test.handler
		outcome, err := s.pusher(t).Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
		if outcome != test.outcome || err == nil || err.Error() != test.want {
			t.Errorf("%s: Push = %d, %s; want %d, %q", name, outcome, shown(err), test.outcome, test.want)
		}
		if err != nil {
			wantSafe(t, err)
		}
	}
}

// A failure from before any reply holds nothing the service said, so it is
// told.
func TestPushSaysWhyItCantReachAService(t *testing.T) {
	for name, test := range map[string]struct {
		change func(s *pushServer, p *Pusher)
		want   string
	}{
		"closed":            {func(s *pushServer, _ *Pusher) { s.Close() }, "dial"},
		"unknown authority": {func(_ *pushServer, p *Pusher) { p.Client = NewPushClient() }, "certificate"},
	} {
		s := newPushServer(t)
		p := s.pusher(t)
		test.change(s, p)
		outcome, err := p.Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
		if outcome != Retry || err == nil {
			t.Fatalf("%s: Push = %d, %s; want Retry", name, outcome, shown(err))
		}
		wantSafe(t, err)
		if text := err.Error(); !strings.HasPrefix(text, "couldn't reach the push service: ") || !strings.Contains(text, test.want) {
			t.Errorf("%s: error %s, want it to say %q", name, shown(err), test.want)
		}
	}
}

// Which of the client's timers ends a request is chance, and each words it
// differently, so a timeout has words of its own. A push that was called off
// did not time out.
func TestPushThatTimesOut(t *testing.T) {
	const late = "the push service didn't answer in time"
	s := newPushServer(t)
	stalled := make(chan struct{})
	s.Config.Handler = http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stalled })
	defer close(stalled) // lets the server close
	short := s.pusher(t)
	short.Client.(*http.Client).Timeout = 100 * time.Millisecond
	expired, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer stop()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, test := range map[string]struct {
		p    *Pusher
		ctx  context.Context
		want string
	}{
		"the client's timeout":   {short, context.Background(), late},
		"the context's deadline": {s.pusher(t), expired, late},
		"cancelled":              {s.pusher(t), cancelled, "the push service couldn't be reached or gave a reply Nearhost can't read"},
	} {
		outcome, err := test.p.Push(test.ctx, s.sub, Notification{ID: "1", Title: "t"})
		if outcome != Retry || err == nil || err.Error() != test.want {
			t.Errorf("%s: Push = %d, %s; want Retry, %q", name, outcome, shown(err), test.want)
		}
	}
}

func TestPushWithoutKeys(t *testing.T) {
	s := newPushServer(t)
	p := s.pusher(t)
	p.Keys = func() (string, string, error) { return "", "", errors.New("no keys") }
	outcome, err := p.Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
	if outcome != Refused || err == nil || len(s.requests()) != 0 {
		t.Errorf("Push = %d, %s with %d requests; want Refused and none", outcome, shown(err), len(s.requests()))
	}
}

// A subscription that can't be encrypted for never reaches the network, so
// trying again would not help.
func TestPushWithBadSubscriptionKeys(t *testing.T) {
	s := newPushServer(t)
	p := s.pusher(t)
	sub := s.sub
	sub.P256dh = "AAAA"
	outcome, err := p.Push(context.Background(), sub, Notification{ID: "1", Title: "t"})
	if outcome != Refused || err == nil || len(s.requests()) != 0 {
		t.Fatalf("Push = %d, %s with %d requests; want Refused and none", outcome, shown(err), len(s.requests()))
	}
	wantSafe(t, err)
}

// Endpoints read from the file aren't checked again, so Push checks.
func TestPushRefusesABadEndpoint(t *testing.T) {
	s := newPushServer(t)
	p := s.pusher(t)
	p.check = nil
	outcome, err := p.Push(context.Background(), s.sub, Notification{ID: "1", Title: "t"})
	if outcome != Refused || len(s.requests()) != 0 {
		t.Errorf("Push = %d with %d requests; want Refused and none", outcome, len(s.requests()))
	}
	if m, ok := report.As(err); !ok || m.Code != report.NotifyInvalid {
		t.Fatalf("error %s, want notify.invalid", shown(err))
	}
	wantSafe(t, err)
}

func TestPushFollowsNoRedirect(t *testing.T) {
	second := newPushServer(t)
	redirect := http.RedirectHandler(second.URL+"/elsewhere", http.StatusFound)
	over, plain := httptest.NewTLSServer(redirect), httptest.NewServer(redirect)
	defer over.Close()
	defer plain.Close()
	own := second.pusher(t)
	// With no Client of its own a Pusher must not follow either. The default
	// transport trusts no test server, so that one is asked over plain HTTP.
	none := second.pusher(t)
	none.Client = nil
	// Nor with a Client that would, which is left as the caller had it.
	given := second.pusher(t)
	followsByDefault := &http.Client{Transport: second.Client().Transport}
	given.Client = followsByDefault
	for name, test := range map[string]struct {
		p     *Pusher
		first string
	}{"NewPushClient": {own, over.URL}, "no client": {none, plain.URL}, "a plain client": {given, over.URL}} {
		sub := second.sub
		sub.Endpoint = test.first + "/push/" + pushSecret
		outcome, err := test.p.Push(context.Background(), sub, Notification{ID: "1", Title: "t"})
		if outcome != Refused || err == nil || !strings.Contains(err.Error(), "302") {
			t.Fatalf("%s: Push = %d, %s; want Refused for the 302", name, outcome, shown(err))
		}
		wantSafe(t, err)
	}
	if n := len(second.requests()); n != 0 {
		t.Errorf("the second server got %d requests", n)
	}
	if followsByDefault.CheckRedirect != nil {
		t.Error("the caller's client was changed")
	}
}

func TestNewPushClient(t *testing.T) {
	if got := NewPushClient().Timeout; got != 10*time.Second {
		t.Errorf("timeout %v, want 10s", got)
	}
}
