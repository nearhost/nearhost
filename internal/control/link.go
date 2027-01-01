package control

import (
	"context"
	"net/http"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// LinkCode is a link that has another core join this one.
type LinkCode struct {
	// URL holds a secret code after its #. Only the user is to see it.
	URL     string    `json:"url"`
	Expires time.Time `json:"expires"`
}

// LinkCodeState is what became of a link's code.
type LinkCodeState struct {
	Linked bool `json:"linked"`
	// Machine is the one that joined with it.
	Machine string `json:"machine"`
	Expired bool   `json:"expired"`
	// Failed is whether the machine that joined then ended the link at once,
	// as one does that couldn't save its half.
	Failed bool `json:"failed,omitempty"`
}

// LinkBody is the link to join with.
type LinkBody struct {
	URL string `json:"url"`
}

// LinkWatchBody is what of the link to another core can be changed.
type LinkWatchBody struct {
	// Watch is whether this core's user is told when the other can't be reached.
	Watch bool `json:"watch"`
}

// LinkInfo is the link to another core, without its secrets.
type LinkInfo struct {
	Linked bool `json:"linked"`
	// Machine and URL are the other core's.
	Machine string `json:"machine"`
	URL     string `json:"url"`
	// Joined is whether this core joined the other, and took its push key.
	Joined bool `json:"joined"`
	// LastSeen is when the other core last called or answered; zero when it
	// hasn't since this one started.
	LastSeen time.Time `json:"last_seen,omitzero"`
	// Watch is whether this core's user is told when the other can't be reached.
	Watch bool `json:"watch"`
	// State is how the two reach each other: "unchecked", "answering",
	// "not-answering", "one-way", "restarting" or "stopped", as link.Standing
	// says; "" when there is no link.
	State string `json:"state,omitempty"`
	// Reason is why calls to the other core fail, for not-answering and one-way:
	// "unreachable", "certificate", "refused", "not-linked", "not-known" or
	// "link-file", as link.Reason says.
	Reason string `json:"reason,omitempty"`
	// Since is when the state began, for all but unchecked and answering.
	Since time.Time `json:"since,omitzero"`
	// LastAnswered is when the other core last answered this one, and LastCalled
	// when it last called. Each is zero when it hasn't since this one started.
	LastAnswered time.Time `json:"last_answered,omitzero"`
	LastCalled   time.Time `json:"last_called,omitzero"`
	// InStep is whether this core has all that the other shares. BehindSince is
	// since when it hasn't though the other answers, or zero.
	InStep      bool      `json:"in_step"`
	BehindSince time.Time `json:"behind_since,omitzero"`
	// BehindReason is why, with BehindSince: "cut-off", "their-state", "unusable",
	// "not-saved", "own-state", "busy", "too-long", "their-size" or "own-size", as link.Lag says.
	BehindReason string `json:"behind_reason,omitempty"`
	// ClockAhead is how many seconds the other core's clock is ahead of this
	// one's, or behind if it is negative; 0 within a minute, and when not known.
	ClockAhead int `json:"clock_ahead,omitempty"`
	// KeysDiffer is whether the two have different push keys, so that neither can
	// push to the other's devices.
	KeysDiffer bool `json:"keys_differ,omitempty"`
	// Problem is what is wrong with the link and what to do, or "". It names
	// this core's machine, as it is read on other devices. It holds no path and no text of an error, as paired devices get it with the status.
	Problem string `json:"problem,omitempty"`
}

// Unlinked is how a link ended.
type Unlinked struct {
	// Told is whether the other core ended it too.
	Told bool `json:"told"`
}

// registerLink adds the routes of the link to another core to the server's
// mux. body is registerActions' helper.
func (s *Server) registerLink(body func(http.ResponseWriter, *http.Request, any) bool) {
	b := s.b
	answer := func(w http.ResponseWriter, status int, v any, err error) {
		if err != nil {
			failAction(w, err)
			return
		}
		reply(w, status, v)
	}
	s.handle("POST /v1/link/code", func(w http.ResponseWriter, r *http.Request) {
		code, err := b.NewLinkCode()
		answer(w, http.StatusCreated, code, err)
	})
	s.handle("GET /v1/link/code/{code}", func(w http.ResponseWriter, r *http.Request) {
		st, err := b.LinkCodeState(r.PathValue("code"))
		answer(w, http.StatusOK, st, err)
	})
	s.handle("POST /v1/link", func(w http.ResponseWriter, r *http.Request) {
		var in LinkBody
		if !body(w, r, &in) {
			return
		}
		info, err := b.JoinLink(r.Context(), in.URL)
		answer(w, http.StatusOK, info, err)
	})
	s.handle("GET /v1/link", func(w http.ResponseWriter, r *http.Request) {
		info, err := b.LinkInfo()
		answer(w, http.StatusOK, info, err)
	})
	s.handle("PUT /v1/link", func(w http.ResponseWriter, r *http.Request) {
		// LinkWatchBody, which must say which.
		var in struct {
			Watch *bool `json:"watch"`
		}
		if !body(w, r, &in) {
			return
		}
		if in.Watch == nil {
			fail(w, http.StatusBadRequest, report.Errorf(report.ControlBadRequest, "the body lacks watch"))
			return
		}
		info, err := b.SetLinkWatch(*in.Watch)
		answer(w, http.StatusOK, info, err)
	})
	s.handle("DELETE /v1/link", func(w http.ResponseWriter, r *http.Request) {
		told, err := b.Unlink()
		answer(w, http.StatusOK, Unlinked{Told: told}, err)
	})
}

// NewLinkCode asks the core for a link that has another core join it.
func (c *Client) NewLinkCode(ctx context.Context) (LinkCode, error) {
	var out LinkCode
	err := c.act(ctx, "/v1/link/code", nil, &out, false)
	return out, err
}

// LinkCodeState asks what became of the code in such a link.
func (c *Client) LinkCodeState(ctx context.Context, code string) (LinkCodeState, error) {
	var out LinkCodeState
	err := c.actMethod(ctx, http.MethodGet, "/v1/link/code/"+esc(code), nil, &out, false)
	return out, err
}

// JoinLink links the core with the one that gave url. It waits for the other
// core.
func (c *Client) JoinLink(ctx context.Context, url string) (LinkInfo, error) {
	var out LinkInfo
	err := c.act(ctx, "/v1/link", LinkBody{URL: url}, &out, true)
	return out, err
}

// LinkInfo asks for the link there is, if any.
func (c *Client) LinkInfo(ctx context.Context) (LinkInfo, error) {
	var out LinkInfo
	err := c.actMethod(ctx, http.MethodGet, "/v1/link", nil, &out, false)
	return out, err
}

// SetLinkWatch sets whether the user is told when the other core can't be
// reached.
func (c *Client) SetLinkWatch(ctx context.Context, on bool) (LinkInfo, error) {
	var out LinkInfo
	err := c.actMethod(ctx, http.MethodPut, "/v1/link", LinkWatchBody{Watch: on}, &out, false)
	return out, err
}

// Unlink ends the link, and reports whether the other core ended it too. It
// waits for the other core.
func (c *Client) Unlink(ctx context.Context) (told bool, err error) {
	var out Unlinked
	err = c.actMethod(ctx, http.MethodDelete, "/v1/link", nil, &out, true)
	return out.Told, err
}
