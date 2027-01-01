package link

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// NewCode gives a link that has another core join this one. It holds a code,
// which works once and until expires, and this core's root certificate's
// fingerprint when no system root signs its certificate:
//
//	https://nearhost.<domain>[:port]/link#<code>[.<SHA-256 in hex>]
//
// What follows the # is not sent to a server by a browser it is opened in.
func (s *Service) NewCode() (link string, expires time.Time, err error) {
	self, err := s.o.Self()
	if err != nil {
		return "", time.Time{}, err
	}
	link = self.URL + "/link#"
	code := devices.NewCode()
	link += code
	if self.RootPEM != "" {
		print, err := rootPrint(self.RootPEM)
		if err != nil {
			return "", time.Time{}, err
		}
		link += "." + hex.EncodeToString(print[:])
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, linked, err := s.o.File.Peer()
	if err != nil {
		return "", time.Time{}, err
	}
	if linked {
		return "", time.Time{}, s.exists(p)
	}
	// The core that joins is given the push keys, so it is better to hear
	// now that there are none to give.
	if _, _, err := s.o.Push.Keys(); err != nil {
		return "", time.Time{}, err
	}
	now := s.o.Now()
	for c, st := range s.codes {
		if now.After(st.expires.Add(devices.CodeLife)) {
			delete(s.codes, c)
		}
	}
	expires = now.Add(devices.CodeLife)
	s.codes[code] = &codeState{expires: expires}
	return link, expires, nil
}

// CodeState says what became of code.
func (s *Service) CodeState(code string) CodeStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.codes[devices.NormaliseCode(code)]
	if !ok {
		return CodeStatus{Expired: true}
	}
	return CodeStatus{
		Linked: st.linked && !st.failed, Machine: st.machine, Failed: st.failed,
		// A join that began in time may yet link.
		Expired: !st.linked && !st.joining && s.o.Now().After(st.expires),
	}
}

// CodeIn returns the code in a link from NewCode, and "" when there is none.
func CodeIn(link string) string {
	_, rest, _ := strings.Cut(link, "#")
	code, _, _ := strings.Cut(rest, ".")
	return code
}

// invitation is a link from NewCode, taken apart.
type invitation struct {
	base string // the core's address, as Peer.URL
	code string
	// print is the fingerprint of the core's root; nil for a system root.
	print *[sha256.Size]byte
}

// parseLink takes apart a link from NewCode. The error doesn't quote it, as it
// may hold a code.
func parseLink(link string) (invitation, error) {
	bad := report.Errorf(report.LinkCodeInvalid, "That is not a link from another core.").
		Because("It must be all that `nearhost link` printed there, within its quotes: a shell may drop what follows the # without them.").
		Step("Get a new one on the other machine:", "nearhost link")
	// cmd.exe leaves the quotes that other shells take off.
	u, err := url.Parse(strings.Trim(link, " \t\r\n'\""))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "/link" || u.RawQuery != "" {
		return invitation{}, bad
	}
	code, print, ca := strings.Cut(u.Fragment, ".")
	if code == "" {
		return invitation{}, bad
	}
	to := invitation{base: "https://" + u.Host, code: code}
	if ca {
		sum, err := hex.DecodeString(print)
		if err != nil || len(sum) != sha256.Size {
			return invitation{}, bad
		}
		to.print = (*[sha256.Size]byte)(sum)
	}
	return to, nil
}

