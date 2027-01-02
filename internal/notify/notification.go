// Package notify holds the notifications a core keeps for its user: the
// records, the rules a sender's fields must meet, and their history on disk.
package notify

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// Priority says how much a notification matters.
type Priority string

// The priorities. A Low notification is listed without a push, unless it is the
// first with its key since one that was pushed: then it says that what that one
// told of is over.
const (
	Low    Priority = "low"
	Normal Priority = "normal"
	High   Priority = "high"
)

// SourceKind says what sort of sender made a notification.
type SourceKind string

// The kinds of sender.
const (
	FromNearhost SourceKind = "nearhost"
	FromMachine  SourceKind = "machine"
	FromToken    SourceKind = "token"
)

// known reports whether k is one of those.
func (k SourceKind) known() bool { return k == FromNearhost || k == FromMachine || k == FromToken }

// Source is who sent a notification. The core sets it, never the sender.
type Source struct {
	Kind SourceKind `json:"kind"`
	Name string     `json:"name"` // the machine or token; for Nearhost, this machine
}

// Reason says why a notification reached no device.
type Reason string

// The reasons.
const (
	ReasonDelivered    Reason = "" // it did reach one
	ReasonLow          Reason = "low"
	ReasonMuted        Reason = "muted"
	ReasonNoDevices    Reason = "no-devices"
	ReasonNotNetworked Reason = "not-networked"
	ReasonPushFailed   Reason = "push-failed"
	ReasonPending      Reason = "pending"
)

var reasons = []Reason{ReasonDelivered, ReasonLow, ReasonMuted, ReasonNoDevices, ReasonNotNetworked, ReasonPushFailed, ReasonPending}

// MaxRequest bounds the body of a request to send a notification. Some senders
// write each character outside ASCII as \u escapes, 12 bytes for an emoji, so
// the longest fields come to 77 KB: 4,000 characters of body, 2,048 of link,
// 200 of title and 64 each of app and key, and the ID and the JSON round them.
const MaxRequest = 128 << 10

// Input is what a sender gives, and the JSON it is sent as. A field this core
// doesn't know is ignored, so that an older core accepts a newer sender, and so
// is a source: how a notification arrived says who sent it.
type Input struct {
	ID       string   `json:"id,omitempty"`
	Title    string   `json:"title"`
	Body     string   `json:"body,omitempty"`
	Link     string   `json:"link,omitempty"`
	Priority Priority `json:"priority,omitempty"` // "" is Normal
	App      string   `json:"app,omitempty"`
	Key      string   `json:"key,omitempty"`
}

// Notification is one record of the history.
type Notification struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	Body      string    `json:"body,omitempty"`
	Link      string    `json:"link,omitempty"`
	Priority  Priority  `json:"priority"`
	App       string    `json:"app,omitempty"`
	Key       string    `json:"key,omitempty"`
	Source    Source    `json:"source"`
	Core      string    `json:"core"`               // config.ID of the core it was made on
	Event     string    `json:"event,omitempty"`    // Nearhost's own event row, one of EventRows
	Approval  string    `json:"approval,omitempty"` // the request it is about
	Expires   time.Time `json:"expires,omitzero"`   // no push after this
	Created   time.Time `json:"created"`
	Read      bool      `json:"read"`
	Delivered int       `json:"delivered"`        // devices a push service took it for, or that showed it
	Reason    Reason    `json:"reason,omitempty"` // why Delivered is 0, see Task 4
}

// The longest a sender's fields may be, in characters.
const (
	maxTitle = 200
	maxBody  = 4000
	maxName  = 64 // an app or a key
	maxLink  = 2048
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)

