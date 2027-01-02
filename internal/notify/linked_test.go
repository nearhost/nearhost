package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nearhost/nearhost/internal/fsretry"
)

// pair is two cores, each with its real service and files, and a link between
// them that does what package link does, in the same order and as often, but by
// calls.
type pair struct {
	t     *testing.T
	cores [2]*linkedCore

	mu    sync.Mutex
	cut   bool
	rand  *rand.Rand // nil when nothing takes any time
	modes map[onCore]mode
	got   map[onCore]int // the pushes taken
	log   []string
	began time.Time
}

// onCore is a device as one core's push service has it.
type onCore struct {
	core   int
	device string
}

// mode is what a push service does with pushes: takes them, after a while, or
// doesn't.
type mode struct {
	down  bool
	takes time.Duration
}

// linkedCore is one of the two, and its link.Service.
type linkedCore struct {
	*world
	p  *pair
	at int

	older   bool // it names no devices to the other, nor takes the names it is given
	stop    context.CancelFunc
	loops   sync.WaitGroup
	woken   chan struct{}
	records chan string
	apply   sync.Mutex // held while something of the other core's is taken in
	came    int
	applied string

	mu     sync.Mutex
	lost   bool
	missed int
}

// newPair links two cores, of which the first has the devices in first.
func newPair(t *testing.T, r *rand.Rand, first, second []string) *pair {
	p := &pair{t: t, rand: r, modes: map[onCore]mode{}, got: map[onCore]int{}, began: time.Now()}
	for i, devices := range [][]string{first, second} {
		c := &linkedCore{world: newWorldOf(t, fmt.Sprint("core-", i+1)), p: p, at: i}
		if i > 0 { // the two have one key, as the devices of each take pushes from both
			public, private, err := p.cores[0].push.Keys()
			must(t, err)
			must(t, c.push.AdoptKeys(public, private))
		}
		for _, d := range devices {
			must(t, c.push.Subscribe(d, browserSub(t, endpointBase+d)))
		}
		c.paired = devices
		c.pusher.answer = func(ctx context.Context, device string, _ int) (Outcome, error) { return p.push(ctx, i, device) }
		p.cores[i] = c
	}
	for _, c := range p.cores {
		c.start()
		t.Cleanup(c.halt)
	}
	time.Sleep(5 * time.Second)
	synctest.Wait()
	return p
}

func (p *pair) note(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.log = append(p.log, time.Since(p.began).Round(time.Millisecond).String()+" "+fmt.Sprintf(format, args...))
}

func (p *pair) push(ctx context.Context, core int, device string) (Outcome, error) {
	at := onCore{core, device}
	p.mu.Lock()
	m := p.modes[at]
	p.mu.Unlock()
	select {
	case <-time.After(m.takes):
	case <-ctx.Done():
		return Retry, ctx.Err()
	}
	if m.down {
		return Retry, errors.New("the push service can't be reached")
	}
	p.note("core %d reached %s", core+1, device)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got[at]++
	return Took, nil
}

func (p *pair) set(core int, m mode, devices ...string) {
	for _, d := range devices {
		p.note("core %d, %s: %+v", core+1, d, m)
		p.mu.Lock()
		p.modes[onCore{core, d}] = m
		p.mu.Unlock()
	}
}

func (p *pair) setCut(cut bool) {
	p.note("cut: %v", cut)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cut = cut
}

// joined has a call to the other core take its time, and reports whether it is
// answered.
func (p *pair) joined() bool {
	p.mu.Lock()
	var takes time.Duration
	if p.rand != nil {
		takes = time.Duration(p.rand.IntN(300)) * time.Millisecond
	}
	p.mu.Unlock()
	time.Sleep(takes)
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.cut
}

func (p *pair) older() bool { return p.cores[0].older || p.cores[1].older }

// reached is how many devices have had the alert.
func (p *pair) reached() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	devices := map[string]bool{}
	for at := range p.got {
		devices[at.device] = true
	}
	return len(devices)
}

func (p *pair) has(device string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.got[onCore{0, device}]+p.got[onCore{1, device}] > 0
}