// Join links this core with the one that gave link, and returns that one. This
// core takes the other's push key, and so drops its own devices'
// subscriptions.
//
// When it fails, this core has no link and its old push key, or the error says
// what it has instead. Once the other core has been asked to link, ctx no
// longer ends the join, which would leave the other core linked alone.
func (s *Service) Join(ctx context.Context, link string) (Peer, error) {
	to, err := parseLink(link)
	if err != nil {
		return Peer{}, err
	}
	self, err := s.o.Self()
	if err != nil {
		return Peer{}, err
	}
	s.mu.Lock()
	done, err := s.begin()
	s.mu.Unlock()
	if err != nil {
		return Peer{}, err
	}
	defer done()
	// A file that can't be read could take no key from the other core.
	if _, _, err := s.o.Push.Keys(); err != nil {
		return Peer{}, err
	}
	p := Peer{URL: to.base}
	if to.print != nil {
		if p.RootPEM, err = fetchRoot(s.running, to.base, *to.print); err != nil {
			return Peer{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return Peer{}, err
	}
	accepts := rand.Text()
	out, err := s.ask(p, joinRequest{Code: to.code, Core: s.o.Core, Machine: self.Machine, URL: self.URL, Root: self.RootPEM, Token: accepts})
	if err != nil {
		return Peer{}, err
	}
	p.Core, p.Machine, p.Token = out.Core, machineName(out.Machine, p.URL), out.Token
	p.Accepts, p.Joined, p.Linked = hashToken(accepts), true, s.clock()
	if err := s.adopt(p, out); err != nil {
		return Peer{}, err
	}
	return p, nil
}

// ask sends in to p, whose certificate is verified first, and returns its
// answer.
func (s *Service) ask(p Peer, in joinRequest) (joinAnswer, error) {
	c, err := NewClient(p)
	if err != nil {
		return joinAnswer{}, err
	}
	// A connection is had once the certificate has been verified. From then
	// on the other core may have the request.
	var sent atomic.Bool
	ctx := httptrace.WithClientTrace(s.running, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})
	status, answer, err := c.ask(ctx, http.MethodPost, Prefix+"/join", in)
	switch {
	case err != nil && !sent.Load():
		return joinAnswer{}, err
	case err != nil:
		m := report.From(err)
		return joinAnswer{}, lost(cmp.Or(m.Why, m.Title), err)
	case !success(status):
		return joinAnswer{}, c.problem(status, answer)
	}
	var out joinAnswer
	// Why it can't be decoded is left out: that may quote the answer.
	if json.Unmarshal(answer, &out) != nil || out.Core == "" || out.Token == "" {
		return joinAnswer{}, lost("The answer was not one from Nearhost, or not whole.", nil)
	}
	return out, nil
}

// lost is the error when the other core was asked to link and its answer
// can't be had, for the reason why.
func lost(why string, cause error) error {
	return report.Errorf(report.LinkUnreachable, "The other core's answer was lost, so this one isn't linked.").
		Because("%s", why).
		Because("The other core may have saved the link all the same.").
		Step("End the link there, on the other machine:", "nearhost unlink").
		Step("Then get a new one there, and try again:", "nearhost link").Wrap(cause)
}

// adopt saves the link to p and takes its push key. When either fails it puts
// back what there was and has p drop its half.
//
// The link is saved first: it can be deleted again, while the subscriptions
// that go with the old key can't be brought back.
func (s *Service) adopt(p Peer, out joinAnswer) error {
	defer s.tellOfLink() // once s.mu is free
	s.mu.Lock()
	err := s.stopping()
	if err == nil {
		err = s.o.File.Save(p)
	}
	if err == nil {
		err = s.o.Push.AdoptKeys(out.VAPID.Public, out.VAPID.Private)
	}
	if err == nil {
		s.seen = p.Linked
		s.how.answers(p.Linked)
		s.run(0)
		s.mu.Unlock()
		return nil
	}
	cleared := s.forget()
	s.mu.Unlock()
	m := report.Errorf(report.From(err).Code, "%s could not save the link, so it isn't linked.", s.name()).
		Because("%s", err).Wrap(err)
	if cleared != nil {
		m.Because("Nor could it delete what it may have saved of it: %s", cleared).
			Step("Put that right, then end what is left of the link here:", "nearhost unlink")
	}
	if !s.tell(p) {
		m.Because("%s couldn't be told, so it may still be linked.", p.Machine).
			Step("End the link there, on "+p.Machine+":", "nearhost unlink")
	}
	return m
}

// fetchRoot returns, as PEM, the root certificate of the core at base, whose
// SHA-256 must be print. That is all that says who answers, as the
// certificate of the connection can't be verified yet. So this is the one
// call that doesn't verify it, and it is given nothing that could be sent.
func fetchRoot(ctx context.Context, base string, print [sha256.Size]byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+Prefix+"/root", nil)
	if err != nil {
		return "", err
	}
	client := &http.Client{
		// No Proxy, so none is used.
		Transport: &http.Transport{
			DialContext:       dial,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var body []byte
	resp, err := client.Do(req)
	if err == nil {
		defer resp.Body.Close()
		body, err = io.ReadAll(io.LimitReader(resp.Body, maxSmall+1))
	}
	if err != nil {
		return "", unreachable(ctx, "the other core", callTimeout, err)
	}
	if resp.StatusCode == http.StatusOK && len(body) <= maxSmall {
		if der, err := parseRoot(body); err == nil {
			if got := printOf(der); subtle.ConstantTimeCompare(got[:], print[:]) == 1 {
				return string(pemOf(der)), nil
			}
		}
	}
	return "", report.Errorf(report.LinkCertificate, "What answers at the link's address doesn't have the root certificate that the link names, so nothing was sent to it.").
		Because("It may be another server, or the other core may have a new certificate authority since.").
		Step("Get a new link on the other machine:", "nearhost link")
}

// parseRoot returns the one certificate that data holds as PEM, which must be
// an authority's. Anything beside it is refused, so that nothing more than
// was checked is ever trusted.
func parseRoot(data []byte) (der []byte, err error) {
	data = bytes.TrimSpace(data)
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || !bytes.HasPrefix(data, []byte("-----BEGIN ")) || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("it is not one certificate as PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("its certificate can't be read")
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, errors.New("its certificate is not an authority's")
	}
	return block.Bytes, nil
}

// printOf is the fingerprint of a certificate.
func printOf(der []byte) [sha256.Size]byte { return sha256.Sum256(der) }

// rootPrint is the fingerprint of the root certificate in data, as PEM.
func rootPrint(data string) ([sha256.Size]byte, error) {
	der, err := parseRoot([]byte(data))
	if err != nil {
		return [sha256.Size]byte{}, report.Errorf(report.CAUnreadable, "Nearhost can't use its own root certificate: %s.", err)
	}
	return printOf(der), nil
}

func pemOf(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// maxMachine is the most characters kept of the other core's name.
const maxMachine = 64

// machineName is the other core's name for its machine, fit to show: on one
// line, and not too long. Without one it is the host in its address.
func machineName(name, address string) string {
	if r := []rune(safetext.Line(name)); len(r) > 0 {
		return string(r[:min(len(r), maxMachine)])
	}
	if u, err := url.Parse(address); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "the other core"
}