// Clean applies the rules for a sender's fields and returns them ready to
// keep: text made safe to print, a title or body over its limit cut with "…"
// (a cut alert beats a lost one), a priority, and an ID made up when the
// sender gave none. It refuses the rest with a notify.invalid error, which
// never repeats a link or ID, as either may hold a secret.
func Clean(in Input) (Input, error) {
	in.Title = safetext.Line(in.Title)
	if Blank(in.Title) {
		return Input{}, report.Errorf(report.NotifyInvalid, "A notification needs a title.")
	}
	in.Title = cut(in.Title, maxTitle)
	in.Body = cut(safetext.Lines(in.Body), maxBody)
	in.App = shorten(safetext.Line(in.App), maxName)
	if strings.EqualFold(visible(in.App), "nearhost") {
		return Input{}, report.Errorf(report.NotifyInvalid, "The app name Nearhost is kept for Nearhost's own notifications.")
	}
	in.Key = shorten(safetext.Line(in.Key), maxName)

	in.Link = strings.TrimSpace(in.Link)
	if utf8.RuneCountInString(in.Link) > maxLink {
		return Input{}, report.Errorf(report.NotifyInvalid, "The link is over %d characters.", maxLink)
	}
	if in.Link != "" && !goodLink(in.Link) {
		return Input{}, report.Errorf(report.NotifyInvalid, "The link must be an http or https address without a user name, or a path starting with one /.")
	}

	switch in.Priority {
	case "":
		in.Priority = Normal
	case Low, Normal, High:
	default:
		return Input{}, report.Errorf(report.NotifyInvalid, "The priority must be low, normal or high.")
	}

	switch {
	case in.ID == "":
		in.ID = newID()
	case !idPattern.MatchString(in.ID):
		return Input{}, report.Errorf(report.NotifyInvalid, "The ID must be 1 to 64 letters, digits, dots, underscores, colons or hyphens.")
	}
	return in, nil
}

// newID makes up an ID.
func newID() string {
	b := make([]byte, 16)
	rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// invisible are the characters that show as nothing: spaces, format characters
// (joiners among them) and the rest of Unicode's default-ignorable ones, such
// as variation selectors and Hangul fillers.
var invisible = []*unicode.RangeTable{
	unicode.White_Space, unicode.Cf, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point,
}

// visible returns s without its invisible characters: what is left is what a
// reader can tell apart, so a title of nothing else is blank and
// "Near\u200dhost" is Nearhost.
func visible(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, invisible...) {
			return -1
		}
		return r
	}, s)
}

// Blank reports whether s has nothing in it to see, which Clean refuses as a
// title.
func Blank(s string) bool { return visible(safetext.Line(s)) == "" }

// TakesLink reports whether link is one Clean takes, for a sender whose
// notification should go without its link rather than be refused.
func TakesLink(link string) bool {
	link = strings.TrimSpace(link)
	return utf8.RuneCountInString(link) <= maxLink && goodLink(link)
}

// OpensLink reports whether link is one a client may open. It can be longer than
// what TakesLink allows a sender, with a core's address in front: see SeenFrom.
func OpensLink(link string) bool { return goodLink(strings.TrimSpace(link)) }

// goodLink reports whether link is safe to open from a notification: an http
// or https address with a host and no user, or a path in the app. The host
// must be ASCII once percent-decoded, so that a look-alike is not opened; its
// xn-- form is allowed, as it shows what it is. Browsers
// read a backslash as a slash and drop tabs and line breaks, so either could
// turn a path into another site's address: both are refused.
func goodLink(link string) bool {
	if safetext.Clean(link) != link || strings.ContainsAny(link, "\t\r\n\\") {
		return false
	}
	if strings.HasPrefix(link, "/") {
		return !strings.HasPrefix(link, "//")
	}
	u, err := url.Parse(link)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil &&
		!strings.ContainsFunc(u.Host, func(r rune) bool { return r > unicode.MaxASCII })
}

// isPath reports whether link is a path in the app that is safe to open.
func isPath(link string) bool { return strings.HasPrefix(link, "/") && goodLink(link) }

// cut returns s in at most n characters, the last being "…" when some had to
// go.
func cut(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// shorten returns the first n characters of s, without a space left at the
// end. An app and a key are names to match, so they get no "…".
func shorten(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n]))
}