func (c *linkedCore) other() *linkedCore { return c.p.cores[1-c.at] }

// start starts the link, as the core does once its service is open.
func (c *linkedCore) start() {
	ctx, stop := context.WithCancel(context.Background())
	woken, records := make(chan struct{}, 1), make(chan string, 1000)
	c.mu.Lock()
	c.stop, c.woken, c.records, c.lost, c.missed = stop, woken, records, false, 0
	c.mu.Unlock()
	c.SetLinked(c)
	c.store.OnChange(func(own []string) {
		if len(own) == 0 {
			c.wake()
		}
		for _, id := range own {
			records <- id
		}
	})
	c.push.OnChange(c.wake)
	c.loops.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case id := <-records:
				c.sendRecord(ctx, id)
			}
		}
	})
	c.loops.Go(func() {
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			due := false
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				due = true
				timer.Reset(30 * time.Second)
			case <-woken:
			}
			c.round(ctx)
			if due && ctx.Err() == nil {
				c.TakeUp()
				c.mu.Lock()
				if c.lost {
					c.missed++
				}
				missed := c.missed
				c.mu.Unlock()
				if missed >= 2 {
					c.AdoptPending()
				}
			}
		}
	})
}

func (c *linkedCore) wake() {
	c.mu.Lock()
	defer c.mu.Unlock()
	select {
	case c.woken <- struct{}{}:
	default:
	}
}

func (c *linkedCore) halt() {
	c.stop()
	c.loops.Wait()
}

func (c *linkedCore) restart() {
	c.halt()
	c.apply.Lock() // no call comes in while it is down
	defer c.apply.Unlock()
	c.Close()
	c.p.note("core %d restarts", c.at+1)
	c.applied = ""
	c.open()
	c.start()
}

func (c *linkedCore) heard(there bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lost = !there; there {
		c.missed = 0
	}
	return there
}

func (c *linkedCore) round(ctx context.Context) {
	if !c.heard(c.p.joined()) || ctx.Err() != nil {
		return
	}
	c.other().heard(true)
	c.take(ctx)
	o := c.other()
	if !o.apply.TryLock() {
		return // it is down, and asks when it starts
	}
	applied := o.applied
	o.apply.Unlock()
	if applied != c.state() {
		o.wake()
	}
}

// state is link.State, as far as notify has a part in it.
type state struct {
	Records []Shared
	Read    []string
	Pushed  map[string]int
	Reached map[string][]string
	Devices map[string]PushDevice
	Gone    []GoneSub
}

func (c *linkedCore) state() string {
	var st state
	st.Records = c.shared()
	st.Read, st.Pushed = c.store.ReadAndPushed()
	if st.Reached = c.store.Reached(); c.p.older() {
		st.Reached = nil
	}
	c.world.mu.Lock()
	paired := slices.Clone(c.paired)
	c.world.mu.Unlock()
	var err error
	_, st.Devices, st.Gone, err = c.push.Own(paired)
	must(c.t, err)
	data, err := json.Marshal(st)
	must(c.t, err)
	return string(data)
}

// shared is c's own records as the other core is told of them.
func (c *linkedCore) shared() []Shared {
	out := c.store.Shared(c.core)
	if c.p.older() {
		for i, n := range out {
			out[i] = Shared{Notification: n.Notification}
		}
	}
	return out
}

// take has c take the other core's State, unless it has it.
func (c *linkedCore) take(ctx context.Context) {
	o := c.other()
	for ctx.Err() == nil {
		c.apply.Lock()
		came := c.came
		c.apply.Unlock()
		if !o.apply.TryLock() {
			return // it is down, or takes this one's
		}
		said := o.state()
		o.apply.Unlock()
		if !c.p.joined() {
			return
		}
		c.apply.Lock()
		if ctx.Err() != nil || said == c.applied || c.came != came {
			again := c.came != came
			c.apply.Unlock()
			if again {
				continue
			}
			return
		}
		var st state
		must(c.t, json.Unmarshal([]byte(said), &st))
		for i, n := range st.Records {
			var err error
			st.Records[i], err = CleanShared(n)
			must(c.t, err)
		}
		must(c.t, c.ApplyPeer(o.core, st.Records, said))
		must(c.t, c.ApplyOwn(st.Read, st.Pushed, st.Reached))
		must(c.t, c.push.SetPeer(st.Devices, said))
		for _, g := range st.Gone {
			must(c.t, c.push.Gone(g.Device, g.Endpoint))
		}
		c.applied = said
		c.apply.Unlock()
		return
	}
}

