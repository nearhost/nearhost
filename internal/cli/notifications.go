package cli

import (
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// openNotifications makes the core's notification service, over the history
// and push file in the data directory. eng and paired hold the run's engine
// and its open devices store, each nil until there is one; onAtStart is
// whether the config read at start turns networked mode on. problem is the
// warning to report when the history on disk couldn't be used, or nil.
//
// The service's Close waits for what it asks of the two, so neither may wait
// for anything the shutdown has stopped or holds.
func openNotifications(onAtStart bool, eng *atomic.Pointer[engine.Engine], paired *atomic.Pointer[devices.Store]) (svc *notify.Service, problem *report.Message, err error) {
	historyPath, err := config.NotificationsPath()
	if err != nil {
		return nil, nil, err
	}
	pushPath, err := config.PushPath()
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
	return notify.New(notify.Options{
		Store:  history,
		Push:   push,
		Pusher: &notify.Pusher{Keys: push.Keys},
		// With no store open, as while the page is not served, the devices
		// are read from the file, as for the control API.
		Paired: func() ([]string, error) {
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
		},
		// Networked mode being on is enough, listening or not: a push needs
		// only the internet, so a slow start or a firewall in the way of
		// this core must not lose an alert.
		Networked: func() bool {
			if e := eng.Load(); e != nil {
				return e.NetworkState().On
			}
			return onAtStart
		},
		Core:    core,
		Publish: func(notify.Notification) {}, // no open app is told of them yet
		Now:     time.Now,
	}), problem, nil
}
