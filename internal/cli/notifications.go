package cli

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// notifications is the run's notification service, with the files it works
// over, which the control API reads and changes too.
type notifications struct {
	*notify.Service
	history *notify.Store
	push    *notify.PushStore
	tokens  *notify.Tokens
	link    *link.Service // to another core
	// networked is whether networked mode is on, and paired the IDs of the
	// paired devices, as the service has them.
	networked func() bool
	paired    func() ([]string, error)
	// offline is devices.json, opened once for status to name devices from
	// while the core has no store open. Each use of the store takes its lock
	// and looks at the file, which it reads when the time or size has changed,
	// and every time while it can't be used.
	offline func() (*devices.Store, error)
	pruning sync.WaitGroup // forgetUnpaired's goroutine
}

// notesClosing runs as a core is about to close its notification service. It
// does nothing; tests replace it, to see that nothing then still sends.
var notesClosing = func() {}

// Close is the service's, and waits for forgetUnpaired and the link too.
func (n *notifications) Close() {
	notesClosing()
	n.link.Close()
	n.Service.Close()
	n.pruning.Wait()
}

// forgetUnpaired drops, in the background, what is held for the pushes of
// devices revoked while no core ran. Only a core that has started may call it,
// before Close: until then the push file may be another core's. When it can't
// be done nothing is lost, as only paired devices are pushed to.
func (n *notifications) forgetUnpaired() {
	n.pruning.Go(func() { _ = n.push.Prune(n.paired) })
}

// kept returns err, from a change to what is held for the device's pushes,
// or an error when the device is no longer paired. A request that passed the
// gate just before the device was revoked can end after RevokeDevice has
// forgotten it, so what it kept is forgotten here.
func (n *notifications) kept(device string, err error) error {
	if err != nil {
		return err
	}
	ids, err := n.paired()
	if err != nil || slices.Contains(ids, device) {
		return nil // the change was made, and may be the device's
	}
	_ = n.push.Forget(device)
	return report.Errorf(report.NotifyDeviceNeeded, "This device is no longer paired.")
}

// Check returns the name of a sender's token. With Send it makes the service
// what the network host sends through.
func (n *notifications) Check(token string) (string, bool) { return n.tokens.Check(token) }

// openNotifications makes the core's notification service, over the history,
// push file and tokens in the data directory, publishing each notification on
// hub.
// eng and paired hold the run's engine and its open devices store, each nil
// until there is one; onAtStart is whether the config read at start turns
// networked mode on. problem is the warning to report when the history on
// disk couldn't be used, or nil.
//
// The service's Close waits for what it asks of the two, so neither may wait
// for anything the shutdown has stopped or holds.
func openNotifications(onAtStart bool, eng *atomic.Pointer[engine.Engine], paired *atomic.Pointer[devices.Store], hub *control.Hub) (notes *notifications, problem *report.Message, err error) {
	historyPath, err := config.NotificationsPath()
	if err != nil {
		return nil, nil, err
	}
	pushPath, err := config.PushPath()
	if err != nil {
		return nil, nil, err
	}
	tokensPath, err := config.NotifyTokensPath()
	if err != nil {
		return nil, nil, err
	}
	history := notify.OpenStore(historyPath, time.Now)
	if err := history.Problem(); err != nil {
		problem = report.Warnf(report.NotifyHistory, "Notifications go on, but their history on disk couldn't be used: %s", err).Wrap(err)
	}
	push := notify.OpenPushStore(pushPath, time.Now)
	// Without an id the records say no core. The agents' socket needs the
	// same id, so why there is none is said there.
	core, _ := config.InstallID()
	// Networked mode being on is enough, listening or not: a push needs only
	// the internet, so a slow start or a firewall in the way of this core
	// must not lose an alert.
	networked := func() bool {
		if e := eng.Load(); e != nil {
			return e.NetworkState().On
		}
		return onAtStart
	}
	// With no store open, as while the page is not served, the devices are
	// read from the file, as for the control API.
	pairedIDs := func() ([]string, error) {
		store := paired.Load()
		if store == nil {
			var err error
			if store, err = offlineDevices(); err != nil {
				return nil, err
			}
		}
		list, err := store.List()
		if err != nil {
			return nil, err
		}
		ids := make([]string, len(list))
		for i, d := range list {
			ids[i] = d.ID
		}
		return ids, nil
	}
	svc := notify.New(notify.Options{
		Store:     history,
		Push:      push,
		Pusher:    &notify.Pusher{Keys: push.Keys},
		Paired:    pairedIDs,
		Networked: networked,
		Core:      core,
		// A hub never waits for a client: one that reads too slowly loses
		// what waits for it and is sent a reset. It needs no server either,
		// so this is safe while the core stops.
		Publish: func(n notify.Notification) {
			seen := notes.SeenFrom(n, core)
			hub.Publish(control.Envelope{Kind: control.KindNotification, Notification: &seen})
		},
		Other: func() (notify.OtherCore, bool) { return notes.link.OtherCore() },
		Read:  func(ids []string) { hub.Publish(control.Envelope{Kind: control.KindRead, IDs: ids}) },
		Now:   time.Now,
	})
	notes = &notifications{
		Service: svc, history: history, push: push, tokens: notify.OpenTokens(tokensPath, time.Now),
		networked: networked, paired: pairedIDs,
		offline: sync.OnceValues(offlineDevices),
	}
	if notes.link, err = openLink(core, eng, notes); err != nil {
		svc.Close()
		return nil, nil, err
	}
	return notes, problem, nil
}

