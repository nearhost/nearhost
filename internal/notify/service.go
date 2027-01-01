package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	// retryFor is how long after the first try a push is tried again. If the
	// last try finds that the device has renewed its subscription, the push to
	// the new endpoint can come just after that.
	retryFor = 10 * time.Minute
	// retryGap is the least time between an answer, or the lack of one, and
	// the next try.
	retryGap = 5 * time.Second
	// maxRenewals is how many times one delivery follows a device to a new
	// endpoint, so that one renewing over and over ends.
	maxRenewals = 3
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
	// Pusher makes one push from this core.
	Pusher    pusher
	Paired    func() ([]string, error) // the IDs of the paired devices
	Networked func() bool              // networked mode is on, so devices may take pushes
	Core      string                   // config.ID
	// Publish gives a notification to the apps that are open. It is called
	// once for each new record, when it is in the history and before any push,
	// so that a visible app can show it and call Shown. It is called once more
	// for a record that was pending then: when the first device has it, or when
	// the delivery ends without one, but not when Close ends it. A reader must take an ID it has seen as an update, not as a new
	// notification. A record that a newer one with its key has replaced is not
	// published again, as lists hide it, so an update always comes before the
	// newer record.
	//
	// Every send waits for an update to be published, so Publish must not
	// block, nor call Send, SendTest or Close. It may call Shown and
	// SetVisible.
	Publish func(Notification)
	// Read tells the open apps which notifications were read on the other
	// core. It is called as Publish is.
	Read func(ids []string)
	Now  func() time.Time
}

// Service sends notifications: it keeps each in the history, publishes it to
// the open apps and pushes it to the devices whose settings let it through. It
// is safe for concurrent use.
type Service struct {
	o    Options
	ctx  context.Context // ends at Close
	stop context.CancelFunc
	work sync.WaitGroup // calls and goroutines that Close waits for

	linked Linked // the other core, or nil; see SetLinked
	once   oncePusher

	// accepting is held from looking an ID up to saving its record, so that
	// one ID is sent once, and while a record is published, so that no newer
	// one is accepted, nor its ID in the list changed, meanwhile. It covers limits. mu may be taken under
	// it, never the reverse, and Shown and SetVisible, which Publish may call,
	// never take it.
	accepting sync.Mutex
	limits    *limiter

	// mu covers the fields below. Nothing that may block is called under it.
	mu       sync.Mutex
	closed   bool
	active   map[keptAt]*delivery
	visible  map[string]time.Time // when each device last said its app is visible
	waits    map[wait]chan bool   // the devices given time to show a notification
	own      []ownStep            // from SendOwn and End, not yet dealt with
	draining bool                 // a goroutine is taking from own
}

// ownStep is one call of SendOwn, with n, or of End, with the ID to end.
type ownStep struct {
	n   Notification
	end string
}

