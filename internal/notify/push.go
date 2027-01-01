package notify

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"

	"github.com/nearhost/nearhost/internal/safetext"
)

// Payload is the JSON a push carries. The app's service worker reads it.
type Payload struct {
	V        int       `json:"v"` // 1
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Body     string    `json:"body,omitempty"`
	Cut      bool      `json:"cut,omitempty"` // Body is shorter than the record's, or Link was left out
	Link     string    `json:"link,omitempty"`
	Priority Priority  `json:"priority"`
	App      string    `json:"app,omitempty"`
	Key      string    `json:"key,omitempty"`
	Source   Source    `json:"source"`
	Core     string    `json:"core"`
	Approval string    `json:"approval,omitempty"`
	Created  time.Time `json:"created"`
}

// Outcome is what became of one push.
type Outcome int

// The outcomes.
const (
	Took    Outcome = iota // the push service took it
	Gone                   // the subscription is no more: forget it
	Retry                  // the service could not be reached, or asks for later
	Refused                // trying again would not help
)

const (
	// maxPayload is the most JSON a push carries, in bytes. A push service
	// takes 4096, which also hold what encryption adds.
	maxPayload = 3800
	// pushTTL is how long a push service holds a push for a device that is
	// away, when the notification doesn't expire.
	pushTTL = 24 * time.Hour
	// subscriber is who a push service may contact about these pushes.
	subscriber = "https://nearhost.dev"
	// maxReply is as much of a push service's reply as is read, and maxQuote
	// as much of it as an error repeats.
	maxReply = 4096
	maxQuote = 200
	// secretStart is how much of a secret's start is enough to hide the text
	// that holds it.
	secretStart = 8
)

// Pusher encrypts notifications and sends them to push services.
type Pusher struct {
	Client webpush.HTTPClient // nil is NewPushClient's
	Keys   func() (public, private string, err error)
	Now    func() time.Time // nil is time.Now

	check func(endpoint string) error // nil is CheckEndpoint; tests replace it
}

// pusher makes one push. It gives an error with every outcome but Took, in words
// fit to show and without the endpoint.
type pusher interface {
	Push(context.Context, Subscription, Notification) (Outcome, error)
}

// pushWithin is how long one push may take in all.
const pushWithin = 10 * time.Second

const (
	// directWithin is how long the push service has to answer this core before
	// the other one is asked too, and relayWithin how long that one then has.
	// Both fit into the time in which a sender hears.
	directWithin = 5 * time.Second
	relayWithin  = 4 * time.Second
)

// ErrNoAnswer is the cause of the end of a context that gave the other core so
// long to answer. A caller that gave up has another.
var ErrNoAnswer = errors.New("the other core didn't answer in time")

// RelayPusher pushes directly, and asks the other core when that gives Retry,
// or hasn't ended within directWithin: then the two go on beside each other.
// Without one it is Direct alone.
type RelayPusher struct {
	Direct interface {
		Push(context.Context, Subscription, Notification) (Outcome, error)
	}
	Peer func(ctx context.Context, sub Subscription, n Notification) (Outcome, error) // nil when not linked
}

