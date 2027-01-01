package control

import (
	"context"
	"net/http"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
)

// NotificationList is what GET /v1/notifications answers.
type NotificationList struct {
	// Notifications is the history, newest first, with only the newest of
	// each source, app and key; never null.
	Notifications []notify.Notification `json:"notifications"`
	// Unread is how many of them are unread.
	Unread int `json:"unread"`
}

// ReadBody says which notifications to mark as read: those with IDs, or All
// of them. One of the two is set.
type ReadBody struct {
	IDs []string `json:"ids,omitzero"`
	All bool     `json:"all,omitempty"`
}

// PresenceBody says whether the app that sends it is open and in view.
type PresenceBody struct {
	Visible bool `json:"visible"`
}

// PushInfo is what one device's app needs to take pushes, and its choices.
type PushInfo struct {
	// Available is whether networked mode is on, so devices may take pushes.
	Available bool `json:"available"`
	// PublicKey is the key a browser subscribes with.
	PublicKey string `json:"publicKey"`
	// Endpoint is where this device takes pushes, "" when it is not
	// subscribed. It is a secret address: only the device itself is told it.
	Endpoint string `json:"endpoint"`
	// Through is the machine whose app this device's notifications come
	// through, as this core joined that one; "" when it may subscribe here.
	Through  string          `json:"through,omitempty"`
	Settings notify.Settings `json:"settings"`
	// Events is every row a device can turn off, in the order to show them.
	Events []string `json:"events"`
}

// SubscriptionBody is where the device that sends it takes pushes.
type SubscriptionBody struct {
	notify.Subscription
	// Anyway has a core that joined another take it all the same. Its user
	// has to have asked for that.
	Anyway bool `json:"anyway,omitempty"`
}

// DevicePush is how pushes to one paired device go, for any of the user's
// interfaces to show. It has no endpoint, which is the device's secret.
type DevicePush struct {
	// Name is the device's, where the list is not of devices already.
	Name string `json:"name,omitempty"`
	// Subscribed is whether the device takes pushes now.
	Subscribed bool `json:"subscribed"`
	// Confirmed is when its app last confirmed a subscription.
	Confirmed time.Time `json:"confirmed"`
	// LastPush is when a push service last took a push for it.
	LastPush time.Time `json:"last_push"`
	// LastError is why the last push failed, "" if it didn't.
	LastError string `json:"last_error"`
}

// NotifyToken is a token that lets something off this machine send
// notifications, without the token itself.
type NotifyToken struct {
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used"`
}

// NotifyTokenBody names a token to make.
type NotifyTokenBody struct {
	Name string `json:"name"`
}

// NewNotifyToken is a token just made: the only time it is told.
type NewNotifyToken struct {
	Name  string `json:"name"`
	Token string `json:"token"`
}