func (c *linkedCore) sendRecord(ctx context.Context, id string) {
	i := -1
	own := c.shared()
	if i = slices.IndexFunc(own, func(n Shared) bool { return n.ID == id }); i < 0 {
		return
	}
	data, err := json.Marshal(own[i])
	must(c.t, err)
	if !c.heard(c.p.joined()) || ctx.Err() != nil {
		return
	}
	var n Shared
	must(c.t, json.Unmarshal(data, &n))
	n, err = CleanShared(n)
	must(c.t, err)
	o := c.other()
	if !o.apply.TryLock() {
		c.wake()
		return
	}
	defer o.apply.Unlock()
	o.came++
	must(c.t, o.ApplyPeerRecord(c.core, n))
}

func (c *linkedCore) Linked() bool { return true }

func (c *linkedCore) Answers(ctx context.Context) bool {
	if c.heard(c.p.joined()) {
		return true
	}
	<-ctx.Done()
	return false
}

func (c *linkedCore) Relay() func(context.Context, Subscription, Notification) (Outcome, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lost {
		return nil
	}
	return func(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
		if !c.heard(c.p.joined()) {
			return Retry, errors.New("the other core can't be reached")
		}
		o := c.other()
		if !o.apply.TryLock() {
			return Retry, errors.New("the other core is down")
		}
		s := o.Service
		o.apply.Unlock()
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		outcome, err := s.PushFor(ctx, sub.Endpoint, n)
		if !c.p.joined() { // the answer is lost
			return Retry, errors.New("the other core can't be reached")
		}
		return outcome, err
	}
}

// mute has one of c's devices take nothing from leto.
func (c *linkedCore) mute(device string) {
	c.p.note("core %d mutes %s", c.at+1, device)
	must(c.t, c.push.SetSettings(device, Settings{Muted: []Mute{{Source: leto}}}))
}

func (c *linkedCore) revoke(device string) {
	c.p.note("core %d revokes %s", c.at+1, device)
	c.world.mu.Lock()
	c.paired = slices.DeleteFunc(slices.Clone(c.paired), func(d string) bool { return d == device })
	c.world.mu.Unlock()
	must(c.t, c.push.Forget(device))
	c.wake()
}

// wantAll checks, once all is done, that these devices have the alert, and that
// the first core's record counts those that do and no more.
func (p *pair) wantAll(devices ...string) {
	p.t.Helper()
	for _, d := range devices {
		if !p.has(d) {
			p.t.Errorf("%s never got the alert", d)
		}
	}
	if n, _ := p.cores[0].store.own("a"); n.Delivered != p.reached() || n.Reason != ReasonDelivered {
		p.t.Errorf("the record says %d %s, and %d have it", n.Delivered, n.Reason, p.reached())
	}
	if p.t.Failed() {
		p.t.Log(strings.Join(p.log, "\n"))
	}
}

// Both cores push to the phone and the tablet. That is no reason to think that
// the watch has it, which neither could reach.
func TestTwicePushedIsNotAnotherDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPair(t, nil, []string{"phone", "tablet"}, []string{"watch"})
		a, down := p.cores[0], mode{down: true}
		p.set(0, down, "phone", "tablet", "watch")
		p.set(1, down, "phone", "tablet", "watch")
		a.sendAside(Input{ID: "a", Title: "x"})
		time.Sleep(time.Second)
		p.setCut(true)
		time.Sleep(100 * time.Second) // the second core adopts it
		p.set(0, mode{}, "phone", "tablet")
		time.Sleep(time.Minute)
		p.set(1, mode{takes: time.Second}, "phone")
		p.set(1, mode{takes: 2 * time.Second}, "tablet")
		p.setCut(false)
		time.Sleep(time.Minute)
		p.setCut(true) // or the second would have the first push it
		p.set(0, mode{}, "watch")
		time.Sleep(20 * time.Minute)
		p.setCut(false)
		time.Sleep(time.Minute)
		p.wantAll("phone", "tablet", "watch")
	})
}

