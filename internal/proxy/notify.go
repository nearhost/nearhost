package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// Sender takes the notifications that scripts and apps on the network send at
// the network host.
type Sender interface {
	// Check returns the name of a sender's token, and false for any other.
	Check(token string) (string, bool)
	// Send may wait some seconds for the devices; the delivery goes on when
	// ctx ends.
	Send(ctx context.Context, src notify.Source, in notify.Input) (notify.Result, error)
}

// senderHandle wraps what SetSender stored, as atomic.Pointer needs a
// concrete type.
type senderHandle struct {
	s Sender
}

// sender holds what SetSender stored last, nil while nothing is set. It is
// package-level, as api is.
var sender atomic.Pointer[senderHandle]

// SetSender sets what takes the notifications sent at the network host, or
// clears it with nil: then every send is refused.
func SetSender(s Sender) {
	if s == nil {
		sender.Store(nil)
		return
	}
	sender.Store(&senderHandle{s: s})
}

// apiSendPath is where the API takes a notification, for a sender's token
// alone.
const apiSendPath = apiPrefix + "/v1/notifications"

// ntfyPath is where notifications are taken in ntfy's format, so that a tool
// that sends to ntfy needs only a new address and token.
const ntfyPath = "/ntfy"

// isNtfyPath reports whether the escaped path p is ntfyPath or below it.
func isNtfyPath(p string) bool {
	return p == ntfyPath || strings.HasPrefix(p, ntfyPath+"/")
}

// sendAs returns what takes a notification sent with token, and the source it
// is from, which nothing else in the request can set.
func sendAs(token string) (Sender, notify.Source, error) {
	h := sender.Load()
	if h == nil {
		return nil, notify.Source{}, report.Errorf(report.CoreNotRunning, "Nearhost is starting or stopping, so it can't take the notification.")
	}
	name, ok := h.s.Check(token)
	if !ok {
		return nil, notify.Source{}, report.Errorf(report.ProxyAPISignIn, "A notification needs a token that Nearhost made for its sender.").
			Because("The request has none, or one that Nearhost doesn't know.")
	}
	return h.s, notify.Source{Kind: notify.FromToken, Name: name}, nil
}

// readSend reads the body of a send. tooBig is whether it is over
// notify.MaxRequest.
func readSend(w http.ResponseWriter, r *http.Request) (body []byte, tooBig bool, err error) {
	body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, notify.MaxRequest))
	var over *http.MaxBytesError
	return body, errors.As(err, &over), err
}

// retryLater says in Retry-After when to send again, if err is about a limit.
func retryLater(w http.ResponseWriter, err error) {
	if seconds := notify.RetryAfter(err); seconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
}