// registerNotifications adds the routes of the notifications, of the devices'
// pushes and of the senders' tokens to the server's mux. body and noContent
// are registerActions' helpers.
func (s *Server) registerNotifications(body func(http.ResponseWriter, *http.Request, any) bool, noContent func(func(*http.Request) error) http.HandlerFunc) {
	b := s.b
	// ofDevice serves with h what only a paired device may ask, about itself.
	// The page host's gate alone says which device that is, so a request on
	// the control socket or with the page's cookie has none.
	ofDevice := func(h func(w http.ResponseWriter, r *http.Request, device string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			d, ok := proxy.RequestDevice(r.Context())
			if !ok {
				failAction(w, report.Errorf(report.NotifyDeviceNeeded, "Only a paired device can do this, for itself.").
					Because("Open Nearhost on a device paired with it, and try again there."))
				return
			}
			h(w, r, d.ID)
		}
	}
	done := func(w http.ResponseWriter, err error) {
		if err != nil {
			failAction(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}

	s.handle("GET /v1/notifications", func(w http.ResponseWriter, r *http.Request) {
		list := NotificationList{Notifications: b.Notifications()}
		if list.Notifications == nil {
			list.Notifications = []notify.Notification{}
		}
		for _, n := range list.Notifications {
			if !n.Read {
				list.Unread++
			}
		}
		reply(w, http.StatusOK, list)
	})
	s.handle("POST /v1/notifications/read", func(w http.ResponseWriter, r *http.Request) {
		var in ReadBody
		if !body(w, r, &in) {
			return
		}
		// No IDs would mean all of them below, so the body must say so.
		if in.All == (in.IDs != nil) {
			fail(w, http.StatusBadRequest, report.Errorf(report.ControlBadRequest, `the body must have either "ids", a list, or "all": true`))
			return
		}
		if changed := b.MarkNotificationsRead(in.IDs); len(changed) > 0 {
			s.hub.Publish(Envelope{Kind: KindRead, IDs: changed})
		}
		w.WriteHeader(http.StatusNoContent)
	})
	s.handle("POST /v1/notifications/{id}/shown", ofDevice(func(w http.ResponseWriter, r *http.Request, device string) {
		b.NotificationShown(device, r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	}))
	s.handle("POST /v1/notifications/presence", ofDevice(func(w http.ResponseWriter, r *http.Request, device string) {
		// PresenceBody, but one that leaves visible out is told apart.
		var in struct {
			Visible *bool `json:"visible"`
		}
		if !body(w, r, &in) {
			return
		}
		if in.Visible == nil {
			fail(w, http.StatusBadRequest, report.Errorf(report.ControlBadRequest, `the body must have "visible": true or false`))
			return
		}
		b.SetVisible(device, *in.Visible)
		w.WriteHeader(http.StatusNoContent)
	}))

	s.handle("GET /v1/push", ofDevice(func(w http.ResponseWriter, r *http.Request, device string) {
		info, err := b.PushInfo(device)
		if err != nil {
			failAction(w, err)
			return
		}
		reply(w, http.StatusOK, info)
	}))
	s.handle("PUT /v1/push/subscription", ofDevice(func(w http.ResponseWriter, r *http.Request, device string) {
		var in SubscriptionBody
		if body(w, r, &in) {
			done(w, b.SubscribePush(device, in.Subscription, in.Anyway))
		}
	}))
	s.handle("DELETE /v1/push/subscription", ofDevice(func(w http.ResponseWriter, r *http.Request, device string) {
		done(w, b.UnsubscribePush(device))
	}))
	s.handle("PUT /v1/push/settings", ofDevice(func(w http.ResponseWriter, r *http.Request, device string) {
		var in notify.Settings
		if body(w, r, &in) {
			done(w, b.SetPushSettings(device, in))
		}
	}))
	s.handle("POST /v1/push/test", ofDevice(func(w http.ResponseWriter, r *http.Request, device string) {
		result, err := b.TestPush(r.Context(), device)
		if err != nil {
			failAction(w, err)
			return
		}
		reply(w, http.StatusOK, result)
	}))

	s.handle("GET /v1/notify/tokens", func(w http.ResponseWriter, r *http.Request) {
		list, err := b.NotifyTokens()
		if err != nil {
			failAction(w, err)
			return
		}
		if list == nil {
			list = []NotifyToken{}
		}
		reply(w, http.StatusOK, list)
	})
	s.handle("POST /v1/notify/tokens", func(w http.ResponseWriter, r *http.Request) {
		var in NotifyTokenBody
		if !body(w, r, &in) {
			return
		}
		token, err := b.AddNotifyToken(in.Name)
		if err != nil {
			failAction(w, err)
			return
		}
		reply(w, http.StatusCreated, NewNotifyToken{Name: in.Name, Token: token})
	})
	s.handle("DELETE /v1/notify/tokens/{name}", noContent(func(r *http.Request) error {
		return b.RemoveNotifyToken(r.PathValue("name"))
	}))
}

// Notifications returns the history and how much of it is unread.
func (c *Client) Notifications(ctx context.Context) (NotificationList, error) {
	var out NotificationList
	err := c.actMethod(ctx, http.MethodGet, "/v1/notifications", nil, &out, false)
	return out, err
}

// MarkNotificationsRead marks the notifications with ids as read, or all of
// them when ids is nil.
func (c *Client) MarkNotificationsRead(ctx context.Context, ids []string) error {
	return c.act(ctx, "/v1/notifications/read", ReadBody{IDs: ids, All: ids == nil}, nil, false)
}

// NotifyTokens lists the tokens that send notifications.
func (c *Client) NotifyTokens(ctx context.Context) ([]NotifyToken, error) {
	var out []NotifyToken
	err := c.actMethod(ctx, http.MethodGet, "/v1/notify/tokens", nil, &out, false)
	return out, err
}

// AddNotifyToken makes a token called name and returns it. It is a secret,
// and is not told again.
func (c *Client) AddNotifyToken(ctx context.Context, name string) (string, error) {
	var out NewNotifyToken
	err := c.act(ctx, "/v1/notify/tokens", NotifyTokenBody{Name: name}, &out, false)
	return out.Token, err
}

// RemoveNotifyToken ends the token called name.
func (c *Client) RemoveNotifyToken(ctx context.Context, name string) error {
	return c.actMethod(ctx, http.MethodDelete, "/v1/notify/tokens/"+esc(name), nil, nil, false)
}