// What its own core says of each device ends the pushes here to that one.
func TestAdoptedEndsForEachDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet", "watch")
		w.linkTo(&fakeLinked{})
		w.pusher.answer = retrying(-1)
		n := Shared{Notification: pendingCopy("a"), Left: []string{"phone", "tablet", "watch"}}
		must(t, w.ApplyPeerRecord(other, n))
		w.Adopt("a")
		time.Sleep(time.Second)
		n.Delivered, n.Reason, n.Left, n.Reached = 2, ReasonDelivered, []string{"watch"}, []string{"phone", "tablet"}
		must(t, w.ApplyPeerRecord(other, n))
		w.pusher.setAnswer(nil)
		time.Sleep(time.Hour)
		w.wantPushes("phone a", "tablet a", "watch a", "watch a")
		w.wantRecord("a", 3, ReasonDelivered)
	})
}

// The tablet is muted on its own core, and the other one doesn't know yet. That
// it is reached there says nothing of the phone.
func TestReachedThoughMutedIsNotAnotherDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPair(t, nil, []string{"phone", "tablet"}, nil)
		a, down := p.cores[0], mode{down: true}
		p.set(0, down, "phone", "tablet")
		p.set(1, down, "phone")
		a.sendAside(Input{ID: "a", Title: "x"})
		time.Sleep(time.Second)
		p.setCut(true)
		a.mute("tablet")
		time.Sleep(3 * time.Minute)
		p.setCut(false)
		time.Sleep(time.Minute)
		p.setCut(true)
		a.restart() // it goes on for the devices left
		p.set(0, mode{}, "phone")
		time.Sleep(20 * time.Minute)
		p.setCut(false)
		time.Sleep(time.Minute)
		p.wantAll("phone", "tablet")
	})
}

// An alert may have gone out before its core died, without that being known. Its
// recovery is pushed, though no core has reached anyone since.
func TestRecoveryOfWhatMayHaveBeenPushed(t *testing.T) {
	up := Input{ID: "up", Key: "disk", Priority: Low}
	const all = 11 * time.Minute
	for name, set := range map[string]func(w *world){
		"adopted and given up": func(w *world) {
			down := pendingCopy("down")
			down.Key = "disk"
			w.fromPeer(down)
			w.Adopt("down")
			time.Sleep(all)
		},
		"taken up and given up": func(w *world) {
			w.sendAside(Input{ID: "down", Title: "x", Key: "disk"})
			time.Sleep(time.Second)
			w.restart(&fakeLinked{})
			w.TakeUp()
			time.Sleep(all)
		},
		"too old to take up": func(w *world) {
			w.sendAside(Input{ID: "down", Title: "x", Key: "disk"})
			time.Sleep(time.Second)
			w.Close()
			time.Sleep(all)
			w.open()
			w.linkTo(&fakeLinked{})
			w.TakeUp()
		},
		"given up by its restarted core": func(w *world) {
			of := newWorldOf(w.t, other, "phone")
			of.linkTo(&fakeLinked{})
			of.pusher.answer = retrying(-1)
			of.sendAside(Input{ID: "down", Title: "x", Key: "disk"})
			time.Sleep(time.Second)
			of.restart(&fakeLinked{})
			of.TakeUp()
			time.Sleep(all)
			must(w.t, w.ApplyPeer(other, of.store.Shared(other), "digest"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.linkTo(&fakeLinked{})
				w.pusher.answer = retrying(-1)
				set(w)
				synctest.Wait()
				w.wantRecord("down", 0, ReasonPushFailed)
				w.pusher.setAnswer(nil)
				w.wantResult(w.send(up), Result{ID: "up", Delivered: 1})
			})
		})
	}
	// One that this core alone pushed in vain is known to have reached nobody.
	t.Run("never pushed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.linkTo(&fakeLinked{})
			w.pusher.answer = retrying(-1)
			w.send(Input{ID: "down", Key: "disk"})
			time.Sleep(all)
			w.wantResult(w.send(up), Result{ID: "up", Reason: ReasonLow})
		})
	})
}

