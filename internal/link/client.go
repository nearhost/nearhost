package link

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// callTimeout bounds every call, unless the context's deadline is sooner.
var callTimeout = 5 * time.Second

// systemRoots are the roots that verify a core with no root of its own; nil
// for the system's. Tests put their own here.
var systemRoots *x509.CertPool

// dial makes the connections to another core; nil for the network's own way. The
// e2e build stands in one that stays on this machine.
var dial func(ctx context.Context, network, addr string) (net.Conn, error)

// maxAnswer is the most that is read of an answer.
const maxAnswer = 8 << 20

// Client calls the other core. Its methods are safe for concurrent use.
type Client struct {
	http    *http.Client
	base    string // https://host[:port]
	token   string
	machine string // what messages call the other core
	// timeout bounds each call; 0 is callTimeout.
	timeout time.Duration
	run     string // what runHeader says; "" for none
}

// NewClient returns a client for p, which makes no call yet. Calls are made
// over https only, through no proxy, and follow no redirect. The other core's
// certificate must be signed by p.RootPEM alone, or by a system root when
// that is empty. p.Token, when there is one, is sent with every call, so a
// caller with no token yet leaves it empty.
func NewClient(p Peer) (*Client, error) {
	c := &Client{token: p.Token, machine: cmp.Or(p.Machine, "the other core")}
	// The address is not quoted in the error, nor is why it can't be parsed:
	// what was given may hold a link code.
	u, err := url.Parse(p.URL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, report.Errorf(report.LinkUnreachable, "Nearhost cannot call %s: its address must be https://, then a host and perhaps a port.", c.machine)
	}
	c.base = "https://" + u.Host
	roots := systemRoots
	if p.RootPEM != "" {
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(p.RootPEM)) {
			return nil, report.Errorf(report.LinkCertificate, "Nearhost cannot read the root certificate of %s.", c.machine)
		}
	}
	c.http = &http.Client{
		// No Proxy, so none is used.
		Transport: &http.Transport{
			DialContext:       dial,
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// Call sends in as JSON and reads the answer into out; either may be nil. With no
// out it is for a route that answers 204, and no other success is one: a proxy
// before a core that is off may say 200 to anything.
//
// An answer that is not a success is an error: the other core's own message
// when it sent one with a code this core knows, and otherwise link.refused,
// which keeps its title if it has one. A core that can't be reached is
// link.unreachable, and one whose certificate can't be verified, to which
// nothing is sent, is link.certificate. When ctx ends the call, the error is
// ctx.Err().
func (c *Client) Call(ctx context.Context, method, path string, in, out any) error {
	status, answer, err := c.ask(ctx, method, path, in)
	if err != nil {
		return err
	}
	if !success(status) {
		return c.problem(status, answer)
	}
	if out == nil {
		if status != http.StatusNoContent {
			return report.Errorf(report.LinkRefused, "Nearhost did not understand the answer from %s.", c.machine)
		}
		return nil
	}
	// Why it can't be decoded is left out: that may quote the answer, which
	// can hold secrets.
	if json.Unmarshal(answer, out) != nil {
		return report.Errorf(report.LinkRefused, "Nearhost did not understand the answer from %s.", c.machine)
	}
	return nil
}

func success(status int) bool { return status >= 200 && status <= 299 }

// ask is Call, giving the answer as it came, whatever its status. An error
// means that there was no whole answer.
func (c *Client) ask(ctx context.Context, method, path string, in any) (status int, answer []byte, err error) {
	caller, limit := ctx, cmp.Or(c.timeout, callTimeout)
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return 0, nil, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if c.run != "" {
		req.Header.Set(runHeader, c.run)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, c.failed(caller, ctx, limit, err)
	}
	defer resp.Body.Close()
	answer, err = io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return 0, nil, c.failed(caller, ctx, limit, err)
	}
	if len(answer) > maxAnswer {
		return 0, nil, report.Errorf(report.LinkRefused, "The answer from %s is over %d MiB.", c.machine, maxAnswer>>20).Wrap(errTooLong)
	}
	return resp.StatusCode, answer, nil
}

// failed is the error for a call that got no whole answer. caller is the
// context Call was given, and ctx the one bounded by limit.
func (c *Client) failed(caller, ctx context.Context, limit time.Duration, err error) error {
	if ended := caller.Err(); ended != nil {
		return ended
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return report.Errorf(report.LinkCertificate, "Nearhost could not verify the certificate of %s.", c.machine).
			Because("%s", reason(err)).Wrap(err)
	}
	return unreachable(ctx, c.machine, limit, err)
}

// unreachable is the error for a call to machine, bounded by limit in ctx,
// that failed with err.
func unreachable(ctx context.Context, machine string, limit time.Duration, err error) error {
	if !quotesNothing(err) {
		err = errNotHTTP
	}
	why := reason(err)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		why = fmt.Sprintf("It did not answer within %v.", limit)
	}
	return report.Errorf(report.LinkUnreachable, "Nearhost could not reach %s.", machine).
		Because("%s", why).Wrap(err)
}

