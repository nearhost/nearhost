package notify

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

const (
	// answerWithin is the longest a sender waits to hear what became of its
	// notification.
	answerWithin = 10 * time.Second
	// visibleFor is how long an app that said it is visible is believed.
	visibleFor = 45 * time.Second
	// showWithin is how long a visible app has to say it showed a
	// notification. A phone that locked a moment ago still looks visible, so
	// one that says nothing is pushed to.
	showWithin = 3 * time.Second
	// retryFor is how long after the first try a push is tried again.
	retryFor = 10 * time.Minute
)

// retryAt is when a push is tried again after the first try. Then it is tried
// every retryEvery.
var retryAt = []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute}

const retryEvery = 2 * time.Minute

// Result is what a sender hears about its notification.
type Result struct {
	ID        string `json:"id"`
	Duplicate bool   `json:"duplicate"` // the ID was known, so nothing new was sent
	Delivered int    `json:"delivered"`
	Reason    Reason `json:"reason,omitempty"`
}

// Options is what a Service works with. Every field is needed.
type Options struct {
	Store *Store
	Push  *PushStore
	// Pusher makes one push. It gives an error with every outcome but Took,
	// in words fit to show and without the endpoint.
	Pusher interface {
		Push(context.Context, Subscription, Notification) (Outcome, error)
	}
	Paired    func() ([]string, error) // the IDs of the paired devices
	Networked func() bool              // devices can reach this core
	Core      string                   // config.ID
	// Publish gives a notification to the apps that are open. It is called
	// once for each new record, when it is in the history and before any push,
	// so that a visible app can show it and call Shown. It is called once more
	// for a record whose delivery was still pending when its sender was
	// answered, when that delivery ends: a reader must take an ID it has seen
	// as an update, not as a new notification.
	Publish func(Notification)
	Now     func() time.Time
}

// Service sends notifications: it keeps each in the history, publishes it to
// the open apps and pushes it to the devices whose settings let it through. It
// is safe for concurrent use.
type Service struct {
	o    Options
	ctx  context.Context // ends at Close
	stop context.CancelFunc
	work sync.WaitGroup // calls and goroutines that Close waits for

	// accepting is held from looking an ID up to saving its record, so that
	// one ID is sent once. It covers limits. mu may be taken under it, never
	// the reverse.
	accepting sync.Mutex
	limits    *limiter

	// mu covers the fields below. Nothing that may block is called under it.
	mu       sync.Mutex
	closed   bool
	active   map[string]*delivery // by record ID
	visible  map[string]time.Time // when each device last said its app is visible
	waits    map[wait]chan bool   // the devices given time to show a notification
	own      []Notification       // from SendOwn, not yet accepted
	draining bool                 // a goroutine is taking from own
}

// wait names the time given to one device to show one notification.
type wait struct{ device, id string }

// delivery is one record on its way. Only the goroutine that delivers it uses
// n; the result and err are set before answered is closed.
type delivery struct {
	n        Notification
	timeout  <-chan time.Time // when to answer at the latest
	answered chan struct{}
	result   Result
	err      error
}

// target is a device a delivery goes to.
type target struct {
	device PushDevice
	shown  chan bool // true once it showed the notification, false once hidden; nil for one that is not visible
}

// New returns a service, having settled what a core that stopped left pending:
// its retries don't go on.
func New(o Options) *Service {
	// An error means the change holds but was not saved, and history must not
	// stop alerts.
	_ = o.Store.settlePending()
	ctx, stop := context.WithCancel(context.Background())
	return &Service{
		o: o, ctx: ctx, stop: stop, limits: newLimiter(),
		active: map[string]*delivery{}, visible: map[string]time.Time{}, waits: map[wait]chan bool{},
	}
}

// Close cancels the pushes under way and the retries, and waits for them and
// for every call. A record still pending stays so in the history, for New to
// settle. Later sends are refused.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.stop()
	s.work.Wait()
}