// The devices can't be read when the core starts, and nothing calls TakeUp again,
// as while the link can't be read either.
func TestTakeUpTriesTheDevicesAgain(t *testing.T) {
	for _, readable := range []bool{true, false} {
		t.Run(fmt.Sprint(readable), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.linkTo(&fakeLinked{})
				w.pusher.answer = retrying(-1)
				w.sendAside(Input{ID: "a", Title: "x"})
				time.Sleep(time.Second)
				w.restart(&fakeLinked{})
				w.pusher.setAnswer(nil)
				w.setPaired(errors.New("can't be read"))
				w.TakeUp()
				time.Sleep(time.Minute)
				w.wantRecord("a", 0, ReasonPending)
				if readable {
					w.setPaired(nil, "phone")
				}
				time.Sleep(10 * time.Minute)
				synctest.Wait()
				if readable {
					w.wantRecord("a", 1, ReasonDelivered)
				} else {
					w.wantRecord("a", 0, ReasonPushFailed)
				}
				if w.underWay() != 0 {
					t.Error("it is still under way")
				}
			})
		})
	}
}

// The other core asked for a push that took too long for it to hear of. It is
// told all the same, and what was taken isn't pushed again after a restart.
func TestPushedForTheOtherCoreIsKept(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, core := range []string{other, "core-1"} {
			w := newWorld(t, "phone")
			w.linkTo(&fakeLinked{})
			n := pendingCopy("a")
			if n.Core = core; core == other {
				w.fromPeer(n)
			} else {
				w.pusher.answer = retrying(-1)
				w.sendAside(Input{ID: "a", Title: "x"})
				synctest.Wait()
				n, _ = w.store.own("a")
			}
			w.pusher.setAnswer(taking(7 * time.Second))
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			if got, _ := w.PushFor(ctx, endpointBase+"phone", n); got != Retry {
				t.Errorf("%s: PushFor = %v", core, got)
			}
			cancel()
			time.Sleep(5 * time.Second)
			synctest.Wait()
			w.wantRecord("a", 1, ReasonDelivered)
			if core == other {
				w.wantReached(map[string][]string{"a": {"phone"}})
			}
			pushed := len(w.pusher.sent())
			w.restart(&fakeLinked{})
			if got, err := w.pushFor("phone", n); got != Took || len(w.pusher.sent()) != pushed {
				t.Errorf("%s: PushFor after a restart = %v, %v, and there were %d pushes, then %d", core, got, err, pushed, len(w.pusher.sent()))
			}
		}
	})
}

// The other core asks for a push before its record has come. That is kept until it
// comes, over a restart too, and isn't listed.
func TestPushedBeforeItsRecordCame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.linkTo(&fakeLinked{})
		n := pendingCopy("a")
		if got, err := w.pushFor("phone", n); got != Took {
			t.Fatalf("PushFor = %v, %v", got, err)
		}
		w.restart(&fakeLinked{})
		if got, err := w.pushFor("phone", n); got != Took {
			t.Errorf("PushFor after a restart = %v, %v", got, err)
		}
		w.wantPushes("phone a")
		wantIDs(t, ids(w.store.List()))
		w.fromPeer(n)
		w.wantRecord("a", 1, ReasonDelivered)
		w.wantReached(map[string][]string{"a": {"phone"}})
		w.AdoptPending()
		synctest.Wait()
		w.wantPushes("phone a", "tablet a")
		// Once the link has ended nothing of it is left.
		w.pushFor("phone", pendingCopy("b"))
		must(t, w.ApplyPeer("", nil, ""))
		data, err := os.ReadFile(w.storePath)
		must(t, err)
		if strings.Contains(string(data), "phone") {
			t.Errorf("the file is %s", data)
		}
	})
}