// reason is err without the method and address the HTTP client puts on it.
func reason(err error) string {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	return err.Error()
}

// errNotHTTP stands for what net/http says of an answer that it can't parse, which
// quotes it.
var errNotHTTP = errors.New("the answer was not whole, or not HTTP that Nearhost understands")

// quotesNothing reports whether err, why there was no whole answer, is of a kind
// that holds nothing of what the other side sent: of the network, of TLS, or that
// the answer ended too soon.
func quotesNothing(err error) bool {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	var timeout interface{ Timeout() bool }
	_, network := errors.AsType[*net.OpError](err)
	_, name := errors.AsType[*net.DNSError](err)
	_, record := errors.AsType[tls.RecordHeaderError](err)
	return network || name || record || errors.As(err, &timeout) && timeout.Timeout() ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.Canceled) ||
		strings.HasPrefix(err.Error(), "tls: ") || err.Error() == "http: server gave HTTP response to HTTPS client"
}

// answerStatus is the cause of a link.refused for an answer with that status.
type answerStatus int

func (s answerStatus) Error() string { return fmt.Sprintf("the status was %d", int(s)) }

// otherCode is the cause when the answer also had a code that this release doesn't
// know: another release of Nearhost gave it, and no proxy.
type otherCode struct{ answerStatus }

func (c otherCode) Unwrap() error { return c.answerStatus }

// errTooLong is the cause of a link.refused for an answer over maxAnswer.
var errTooLong = errors.New("the answer is too long")

// problem is the error for an answer with the status code code: the message
// in its problem body, or one that says the status when the body holds none.
// The other core may run another release, so a message whose code is missing
// or unknown here keeps its words under link.refused, and one whose level is
// unknown is an error as any other.
func (c *Client) problem(code int, body []byte) error {
	var m report.Message
	if json.Unmarshal(body, &m) != nil {
		// The level alone may be why. It makes no difference below.
		fields := map[string]json.RawMessage{}
		_ = json.Unmarshal(body, &fields)
		delete(fields, "level")
		rest, err := json.Marshal(fields)
		if err != nil || json.Unmarshal(rest, &m) != nil {
			m = report.Message{}
			_ = json.Unmarshal(fields["title"], &m.Title)
		}
	}
	if m.Title == "" {
		return report.Errorf(report.LinkRefused, "Nearhost's call was refused: %s answered %d.", c.machine, code).Wrap(answerStatus(code))
	}
	if _, known := report.Lookup(m.Code); !known {
		m.Cause = answerStatus(code)
		if m.Code != "" {
			m.Cause = otherCode{answerStatus(code)}
		}
		m.Code = report.LinkRefused
	}
	m.Level = report.Error
	m.Context = fmt.Sprintf("%s answered %d", c.machine, code)
	return &m
}