// Push sends n to sub once from each core at most, and returns as soon as the
// push service has taken one. What the other core says counts only for that, or
// if the subscription has ended: this one can still try again after all else.
// The direct push is never given up for the other, as the push service may have
// taken it by then.
func (p RelayPusher) Push(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
	if p.Peer == nil {
		return p.Direct.Push(ctx, sub, n)
	}
	type result struct {
		outcome Outcome
		err     error
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	direct, relayed := make(chan result, 1), make(chan result, 1)
	go func() {
		outcome, err := p.Direct.Push(ctx, sub, n)
		direct <- result{outcome, err}
	}()
	asked := false
	ask := func() {
		if asked {
			return
		}
		asked = true
		go func() {
			ctx, cancel := context.WithTimeoutCause(ctx, relayWithin, ErrNoAnswer)
			defer cancel()
			outcome, err := p.Peer(ctx, sub, n)
			relayed <- result{outcome, err}
		}()
	}
	slow := time.NewTimer(directWithin)
	defer slow.Stop()
	var here, there *result // once each has ended
	for here == nil || there == nil {
		select {
		case r := <-direct:
			if r.outcome != Retry || ctx.Err() != nil {
				return r.outcome, r.err
			}
			here = &r
			ask()
		case r := <-relayed:
			if r.outcome == Took {
				return Took, nil
			}
			there = &r
		case <-slow.C:
			ask()
		}
	}
	if there.outcome == Gone {
		return Gone, there.err
	}
	return here.outcome, here.err
}

// pushTransport makes the calls to push services; nil for http.DefaultTransport.
// The e2e build stands in one that reaches none.
var pushTransport http.RoundTripper

// NewPushClient returns the client pushes are sent with. It follows no
// redirect, which would send the push to an address nobody has checked.
func NewPushClient() *http.Client {
	return &http.Client{
		Timeout:       pushWithin,
		Transport:     pushTransport,
		CheckRedirect: noRedirect,
	}
}

// noRedirect is an http.Client's CheckRedirect that follows none: the client
// returns the redirect as the reply.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// watched notes what became of a request: whether it got as far as being
// sent, which tells a network that failed from a push that could not be made,
// and the status of the reply, which the client's error does not tell.
type watched struct {
	client webpush.HTTPClient
	sent   bool
	status int // 0 until a reply arrives
}

func (w *watched) Do(r *http.Request) (*http.Response, error) {
	w.sent = true
	client := w.client
	// A redirect would send the push to an address nobody has checked, so a
	// copy of the client follows none, whatever the caller's would do.
	// The client fails on a redirect it can't parse before CheckRedirect is
	// asked, so the status is seen at the transport.
	if c, ok := client.(*http.Client); ok {
		base := c.Transport
		if base == nil {
			base = http.DefaultTransport
		}
		seen := *c
		seen.CheckRedirect = noRedirect
		seen.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			resp, err := base.RoundTrip(r)
			if err == nil {
				w.status = resp.StatusCode
			}
			return resp, err
		})
		client = &seen
	}
	return client.Do(r)
}

// roundTrip is a function as an http.RoundTripper.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Push sends n to sub once. The error says why it was not taken, in words fit
// to show the user: it never holds the endpoint, which is a secret.
func (p *Pusher) Push(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
	check := p.check
	if check == nil {
		check = CheckEndpoint
	}
	if err := check(sub.Endpoint); err != nil {
		return Refused, err
	}
	ttl := pushTTL
	if !n.Expires.IsZero() {
		now := p.Now
		if now == nil {
			now = time.Now
		}
		left := n.Expires.Sub(now())
		if left <= 0 {
			return Refused, errors.New("the notification has expired")
		}
		ttl = min(left, pushTTL)
	}
	public, private, err := p.Keys()
	if err != nil {
		return Refused, err
	}
	data, err := payload(n)
	if err != nil {
		return Refused, err
	}
	urgency := webpush.UrgencyNormal
	if n.Priority == High {
		urgency = webpush.UrgencyHigh
	}
	client := &watched{client: p.Client}
	if client.client == nil {
		client.client = NewPushClient()
	}
	// No Topic: iOS ignored it.
	resp, err := webpush.SendNotificationWithContext(ctx, data,
		&webpush.Subscription{Endpoint: sub.Endpoint, Keys: webpush.Keys{Auth: sub.Auth, P256dh: sub.P256dh}},
		&webpush.Options{
			HTTPClient:      client,
			Subscriber:      subscriber,
			TTL:             int(ttl / time.Second),
			Urgency:         urgency,
			VAPIDPublicKey:  public,
			VAPIDPrivateKey: private,
		})
	if err != nil {
		if client.status != 0 {
			return answered(client.status, "")
		}
		// The HTTP client's errors name the URL, so only their cause is kept.
		var withURL *url.Error
		if errors.As(err, &withURL) {
			err = withURL.Err
		}
		if !client.sent {
			return Refused, failed("couldn't make the push", quote(err.Error(), sub.Endpoint))
		}
		// The client words a timeout according to which of its timers ended
		// the request, so none of its words are used.
		if timedOut(err) {
			return Retry, errors.New("the push service didn't answer in time")
		}
		if !beforeReply(err) {
			return Retry, errors.New("the push service couldn't be reached or gave a reply Nearhost can't read")
		}
		return Retry, failed("couldn't reach the push service", quote(err.Error(), sub.Endpoint))
	}
	defer resp.Body.Close()
	// What can't be read is left out: the status says enough.
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	return answered(resp.StatusCode, quote(string(reply), sub.Endpoint))
}