// Notifications is the history as this core's clients see it, newest first.
func (o *coreOps) Notifications() []notify.Seen { return o.notes.List() }

// MarkNotificationsRead marks the notifications with ids as read, or every
// one when ids is nil, and returns those that were unread. An error means
// they are read for this run but that was not saved, which a user who marks
// an alert as read has no use for.
func (o *coreOps) MarkNotificationsRead(ids []string) []string {
	changed, _ := o.notes.history.MarkRead(ids)
	return changed
}

// NotificationShown says that the device's app showed the notification id.
func (o *coreOps) NotificationShown(device, id string) { o.notes.Shown(device, id) }

// SetVisible says whether the device's app is open and in view.
func (o *coreOps) SetVisible(device string, visible bool) { o.notes.SetVisible(device, visible) }

// pushStatus is how pushes to the paired devices go, for status; nil when
// there is nothing to say. Clients ask for status every second, so it reads
// what the push store has seen, and reads a file again only once it has
// changed, or while it can't be used.
func (o *coreOps) pushStatus() *control.PushStatus {
	if o.notes == nil {
		return nil
	}
	records, err := o.notes.push.Seen()
	return pushStatusOf(records, err, func() ([]devices.Device, error) {
		store := o.devices
		if store == nil {
			var err error
			if store, err = o.notes.offline(); err != nil {
				return nil, err
			}
		}
		return store.List()
	})
}

// PushInfo is what the device's app needs to take pushes, and its choices.
func (o *coreOps) PushInfo(device string) (control.PushInfo, error) {
	key, err := o.notes.push.PublicKey()
	if err != nil {
		return control.PushInfo{}, err
	}
	d, err := o.notes.push.Device(device)
	if err != nil {
		return control.PushInfo{}, err
	}
	info := control.PushInfo{Available: o.notes.networked(), PublicKey: key, Settings: d.Settings, Events: notify.EventRows()}
	if d.Sub != nil {
		info.Endpoint = d.Sub.Endpoint
	}
	// A link file that can't be used doesn't keep the app from the rest.
	// LinkInfo says what is wrong with it, and SubscribePush refuses.
	if info.Through, err = o.notes.link.Through(device); err != nil && !linkFileBad(err) {
		return control.PushInfo{}, err
	}
	return info, nil
}

// SubscribePush keeps sub as where the device takes pushes, which a core that
// joined another does only once anyway is set.
func (o *coreOps) SubscribePush(device string, sub notify.Subscription, anyway bool) error {
	return o.notes.kept(device, o.notes.link.Subscribe(device, sub, anyway))
}

// UnsubscribePush stops pushes to the device, keeping its settings.
func (o *coreOps) UnsubscribePush(device string) error { return o.notes.push.Unsubscribe(device) }

// SetPushSettings replaces the device's choices.
func (o *coreOps) SetPushSettings(device string, v notify.Settings) error {
	return o.notes.kept(device, o.notes.push.SetSettings(device, v))
}

// TestPush pushes a test to the device.
func (o *coreOps) TestPush(ctx context.Context, device string) (notify.Result, error) {
	return o.notes.SendTest(ctx, device)
}

// NotifyTokens lists the tokens that send notifications.
func (o *coreOps) NotifyTokens() ([]control.NotifyToken, error) {
	held, err := o.notes.tokens.List()
	if err != nil {
		return nil, err
	}
	list := make([]control.NotifyToken, len(held))
	for i, t := range held {
		list[i] = control.NotifyToken(t)
	}
	return list, nil
}

// AddNotifyToken makes a token called name and returns it, this once.
func (o *coreOps) AddNotifyToken(name string) (string, error) { return o.notes.tokens.Add(name) }

// RemoveNotifyToken ends the token called name.
func (o *coreOps) RemoveNotifyToken(name string) error { return removeToken(o.notes.tokens, name) }

// devicePush is how pushes to the device with id go; nil when it never
// subscribed. It is nil too when the push file can't be read, which must not
// keep the user from seeing and revoking devices: GET /v1/push says why.
func (n *notifications) devicePush(id string) *control.DevicePush {
	if n == nil {
		return nil
	}
	d, err := n.push.Device(id)
	if err != nil {
		return nil
	}
	return devicePushOf(d)
}

// devicePushOf is d as clients are told of it; nil when it never subscribed.
func devicePushOf(d notify.PushDevice) *control.DevicePush {
	if d.Sub == nil && d.Confirmed.IsZero() {
		return nil
	}
	return &control.DevicePush{Subscribed: d.Sub != nil, Confirmed: d.Confirmed, LastPush: d.LastPush, LastError: d.LastError}
}
