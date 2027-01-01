package control

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

func (f *actionFake) NewLinkCode() (LinkCode, error) {
	return LinkCode{URL: "https://nearhost.lab.example.dev/link#K7Q2MFXD", Expires: time.Now()}, f.record("NewLinkCode")
}
func (f *actionFake) LinkCodeState(code string) (LinkCodeState, error) {
	return LinkCodeState{Linked: true, Machine: "mini"}, f.record("LinkCodeState %q", code)
}
func (f *actionFake) JoinLink(_ context.Context, url string) (LinkInfo, error) {
	return LinkInfo{Linked: true, Machine: "leto", Joined: true}, f.record("JoinLink %q", url)
}
func (f *actionFake) LinkInfo() (LinkInfo, error) {
	return LinkInfo{Linked: true, Machine: "leto", URL: "https://nearhost.lab.example.dev", LastSeen: time.Now()}, f.record("LinkInfo")
}
func (f *actionFake) SetLinkWatch(on bool) (LinkInfo, error) {
	return LinkInfo{Linked: true, Machine: "leto", Watch: on}, f.record("SetLinkWatch %v", on)
}
func (f *actionFake) Unlink() (bool, error) { return true, f.record("Unlink") }

func TestLinkRoutes(t *testing.T) {
	ctx := context.Background()
	b := newActionFake()
	c := dial(t, serve(t, b))
	code, err := c.NewLinkCode(ctx)
	if err != nil || !strings.HasSuffix(code.URL, "#K7Q2MFXD") || code.Expires.IsZero() {
		t.Errorf("NewLinkCode = %+v, %v", code, err)
	}
	if st, err := c.LinkCodeState(ctx, "K7Q2MFXD"); err != nil || !st.Linked || st.Machine != "mini" || st.Expired {
		t.Errorf("LinkCodeState = %+v, %v", st, err)
	}
	if info, err := c.JoinLink(ctx, "https://x/link#A"); err != nil || !info.Linked || info.Machine != "leto" || !info.Joined {
		t.Errorf("JoinLink = %+v, %v", info, err)
	}
	if info, err := c.LinkInfo(ctx); err != nil || info.URL == "" || info.LastSeen.IsZero() {
		t.Errorf("LinkInfo = %+v, %v", info, err)
	}
	for _, on := range []bool{false, true} {
		if info, err := c.SetLinkWatch(ctx, on); err != nil || !info.Linked || info.Watch != on {
			t.Errorf("SetLinkWatch(%v) = %+v, %v", on, info, err)
		}
	}
	if told, err := c.Unlink(ctx); err != nil || !told {
		t.Errorf("Unlink = %v, %v", told, err)
	}
	want := `NewLinkCode; LinkCodeState "K7Q2MFXD"; JoinLink "https://x/link#A"; LinkInfo; SetLinkWatch false; SetLinkWatch true; Unlink`
	if got := strings.Join(b.recorded(), "; "); got != want {
		t.Errorf("the backend got %s, want %s", got, want)
	}

	b.err = report.Errorf(report.LinkExists, "Linked.")
	for name, call := range map[string]func() error{
		"NewLinkCode":   func() error { _, err := c.NewLinkCode(ctx); return err },
		"LinkCodeState": func() error { _, err := c.LinkCodeState(ctx, "x"); return err },
		"JoinLink":      func() error { _, err := c.JoinLink(ctx, "x"); return err },
		"LinkInfo":      func() error { _, err := c.LinkInfo(ctx); return err },
		"SetLinkWatch":  func() error { _, err := c.SetLinkWatch(ctx, true); return err },
		"Unlink":        func() error { _, err := c.Unlink(ctx); return err },
	} {
		if m, ok := report.As(call()); !ok || m.Code != report.LinkExists {
			t.Errorf("%s = %v, want %s", name, m, report.LinkExists)
		}
	}
}

// A body that doesn't say which changes nothing.
func TestLinkWatchNeedsAnAnswer(t *testing.T) {
	b := newActionFake()
	c := dial(t, serve(t, b))
	for _, body := range []string{"{}", "", "no JSON"} {
		code, _, err := c.send(t.Context(), http.MethodPut, "/v1/link", []byte(body), true)
		if err != nil || code != http.StatusBadRequest {
			t.Errorf("PUT /v1/link with %q = %d, %v", body, code, err)
		}
	}
	if got := b.recorded(); len(got) != 0 {
		t.Errorf("the backend got %q", got)
	}
}

// Linking happens on the machine alone: no link route is on the network.
func TestLinkRoutesAreNotOnTheNetwork(t *testing.T) {
	b := newActionFake()
	_, ts := serveNetwork(t, b)
	for _, r := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/link/code"}, {http.MethodGet, "/api/v1/link/code/K7Q2MFXD"},
		{http.MethodPost, "/api/v1/link"}, {http.MethodGet, "/api/v1/link"}, {http.MethodDelete, "/api/v1/link"},
		{http.MethodPut, "/api/v1/link"},
	} {
		if code, body := netDo(t, ts, r.method, r.path); code != http.StatusNotFound || body != notFoundBody(t, ts, r.path) {
			t.Errorf("%s %s = %d %s, want it unknown", r.method, r.path, code, body)
		}
	}
	if got := b.recorded(); len(got) != 0 {
		t.Errorf("the backend got %q", got)
	}
}