// answered is what a reply with status means for the push; text is what the
// service said, fit to show, or "".
func answered(status int, text string) (Outcome, error) {
	if status >= 200 && status < 300 {
		return Took, nil
	}
	outcome := Refused
	switch {
	case status == http.StatusNotFound, status == http.StatusGone:
		outcome = Gone
	case status == http.StatusTooManyRequests, status >= 500:
		outcome = Retry
	}
	// The status line's own words are the server's, so they are not used.
	return outcome, failed(fmt.Sprintf("the push service answered %d %s", status, http.StatusText(status)), text)
}

// failed is the error for what happened, with its detail if there is any.
func failed(what, detail string) error {
	if detail != "" {
		what += ": " + detail
	}
	return errors.New(what)
}

// timedOut reports whether err is a wait that ran out. A push that was called
// off is not one.
func timedOut(err error) bool {
	var timeout net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}

// beforeReply reports whether err arose before any reply, so that it can
// quote nothing the server sent as one. Other causes can, such as the client's
// "malformed HTTP response".
func beforeReply(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	var certificate *tls.CertificateVerificationError
	return errors.As(err, &op) && op.Op == "dial" || errors.As(err, &dns) || errors.As(err, &certificate)
}

// quote makes text from outside fit for an error: one printable line of at
// most maxQuote bytes, or "" if it repeats the secret of endpoint.
func quote(text, endpoint string) string {
	clean := safetext.Line(strings.ToValidUTF8(text, ""))
	// Cleaning can rejoin a secret split by a control character, and what
	// doesn't show can split one too.
	if holdsSecret(text, endpoint) || holdsSecret(visible(clean), endpoint) {
		return ""
	}
	// Drops the character the limit fell within.
	return strings.ToValidUTF8(clean[:min(len(clean), maxQuote)], "")
}

// holdsSecret reports whether text repeats a secret part of endpoint, the end
// of its path or a value of its query, or as much of the start of one as
// secretStart bytes.
func holdsSecret(text, endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil {
		return true
	}
	secrets := []string{path.Base(u.EscapedPath()), path.Base(u.Path)}
	for _, field := range strings.Split(u.RawQuery, "&") {
		_, value, _ := strings.Cut(field, "=")
		secrets = append(secrets, value) // as written
	}
	for _, values := range u.Query() { // and decoded
		secrets = append(secrets, values...)
	}
	// A shorter one is a fixed word of the service's, such as "w".
	return slices.ContainsFunc(secrets, func(s string) bool {
		return len(s) >= secretStart && strings.Contains(text, s[:secretStart])
	})
}

// payload is n as a push carries it, in at most maxPayload bytes. The body is
// cut to make room, measured as JSON, which escapes some characters into
// several bytes. A link can't be cut, so one that leaves no room even beside
// an empty body is left out and the payload marked cut: the app still has it
// in the history. It is an error if the rest is too large by itself.
func payload(n Notification) ([]byte, error) {
	p := Payload{
		V: 1, ID: n.ID, Title: n.Title, Body: n.Body, Link: n.Link, Priority: n.Priority, App: n.App,
		Key: n.Key, Source: n.Source, Core: n.Core, Approval: n.Approval, Created: n.Created,
	}
	data, err := json.Marshal(p)
	if err != nil || len(data) <= maxPayload {
		return data, err
	}
	// It marshalled once, so it does again.
	over := func() bool {
		data, _ = json.Marshal(p)
		return len(data) > maxPayload
	}
	body := []rune(n.Body)
	// cutTo keeps the first k characters of the body.
	cutTo := func(k int) bool {
		p.Body, p.Cut = string(body[:k])+"…", true
		return over()
	}
	if len(body) > 0 {
		cutTo(0)
	}
	left := false // the link was left out
	if over() && p.Link != "" {
		p.Link, left = "", true
	}
	p.Body, p.Cut = n.Body, left
	if len(body) > 0 && over() {
		// The first length that is too long; the one before it fits.
		long := sort.Search(len(body), cutTo)
		cutTo(max(long-1, 0))
	}
	if over() {
		return nil, errors.New("the notification is too large to push")
	}
	return data, nil
}
