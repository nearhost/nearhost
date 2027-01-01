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
	"net/http"
	"net/url"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// callTimeout bounds every call, unless the context's deadline is sooner.
var callTimeout = 5 * time.Second

// systemRoots are the roots that verify a core with no root of its own; nil
// for the system's. Tests put their own here.
var systemRoots *x509.CertPool

// maxAnswer is the most that is read of an answer.
const maxAnswer = 8 << 20

// Client calls the other core. Its methods are safe for concurrent use.
type Client struct {
	http    *http.Client
	base    string // https://host[:port]
	token   string
	machine string // what messages call the other core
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
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// Call sends in as JSON and reads the answer into out; either may be nil.
//
// An answer that is not a success is an error: the other core's own message
// when it sent one with a code this core knows, and otherwise link.refused,
// which keeps its title if it has one. A core that can't be reached is
// link.unreachable, and one whose certificate can't be verified, to which
// nothing is sent, is link.certificate. When ctx ends the call, the error is
// ctx.Err().
func (c *Client) Call(ctx context.Context, method, path string, in, out any) error {
	caller := ctx
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return c.failed(caller, ctx, err)
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer+1))
	if err != nil {
		return c.failed(caller, ctx, err)
	}
	if len(answer) > maxAnswer {
		return report.Errorf(report.LinkRefused, "The answer from %s is over %d MiB.", c.machine, maxAnswer>>20)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return c.problem(resp.StatusCode, answer)
	}
	if out == nil {
		return nil
	}
	// Why it can't be decoded is left out: that may quote the answer, which
	// can hold secrets.
	if json.Unmarshal(answer, out) != nil {
		return report.Errorf(report.LinkRefused, "Nearhost did not understand the answer from %s.", c.machine)
	}
	return nil
}

// failed is the error for a call that got no whole answer. caller is the
// context Call was given, and ctx the one bounded by callTimeout.
func (c *Client) failed(caller, ctx context.Context, err error) error {
	if ended := caller.Err(); ended != nil {
		return ended
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return report.Errorf(report.LinkCertificate, "Nearhost could not verify the certificate of %s.", c.machine).
			Because("%s", reason(err)).Wrap(err)
	}
	why := reason(err)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		why = fmt.Sprintf("It did not answer within %v.", callTimeout)
	}
	return report.Errorf(report.LinkUnreachable, "Nearhost could not reach %s.", c.machine).
		Because("%s", why).Wrap(err)
}

// reason is err without the method and address the HTTP client puts on it.
func reason(err error) string {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	return err.Error()
}

// problem is the error for an answer with the status code code: the message
// in its problem body, or one that says the status when the body holds none.
// The other core may run another release, so a message whose code is missing
// or unknown here, or whose level is, keeps its words under link.refused.
func (c *Client) problem(code int, body []byte) error {
	var m report.Message
	if json.Unmarshal(body, &m) != nil {
		var words struct {
			Title string `json:"title"`
		}
		// A body that is not JSON leaves the title empty.
		_ = json.Unmarshal(body, &words)
		m = report.Message{Title: words.Title}
	}
	if m.Title == "" {
		return report.Errorf(report.LinkRefused, "Nearhost's call was refused: %s answered %d.", c.machine, code)
	}
	if _, known := report.Lookup(m.Code); !known {
		m.Code = report.LinkRefused
	}
	m.Level = report.Error
	m.Context = fmt.Sprintf("%s answered %d", c.machine, code)
	return &m
}