// What becomes of a record that a newer one has replaced is no news for the open
// apps, which hide it.
func TestReplacedIsNotPublishedLate(t *testing.T) {
	for name, play := range map[string]func(w *world){
		"pushed for the other core": func(w *world) {
			down, up := pendingCopy("down"), pendingCopy("up")
			down.Key, up.Key, up.Priority, up.Created = "disk", "disk", Low, down.Created.Add(time.Second)
			w.fromPeer(down)
			w.pusher.answer = taking(7 * time.Second)
			go w.pushFor("phone", down)
			time.Sleep(time.Second)
			w.fromPeer(up, down)
		},
		"taken up too late": func(w *world) {
			w.pusher.answer = retrying(-1)
			w.sendAside(Input{ID: "down", Title: "x", Key: "disk"})
			time.Sleep(time.Second)
			w.restart(&fakeLinked{})
			w.send(Input{ID: "up", Key: "disk"})
			w.TakeUp()
		},
		"settled": func(w *world) {
			w.pusher.answer = retrying(-1)
			w.sendAside(Input{ID: "down", Title: "x", Key: "disk"})
			time.Sleep(time.Second)
			w.restart(&fakeLinked{})
			w.send(Input{ID: "up", Key: "disk"})
			w.Settle()
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.linkTo(&fakeLinked{})
				play(w)
				time.Sleep(time.Minute)
				synctest.Wait()
				w.mu.Lock()
				defer w.mu.Unlock()
				late := false
				for _, n := range w.published {
					if n.ID == "down" && late {
						t.Errorf("down is published after up: %+v", n)
					}
					late = late || n.ID == "up"
				}
				if !late {
					t.Error("up was never published")
				}
			})
		})
	}
}

// quickSave saves as config.WritePrivate does, without waiting for the disk. While
// another program has the file open, as a virus scanner may on Windows, it tries
// again. It is called in a bubble, whose clock must not move for that, and where
// no time would pass outside. So a goroutine beside the bubble waits.
func quickSave(t *testing.T, rename func(old, new string) error, busy func(error) bool) func(path string, data []byte) error {
	asked, waited := make(chan time.Duration), make(chan struct{})
	t.Cleanup(func() { close(asked) })
	go func() {
		for d := range asked {
			time.Sleep(d)
			waited <- struct{}{}
		}
	}()
	rename = fsretry.Retry(rename, busy, func(d time.Duration) { asked <- d; <-waited }, quickSaveEvery, time.Second)
	return func(path string, data []byte) error {
		if err := os.WriteFile(path+".tmp", data, 0o600); err != nil {
			return err
		}
		return rename(path+".tmp", path)
	}
}

func TestQuickSaveWaitsBesideTheBubble(t *testing.T) {
	held, tries := errors.New("held"), 0
	save := quickSave(t, func(old, new string) error {
		if tries++; tries < 4 {
			return held
		}
		return os.Rename(old, new)
	}, func(err error) bool { return errors.Is(err, held) })
	path := filepath.Join(t.TempDir(), "a")
	began := time.Now()
	synctest.Test(t, func(t *testing.T) {
		began := time.Now()
		if err := save(path, []byte("x")); err != nil {
			t.Error(err)
		}
		if took := time.Since(began); took != 0 {
			t.Errorf("it took %v of the bubble's time", took)
		}
	})
	if data, err := os.ReadFile(path); err != nil || string(data) != "x" || tries != 4 || time.Since(began) < 3*quickSaveEvery {
		t.Errorf("after %d tries in %v the file holds %q, %v", tries, time.Since(began), data, err)
	}
}

const quickSaveEvery = 5 * time.Millisecond

// Whatever happens to two cores while an alert is under way, each device that
// wants it gets it if any core that is left with the alert has a way to it, no
// core pushes it to one more than twice, and no record says that more have it
// than do. See endings for how the games end.
//
// NEARHOST_LINKED_SEEDS=from-to plays others than those that are always played.
func TestLinkedCoresAtRandom(t *testing.T) {
	// Each game saves a hundred times, and a core that stops here does so in
	// good order, so the disk need not be waited for.
	was := writePrivate
	writePrivate = quickSave(t, os.Rename, fsretry.Busy)
	t.Cleanup(func() { writePrivate = was })
	from, to := uint64(1), uint64(300)
	if v := os.Getenv("NEARHOST_LINKED_SEEDS"); v != "" {
		if _, err := fmt.Sscanf(v, "%d-%d", &from, &to); err != nil {
			t.Fatal(err)
		}
	}
	for seed := from; seed <= to; seed++ {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { playAtRandom(t, seed) })
		})
	}
}

