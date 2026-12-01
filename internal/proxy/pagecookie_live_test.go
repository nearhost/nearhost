package proxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/hostname"
)

// pageClient is a client with a cookie jar of its own that dials
// 127.0.0.1 on the proxy's port for every request, whatever the URL's
// host, so no request depends on the system resolver. The URL's host is
// the SNI and the Host.
func (h *harness) pageClient(t *testing.T, port int) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: h.pool},
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", port))
		},
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Jar: jar, Timeout: 10 * time.Second}
}

// get GETs path at Nearhost's page, nearhost.localhost:port, with c, and
// returns the final status and body.
func get(t *testing.T, c *http.Client, port int, path string) (int, string) {
	t.Helper()
	return getAt(t, c, hostname.PageHost, port, path)
}

// getAt is get at host:port.
func getAt(t *testing.T, c *http.Client, host string, port int, path string) (int, string) {
	t.Helper()
	resp, err := c.Get(fmt.Sprintf("https://%s:%d%s", host, port, path))
	if err != nil {
		t.Fatalf("GET %s on %s:%d: %v", path, host, port, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The browser is given the page cookie by /?k= or by a document's link and
// by nothing else, and not at localhost, and the proxy's logs never hold the
// secret.
func TestPageCookieIsGivenByKeyOrDocument(t *testing.T) {
	secret := freshSecret(t)
	t.Cleanup(func() { SetApp(nil) })
	SetApp(testApp())
	h := startProxyOpts(t, []Site{{Alias: "a.test", Hosts: []string{"a.test"}, Upstream: addr(named(t, "project"))}}, Options{WebPort: freePort(t)})
	waitUntil(t, 10*time.Second, func() bool {
		resp, err := h.pageClient(t, h.webPort).Get(fmt.Sprintf("https://%s:%d/", hostname.PageHost, h.webPort))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	}, "Nearhost's page")
	t.Cleanup(func() { SetDocuments(nil) })
	SetDocuments(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/d/abc123/plan.md" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, "the plan")
	}))

	port := h.webPort
	cookies := func(c *http.Client, host string) int {
		return len(c.Jar.Cookies(&url.URL{Scheme: "https", Host: host}))
	}
	c := h.pageClient(t, port)
	if code, _ := get(t, c, port, "/"); code != 200 || cookies(c, hostname.PageHost) != 0 {
		t.Fatalf("port %d with no cookie: status %d, %d cookies", port, code, cookies(c, hostname.PageHost))
	}
	if code, _ := get(t, c, port, "/?k="+wrongSecret(secret)); code != 200 || cookies(c, hostname.PageHost) != 0 {
		t.Fatalf("port %d after a wrong key: status %d, %d cookies", port, code, cookies(c, hostname.PageHost))
	}
	if code, _ := get(t, c, port, "/?k="+secret); code != 200 || cookies(c, hostname.PageHost) != 1 {
		t.Fatalf("port %d after the right key: status %d, %d cookies", port, code, cookies(c, hostname.PageHost))
	}

	// A browser that only ever opened a document's link is given it too.
	c = h.pageClient(t, port)
	if code, _ := get(t, c, port, "/d/nope/plan.md"); code != 404 || cookies(c, hostname.PageHost) != 0 {
		t.Fatalf("port %d: an unknown document answered %d with %d cookies", port, code, cookies(c, hostname.PageHost))
	}
	if code, body := get(t, c, port, "/d/abc123/plan.md"); code != 200 || body != "the plan" || cookies(c, hostname.PageHost) != 1 {
		t.Fatalf("port %d: the document answered %d %q with %d cookies", port, code, body, cookies(c, hostname.PageHost))
	}

	// At localhost, the page's other host, the browser is given no cookie.
	c = h.pageClient(t, port)
	if code, _ := getAt(t, c, "localhost", port, "/?k="+secret); code != 200 {
		t.Fatalf("localhost after the right key: status %d", code)
	}
	if code, body := getAt(t, c, "localhost", port, "/d/abc123/plan.md"); code != 200 || body != "the plan" {
		t.Fatalf("localhost: the document answered %d %q", code, body)
	}
	if n := cookies(c, "localhost"); n != 0 {
		t.Fatalf("localhost gave the browser %d cookies", n)
	}

	h.rec.mu.Lock()
	defer h.rec.mu.Unlock()
	for _, l := range h.rec.lines {
		if strings.Contains(l, secret) {
			t.Error("a log line holds the page secret")
		}
	}
}