// begin counts a call as work Close waits for, or refuses it after Close. The
// caller must call s.work.Done.
func (s *Service) begin() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errStopping()
	}
	s.work.Add(1)
	return nil
}

func errStopping() error {
	return report.Errorf(report.CoreNotRunning, "Nearhost is stopping, so it can't deliver the notification.")
}

// Send sends in from src and says what became of it, waiting at most
// answerWithin for each device's first answer. An ID that is known sends
// nothing: its result is that of the first send, once there is one. When ctx
// ends Send returns, but the delivery goes on.
func (s *Service) Send(ctx context.Context, src Source, in Input) (Result, error) {
	if err := s.begin(); err != nil {
		return Result{}, err
	}
	defer s.work.Done()
	in, err := Clean(in)
	if err != nil {
		return Result{}, err
	}
	d, known, err := s.accept(Notification{
		ID: in.ID, Title: in.Title, Body: in.Body, Link: in.Link, Priority: in.Priority,
		App: in.App, Key: in.Key, Source: src,
	}, true)
	if err != nil {
		return Result{}, err
	}
	if !known {
		s.work.Go(func() { s.deliver(d, s.publish(d)) })
	}
	select {
	case <-d.answered:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	if d.err != nil {
		return Result{}, d.err
	}
	result := d.result
	result.Duplicate = known
	return result, nil
}

// SendOwn sends one of Nearhost's own notifications, which no limit applies
// to. The caller fills in what it says and the name of its source. SendOwn
// returns at once, and they are sent in the order given, so that a recovery
// follows its failure. After Close it does nothing.
func (s *Service) SendOwn(n Notification) {
	n.Title = cut(safetext.Line(n.Title), maxTitle)
	n.Body = cut(safetext.Lines(n.Body), maxBody)
	if n.ID == "" {
		n.ID = newID()
	}
	if n.Priority == "" {
		n.Priority = Normal
	}
	n.Source.Kind = FromNearhost
	n.Read, n.Delivered = false, 0

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.own = append(s.own, n)
	if !s.draining {
		s.draining = true
		s.work.Go(s.drain)
	}
}

// drain accepts and publishes what SendOwn queued, one after another, and
// leaves the pushes to goroutines.
func (s *Service) drain() {
	for {
		s.mu.Lock()
		if len(s.own) == 0 {
			s.own, s.draining = nil, false
			s.mu.Unlock()
			return
		}
		n := s.own[0]
		s.own = s.own[1:]
		s.mu.Unlock()

		// Only a limit is an error, and none applies.
		if d, known, _ := s.accept(n, false); !known {
			targets := s.publish(d)
			s.work.Go(func() { s.deliver(d, targets) })
		}
	}
}

// accept puts n in the history and returns its delivery, for the caller to
// publish and deliver. For an ID that is known it returns the delivery under
// way, or one already answered, and true. limited says whether the limits
// apply; reaching one is the only error.
func (s *Service) accept(n Notification, limited bool) (d *delivery, known bool, err error) {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	if d := s.known(n.ID); d != nil {
		return d, true, nil
	}
	n.Core, n.Created = s.o.Core, s.o.Now()
	if limited {
		if left := s.limits.allow(n.Source, n.App, n.Created); left > 0 {
			seconds := int(math.Ceil(left.Seconds()))
			return nil, false, report.Errorf(report.NotifyLimited, "Too many notifications in 5 minutes; try again in %d s.", seconds).
				With("seconds", seconds)
		}
	}
	n.Reason = ReasonPending
	if n.Priority == Low && !s.recovers(n) {
		n.Reason = ReasonLow
	}
	d = &delivery{n: n, timeout: time.After(answerWithin), answered: make(chan struct{})}
	// An error means the record is kept for this run but was not saved: an
	// alert outlives a disk fault.
	_ = s.o.Store.Add(n)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active[n.ID] = d
	return d, false, nil
}

// known is the delivery to answer a send of a known ID with, or nil if id is
// new. The caller holds s.accepting.
func (s *Service) known(id string) *delivery {
	s.mu.Lock()
	d := s.active[id]
	s.mu.Unlock()
	if d != nil && !d.isAnswered() {
		return d
	}
	if n, ok := s.o.Store.Get(id); ok {
		d = &delivery{n: n, answered: make(chan struct{})}
		d.answer(nil)
	}
	// One that is being retried is known even if the history has dropped it.
	return d
}

// recovers reports whether n replaces a record that was pushed: the user must
// hear of the recovery too. A record still pending counts, at worst for one
// push too many.
func (s *Service) recovers(n Notification) bool {
	last, ok := s.o.Store.Latest(n.Source, n.App, n.Key)
	return ok && (last.Delivered > 0 || last.Reason == ReasonPending)
}

func (d *delivery) isAnswered() bool {
	select {
	case <-d.answered:
		return true
	default:
		return false
	}
}

// answer tells the senders how the delivery stands, or err. Only the first
// call counts.
func (d *delivery) answer(err error) {
	if !d.isAnswered() {
		d.result, d.err = Result{ID: d.n.ID, Delivered: d.n.Delivered, Reason: d.n.Reason}, err
		close(d.answered)
	}
}

// record keeps how the delivery of d stands in its record. A record that has
// gone from the history is left gone.
func (s *Service) record(d *delivery, delivered int, reason Reason) {
	if d.n.Delivered == delivered && d.n.Reason == reason {
		return
	}
	d.n.Delivered, d.n.Reason = delivered, reason
	// An error means it was not saved, as in accept.
	_ = s.o.Store.Update(d.n.ID, func(n *Notification) { n.Delivered, n.Reason = delivered, reason })
}

// publish works out which devices d goes to, and publishes it with the reason
// if there are none. A visible app may answer from within Publish, so its wait
// is set up first.
func (s *Service) publish(d *delivery) []target {
	var targets []target
	if d.n.Reason != ReasonLow {
		devices, reason := s.devicesFor(d.n)
		for _, device := range devices {
			targets = append(targets, target{device, s.expectShown(device.DeviceID, d.n.ID)})
		}
		s.record(d, 0, reason)
	}
	s.o.Publish(d.n)
	return targets
}

// devicesFor is the devices to push n to, or the reason there are none.
func (s *Service) devicesFor(n Notification) ([]PushDevice, Reason) {
	if !s.o.Networked() {
		return nil, ReasonNotNetworked
	}
	devices, err := s.subscribed()
	if err != nil || n.expiredAt(s.o.Now()) {
		return nil, ReasonPushFailed
	}
	if len(devices) == 0 {
		return nil, ReasonNoDevices
	}
	devices = slices.DeleteFunc(devices, func(d PushDevice) bool { return !d.Settings.allow(n) })
	if len(devices) == 0 {
		return nil, ReasonMuted
	}
	return devices, ReasonPending
}

// subscribed is the paired devices that take pushes.
func (s *Service) subscribed() ([]PushDevice, error) {
	paired, err := s.o.Paired()
	if err != nil {
		return nil, err
	}
	return s.o.Push.Subscribed(paired)
}

// expiredAt reports whether n must no longer be pushed at time at.
func (n Notification) expiredAt(at time.Time) bool {
	return !n.Expires.IsZero() && !at.Before(n.Expires)
}

// allow reports whether the settings let n through to the device.
func (v Settings) allow(n Notification) bool {
	return !(n.Event != "" && slices.Contains(v.Off, n.Event)) &&
		!slices.ContainsFunc(v.Muted, func(m Mute) bool { return m.Source == n.Source && (m.All || m.App == n.App) })
}

// step is news of the push to one device.
type step struct {
	first     bool // the first from this device
	done      bool // nothing more will come
	delivered bool
	stopped   bool // Close ended it
}

// deliver pushes d to targets, answers its senders and keeps the outcome. It
// returns when no push is left to try.
func (s *Service) deliver(d *delivery, targets []target) {
	steps := make(chan step, 2*len(targets)) // each sends at most two
	n := d.n                                 // d.n changes as the steps come in
	for _, t := range targets {
		s.work.Go(func() { s.pushTo(n, t, steps) })
	}
	silent, open, stopped := len(targets), len(targets), false
	for open > 0 {
		select {
		case news := <-steps:
			if news.first {
				silent--
			}
			if news.done {
				open--
			}
			if news.delivered {
				s.record(d, d.n.Delivered+1, ReasonDelivered)
			}
			stopped = stopped || news.stopped
		case <-d.timeout:
			d.answer(nil)
		}
		if silent == 0 && open > 0 {
			d.answer(nil)
		}
	}

	var err error
	if d.n.Reason == ReasonPending {
		if stopped {
			err = errStopping() // left pending, for New
		} else {
			s.record(d, 0, ReasonPushFailed)
		}
	}
	d.answer(err)
	s.mu.Lock()
	delete(s.active, d.n.ID)
	s.mu.Unlock()
	if d.result.Reason == ReasonPending && d.n.Reason != ReasonPending {
		// As it is now: it may have been read meanwhile.
		if n, ok := s.o.Store.Get(d.n.ID); ok {
			s.o.Publish(n)
		}
	}
}

// pushTo gets n to one device, by its app if that is visible or else by push,
// and tells steps how it goes.
func (s *Service) pushTo(n Notification, t target, steps chan<- step) {
	end := step{first: true, done: true}
	defer func() { steps <- end }()

	device := t.device
	again := t.shown != nil // time has passed since device was looked up
	if again && s.wasShown(t, n.ID) {
		end.delivered = true
		return
	}
	began := s.o.Now()
	for try := 0; ; try++ {
		if s.ctx.Err() != nil {
			end.stopped = true
			return
		}
		if n.expiredAt(s.o.Now()) {
			return
		}
		var err error
		if again {
			// It may have been revoked, muted or subscribed anew.
			var ok bool
			if device, ok, err = s.lookAgain(device.DeviceID, n); err == nil && !ok {
				return
			}
		}
		outcome := Retry // what an error above comes to: whether it may be pushed to isn't known
		if err == nil {
			outcome, _ = s.pushOnce(s.ctx, device, n)
		}
		if outcome == Took {
			end.delivered = true
			return
		}
		if s.ctx.Err() != nil {
			continue // the push was called off, which is no answer
		}
		if outcome != Retry {
			return
		}

		after := retryEvery * time.Duration(try-len(retryAt)+2)
		if try < len(retryAt) {
			after = retryAt[try]
		}
		next := began.Add(after)
		if after > retryFor || n.expiredAt(next) {
			return
		}
		if end.first {
			end.first = false
			steps <- step{first: true}
		}
		select {
		case <-time.After(next.Sub(s.o.Now())):
		case <-s.ctx.Done():
		}
		again = true
	}
}

// lookAgain is the device with id as it is now, and whether n may still be
// pushed to it.
func (s *Service) lookAgain(id string, n Notification) (PushDevice, bool, error) {
	devices, err := s.subscribed()
	if err != nil {
		return PushDevice{DeviceID: id}, false, err
	}
	i := slices.IndexFunc(devices, func(d PushDevice) bool { return d.DeviceID == id })
	if i < 0 || !devices[i].Settings.allow(n) {
		return PushDevice{DeviceID: id}, false, nil
	}
	return devices[i], true, nil
}

// pushOnce pushes n to device and keeps the outcome with its subscription. A
// push that ctx ended says nothing about the device, so it is not kept.
func (s *Service) pushOnce(ctx context.Context, device PushDevice, n Notification) (Outcome, error) {
	outcome, err := s.o.Pusher.Push(ctx, *device.Sub, n)
	// What can't be kept is only news for nearhost doctor, or a subscription
	// the next push finds gone again.
	switch {
	case outcome == Took:
		_ = s.o.Push.Result(device.DeviceID, device.Sub.Endpoint, "")
	case ctx.Err() != nil:
	case outcome == Gone:
		_ = s.o.Push.Gone(device.DeviceID, device.Sub.Endpoint)
	default:
		_ = s.o.Push.Result(device.DeviceID, device.Sub.Endpoint, err.Error())
	}
	return outcome, err
}

// SetVisible says whether the app on the device is open and in view. An app
// that stays so says it again within visibleFor. One that is hidden no longer
// has time to show anything: what it was given is pushed at once.
func (s *Service) SetVisible(deviceID string, visible bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.o.Now()
	for id, seen := range s.visible {
		if now.Sub(seen) > visibleFor {
			delete(s.visible, id)
		}
	}
	if visible {
		s.visible[deviceID] = now
		return
	}
	delete(s.visible, deviceID)
	for w := range s.waits {
		if w.device == deviceID {
			s.endWait(w, false)
		}
	}
}

// Shown says that the app on the device showed the notification with id. It
// counts only while the device is given time to, so not after a push.
func (s *Service) Shown(deviceID, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endWait(wait{deviceID, id}, true)
}

// endWait ends w, if it hasn't ended, telling it whether the notification was
// shown. The caller holds s.mu.
func (s *Service) endWait(w wait, shown bool) {
	if ch, ok := s.waits[w]; ok {
		delete(s.waits, w)
		ch <- shown // it has room, and w can't be ended twice
	}
}

// expectShown starts a wait for the device to show the notification with id.
// It returns nil when the app there is not visible.
func (s *Service) expectShown(deviceID, id string) chan bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen, ok := s.visible[deviceID]
	if !ok || s.o.Now().Sub(seen) > visibleFor {
		return nil
	}
	ch := make(chan bool, 1)
	s.waits[wait{deviceID, id}] = ch
	return ch
}