// delivery is one record on its way. Only the goroutine that delivers it uses
// n, and others use kept; the result and err are set before answered is closed.
type delivery struct {
	n        Notification
	kept     Notification     // n as it was accepted or read; never changes
	adopted  bool             // it is the other core's: see Adopt
	devices  int              // how many it goes to, once that is known; under Service.mu
	reached  bool             // the other core pushed it to as many; under Service.mu
	group    group            // what a newer record must share to replace this one
	over     chan struct{}    // closed, under Service.mu, once it is to be pushed no more
	replaced bool             // a newer record has; under Service.accepting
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

// New returns a service. The retries of a core that stopped don't go on: the
// store settles what it left pending as it reads it.
func New(o Options) *Service {
	ctx, stop := context.WithCancel(context.Background())
	s := &Service{
		o: o, ctx: ctx, stop: stop, limits: newLimiter(),
		active: map[keptAt]*delivery{}, visible: map[string]time.Time{}, waits: map[wait]chan bool{},
	}
	s.once = oncePusher{s: s, pushes: map[pushedTo]*onePush{}, limits: newLimiter(), counted: map[keptAt]time.Time{}}
	return s
}

// newDelivery is the delivery of n, whose senders are answered within so long.
func newDelivery(n Notification, within time.Duration) *delivery {
	return &delivery{
		n: n, kept: n, group: group{n.Source, n.App, n.Key}, over: make(chan struct{}),
		timeout: time.After(within), answered: make(chan struct{}),
	}
}

// at is where the record of d is kept.
func (d *delivery) at() keptAt { return keptAt{d.kept.Core, d.kept.ID} }

// Close cancels the pushes under way and the retries, and waits for them and
// for every call. A record still pending stays so in the history, which settles
// it when it is next read. Later sends are refused.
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
// answerWithin for each device's first answer. That covers the pushes and a
// visible app's time to show it, but not Networked, Paired or Publish: a slow
// one of those makes Send slower. An ID that src has sent before sends nothing:
// its result is that of the first send, once there is one. If another source
// has used the ID, the record gets one of its own, which the result has. When
// ctx ends Send returns, but the delivery goes on. An ID that src sent to the
// other core is answered by what that one has said of it, or adopted when that
// one left it pending and doesn't answer: that is no duplicate, as it is pushed
// for this sender.
func (s *Service) Send(ctx context.Context, src Source, in Input) (Result, error) {
	if err := s.begin(); err != nil {
		return Result{}, err
	}
	defer s.work.Done()
	d, known, err := s.take(src, in)
	if err != nil {
		return Result{}, err
	}
	if known && s.unpushed(d) {
		var adopted bool
		if d, adopted, err = s.repeated(ctx, d); err != nil {
			return Result{}, err
		}
		known = !adopted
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

// Post sends in from src as Send does, but returns once the notification is
// listed, with the record of it, and never waits for a device. It is for a
// sender that has no ID to give, whose second try after a slow answer would be
// a second alert.
func (s *Service) Post(src Source, in Input) (Notification, error) {
	if err := s.begin(); err != nil {
		return Notification{}, err
	}
	defer s.work.Done()
	d, _, err := s.take(src, in)
	if err != nil {
		return Notification{}, err
	}
	return d.kept, nil
}

// take cleans and accepts in from src and starts its delivery, unless it is
// known: a repeat. The caller has called begin.
func (s *Service) take(src Source, in Input) (d *delivery, known bool, err error) {
	if in, err = Clean(in); err != nil {
		return nil, false, err
	}
	d, known, err = s.accept(Notification{
		ID: in.ID, Title: in.Title, Body: in.Body, Link: in.Link, Priority: in.Priority,
		App: in.App, Key: in.Key, Source: src,
	}, true)
	if err == nil && !known {
		s.work.Go(func() { s.deliver(d, s.publish(d)) })
	}
	return d, known, err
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
	s.queueOwn(ownStep{n: n})
}

// End stops the pushes of the one of Nearhost's own notifications that SendOwn
// was given with id, once what it asks has been answered. It stays in the
// history, delivered or not as it is by then. End returns at once, and does
// nothing for an ID that is not on its way. A push already under way can't be
// called back.
func (s *Service) End(id string) { s.queueOwn(ownStep{end: id}) }

// queueOwn has drain deal with step after those queued before it, so that End
// finds what was sent just before.
func (s *Service) queueOwn(step ownStep) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.own = append(s.own, step)
	if !s.draining {
		s.draining = true
		s.work.Go(s.drain)
	}
}

// drain accepts and publishes what SendOwn queued, one after another, and
// leaves the pushes to goroutines. It ends what End queued.
func (s *Service) drain() {
	for {
		s.mu.Lock()
		if len(s.own) == 0 {
			s.own, s.draining = nil, false
			s.mu.Unlock()
			return
		}
		step := s.own[0]
		s.own = s.own[1:]
		if step.end != "" {
			if d := s.active[keptAt{s.o.Core, step.end}]; d != nil && d.group.source.Kind == FromNearhost {
				d.endPushes()
			}
			s.mu.Unlock()
			continue
		}
		s.mu.Unlock()

		// Only a limit is an error, and none applies.
		if d, known, _ := s.accept(step.n, false); !known {
			targets := s.publish(d)
			s.work.Go(func() { s.deliver(d, targets) })
		}
	}
}

// accept puts n in the history and returns its delivery, for the caller to
// publish and deliver. For an ID that n's source has sent before it returns the
// delivery under way, or one already answered, and true. limited says whether the limits
// apply; reaching one is the only error.
func (s *Service) accept(n Notification, limited bool) (d *delivery, known bool, err error) {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	if n.ID, d = s.identify(n); d != nil {
		return d, true, nil
	}
	now := s.o.Now()
	n.Core, n.Created = s.o.Core, now
	// What comes later in a group replaces the rest, whatever the clocks say:
	// this one's may have been put back, or be behind the other core's. Clients
	// go by whole milliseconds.
	if group := s.o.Store.sharing(group{n.Source, n.App, n.Key}); len(group) > 0 && !group[0].Created.Before(now) {
		n.Created = group[0].Created.Add(time.Millisecond)
	}
	if limited {
		if left := s.limits.allow(n.Source, n.App, now); left > 0 {
			return nil, false, overLimit(left)
		}
	}
	n.Reason = ReasonPending
	if n.Priority == Low && !s.recovers(n) {
		n.Reason = ReasonLow
	}
	d = newDelivery(n, answerWithin)
	// An error means the record is kept for this run but was not saved: an
	// alert outlives a disk fault.
	_ = s.o.Store.Add(n)
	s.mu.Lock()
	defer s.mu.Unlock()
	// The records n replaces are pushed no more, or "down" could arrive after
	// "recovered". Whether n is pushed as a recovery is already settled, so
	// their ending can't change it. A low one that isn't pushed ends no low one:
	// that is the recovery itself, which one device has and another has yet to
	// get. The clients have had its update.
	if n.Key != "" {
		for _, other := range s.active {
			if other.endedBy(n) {
				other.replaced = true
				other.endPushes()
			}
		}
	}
	s.active[d.at()] = d
	return d, false, nil
}

// endedBy reports whether n, which is newer, ends the pushes of d: it is of
// d's group, and not a low one that isn't pushed when d's is low too.
func (d *delivery) endedBy(n Notification) bool {
	return ends(n, d.kept)
}

// ends reports whether newer ends the pushes of older, as endedBy has it.
func ends(newer, older Notification) bool {
	same := group{newer.Source, newer.App, newer.Key} == group{older.Source, older.App, older.Key}
	return same && (newer.Reason != ReasonLow || older.Priority != Low)
}

// identify returns the delivery of the record that n repeats, or, if it
// repeats none, the ID for its own record. Two machines that run one script can
// make the same ID, so only the same source's is a repeat. A source whose ID is
// taken by another gets one derived from it, which it gets again when it
// repeats itself. The derived one is looked up even if the ID is free, as the
// other source's record may have left the history. The caller holds s.accepting.
func (s *Service) identify(n Notification) (string, *delivery) {
	free := ""
	for id, i := n.ID, 0; i < 2 || free == ""; i++ {
		d := s.known(id, n.Source)
		if d != nil && d.group.source == n.Source {
			return id, d
		}
		if d == nil && free == "" {
			free = id
		}
		id = derivedID(n.Source, id)
	}
	return free, nil
}

// derivedID is the ID for a record that src sent as id, when id is taken. The
// quotes keep the parts apart, whatever they hold.
func derivedID(src Source, id string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q %q", src.Kind, src.Name, id))
	return hex.EncodeToString(sum[:16])
}

// known is the delivery of the record with id, or nil if id is new. Each core
// may have made one, in which case it is the one from src, if either is. The
// caller holds s.accepting.
func (s *Service) known(id string, src Source) *delivery {
	s.mu.Lock()
	d := s.active[keptAt{s.o.Core, id}]
	for at, other := range s.active {
		if at.id == id && !isClosed(other.answered) && other.group.source == src {
			d = other // perhaps one of the other core's, adopted
		}
	}
	s.mu.Unlock()
	if d != nil && !isClosed(d.answered) && d.group.source == src {
		return d
	}
	held := s.o.Store.withID(id)
	if len(held) > 0 {
		n := held[0]
		if i := slices.IndexFunc(held, func(n Notification) bool { return n.Source == src }); i > 0 {
			n = held[i]
		}
		if d != nil && !isClosed(d.answered) && n.Source != src {
			return d
		}
		d = &delivery{n: n, kept: n, group: group{n.Source, n.App, n.Key}, answered: make(chan struct{})}
		d.answer(nil)
	}
	// One that is being retried is known even if the history has dropped it.
	return d
}

// recovers reports whether n, a low notification, is to be pushed: whether any
// with its key was pushed since the last low one. The user must hear of the
// recovery too, but once, and not of each routine "OK" after it. A record still
// pending counts, at worst for one push too many; so does a low one, as n ends
// its pushes. A low one that was to be pushed and reached nobody is passed over,
// as the user has yet to hear of that recovery. Only the history is looked at:
// what it has dropped, or what had another key, doesn't count.
func (s *Service) recovers(n Notification) bool {
	for _, earlier := range s.o.Store.sharing(group{n.Source, n.App, n.Key}) {
		switch {
		case earlier.Reason == ReasonPending:
			return true
		case earlier.Priority != Low:
			if earlier.Delivered > 0 {
				return true
			}
		case earlier.Delivered > 0, earlier.Reason == ReasonLow, earlier.Reason == ReasonMuted:
			return false
		}
	}
	return false
}

// isClosed reports whether ch, which nothing is sent on, is closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// endPushes has d pushed no more. The caller holds Service.mu.
func (d *delivery) endPushes() {
	if !isClosed(d.over) {
		close(d.over)
	}
}

// answer tells the senders how the delivery stands, or err. Only the first
// call counts.
func (d *delivery) answer(err error) {
	if !isClosed(d.answered) {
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
	if d.adopted {
		// Why it isn't delivered is for its own core to say.
		_ = s.o.Store.pushedCopy(d.n.ID, delivered)
		return
	}
	// An error means it was not saved, as in accept. The other core may have
	// said meanwhile that it went to more devices.
	_ = s.o.Store.Update(d.n.ID, func(n *Notification) {
		if n.Delivered <= delivered {
			n.Delivered, n.Reason = delivered, reason
		}
	})
}

// took notes that one more device has d. The first to have it is news for the
// clients too, which were told that it is pending.
func (s *Service) took(d *delivery) {
	if d.n.Delivered > 0 {
		s.record(d, d.n.Delivered+1, ReasonDelivered)
		return
	}
	s.update(d, 1, ReasonDelivered)
}

// update records how the delivery of d stands and publishes it, unless a newer
// record has replaced d's. One with its key is either accepted by now, or is
// accepted after this update is published.
func (s *Service) update(d *delivery, delivered int, reason Reason) {
	s.accepting.Lock()
	defer s.accepting.Unlock()
	s.record(d, delivered, reason)
	if d.replaced {
		return
	}
	// As it is now: it may have been read meanwhile.
	find := s.o.Store.own
	if d.adopted {
		find = s.o.Store.copyWith
	}
	n, ok := find(d.n.ID)
	if ok && (delivered > 0 || !d.adopted) {
		s.publishListed(n)
	}
	if ok && delivered == 0 && n.Delivered > 0 {
		// The other core has pushed it meanwhile, which the sender may yet hear.
		d.n.Delivered, d.n.Reason = n.Delivered, n.Reason
	}
}

// publish works out which devices d goes to, and publishes it with the reason
// if there are none. A visible app may answer from within Publish, so its wait
// is set up first.
func (s *Service) publish(d *delivery) []target {
	var targets []target
	if d.n.Reason != ReasonLow {
		devices, reason := s.devicesFor(d.n)
		for _, device := range devices {
			t := target{device: device}
			if !device.Peer { // whose app says to its own core that it is visible
				t.shown = s.expectShown(device.DeviceID, d.n.ID)
			}
			targets = append(targets, t)
		}
		s.record(d, 0, reason)
	}
	s.accepting.Lock()
	defer s.accepting.Unlock()
	s.publishListed(d.n)
	return targets
}

// publishListed publishes n by the ID it has in the list. One that is left out
// for the same alert on the other core is not published. The caller holds s.accepting.
func (s *Service) publishListed(n Notification) {
	if id, ok := s.o.Store.listedAs(n); ok {
		n.ID = id
		s.o.Publish(n)
	}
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

// subscribed is the paired devices that take pushes, and the other core's.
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
	muted     bool // the device muted it meanwhile
	stopped   bool // Close ended it
}

// deliver pushes d to targets, answers its senders and keeps the outcome. It
// returns when no push is left to try.
func (s *Service) deliver(d *delivery, targets []target) {
	s.mu.Lock()
	d.devices = len(targets)
	s.mu.Unlock()
	steps := make(chan step, 2*len(targets)) // each sends at most two
	n := d.n                                 // d.n changes as the steps come in
	for _, t := range targets {
		s.work.Go(func() { s.pushTo(n, d, t, steps) })
	}
	silent, open, muted, stopped := len(targets), len(targets), 0, false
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
				s.took(d)
			}
			if news.muted {
				muted++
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
		reason := ReasonPushFailed
		if muted == len(targets) {
			reason = ReasonMuted
		}
		switch {
		case stopped:
			err = errStopping() // left pending, for the next core to settle
		default:
			s.update(d, 0, reason)
		}
	}
	d.answer(err)

	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, d.at())
}

// pushTo gets n, the record of d as it was, to one device, by its app if that
// is visible or else by push, and tells steps how it goes. It stops once d.over
// is closed, but a push already under way then can't be called back: it may
// arrive after a newer record's.
func (s *Service) pushTo(n Notification, d *delivery, t target, steps chan<- step) {
	end := step{first: true, done: true}
	defer func() { steps <- end }()

	device := t.device
	again := t.shown != nil // time has passed since device was looked up
	if again && s.wasShown(t, n.ID) {
		end.delivered = true
		return
	}
	began := s.o.Now()
	dead, renewals := "", 0 // the last endpoint that is gone or refused n
	over := func() bool { return isClosed(d.over) || n.expiredAt(s.o.Now()) }
	// Its own core has tried an adopted one before.
	tooLate := func(next time.Time) bool { return d.adopted && next.Sub(n.Created) > retryFor }
	for try := 0; ; {
		if s.ctx.Err() != nil {
			end.stopped = true
			return
		}
		if over() {
			return
		}
		var err error
		if again {
			// It may have been revoked, muted or subscribed anew.
			var reason Reason
			device, reason, err = s.lookAgain(device, n)
			if reason != ReasonPending || err == nil && device.Sub.Endpoint == dead {
				end.muted = reason == ReasonMuted
				return
			}
		}
		if over() {
			return // looking the device up took time
		}
		outcome := Retry // what an error above comes to: whether it may be pushed to isn't known
		if err == nil {
			outcome, _ = s.pushOnce(s.ctx, s.pusherFor(d, over), device, n)
		}
		if outcome == Took {
			end.delivered = true
			return
		}
		if s.ctx.Err() != nil {
			continue // the push was called off, which is no answer
		}
		again = true
		if outcome != Retry {
			// The device may have subscribed anew during the push: the new
			// endpoint is tried at once.
			dead = device.Sub.Endpoint
			if renewals++; renewals > maxRenewals {
				return
			}
			continue
		}

		after := retryEvery * time.Duration(try-len(retryAt)+2)
		if try < len(retryAt) {
			after = retryAt[try]
		}
		try++
		now := s.o.Now()
		next := began.Add(after)
		if soonest := now.Add(retryGap); next.Before(soonest) {
			next = soonest
		}
		if next.Sub(began) > retryFor || tooLate(next) || n.expiredAt(next) {
			return
		}
		if s.reachedThere(d) {
			return // the sender hears that, and not that it is pending
		}
		if end.first {
			end.first = false
			steps <- step{first: true}
		}
		select {
		case <-time.After(next.Sub(now)):
		case <-d.over:
		case <-s.ctx.Done():
		}
	}
}

// lookAgain is the device that was as it is now, with ReasonPending if n may
// still be pushed to it, or else why not. An error means that isn't known.
func (s *Service) lookAgain(was PushDevice, n Notification) (PushDevice, Reason, error) {
	gone := PushDevice{DeviceID: was.DeviceID, Peer: was.Peer}
	devices, err := s.subscribed()
	if err != nil {
		return gone, ReasonPending, err
	}
	i := slices.IndexFunc(devices, func(d PushDevice) bool { return d.DeviceID == was.DeviceID && d.Peer == was.Peer })
	switch {
	case i < 0:
		return gone, ReasonNoDevices, nil
	case !devices[i].Settings.allow(n):
		return devices[i], ReasonMuted, nil
	}
	return devices[i], ReasonPending, nil
}

// pushOnce has p push n to device and keeps the outcome with its subscription. A
// push that ctx ended says nothing about the device, so it is not kept.
func (s *Service) pushOnce(ctx context.Context, p pusher, device PushDevice, n Notification) (Outcome, error) {
	outcome, err := p.Push(ctx, *device.Sub, n)
	if device.Peer {
		// Its own core keeps how its pushes go, and is told only that the
		// subscription has ended.
		if outcome == Gone && ctx.Err() == nil {
			_ = s.o.Push.peerGone(device.DeviceID, device.Sub.Endpoint)
		}
		return outcome, err
	}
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

// CanPush reports whether a push could reach a device now: this core is
// networked and a paired device, or one of the other core's, takes pushes.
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
	i := slices.IndexFunc(devices, func(d PushDevice) bool { return d.DeviceID == deviceID && !d.Peer })
	if i < 0 {
		return Result{ID: n.ID, Reason: ReasonNoDevices}, nil
	}

	pushing, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	test := s.pusherFor(&delivery{}, func() bool { return false })
	outcome, _ := s.pushOnce(pushing, test, devices[i], n)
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