// ending is how things stay from some time within the 6 minutes after the alert
// was made, which leaves the time for a check to be missed twice and for another
// try. It sets the paths, and returns the cores that are to get the alert to
// every device that wants it: if either has the alert, each such device must have
// it in the end.
type ending struct {
	name string
	set  func(p *pair, r *rand.Rand) (by []*linkedCore)
}

var endings = []ending{
	// Either core reaches every device.
	{"all is up", func(p *pair, _ *rand.Rand) []*linkedCore {
		p.setCut(false)
		p.set(0, mode{}, everyDevice...)
		p.set(1, mode{}, everyDevice...)
		return p.cores[:]
	}},
	// Each device is reached by one of the cores, which the other has to ask.
	{"joined, with one path to each device", func(p *pair, r *rand.Rand) []*linkedCore {
		p.setCut(false)
		for _, d := range everyDevice {
			up := r.IntN(2)
			p.set(up, mode{}, d)
			p.set(1-up, downMode(r), d)
		}
		return p.cores[:]
	}},
	// All go through one of the cores, whichever has the alert.
	{"joined, with the paths of one core", func(p *pair, r *rand.Rand) []*linkedCore {
		p.setCut(false)
		up := r.IntN(2)
		p.set(up, mode{}, everyDevice...)
		p.set(1-up, downMode(r), everyDevice...)
		return p.cores[:]
	}},
	// Both run, and only the one with the paths can do it: it has to have the
	// alert by now, its own or a copy.
	{"cut, with the paths of one core", func(p *pair, r *rand.Rand) []*linkedCore {
		p.setCut(true)
		up := r.IntN(2)
		p.set(up, mode{}, everyDevice...)
		p.set(1-up, downMode(r), everyDevice...)
		return p.cores[up : up+1]
	}},
	// The other core has died.
	{"one core left", func(p *pair, r *rand.Rand) []*linkedCore {
		up := r.IntN(2)
		p.cores[1-up].die()
		p.set(up, mode{}, everyDevice...)
		return p.cores[up : up+1]
	}},
}

var everyDevice = []string{"phone", "tablet", "watch"}

// downMode is a push service that can't be reached: that fails at once, or is
// waited for.
func downMode(r *rand.Rand) mode {
	return mode{down: true, takes: time.Duration(r.IntN(2)) * 10 * time.Second}
}

// die stops c for good.
func (c *linkedCore) die() {
	c.p.setCut(true)
	c.halt()
	c.apply.Lock() // for good: no call comes in any more
	c.Close()
	c.p.note("core %d dies", c.at+1)
}

// answersFor reports whether c has the alert, and so is to push it to all that
// don't have it. An older core doesn't name the devices that its own record is
// left for: once one has it, no other core can tell that another hasn't.
func (c *linkedCore) answersFor(id string) bool {
	if _, ok := c.store.own(id); ok {
		return true
	}
	held, ok := c.store.copyWith(id)
	return ok && (held.Left != nil || held.Notification.Reason == ReasonPending)
}

