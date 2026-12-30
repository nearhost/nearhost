package agentapi

import (
	"context"
	"net/http"
	"strconv"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// Notifier sends the notifications agents and scripts ask for, as
// *notify.Service does.
type Notifier interface {
	// Send may wait some seconds for the devices; the delivery goes on when
	// ctx ends.
	Send(ctx context.Context, src notify.Source, in notify.Input) (notify.Result, error)
	// CanPush reports whether a push could reach a device now.
	CanPush() bool
}

// notify sends a notification from the machine whose socket it arrived on,
// named by its server's name, or for this machine by its host name. It needs
// no reviewer, and holds no lock of the server's while the send waits.
func (s *Server) notify(w http.ResponseWriter, r *http.Request) {
	if s.opts.Notifier == nil {
		noSuchCall(w, r)
		return
	}
	var in notify.Input
	if !readBodyWithin(w, r, &in, notify.MaxRequest, `{"title": "Build done"}`) {
		return
	}
	src := notify.Source{Kind: notify.FromMachine, Name: origin(r)}
	if src.Name == config.LocalServer {
		src.Name = s.hostName()
	}
	result, err := s.opts.Notifier.Send(r.Context(), src, in)
	if err != nil {
		// A sender that hung up hears nothing.
		if r.Context().Err() == nil {
			failSend(w, err)
		}
		return
	}
	reply(w, http.StatusOK, result)
}

// failSend answers a send that err refused, with its code's status, and for
// one past a limit says in Retry-After when to try again.
func failSend(w http.ResponseWriter, err error) {
	m := failed(report.Unexpected, err)
	status := http.StatusInternalServerError
	if e, ok := report.Lookup(m.Code); ok && e.Status != 0 {
		status = e.Status
	}
	if seconds := notify.RetryAfter(err); seconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
	}
	fail(w, status, m)
}