// wasShown gives t showWithin to show the notification with id, and reports
// whether it did.
func (s *Service) wasShown(t target, id string) bool {
	select {
	case shown := <-t.shown:
		return shown
	case <-time.After(showWithin):
	case <-s.ctx.Done():
	}
	s.mu.Lock()
	s.endWait(wait{t.device.DeviceID, id}, false)
	s.mu.Unlock()
	return <-t.shown // true if it was shown just before the wait ended
}

// CanPush reports whether a push could reach a device now: this core is
// networked and a paired device takes pushes.
func (s *Service) CanPush() bool {
	if !s.o.Networked() {
		return false
	}
	devices, err := s.subscribed()
	return err == nil && len(devices) > 0
}

// SendTest pushes "Test from Nearhost" to one device, whatever its settings.
// It is tried once, and neither listed nor published. The error is for a test
// that couldn't be made; a push that failed is a Result, and why is kept as
// the device's LastError.
func (s *Service) SendTest(ctx context.Context, deviceID string) (Result, error) {
	if err := s.begin(); err != nil {
		return Result{}, err
	}
	defer s.work.Done()
	n := Notification{
		ID: newID(), Title: "Test from Nearhost", Priority: Normal,
		Source: Source{Kind: FromNearhost}, Core: s.o.Core, Created: s.o.Now(),
	}
	if !s.o.Networked() {
		return Result{ID: n.ID, Reason: ReasonNotNetworked}, nil
	}
	devices, err := s.subscribed()
	if err != nil {
		return Result{ID: n.ID, Reason: ReasonPushFailed}, err
	}
	i := slices.IndexFunc(devices, func(d PushDevice) bool { return d.DeviceID == deviceID })
	if i < 0 {
		return Result{ID: n.ID, Reason: ReasonNoDevices}, nil
	}

	pushing, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	outcome, _ := s.pushOnce(pushing, devices[i], n)
	switch {
	case outcome == Took:
		return Result{ID: n.ID, Delivered: 1}, nil
	case ctx.Err() != nil:
		return Result{}, ctx.Err()
	case s.ctx.Err() != nil:
		return Result{}, errStopping()
	}
	return Result{ID: n.ID, Reason: ReasonPushFailed}, nil
}
