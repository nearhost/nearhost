package agentapi

import (
	"context"
	"net/http"
	"strconv"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// maxNotificationBody bounds the body of a notification: more than maxBody,
// as the longest body written as \u escapes is about 48 KiB.
const maxNotificationBody = 64 << 10

// Notifier sends the notifications agents and scripts ask for, as
// *notify.Service does.
type Notifier interface {
	// Send may wait some seconds for the devices; the delivery goes on when
	// ctx ends.
	Send(ctx context.Context, src notify.Source, in notify.Input) (notify.Result, error)
	// CanPush reports whether a push could reach a device now.
	CanPush() bool
}

// notificationRequest is what a sender gives. A field this core doesn't know
// is ignored, so that an older core accepts a newer sender, and so is a
// source: the socket says who is sending.
type notificationRequest struct {
	ID       string          `json:"id"`
	Title    string          `json:"title"`
	Body     string          `json:"body"`
	Link     string          `json:"link"`
	Priority notify.Priority `json:"priority"`
	App      string          `json:"app"`
	Key      string          `json:"key"`
}

// notify sends a notification from the machine whose socket it arrived on,
// named by its server's name, or for this machine by its host name. It needs
// no reviewer, and holds no lock of the server's while the send waits.
func (s *Server) notify(w http.ResponseWriter, r *http.Request) {
	if s.opts.Notifier == nil {
		noSuchCall(w, r)
		return
	}
	var req notificationRequest
	if !readBodyWithin(w, r, &req, maxNotificationBody, `{"title": "Build done"}`) {
		return
	}
	src := notify.Source{Kind: notify.FromMachine, Name: origin(r)}
	if src.Name == config.LocalServer {
		src.Name = s.hostName()
	}
	result, err := s.opts.Notifier.Send(r.Context(), src, notify.Input{
		ID: req.ID, Title: req.Title, Body: req.Body, Link: req.Link, Priority: req.Priority, App: req.App, Key: req.Key,
	})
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
	if m.Code == report.NotifyLimited {
		seconds, _ := m.Data["seconds"].(int)
		w.Header().Set("Retry-After", strconv.Itoa(max(seconds, 1)))
	}
	fail(w, status, m)
}
