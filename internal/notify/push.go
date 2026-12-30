package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	Cut      bool      `json:"cut,omitempty"` // Body is shorter than the record's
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
)

// Pusher encrypts notifications and sends them to push services.
type Pusher struct {
	Client webpush.HTTPClient // nil is NewPushClient's
	Keys   func() (public, private string, err error)
	Now    func() time.Time

	check func(endpoint string) error // nil is CheckEndpoint; tests replace it
}

// NewPushClient returns the client pushes are sent with. It follows no
// redirect, which would send the push to an address nobody has checked.
func NewPushClient() *http.Client {
	return &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// asked notes whether a request got as far as being sent, which tells a
// network that failed from a push that could not be made.
type asked struct {
	client webpush.HTTPClient
	sent   bool
}

func (a *asked) Do(r *http.Request) (*http.Response, error) {
	a.sent = true
	return a.client.Do(r)
}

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
		if ttl = n.Expires.Sub(p.Now()); ttl <= 0 {
			return Refused, errors.New("the notification has expired")
		}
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
	client := &asked{client: p.Client}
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
		// The HTTP client's errors name the URL, so only their cause is kept.
		var withURL *url.Error
		if errors.As(err, &withURL) {
			err = withURL.Err
		}
		if !client.sent {
			return Refused, fmt.Errorf("couldn't make the push: %s", quote(err.Error()))
		}
		return Retry, fmt.Errorf("couldn't reach the push service: %s", quote(err.Error()))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return Took, nil
	}

	outcome := Refused
	switch {
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusGone:
		outcome = Gone
	case resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		outcome = Retry
	}
	// The status line's own words are the server's, so they are not used.
	message := fmt.Sprintf("the push service answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	// What can't be read is left out: the status says enough.
	reply, _ := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if text := quote(string(reply)); text != "" && !holdsSecret(string(reply), sub.Endpoint) {
		message += ": " + text
	}
	return outcome, errors.New(message)
}

// quote makes text from outside fit for an error: one printable line of at
// most maxQuote bytes.
func quote(text string) string {
	text = safetext.Line(strings.ToValidUTF8(text, ""))
	text = text[:min(len(text), maxQuote)]
	// Drops the character the limit fell within.
	return strings.ToValidUTF8(text, "")
}

// holdsSecret reports whether text repeats the secret part of endpoint: the
// end of its path, or a value of its query.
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
	// A short one is a fixed word of the service's, such as "w".
	return slices.ContainsFunc(secrets, func(s string) bool { return len(s) >= 8 && strings.Contains(text, s) })
}

// payload is n as a push carries it, in at most maxPayload bytes. The body is
// cut to make room, measured as JSON, which escapes some characters into
// several bytes. A link can't be cut, so one that leaves no room even beside
// an empty body is left out: the app still has it in the history.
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
	if over() {
		p.Link = ""
	}
	p.Body, p.Cut = n.Body, false
	if len(body) > 0 && over() {
		// The first length that is too long; the one before it fits.
		long := sort.Search(len(body), cutTo)
		cutTo(max(long-1, 0))
	}
	return json.Marshal(p)
}