// serveAPISend answers POST /api/v1/notifications at the network host: it
// takes the body the agents' route takes, and gives its answer. Only a
// sender's token, as a bearer token, may send. Errors are problems.
func serveAPISend(w http.ResponseWriter, r *http.Request) {
	token, _ := bearerToken(r)
	s, src, err := sendAs(token)
	if err != nil {
		report.WriteProblem(w, report.From(err), nil)
		return
	}
	if !isJSON(r) {
		report.WriteProblem(w, report.Errorf(report.ProxyAPIWriteRefused, "The notification was refused").
			Because("It must be sent as JSON, with a Content-Type of application/json."), nil)
		return
	}
	body, tooBig, err := readSend(w, r)
	if tooBig {
		report.WriteProblem(w, report.Errorf(report.ControlBadRequest, "the request is over %d KiB", notify.MaxRequest>>10).Wrap(err), nil)
		return
	}
	var in notify.Input
	if err == nil {
		err = json.Unmarshal(body, &in)
	}
	if err != nil {
		report.WriteProblem(w, report.Errorf(report.ControlBadRequest, `the body must be JSON like {"title": "Build done"}: %s`, err).Wrap(err), nil)
		return
	}
	result, err := s.Send(r.Context(), src, in)
	if err != nil {
		// A sender that hung up hears nothing.
		if r.Context().Err() == nil {
			retryLater(w, err)
			report.WriteProblem(w, report.From(err), nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// writeJSON answers status with v, which always marshals.
func writeJSON(w http.ResponseWriter, status int, v any) {
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

// ntfyTopic is what a topic may be, as in ntfy.
var ntfyTopic = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)

// ntfyMessage is a message in ntfy's format, as either of its forms gives it.
type ntfyMessage struct {
	topic, title, text, click string
	priority                  int // 1 to 5, as ntfy has them
	delayed                   bool
}

// ntfyReply is the answer to a message taken, as ntfy gives it.
type ntfyReply struct {
	ID       string `json:"id"`
	Time     int64  `json:"time"`
	Event    string `json:"event"`
	Topic    string `json:"topic"`
	Title    string `json:"title"`
	Message  string `json:"message"`
	Priority int    `json:"priority"`
}

// ntfyError is an error as ntfy gives it. Code is ntfy's own: the status and
// two digits more.
type ntfyError struct {
	Code  int    `json:"code"`
	HTTP  int    `json:"http"`
	Error string `json:"error"`
}

// ntfyRefuse answers with an error in ntfy's form.
func ntfyRefuse(w http.ResponseWriter, status int, text string) {
	writeJSON(w, status, ntfyError{Code: status*100 + 1, HTTP: status, Error: text})
}

// ntfyFail answers err in ntfy's form, with the status of its code.
func ntfyFail(w http.ResponseWriter, err error) {
	m := report.From(err)
	status := http.StatusInternalServerError
	if e, ok := report.Lookup(m.Code); ok && e.Status != 0 {
		status = e.Status
	}
	retryLater(w, err)
	text := m.Title
	if m.Why != "" {
		text += " " + m.Why
	}
	ntfyRefuse(w, status, text)
}

// serveNtfy answers a request for ntfyPath or below, at the network host
// alone: elsewhere there is nothing there. It takes both of ntfy's forms: JSON
// posted to /ntfy, and text sent to /ntfy/<topic> with the rest in headers.
// Only a sender's token may send, as a bearer token or, with any user name, as
// the password of basic auth; no cookie counts. The topic becomes the
// notification's app.
//
// Nearhost has no use for tags, actions and the like, so it ignores them. It
// refuses a delayed message, which would be wrong to send at once.
func (h *Home) serveNtfy(w http.ResponseWriter, r *http.Request) {
	if !h.atNetworkHost(r) {
		refuse(w, r, report.ProxyNotFound, http.StatusNotFound)
		return
	}
	setAPIHeaders(w.Header())
	topic := strings.TrimPrefix(strings.TrimPrefix(r.URL.EscapedPath(), ntfyPath), "/")
	asText := topic != ""
	if r.Method != http.MethodPost && !(asText && r.Method == http.MethodPut) {
		allow := "POST"
		if asText {
			allow = "POST, PUT"
		}
		w.Header().Set("Allow", allow)
		ntfyRefuse(w, http.StatusMethodNotAllowed, "This address takes "+allow+" only.")
		return
	}
	s, src, err := sendAs(ntfyToken(r))
	if err != nil {
		ntfyFail(w, err)
		return
	}
	body, tooBig, err := readSend(w, r)
	switch {
	case tooBig:
		ntfyRefuse(w, http.StatusRequestEntityTooLarge, "The message is over "+strconv.Itoa(notify.MaxRequest>>10)+" KiB.")
		return
	case err != nil:
		ntfyRefuse(w, http.StatusBadRequest, "The message could not be read.")
		return
	}
	var m ntfyMessage
	if asText {
		m = ntfyText(r.Header, topic, string(body))
	} else if m, err = ntfyJSON(body); err != nil {
		ntfyRefuse(w, http.StatusBadRequest, `The body must be JSON like {"topic": "alerts", "message": "Backup done", "priority": 4}.`)
		return
	}
	switch {
	case !ntfyTopic.MatchString(m.topic):
		ntfyRefuse(w, http.StatusBadRequest, "A topic must be 1 to 64 letters, digits, underscores or hyphens.")
		return
	case m.delayed:
		ntfyRefuse(w, http.StatusBadRequest, "Nearhost can't delay a message, so it was not sent.")
		return
	}
	if safetext.Line(m.title) == "" {
		m.title = m.topic
	}
	if safetext.Line(m.text) == "" {
		m.text = "triggered" // as ntfy has it
	}
	in := notify.Input{Title: m.title, Body: m.text, App: m.topic, Priority: notify.Normal}
	switch {
	case m.priority < 3:
		in.Priority = notify.Low
	case m.priority > 3:
		in.Priority = notify.High
	}
	if notify.TakesLink(m.click) {
		in.Link = m.click
	}
	result, err := s.Send(r.Context(), src, in)
	if err != nil {
		// A sender that hung up hears nothing.
		if r.Context().Err() == nil {
			ntfyFail(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, ntfyReply{
		ID: result.ID, Time: time.Now().Unix(), Event: "message",
		Topic: m.topic, Title: m.title, Message: m.text, Priority: m.priority,
	})
}

// ntfyToken is the token r carries, as a bearer token or as the password of
// basic auth, in its one Authorization header; "" when it has none.
func ntfyToken(r *http.Request) string {
	if token, ok := bearerToken(r); ok {
		return token
	}
	if len(r.Header.Values("Authorization")) != 1 {
		return ""
	}
	_, password, _ := r.BasicAuth()
	return password
}

// ntfyText is the message of a request to a topic, given as it is escaped in
// the path: body is its text, unless a header has one.
func ntfyText(h http.Header, topic, body string) ntfyMessage {
	// One that can't be decoded is no topic.
	topic, _ = url.PathUnescape(topic)
	m := ntfyMessage{
		topic:    topic,
		title:    headerText(firstHeader(h, "Title", "X-Title", "t")),
		text:     headerText(firstHeader(h, "Message", "X-Message", "m")),
		click:    firstHeader(h, "Click", "X-Click"),
		priority: ntfyPriority(firstHeader(h, "Priority", "X-Priority", "p")),
		delayed:  firstHeader(h, "Delay", "X-Delay", "At", "In") != "",
	}
	if m.text == "" {
		m.text = strings.TrimSpace(body)
	}
	return m
}

// ntfyJSON is the message in body, ntfy's JSON.
func ntfyJSON(body []byte) (ntfyMessage, error) {
	in := struct {
		Topic, Title, Message, Click string
		Priority                     float64
		Delay                        any
	}{Priority: 3}
	if err := json.Unmarshal(body, &in); err != nil {
		return ntfyMessage{}, err
	}
	return ntfyMessage{
		topic: in.Topic, title: in.Title, text: strings.TrimSpace(in.Message), click: in.Click,
		priority: ntfyPriority(strconv.FormatFloat(in.Priority, 'f', -1, 64)),
		delayed:  in.Delay != nil && in.Delay != "",
	}, nil
}

// ntfyPriority is the priority that s, a number or one of ntfy's names, gives:
// 3, the default, for anything else.
func ntfyPriority(s string) int {
	switch strings.ToLower(s) {
	case "1", "min":
		return 1
	case "2", "low":
		return 2
	case "4", "high":
		return 4
	case "5", "max", "urgent":
		return 5
	}
	return 3
}

// firstHeader is the first value in h that isn't blank, of the headers called
// names in turn.
func firstHeader(h http.Header, names ...string) string {
	for _, name := range names {
		for _, v := range h.Values(name) {
			if v = strings.TrimSpace(v); v != "" {
				return v
			}
		}
	}
	return ""
}

// headerText is the text in v, a header's value: UTF-8 as it is, RFC 2047's
// encoded words, or else Latin-1, which some HTTP clients send. An encoded
// word that is malformed or in another character set is kept as it is.
func headerText(v string) string {
	if !utf8.ValidString(v) {
		runes := make([]rune, len(v))
		for i := range len(v) {
			runes[i] = rune(v[i]) // Latin-1's bytes are Unicode's first 256
		}
		v = string(runes)
	}
	if text, err := new(mime.WordDecoder).DecodeHeader(v); err == nil {
		return text
	}
	return v
}