func playAtRandom(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 0))
	devices := [2][]string{{"phone", "tablet"}, {"watch"}}
	p := newPair(t, rand.New(rand.NewPCG(seed, 1)), devices[0], devices[1])
	defer func() {
		if t.Failed() {
			t.Logf("seed %d:\n%s", seed, strings.Join(p.log, "\n"))
		}
	}()
	check := func() {
		for _, c := range p.cores {
			for _, n := range append(c.store.Owned(c.core), c.copies()...) {
				if got := p.reached(); n.Delivered > got {
					t.Errorf("on core %d the record of %s says %d have it, and %d do", c.at+1, n.Core, n.Delivered, got)
				}
			}
		}
	}
	all := everyDevice
	// In a third of the games little gets through before the end, so that it is for
	// what is kept until then to have the alert arrive. In another third one core
	// is older, and about one push in four gets through, so that it often counts
	// some of the devices, and not all.
	kind := r.IntN(3)
	hard, older := kind == 1, kind == 2
	if older {
		old := r.IntN(2)
		p.cores[old].older = true
		p.note("core %d is of an older release", old+1)
	}
	randomMode := func() mode {
		down := r.IntN(5) < 3
		if hard {
			down = r.IntN(12) > 0
		}
		if older {
			down = r.IntN(4) > 0
		}
		return mode{down: down, takes: []time.Duration{0, 0, time.Second, 7 * time.Second}[r.IntN(4)]}
	}
	for core := range 2 {
		for _, d := range all {
			if hard || older || r.IntN(2) == 0 {
				p.set(core, randomMode(), d)
			}
		}
	}
	out := map[string]bool{} // those that don't want it, from some time on
	for _, c := range p.cores {
		c.setLookUp(time.Duration(r.IntN(3)) * 20 * time.Millisecond)
	}
	sent := time.Now()
	p.cores[0].sendAside(Input{ID: "a", Title: "x"})
	synctest.Wait() // it is taken, or its sender would hear so
	p.note("core 1 is sent the alert")
	steps := []time.Duration{0, 10 * time.Millisecond, time.Second, 5 * time.Second, 20 * time.Second, time.Minute}
	for time.Since(sent) < 5*time.Minute {
		core := r.IntN(2)
		switch r.IntN(12) {
		case 0, 1, 2, 3:
			p.set(core, randomMode(), all[r.IntN(3)])
		case 4, 5:
			p.setCut(r.IntN(2) == 0)
		case 6, 7:
			p.cores[core].restart()
		case 8:
			if hard {
				break // or each core would soon have one of its own
			}
			p.note("core %d is sent it again", core+1)
			p.cores[core].sendAside(Input{ID: "a", Title: "x"})
		case 9:
			if d := devices[core][r.IntN(len(devices[core]))]; r.IntN(3) == 0 && !out[d] {
				out[d] = true
				if r.IntN(2) == 0 {
					p.cores[core].mute(d)
				} else {
					p.cores[core].revoke(d)
				}
			}
		}
		time.Sleep(steps[r.IntN(len(steps))])
		synctest.Wait()
		check()
	}
	end := endings[r.IntN(len(endings))]
	p.note("the end: %s", end.name)
	must := slices.ContainsFunc(end.set(p, r), func(c *linkedCore) bool { return c.answersFor("a") })
	for range 30 {
		time.Sleep(30 * time.Second)
		synctest.Wait()
		check()
	}
	for _, d := range all {
		if must && !out[d] && !p.has(d) {
			t.Errorf("%s never got the alert, though %s", d, end.name)
		}
	}
	for at, n := range p.got {
		if n > 2 {
			t.Errorf("core %d pushed it to %s %d times", at.core+1, at.device, n)
		}
	}
	// One that no longer wants it may have had it just as a core stopped, and
	// isn't counted then. Any other is asked for again.
	first, _ := p.cores[0].store.own("a")
	if _, ok := p.cores[1].store.own("a"); !ok && len(out) == 0 && !p.cut && !p.older() && first.Delivered != p.reached() {
		t.Errorf("in the end its record says %d have it, and %d do", first.Delivered, p.reached())
	}
	for _, c := range p.cores {
		for _, n := range c.store.List() {
			if p.cut && (c.ctx.Err() != nil || n.Core != c.core) {
				continue // it can't know
			}
			if n.Reason == ReasonPending || c.underWay() != 0 {
				t.Errorf("core %d isn't done with %+v", c.at+1, n)
			}
		}
	}
}

// copies is what c lists of the other core's.
func (c *linkedCore) copies() []Notification {
	c.store.mu.Lock()
	defer c.store.mu.Unlock()
	var out []Notification
	for _, n := range c.store.copies {
		out = append(out, n.seen())
	}
	return out
}
