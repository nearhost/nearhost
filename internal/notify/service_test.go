package notify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

var mini = Source{Kind: FromMachine, Name: "mini"}

// sentPush is one push a fakePusher was asked for.
type sentPush struct {
	device, id string
	after      time.Duration // since the test began
}

// fakePusher takes every push, unless answer says otherwise.
type fakePusher struct {
	began time.Time

	mu     sync.Mutex
	pushes []sentPush
	shown  []Notification // what each of them was
	answer func(ctx context.Context, device string, try int) (Outcome, error)
}

const endpointBase = "https://web.push.apple.com/"

func (p *fakePusher) Push(ctx context.Context, sub Subscription, n Notification) (Outcome, error) {
	device := strings.TrimPrefix(sub.Endpoint, endpointBase)
	p.mu.Lock()
	try := 0
	for _, sent := range p.pushes {
		if sent.device == device && sent.id == n.ID {
			try++
		}
	}
	p.pushes = append(p.pushes, sentPush{device, n.ID, time.Since(p.began)})
	p.shown = append(p.shown, n)
	answer := p.answer
	p.mu.Unlock()
	if answer == nil {
		return Took, nil
	}
	return answer(ctx, device, try)
}

// sent lists the pushes as "device id", sorted, as devices are pushed to at
// the same time.
func (p *fakePusher) sent() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, s := range p.pushes {
		out = append(out, s.device+" "+s.id)
	}
	slices.Sort(out)
	return out
}

// times lists when each push was asked for.
func (p *fakePusher) times() []time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []time.Duration
	for _, s := range p.pushes {
		out = append(out, s.after)
	}
	return out
}

// world is a Service with everything round it.
type world struct {
	*Service
	t         *testing.T
	core      string
	store     *Store
	push      *PushStore
	storePath string
	pushPath  string
	pusher    *fakePusher
	networked bool

	mu        sync.Mutex
	paired    []string
	pairedErr error
	lookUp    time.Duration // how long Paired takes
	published []Notification
	read      []string // what Read was given
	onPublish func(Notification)
	other     func() (OtherCore, bool) // of Options; set it before open
}

// newWorld returns a service with devices paired and subscribed. It must be
// called in a synctest bubble, whose clock it uses, and is closed at the end.
func newWorld(t *testing.T, devices ...string) *world {
	t.Helper()
	return newWorldOf(t, "core-1", devices...)
}

func newWorldOf(t *testing.T, core string, devices ...string) *world {
	t.Helper()
	dir := t.TempDir()
	w := &world{t: t, core: core, pushPath: filepath.Join(dir, "push.json"), networked: true, paired: devices, pusher: &fakePusher{began: time.Now()}}
	w.storePath = filepath.Join(dir, "notifications.json")
	w.push = OpenPushStore(w.pushPath, time.Now)
	for _, d := range devices {
		must(t, w.push.Subscribe(d, browserSub(t, endpointBase+d)))
	}
	w.open()
	t.Cleanup(func() { w.Close() })
	return w
}

// open reads the files and makes the service, as a core does when it starts.
func (w *world) open() {
	w.store = OpenStore(w.storePath, time.Now)
	w.push = OpenPushStore(w.pushPath, time.Now)
	w.Service = New(Options{
		Store: w.store, Push: w.push, Pusher: w.pusher, Core: w.core, Now: time.Now, Other: w.other,
		Paired: func() ([]string, error) {
			w.mu.Lock()
			paired, err, lookUp := slices.Clone(w.paired), w.pairedErr, w.lookUp
			w.mu.Unlock()
			time.Sleep(lookUp)
			return paired, err
		},
		Networked: func() bool { return w.networked },
		Publish: func(seen Seen) {
			n := seen.Notification
			w.mu.Lock()
			w.published = append(w.published, n)
			f := w.onPublish
			w.mu.Unlock()
			if f != nil {
				f(n)
			}
		},
		Read: func(ids []string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.read = append(w.read, ids...)
		},
	})
}

func (w *world) setPaired(err error, devices ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.paired, w.pairedErr = devices, err
}

// underWay is how many deliveries the service holds.
func (w *world) underWay() int {
	w.Service.mu.Lock()
	defer w.Service.mu.Unlock()
	return len(w.active)
}

func (w *world) setLookUp(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lookUp = d
}

// send sends in from leto, failing the test on an error.
func (w *world) send(in Input) Result {
	w.t.Helper()
	return w.sendFrom(leto, in)
}

func (w *world) sendFrom(src Source, in Input) Result {
	w.t.Helper()
	if in.Title == "" {
		in.Title = "Disk is full"
	}
	r, err := w.Send(w.t.Context(), src, in)
	if err != nil {
		w.t.Fatalf("Send: %v", err)
	}
	return r
}

func (w *world) wantResult(got, want Result) {
	w.t.Helper()
	if got != want {
		w.t.Fatalf("result = %+v, want %+v", got, want)
	}
}

// wantRecord checks what the history holds for id.
func (w *world) wantRecord(id string, delivered int, reason Reason) {
	w.t.Helper()
	n, ok := w.store.Get(id)
	if !ok || n.Delivered != delivered || n.Reason != reason {
		w.t.Fatalf("record %s = %+v (there: %t), want delivered %d and reason %q", id, n, ok, delivered, reason)
	}
}

func (w *world) wantPushes(want ...string) {
	w.t.Helper()
	if got := w.pusher.sent(); !slices.Equal(got, want) {
		w.t.Fatalf("pushes = %v, want %v", got, want)
	}
}

// wantPublished checks what was published, each as "id delivered reason".
func (w *world) wantPublished(want ...string) {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	var got []string
	for _, n := range w.published {
		got = append(got, fmt.Sprintf("%s %d %s", n.ID, n.Delivered, n.Reason))
	}
	if !slices.Equal(got, want) {
		w.t.Fatalf("published = %q, want %q", got, want)
	}
}

// retrying is a push service that can't be reached for the first n tries, or
// ever when n is negative.
func retrying(n int) func(context.Context, string, int) (Outcome, error) {
	return func(_ context.Context, _ string, try int) (Outcome, error) {
		if n < 0 || try < n {
			return Retry, errors.New("couldn't reach the push service")
		}
		return Took, nil
	}
}

// taking is a push service that needs d to answer.
func taking(d time.Duration) func(context.Context, string, int) (Outcome, error) {
	return func(ctx context.Context, _ string, _ int) (Outcome, error) {
		select {
		case <-time.After(d):
			return Took, nil
		case <-ctx.Done():
			return Retry, ctx.Err()
		}
	}
}

func TestSendPushesAndRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.wantResult(w.send(Input{ID: "a", Body: "/var"}), Result{ID: "a", Delivered: 2})
		w.wantRecord("a", 2, ReasonDelivered)
		n, _ := w.store.Get("a")
		if n.Source != leto || n.Core != "core-1" || !n.Created.Equal(time.Now()) || n.Body != "/var" || n.Priority != Normal {
			t.Fatalf("record = %+v", n)
		}
		w.wantPushes("phone a", "tablet a")
		w.wantPublished("a 0 pending", "a 1 ")
		if held(t, w.push, "phone").LastPush.IsZero() {
			t.Fatal("the push isn't recorded for the phone")
		}
	})
}

// TestClientsHearHowAFastDeliveryEnds: a client is told of a record while it is
// pending, so it is told how that ends, even if the sender hears it first.
func TestClientsHearHowAFastDeliveryEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = func(context.Context, string, int) (Outcome, error) {
			return Refused, errors.New("refused")
		}
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPushFailed})
		w.wantRecord("a", 0, ReasonPushFailed)
		w.wantPublished("a 0 pending", "a 0 push-failed")
	})
}

func TestSendRefusesBadInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		_, err := w.Send(t.Context(), leto, Input{})
		if m, ok := report.As(err); !ok || m.Code != report.NotifyInvalid {
			t.Fatalf("err = %v, want %s", err, report.NotifyInvalid)
		}
		w.wantPublished()
	})
}

// TestSameIDAtOnce is senders that retry one ID together: the first delivers
// it and the others wait for its answer, however it goes.
func TestSameIDAtOnce(t *testing.T) {
	for name, tt := range map[string]struct {
		answer func(context.Context, string, int) (Outcome, error)
		want   Result
		waited time.Duration
	}{
		"delivered": {taking(time.Second), Result{ID: "a", Delivered: 2}, time.Second},
		"pending":   {taking(30 * time.Second), Result{ID: "a", Reason: ReasonPending}, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone", "tablet")
				w.pusher.answer = tt.answer
				began := time.Now()
				var mu sync.Mutex
				var wg sync.WaitGroup
				firsts := 0
				for i := range 20 {
					wg.Go(func() {
						// Half arrive while the first is being delivered.
						time.Sleep(time.Duration(i/10) * 500 * time.Millisecond)
						r, err := w.Send(t.Context(), leto, Input{ID: "a", Title: "x"})
						if err != nil {
							t.Errorf("Send: %v", err)
						}
						if waited := time.Since(began); waited != tt.waited {
							t.Errorf("answered after %s, want %s", waited, tt.waited)
						}
						mu.Lock()
						defer mu.Unlock()
						if !r.Duplicate {
							firsts++
						}
						r.Duplicate = false
						if r != tt.want {
							t.Errorf("result = %+v, want %+v", r, tt.want)
						}
					})
				}
				wg.Wait()
				if firsts != 1 {
					t.Errorf("%d results are not duplicates, want 1", firsts)
				}
				w.wantPushes("phone a", "tablet a")
				wantIDs(t, ids(w.store.List()), "a")
			})
		})
	}
}

// TestSameIDFromTwoSources is one script on two machines, which makes the same
// ID on both: neither alert is a repeat of the other.
func TestSameIDFromTwoSources(t *testing.T) {
	const id = "backup-2026-12-30"
	t.Run("in turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.wantResult(w.sendFrom(leto, Input{ID: id}), Result{ID: id, Delivered: 2})
			must(t, w.push.Unsubscribe("tablet"))
			second := w.sendFrom(mini, Input{ID: id})
			if second.ID == id || !idPattern.MatchString(second.ID) {
				t.Fatalf("the second machine's ID = %q", second.ID)
			}
			w.wantResult(second, Result{ID: second.ID, Delivered: 1})
			// A token with the machine's name is another source.
			token := w.sendFrom(Source{Kind: FromToken, Name: "mini"}, Input{ID: id})
			if token.Duplicate || token.ID == id || token.ID == second.ID {
				t.Fatalf("the token's result = %+v", token)
			}

			w.wantResult(w.sendFrom(leto, Input{ID: id}), Result{ID: id, Duplicate: true, Delivered: 2})
			w.wantResult(w.sendFrom(mini, Input{ID: id}), Result{ID: second.ID, Duplicate: true, Delivered: 1})
			if n, _ := w.store.Get(second.ID); n.Source != mini {
				t.Errorf("the second record's source = %+v", n.Source)
			}
			if n := len(w.pusher.sent()); n != 4 {
				t.Errorf("%d pushes, want 4", n)
			}
			if n := len(w.store.List()); n != 3 {
				t.Errorf("%d are listed, want 3", n)
			}
		})
	})
	t.Run("at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = taking(time.Second)
			var mu sync.Mutex
			var wg sync.WaitGroup
			firsts, ids := map[Source]int{}, map[Source]map[string]bool{leto: {}, mini: {}}
			for i := range 20 {
				src := []Source{leto, mini}[i%2]
				wg.Go(func() {
					r, err := w.Send(t.Context(), src, Input{ID: id, Title: "x"})
					if err != nil || r.Delivered != 1 {
						t.Errorf("result = %+v, %v", r, err)
					}
					mu.Lock()
					defer mu.Unlock()
					ids[src][r.ID] = true
					if !r.Duplicate {
						firsts[src]++
					}
				})
			}
			wg.Wait()
			if firsts[leto] != 1 || firsts[mini] != 1 || len(ids[leto]) != 1 || len(ids[mini]) != 1 {
				t.Errorf("first results %v, IDs %v: want one of each for each machine", firsts, ids)
			}
			if n := len(w.pusher.sent()); n != 2 {
				t.Errorf("%d pushes, want 2", n)
			}
		})
	})
	t.Run("the second's ID is taken too", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.send(Input{ID: id})
			w.send(Input{ID: derivedID(mini, id)})
			r := w.sendFrom(mini, Input{ID: id})
			w.wantResult(r, Result{ID: r.ID, Delivered: 1})
			w.wantResult(w.sendFrom(mini, Input{ID: id}), Result{ID: r.ID, Duplicate: true, Delivered: 1})
		})
	})
	t.Run("the first has left the history", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.send(Input{ID: id})
			time.Sleep(time.Hour)
			r := w.sendFrom(mini, Input{ID: id})
			time.Sleep(MaxAge - time.Minute)
			w.wantResult(w.sendFrom(mini, Input{ID: id}), Result{ID: r.ID, Duplicate: true, Delivered: 1})
		})
	})
	t.Run("own", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.send(Input{ID: id})
			for range 2 {
				w.SendOwn(Notification{ID: id, Title: "x", Source: Source{Name: "leto"}})
			}
			synctest.Wait()
			if n := len(w.pusher.sent()); n != 2 {
				t.Errorf("%d pushes, want 2", n)
			}
		})
	})
}

// Post answers once the notification is listed, and the push goes on without
// its sender.
func TestPost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = taking(8 * time.Second)
		began := time.Now()
		n, err := w.Post(leto, Input{ID: "a", Title: " Disk\n full ", Body: strings.Repeat("x", 5000), App: "ops"})
		must(t, err)
		if waited := time.Since(began); waited != 0 {
			t.Errorf("Post took %s", waited)
		}
		listed, _ := w.store.Get("a")
		if n.ID != "a" || n.Title != "Disk  full" || n.Title != listed.Title || n.Body != listed.Body || len([]rune(n.Body)) != 4000 ||
			n.App != "ops" || n.Source != leto || !n.Created.Equal(began) {
			t.Errorf("Post = %+v", n)
		}
		synctest.Wait()
		w.wantPublished("a 0 pending")
		// A repeat, while the push is under way and after, sends nothing.
		for range 2 {
			again, err := w.Post(leto, Input{ID: "a", Title: "other"})
			must(t, err)
			if again.ID != "a" || again.Title != "Disk  full" {
				t.Errorf("a repeat = %+v", again)
			}
			time.Sleep(9 * time.Second)
		}
		w.wantRecord("a", 1, ReasonDelivered)
		w.wantPushes("phone a")
	})
}

func TestPostRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		_, err := w.Post(leto, Input{})
		wantCode(t, "no title", err, report.NotifyInvalid)
		for range 30 {
			must(t, second(w.Post(leto, Input{Title: "x"})))
		}
		wantLimited(t, second(w.Post(leto, Input{Title: "x"})), 300)
		w.Close()
		wantStopping(t, second(w.Post(leto, Input{Title: "x"})))
	})
}

func TestDuplicateSkipsTheLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		for i := range 30 {
			w.send(Input{ID: fmt.Sprint("n", i)})
		}
		for range 40 {
			w.wantResult(w.send(Input{ID: "n0"}), Result{ID: "n0", Duplicate: true, Delivered: 1})
		}
		if _, err := w.Send(t.Context(), leto, Input{Title: "x"}); err == nil {
			t.Fatal("a new one was let through")
		}
	})
}

func TestVisibleButSilentAppIsPushed(t *testing.T) {
	// Each case makes the phone visible, and may then do more.
	for name, tt := range map[string]struct {
		before    func(*world)
		published func(*world)
		pushed    []time.Duration
		answered  time.Duration
	}{
		"silent": {
			pushed: []time.Duration{3 * time.Second}, answered: 3 * time.Second,
		},
		"shown as it is published": {
			published: func(w *world) { w.Shown("phone", "a") },
		},
		"shown in time": {
			published: func(w *world) { time.AfterFunc(2*time.Second, func() { w.Shown("phone", "a") }) },
			answered:  2 * time.Second,
		},
		"another shown": {
			published: func(w *world) { w.Shown("phone", "b"); w.Shown("tablet", "a") },
			pushed:    []time.Duration{3 * time.Second}, answered: 3 * time.Second,
		},
		"hidden before": {
			before: func(w *world) { w.SetVisible("phone", false) },
			pushed: []time.Duration{0},
		},
		"hidden while waiting": {
			published: func(w *world) { time.AfterFunc(time.Second, func() { w.SetVisible("phone", false) }) },
			pushed:    []time.Duration{time.Second}, answered: time.Second,
		},
		"not seen for 45 seconds": {
			before: func(*world) { time.Sleep(46 * time.Second) },
			pushed: []time.Duration{46 * time.Second}, answered: 46 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				began := time.Now()
				w.SetVisible("phone", true)
				if tt.before != nil {
					tt.before(w)
				}
				if tt.published != nil {
					w.onPublish = func(Notification) { tt.published(w) }
				}
				w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
				if got := time.Since(began); got != tt.answered {
					t.Errorf("answered after %s, want %s", got, tt.answered)
				}
				if got := w.pusher.times(); !slices.Equal(got, tt.pushed) {
					t.Errorf("pushed after %v, want %v", got, tt.pushed)
				}
				w.wantRecord("a", 1, ReasonDelivered)
				if len(w.waits) != 0 {
					t.Errorf("%d waits are left", len(w.waits))
				}
			})
		})
	}
}

func TestShownAfterThePushDoesNotCountTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.SetVisible("phone", true)
		w.send(Input{ID: "a"})
		w.Shown("phone", "a")
		synctest.Wait()
		w.wantRecord("a", 1, ReasonDelivered)
	})
}

func TestVisibilityOfOldDevicesIsForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.SetVisible("old", true)
		time.Sleep(time.Minute)
		w.SetVisible("phone", true)
		if len(w.visible) != 1 {
			t.Fatalf("visible = %v, want only the phone", w.visible)
		}
	})
}

func TestLow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.wantResult(w.send(Input{ID: "a", Priority: Low}), Result{ID: "a", Reason: ReasonLow})
		w.wantRecord("a", 0, ReasonLow)
		w.wantPushes()
		w.wantPublished("a 0 low")
	})
}

func TestLowRecoveryIsPushed(t *testing.T) {
	down := Input{ID: "down", Priority: High, App: "sync", Key: "k"}
	up := Input{ID: "up", Priority: Low, App: "sync", Key: "k"}
	t.Run("pushed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.send(down)
			time.Sleep(time.Second)
			w.wantResult(w.send(up), Result{ID: "up", Delivered: 1})
			w.wantPushes("phone down", "phone up")
			wantIDs(t, ids(w.store.List()), "up")
		})
	})
	t.Run("still pending", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(1)
			w.wantResult(w.send(down), Result{ID: "down", Reason: ReasonPending})
			time.Sleep(time.Second)
			w.wantResult(w.send(up), Result{ID: "up", Reason: ReasonPending})
			time.Sleep(time.Minute)
			w.wantPushes("phone down", "phone up", "phone up")
			w.wantRecord("down", 0, ReasonPushFailed)
			w.wantRecord("up", 1, ReasonDelivered)
		})
	})
	t.Run("not pushed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.networked = false
			w.send(down)
			w.networked = true
			time.Sleep(time.Second)
			w.wantResult(w.send(up), Result{ID: "up", Reason: ReasonLow})
			w.wantPushes()
		})
	})
}

// TestRecoveryIsPushedOnce is low notifications with the key of one that was
// pushed: the first that gets through is the only one that is pushed.
func TestRecoveryIsPushedOnce(t *testing.T) {
	const key = "k"
	low := func(id string) Input { return Input{ID: id, Priority: Low, Key: key} }
	quiet := func(id string) Result { return Result{ID: id, Reason: ReasonLow} }
	run := func(name string, f func(w *world)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { f(newWorld(t, "phone")) })
		})
	}
	run("then routine ones", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok1")), Result{ID: "ok1", Delivered: 1})
		for _, id := range []string{"ok2", "ok3", "ok4"} {
			time.Sleep(time.Minute)
			w.wantResult(w.send(low(id)), quiet(id))
		}
		w.wantPushes("phone down", "phone ok1")
		// The next failure starts over.
		time.Sleep(time.Minute)
		w.send(Input{ID: "again", Key: key})
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok5")), Result{ID: "ok5", Delivered: 1})
	})
	run("after a reminder that reached nobody", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		w.pusher.answer = func(context.Context, string, int) (Outcome, error) { return Refused, errors.New("answered 403") }
		time.Sleep(time.Minute)
		w.wantResult(w.send(Input{ID: "still", Key: key}), Result{ID: "still", Reason: ReasonPushFailed})
		w.pusher.answer = nil
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok")), Result{ID: "ok", Delivered: 1})
	})
	run("another key, app or source", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		time.Sleep(time.Minute)
		w.wantResult(w.send(Input{ID: "key", Priority: Low, Key: "other"}), quiet("key"))
		w.wantResult(w.send(Input{ID: "app", Priority: Low, App: "sync", Key: key}), quiet("app"))
		w.wantResult(w.sendFrom(mini, low("source")), quiet("source"))
		w.wantResult(w.send(Input{ID: "none", Priority: Low}), quiet("none"))
	})
	run("one that reached nobody", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		w.pusher.answer = func(context.Context, string, int) (Outcome, error) { return Refused, errors.New("answered 403") }
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok1")), Result{ID: "ok1", Reason: ReasonPushFailed})
		w.pusher.answer = nil
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok2")), Result{ID: "ok2", Delivered: 1})
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok3")), quiet("ok3"))
	})
	run("one still being tried", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		time.Sleep(time.Minute)
		w.pusher.answer = retrying(1)
		w.wantResult(w.send(low("ok1")), Result{ID: "ok1", Reason: ReasonPending})
		time.Sleep(time.Second)
		w.wantResult(w.send(low("ok2")), Result{ID: "ok2", Reason: ReasonPending})
		time.Sleep(time.Minute)
		w.wantRecord("ok1", 0, ReasonPushFailed)
		w.wantRecord("ok2", 1, ReasonDelivered)
	})
	run("one muted", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		must(w.t, w.push.SetSettings("phone", Settings{Muted: []Mute{{Source: leto, All: true}}}))
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok1")), Result{ID: "ok1", Reason: ReasonMuted})
		must(w.t, w.push.SetSettings("phone", Settings{}))
		time.Sleep(time.Minute)
		w.wantResult(w.send(low("ok2")), quiet("ok2"))
	})
	run("the failure has expired", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		time.Sleep(MaxAge + time.Second)
		w.wantResult(w.send(low("ok")), quiet("ok"))
	})
	run("the failure is over the limit", func(w *world) {
		w.send(Input{ID: "down", Key: key})
		time.Sleep(time.Second)
		addMany(w.t, w.store, MaxRecords, time.Now())
		w.wantResult(w.send(low("ok")), quiet("ok"))
	})
	// A failure that the walk doesn't find is still not pushed after its OK.
	for name, between := range map[string]func(w *world){
		"a failure over the limit is still tried": func(w *world) {
			time.Sleep(time.Second)
			addMany(w.t, w.store, MaxRecords, time.Now())
		},
		"a failure is still tried and the clock was set back": func(w *world) {
			must(w.t, w.store.Add(Notification{ID: "ahead", Source: leto, Key: key, Priority: Low, Reason: ReasonLow, Created: time.Now().Add(time.Hour)}))
			time.Sleep(time.Second)
		},
	} {
		run(name, func(w *world) {
			w.pusher.answer = retrying(1)
			w.wantResult(w.send(Input{ID: "down", Key: key}), Result{ID: "down", Reason: ReasonPending})
			between(w)
			w.wantResult(w.send(low("ok")), quiet("ok"))
			synctest.Wait()
			if n := w.underWay(); n != 0 {
				w.t.Errorf("%d deliveries go on", n)
			}
			time.Sleep(MaxAge / 100)
			w.wantPushes("phone down") // the first try
		})
	}
	// The second device must still hear of the recovery.
	t.Run("a routine one ends no push", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.send(Input{ID: "down", Key: key})
			time.Sleep(time.Minute)
			w.pusher.answer = func(ctx context.Context, device string, try int) (Outcome, error) {
				if device == "tablet" {
					return retrying(1)(ctx, device, try)
				}
				return Took, nil
			}
			w.wantResult(w.send(low("ok1")), Result{ID: "ok1", Delivered: 1})
			time.Sleep(time.Second)
			w.wantResult(w.send(low("ok2")), quiet("ok2"))
			time.Sleep(time.Minute)
			w.wantRecord("ok1", 2, ReasonDelivered)
		})
	})
}

// TestReplacedRecordIsNotPushed is a newer record with the key of one that is
// still on its way: "down" must not arrive after "recovered".
func TestReplacedRecordIsNotPushed(t *testing.T) {
	down := Input{ID: "down", Priority: High, App: "sync", Key: "k"}
	up := Input{ID: "up", Priority: Low, App: "sync", Key: "k"}
	t.Run("between retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			began := time.Now()
			w.pusher.answer = func(_ context.Context, device string, _ int) (Outcome, error) {
				if device == "tablet" || time.Since(began) >= 130*time.Second {
					return Took, nil
				}
				return Retry, errors.New("couldn't reach the push service")
			}
			w.send(down)
			time.Sleep(150 * time.Second)
			w.wantResult(w.send(up), Result{ID: "up", Delivered: 2})
			synctest.Wait()
			if n := w.underWay(); n != 0 {
				t.Errorf("%d deliveries go on, want the waiting retry ended at once", n)
			}
			time.Sleep(time.Hour)
			w.wantPushes("phone down", "phone down", "phone down", "phone down", "phone down", "phone up", "tablet down", "tablet up")
			w.wantRecord("down", 1, ReasonDelivered)
		})
	})
	t.Run("before the first push", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.SetVisible("phone", true)
			sent := make(chan Result, 1)
			go func() { sent <- w.send(down) }()
			time.Sleep(time.Second)
			w.wantResult(w.send(up), Result{ID: "up", Delivered: 1})
			w.wantResult(<-sent, Result{ID: "down", Reason: ReasonPushFailed})
			w.wantPushes("phone up")
		})
	})
	// The newer one is accepted while the device is looked up for the older.
	for name, tt := range map[string]struct {
		visible bool
		answer  func(*world, string, int) (Outcome, error)
		up      time.Duration
		pushes  []string
	}{
		"retry": {
			answer: func(_ *world, _ string, try int) (Outcome, error) {
				if try == 0 {
					return Retry, errors.New("busy")
				}
				return Took, nil
			},
			up: 5500 * time.Millisecond, pushes: []string{"phone down", "phone up", "phone up"},
		},
		"visible wait": {
			visible: true,
			answer:  func(*world, string, int) (Outcome, error) { return Took, nil },
			up:      3500 * time.Millisecond, pushes: []string{"phone up"},
		},
		"renewal": {
			answer: func(w *world, device string, _ int) (Outcome, error) {
				if device == "new" {
					return Took, nil
				}
				must(w.t, w.push.Subscribe("phone", browserSub(w.t, endpointBase+"new")))
				return Gone, errors.New("no more")
			},
			up: 500 * time.Millisecond, pushes: []string{"new up", "phone down"},
		},
	} {
		t.Run("during the look-up, "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.SetVisible("phone", tt.visible)
				w.pusher.answer = func(_ context.Context, device string, try int) (Outcome, error) {
					w.setLookUp(time.Second)
					return tt.answer(w, device, try)
				}
				w.onPublish = func(Notification) { w.setLookUp(time.Second) }
				var wg sync.WaitGroup
				wg.Go(func() { w.send(down) })
				time.Sleep(tt.up)
				w.send(up)
				wg.Wait()
				time.Sleep(time.Hour)
				w.wantPushes(tt.pushes...)
				w.wantRecord("down", 0, ReasonPushFailed)
				w.wantRecord("up", 1, ReasonDelivered)
			})
		})
	}
	t.Run("update comes before the newer one", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(1)
			w.send(down)
			newer := make(chan Result, 1)
			w.mu.Lock()
			w.onPublish = func(n Notification) {
				if n.ID != "down" {
					return
				}
				// These must not wait for the update.
				w.Shown("phone", "down")
				w.SetVisible("phone", false)
				go func() { newer <- w.send(up) }()
				for range 20000 {
					runtime.Gosched()
					if _, ok := w.store.Get("up"); ok {
						t.Error("the newer one was accepted while the older one's update was published")
						return
					}
				}
			}
			w.mu.Unlock()
			time.Sleep(time.Minute)
			if r := <-newer; r.ID != "up" {
				t.Fatalf("result = %+v", r)
			}
			w.wantPublished("down 0 pending", "down 1 ", "up 0 pending", "up 1 ")
		})
	})
	t.Run("is not published again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(1)
			w.wantResult(w.send(down), Result{ID: "down", Reason: ReasonPending})
			time.Sleep(time.Second)
			w.wantResult(w.send(up), Result{ID: "up", Reason: ReasonPending})
			time.Sleep(time.Hour)
			w.wantRecord("down", 0, ReasonPushFailed)
			w.wantPublished("down 0 pending", "up 0 pending", "up 1 ")
		})
	})
	t.Run("another key, app or source", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(1)
			w.send(Input{ID: "a", App: "sync", Key: "k"})
			w.send(Input{ID: "b", App: "sync", Key: "other"})
			w.send(Input{ID: "c", App: "backup", Key: "k"})
			w.sendFrom(Source{Kind: FromToken, Name: "leto"}, Input{ID: "d", App: "sync", Key: "k"})
			w.send(Input{ID: "e", App: "sync"})
			w.send(Input{ID: "f", App: "sync"})
			time.Sleep(time.Minute)
			for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
				w.wantRecord(id, 1, ReasonDelivered)
			}
		})
	})
}

func TestMuted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		must(t, w.push.SetSettings("phone", Settings{Muted: []Mute{{Source: leto, App: "backup"}}}))
		w.wantResult(w.send(Input{ID: "app", App: "backup"}), Result{ID: "app", Reason: ReasonMuted})
		w.wantResult(w.send(Input{ID: "other", App: "sync"}), Result{ID: "other", Delivered: 1})
		w.wantResult(w.sendFrom(mini, Input{ID: "elsewhere", App: "backup"}), Result{ID: "elsewhere", Delivered: 1})

		must(t, w.push.SetSettings("phone", Settings{Muted: []Mute{{Source: leto, All: true}}}))
		w.wantResult(w.send(Input{ID: "machine", App: "sync"}), Result{ID: "machine", Reason: ReasonMuted})
		w.wantPushes("phone elsewhere", "phone other")
		if n := len(w.store.List()); n != 4 {
			t.Fatalf("%d are listed, want 4", n)
		}
		w.wantRecord("machine", 0, ReasonMuted)
		w.wantPublished("app 0 muted", "other 0 pending", "other 1 ", "elsewhere 0 pending", "elsewhere 1 ", "machine 0 muted")
	})
}

func TestMutedOnOneDeviceArrivesOnTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		must(t, w.push.SetSettings("phone", Settings{Muted: []Mute{{Source: leto, All: true}}}))
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
		w.wantPushes("tablet a")
	})
}

// wantLimited fails the test unless err is a notify.rate-limited error that
// says to wait for seconds.
func wantLimited(t *testing.T, err error, seconds int) {
	t.Helper()
	m, ok := report.As(err)
	if !ok || m.Code != report.NotifyLimited {
		t.Fatalf("err = %v, want %s", err, report.NotifyLimited)
	}
	if m.Data["seconds"] != seconds {
		t.Fatalf("seconds = %v, want %d", m.Data["seconds"], seconds)
	}
}

func TestLimits(t *testing.T) {
	t.Run("one app", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t)
			w.send(Input{App: "sync"})
			time.Sleep(time.Minute)
			for range 29 {
				w.send(Input{App: "sync"})
			}
			time.Sleep(500 * time.Millisecond)
			_, err := w.Send(t.Context(), leto, Input{Title: "x", App: "sync"})
			wantLimited(t, err, 240)
			if n := len(w.store.List()); n != 30 {
				t.Fatalf("%d are listed, want 30", n)
			}
			w.send(Input{App: "backup"})
			w.sendFrom(Source{Kind: FromToken, Name: "leto"}, Input{App: "sync"})
			time.Sleep(239500 * time.Millisecond)
			w.send(Input{App: "sync"})
			_, err = w.Send(t.Context(), leto, Input{Title: "x", App: "sync"})
			wantLimited(t, err, 60)
		})
	})
	t.Run("one source", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t)
			for i := range 100 {
				w.send(Input{App: fmt.Sprint("app", i/25)})
			}
			_, err := w.Send(t.Context(), leto, Input{Title: "x", App: "fresh"})
			wantLimited(t, err, 300)
		})
	})
	t.Run("own", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t)
			for range 150 {
				w.SendOwn(Notification{Title: "x"})
			}
			synctest.Wait()
			if n := len(w.store.List()); n != 150 {
				t.Fatalf("%d are listed, want 150", n)
			}
		})
	})
	t.Run("quiet sources are forgotten", func(t *testing.T) {
		now := time.Now()
		l := newLimiter()
		for i := range 50 {
			l.allow(leto, fmt.Sprint(i), now)
		}
		l.allow(mini, "", now.Add(limitWindow))
		if len(l.sent) != 2 {
			t.Fatalf("%d senders are held, want mini's 2", len(l.sent))
		}
	})
}

func TestRetries(t *testing.T) {
	t.Run("taken at last", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(2)
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPending})
			if got := w.pusher.times(); !slices.Equal(got, []time.Duration{0}) {
				t.Fatalf("Send answered after pushes at %v, want it not to wait for retries", got)
			}
			if held(t, w.push, "phone").LastError == "" {
				t.Fatal("the failed try isn't recorded")
			}
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Reason: ReasonPending})
			must(t, second(w.store.MarkRead(nil)))
			time.Sleep(time.Minute)
			w.wantRecord("a", 1, ReasonDelivered)
			w.wantPublished("a 0 pending", "a 1 ")
			if !w.published[1].Read {
				t.Fatal("the update says the record is unread again")
			}
			if e := held(t, w.push, "phone").LastError; e != "" {
				t.Fatalf("LastError = %q after a push that was taken", e)
			}
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Delivered: 1})
		})
	})
	t.Run("one device of two", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.pusher.answer = func(ctx context.Context, device string, try int) (Outcome, error) {
				if device == "tablet" {
					return retrying(1)(ctx, device, try)
				}
				return Took, nil
			}
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
			time.Sleep(time.Minute)
			w.wantRecord("a", 2, ReasonDelivered)
			w.wantPublished("a 0 pending", "a 1 ")
		})
	})
	// Clients hear that it arrived when the first device has it, not once the
	// last has been given up on.
	t.Run("one device late, the other never", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.pusher.answer = func(ctx context.Context, device string, try int) (Outcome, error) {
				if device == "tablet" {
					return retrying(-1)(ctx, device, try)
				}
				return retrying(1)(ctx, device, try)
			}
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPending})
			time.Sleep(6 * time.Second)
			w.wantPublished("a 0 pending", "a 1 ")
			time.Sleep(time.Hour)
			w.wantRecord("a", 1, ReasonDelivered)
			w.wantPublished("a 0 pending", "a 1 ")
		})
	})
	t.Run("one push slow, the other never taken", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.pusher.answer = func(ctx context.Context, device string, try int) (Outcome, error) {
				if device == "tablet" {
					return retrying(-1)(ctx, device, try)
				}
				return taking(20*time.Second)(ctx, device, try)
			}
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPending})
			time.Sleep(11 * time.Second)
			w.wantPublished("a 0 pending", "a 1 ")
		})
	})
	t.Run("gone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = func(context.Context, string, int) (Outcome, error) { return Gone, errors.New("no more") }
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPushFailed})
			if held(t, w.push, "phone").Sub != nil {
				t.Fatal("the subscription is still held")
			}
			w.wantResult(w.send(Input{ID: "b"}), Result{ID: "b", Reason: ReasonNoDevices})
			w.wantPushes("phone a")
		})
	})
	t.Run("refused", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = func(context.Context, string, int) (Outcome, error) { return Refused, errors.New("answered 403") }
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPushFailed})
			time.Sleep(time.Hour)
			w.wantPushes("phone a")
			if e := held(t, w.push, "phone").LastError; e != "answered 403" {
				t.Fatalf("LastError = %q", e)
			}
		})
	})
	t.Run("never taken", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(-1)
			w.send(Input{ID: "a"})
			time.Sleep(10*time.Minute - time.Second)
			w.wantRecord("a", 0, ReasonPending)
			time.Sleep(time.Hour)
			w.wantRecord("a", 0, ReasonPushFailed)
			w.wantPublished("a 0 pending", "a 0 push-failed")
			var want []time.Duration
			for _, s := range []int{0, 5, 15, 45, 120, 240, 360, 480, 600} {
				want = append(want, time.Duration(s)*time.Second)
			}
			if got := w.pusher.times(); !slices.Equal(got, want) {
				t.Fatalf("pushed after %v, want %v", got, want)
			}
			if e := held(t, w.push, "phone").LastError; e != "couldn't reach the push service" {
				t.Fatalf("LastError = %q", e)
			}
			if n := w.underWay(); n != 0 {
				t.Fatalf("%d deliveries are still held", n)
			}
		})
	})
}

// second is the error of a call that gives two results.
func second[T any](_ T, err error) error { return err }

// TestRetriesLookAgain is a retry after the device's state has changed.
func TestRetriesLookAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*world)
		pushes []string
		reason Reason
	}{
		"revoked":      {func(w *world) { w.setPaired(nil) }, []string{"phone a"}, ReasonPushFailed},
		"unsubscribed": {func(w *world) { must(w.t, w.push.Unsubscribe("phone")) }, []string{"phone a"}, ReasonPushFailed},
		"muted": {func(w *world) {
			must(w.t, w.push.SetSettings("phone", Settings{Muted: []Mute{{Source: leto, All: true}}}))
		}, []string{"phone a"}, ReasonMuted},
		"subscribed anew": {func(w *world) {
			must(w.t, w.push.Subscribe("phone", browserSub(w.t, endpointBase+"new")))
		}, []string{"new a", "phone a"}, ReasonDelivered},
		"unknown for a while": {func(w *world) {
			w.setPaired(errors.New("can't read it"), "phone")
			time.AfterFunc(10*time.Second, func() { w.setPaired(nil, "phone") })
		}, []string{"phone a", "phone a"}, ReasonDelivered},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.pusher.answer = func(_ context.Context, device string, try int) (Outcome, error) {
					if device == "phone" && try == 0 {
						return Retry, errors.New("busy")
					}
					return Took, nil
				}
				w.send(Input{ID: "a"})
				tt.change(w)
				time.Sleep(time.Hour)
				w.wantPushes(tt.pushes...)
				if n, _ := w.store.Get("a"); n.Reason != tt.reason {
					t.Fatalf("reason = %q, want %q", n.Reason, tt.reason)
				}
			})
		})
	}
}

// TestMutedDuringRetriesBesideAFailure is one device muted and one that never
// took the push: that one is why it reached nobody.
func TestMutedDuringRetriesBesideAFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		w.pusher.answer = retrying(-1)
		w.send(Input{ID: "a"})
		must(t, w.push.SetSettings("phone", Settings{Muted: []Mute{{Source: leto, All: true}}}))
		time.Sleep(time.Hour)
		w.wantRecord("a", 0, ReasonPushFailed)
	})
}

// TestRenewedWhilePushed is a device that subscribes anew while a push to its
// old endpoint is under way.
func TestRenewedWhilePushed(t *testing.T) {
	for name, outcome := range map[string]Outcome{"gone": Gone, "refused": Refused} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newWorld(t, "phone")
				w.pusher.answer = func(_ context.Context, device string, _ int) (Outcome, error) {
					if device == "new" {
						return Took, nil
					}
					must(t, w.push.Subscribe("phone", browserSub(t, endpointBase+"new")))
					return outcome, errors.New("not taken")
				}
				w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
				w.wantPushes("new a", "phone a")
				if got := w.pusher.times(); !slices.Equal(got, []time.Duration{0, 0}) {
					t.Fatalf("pushed after %v, want both at once", got)
				}
				if d := held(t, w.push, "phone"); d.Sub == nil || d.LastError != "" {
					t.Fatalf("the new subscription is %+v", d)
				}
			})
		})
	}
	t.Run("over and over", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			renewed := 0
			w.pusher.answer = func(context.Context, string, int) (Outcome, error) {
				renewed++
				must(t, w.push.Subscribe("phone", browserSub(t, fmt.Sprint(endpointBase, renewed))))
				return Gone, errors.New("no more")
			}
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPushFailed})
			w.wantPushes("1 a", "2 a", "3 a", "phone a")
		})
	})
	t.Run("not known for a while", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = func(context.Context, string, int) (Outcome, error) {
				w.setPaired(errors.New("can't read it"), "phone")
				return Refused, errors.New("answered 403")
			}
			w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPending})
			w.setPaired(nil, "phone")
			time.Sleep(time.Hour)
			w.wantPushes("phone a") // the endpoint that refused it is not tried again
			w.wantRecord("a", 0, ReasonPushFailed)
		})
	})
}

// TestRetryLeavesTimeAfterAnAnswer is a push service that never answers, which
// each try takes 10 seconds to find out.
func TestRetryLeavesTimeAfterAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = func(context.Context, string, int) (Outcome, error) {
			time.Sleep(10 * time.Second)
			return Retry, errors.New("the push service didn't answer in time")
		}
		w.send(Input{ID: "a"})
		time.Sleep(time.Hour)
		var want []time.Duration
		for _, s := range []int{0, 15, 30, 45, 120, 240, 360, 480, 600} {
			want = append(want, time.Duration(s)*time.Second)
		}
		if got := w.pusher.times(); !slices.Equal(got, want) {
			t.Fatalf("pushed after %v, want %v", got, want)
		}
	})
}

func TestExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = retrying(-1)
		w.SendOwn(Notification{ID: "late", Title: "x", Expires: time.Now()})
		w.SendOwn(Notification{ID: "soon", Title: "x", Expires: time.Now().Add(10 * time.Second)})
		time.Sleep(11 * time.Second)
		w.wantPushes("phone soon", "phone soon")
		w.wantRecord("late", 0, ReasonPushFailed)
		w.wantRecord("soon", 0, ReasonPushFailed)
	})
}

func TestExpiresDuringTheLookUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = retrying(1)
		w.SendOwn(Notification{ID: "a", Title: "x", Expires: time.Now().Add(5500 * time.Millisecond)})
		synctest.Wait()
		w.setLookUp(time.Second)
		time.Sleep(time.Hour)
		w.wantPushes("phone a")
		w.wantRecord("a", 0, ReasonPushFailed)
	})
}

func TestNotNetworked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.networked = false
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonNotNetworked})
		w.wantRecord("a", 0, ReasonNotNetworked)
		w.wantPublished("a 0 not-networked")
		w.wantPushes()
	})
}

func TestRevokedDeviceGetsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "stolen")
		w.setPaired(nil, "phone")
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
		w.wantPushes("phone a")
		// Unpairing it is enough, though its subscription is still held.
		if held(t, w.push, "stolen").Sub == nil {
			t.Fatal("a send forgot a device")
		}
	})
}

func TestPairedFailsStillLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.setPaired(errors.New("can't read it"))
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPushFailed})
		w.wantRecord("a", 0, ReasonPushFailed)
		w.wantPublished("a 0 push-failed")
		w.wantPushes()
	})
}

func TestUnreadablePushFileStillLists(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		must(t, os.WriteFile(w.pushPath, []byte("not JSON"), 0o600))
		w.Close()
		w.open()
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Reason: ReasonPushFailed})
		w.wantPublished("a 0 push-failed")
		if w.CanPush() {
			t.Error("CanPush is true")
		}
		r, err := w.SendTest(t.Context(), "phone")
		wantPushFile(t, err, w.pushPath)
		if r.Reason != ReasonPushFailed {
			t.Errorf("the test's reason = %q", r.Reason)
		}
	})
}

// TestDiskFaultStillPushes is a history that can't be saved.
func TestDiskFaultStillPushes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.Close()
		// Its directory is a file.
		blocked := filepath.Join(t.TempDir(), "file")
		must(t, os.WriteFile(blocked, nil, 0o600))
		w.storePath = filepath.Join(blocked, "notifications.json")
		w.open()
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Delivered: 1})
		w.wantRecord("a", 1, ReasonDelivered)
		w.wantPublished("a 0 pending", "a 1 ")
		w.wantPushes("phone a")
	})
}

// TestDeliveryOutlivesTheSender is a sender that gives up.
func TestDeliveryOutlivesTheSender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.pusher.answer = taking(5 * time.Second)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		began := time.Now()
		if _, err := w.Send(ctx, leto, Input{ID: "a", Title: "x"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		if waited := time.Since(began); waited != time.Second {
			t.Fatalf("Send returned after %s", waited)
		}
		w.wantResult(w.send(Input{ID: "a"}), Result{ID: "a", Duplicate: true, Delivered: 1})
		w.wantPushes("phone a")
	})
}

func TestClose(t *testing.T) {
	t.Run("in flight", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = taking(time.Hour)
			sent := make(chan error, 1)
			go func() { sent <- second(w.Send(t.Context(), leto, Input{ID: "a", Title: "x"})) }()
			time.Sleep(time.Second)
			began := time.Now()
			w.Close()
			if waited := time.Since(began); waited != 0 {
				t.Fatalf("Close took %s", waited)
			}
			wantStopping(t, <-sent)
			w.wantRecord("a", 0, ReasonPending)
			w.wantPublished("a 0 pending")
			if e := held(t, w.push, "phone").LastError; e != "" {
				t.Fatalf("LastError = %q for a push that was called off", e)
			}
			// The core that starts next settles it.
			w.open()
			w.wantRecord("a", 0, ReasonPushFailed)
			w.wantPushes("phone a")
		})
	})
	t.Run("while a visible app has time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.SetVisible("phone", true)
			sent := make(chan error, 1)
			go func() { sent <- second(w.Send(t.Context(), leto, Input{ID: "a", Title: "x"})) }()
			time.Sleep(time.Second)
			w.Close()
			wantStopping(t, <-sent)
			w.wantPushes()
			w.wantRecord("a", 0, ReasonPending)
		})
	})
	t.Run("between retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(-1)
			w.send(Input{ID: "a"})
			w.Close()
			w.Close()
			time.Sleep(time.Hour)
			w.wantPushes("phone a")
		})
	})
	t.Run("sends after it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.Close()
			_, err := w.Send(t.Context(), leto, Input{Title: "x"})
			wantStopping(t, err)
			_, err = w.SendTest(t.Context(), "phone")
			wantStopping(t, err)
			w.SendOwn(Notification{Title: "x"})
			synctest.Wait()
			w.wantPublished()
			w.wantPushes()
		})
	})
	t.Run("waits for own", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			for i := range 10 {
				w.SendOwn(Notification{ID: fmt.Sprint(i), Title: "x"})
			}
			w.Close()
			if n := len(w.store.List()); n != 10 {
				t.Fatalf("%d are listed, want 10", n)
			}
		})
	})
}

func wantStopping(t *testing.T, err error) {
	t.Helper()
	if m, ok := report.As(err); !ok || m.Code != report.CoreNotRunning {
		t.Fatalf("err = %v, want %s", err, report.CoreNotRunning)
	}
}

// TestNewSettlesPending is a core that stopped during its retries, some of
// them for a record a newer one has replaced in the list.
func TestNewSettlesPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		w.Close()
		for _, n := range []Notification{
			{ID: "none", Key: "k", Reason: ReasonPending},
			{ID: "one", Delivered: 1, Reason: ReasonPending},
			{ID: "muted", Reason: ReasonMuted},
			{ID: "newer", Key: "k", Delivered: 1},
		} {
			n.Created = time.Now()
			must(t, w.store.Add(n))
		}
		w.open()
		w.wantRecord("none", 0, ReasonPushFailed)
		w.wantRecord("one", 1, ReasonDelivered)
		w.wantRecord("muted", 0, ReasonMuted)
		time.Sleep(time.Hour)
		w.wantPushes()
	})
}

func TestSendOwn(t *testing.T) {
	t.Run("record", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			created := time.Now()
			w.SendOwn(Notification{
				Title: strings.Repeat("a", 250) + "\n", Event: "requests", Approval: "r1", Link: "/approve/r1",
				Source: Source{Name: "leto"}, Delivered: 7, Read: true,
			})
			synctest.Wait()
			list := w.store.List()
			if len(list) != 1 {
				t.Fatalf("%d are listed", len(list))
			}
			got := list[0]
			if got.ID == "" || len([]rune(got.Title)) != maxTitle {
				t.Errorf("ID %q, title of %d characters", got.ID, len([]rune(got.Title)))
			}
			want := Notification{
				ID: got.ID, Title: got.Title, Priority: Normal, Event: "requests", Approval: "r1", Link: "/approve/r1",
				Source: Source{Kind: FromNearhost, Name: "leto"}, Core: "core-1", Created: got.Created, Delivered: 1,
			}
			if got != want || !got.Created.Equal(created) {
				t.Errorf("record = %+v, want %+v", got, want)
			}
		})
	})
	t.Run("a row turned off", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			off := Settings{Off: []string{"devices"}}
			must(t, w.push.SetSettings("phone", off))
			w.SendOwn(Notification{ID: "a", Title: "x", Event: "devices"})
			synctest.Wait()
			w.wantRecord("a", 1, ReasonDelivered)
			w.wantPushes("tablet a")
			must(t, w.push.SetSettings("tablet", off))
			w.SendOwn(Notification{ID: "b", Title: "x", Event: "devices"})
			synctest.Wait()
			w.wantRecord("b", 0, ReasonMuted)
		})
	})
	t.Run("in order", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.SendOwn(Notification{ID: "down", Title: "x", Key: "server:leto"})
			w.SendOwn(Notification{ID: "up", Title: "x", Key: "server:leto", Priority: Low})
			time.Sleep(time.Minute)
			// Whether down is still pushed depends on how soon up replaces it.
			if sent := w.pusher.sent(); !slices.Contains(sent, "phone up") {
				t.Fatalf("pushes = %v, want one for up", sent)
			}
			w.wantPublished("down 0 pending", "up 0 pending", "up 1 ")
			wantIDs(t, ids(w.store.List()), "up")
		})
	})
	t.Run("does not block", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			release := make(chan struct{})
			w.onPublish = func(Notification) { <-release }
			w.SendOwn(Notification{ID: "a", Title: "x"})
			synctest.Wait()
			w.SendOwn(Notification{ID: "b", Title: "x"}) // the bubble deadlocks if this waits
			w.SetVisible("phone", true)
			w.Shown("phone", "a")
			close(release)
			w.Close()
			wantIDs(t, ids(w.store.List()), "b", "a")
		})
	})
	t.Run("one ID", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.SendOwn(Notification{ID: "a", Title: "x"})
			w.SendOwn(Notification{ID: "a", Title: "x"})
			synctest.Wait()
			w.wantPushes("phone a")
			w.wantPublished("a 0 pending", "a 1 ")
		})
	})
}

// TestEnd is a request that was answered: it is pushed no more.
func TestEnd(t *testing.T) {
	ask := Notification{ID: "request:1", Title: "x", Approval: "1"}
	t.Run("between retries", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(1)
			w.SendOwn(ask)
			w.SendOwn(Notification{ID: "other", Title: "x"})
			time.Sleep(time.Second)
			w.End(ask.ID)
			synctest.Wait()
			w.wantRecord(ask.ID, 0, ReasonPushFailed)
			time.Sleep(time.Hour)
			w.wantPushes("phone other", "phone other", "phone "+ask.ID)
			// The clients were told that it was pending, so they hear of its end.
			w.mu.Lock()
			defer w.mu.Unlock()
			last := ""
			for _, n := range w.published {
				if n.ID == ask.ID {
					last = string(n.Reason)
				}
			}
			if last != string(ReasonPushFailed) {
				t.Errorf("last published with the reason %q", last)
			}
		})
	})
	t.Run("one device has it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone", "tablet")
			w.pusher.answer = func(ctx context.Context, device string, try int) (Outcome, error) {
				if device == "tablet" {
					return retrying(1)(ctx, device, try)
				}
				return Took, nil
			}
			w.SendOwn(ask)
			time.Sleep(time.Second)
			w.End(ask.ID)
			w.End(ask.ID)
			time.Sleep(time.Hour)
			w.wantPushes("phone "+ask.ID, "tablet "+ask.ID)
			w.wantRecord(ask.ID, 1, ReasonDelivered)
		})
	})
	t.Run("before a visible app's time is up", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.SetVisible("phone", true)
			w.SendOwn(ask)
			time.Sleep(time.Second)
			w.End(ask.ID)
			time.Sleep(time.Hour)
			w.wantPushes()
		})
	})
	t.Run("before it is accepted", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.SetVisible("phone", true) // so that no push is made at once
			release := make(chan struct{})
			w.onPublish = func(n Notification) {
				if n.ID == "first" {
					<-release
				}
			}
			w.SendOwn(Notification{ID: "first", Title: "x"})
			synctest.Wait()
			w.SendOwn(ask)
			w.End(ask.ID) // must not wait
			close(release)
			time.Sleep(time.Hour)
			w.wantPushes("phone first")
			w.wantRecord(ask.ID, 0, ReasonPushFailed)
		})
	})
	t.Run("not a sender's", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w := newWorld(t, "phone")
			w.pusher.answer = retrying(1)
			w.send(Input{ID: ask.ID})
			w.End(ask.ID)
			w.End("unknown")
			time.Sleep(time.Hour)
			w.wantRecord(ask.ID, 1, ReasonDelivered)
			w.Close()
			w.End(ask.ID)
		})
	})
}

func TestSendTest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone", "tablet")
		must(t, w.push.SetSettings("phone", Settings{Muted: []Mute{{Source: Source{Kind: FromNearhost}, All: true}}}))
		w.SetVisible("phone", true)
		test := func(device string, want Result) {
			t.Helper()
			r, err := w.SendTest(t.Context(), device)
			must(t, err)
			if r.ID == "" {
				t.Error("the result has no ID")
			}
			r.ID = ""
			w.wantResult(r, want)
		}
		test("phone", Result{Delivered: 1})
		if got := w.pusher.times(); !slices.Equal(got, []time.Duration{0}) || w.pusher.pushes[0].device != "phone" {
			t.Fatalf("pushes = %v, want one to the phone at once", w.pusher.pushes)
		}
		test("unknown", Result{Reason: ReasonNoDevices})
		w.networked = false
		test("phone", Result{Reason: ReasonNotNetworked})
		w.networked = true

		w.pusher.answer = retrying(-1)
		test("phone", Result{Reason: ReasonPushFailed})
		time.Sleep(time.Hour)
		if n := len(w.pusher.sent()); n != 2 {
			t.Fatalf("%d pushes, want 2: a test isn't retried", n)
		}
		if held(t, w.push, "phone").LastError == "" {
			t.Fatal("the failure isn't recorded")
		}

		w.pusher.answer = taking(time.Hour)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := w.SendTest(ctx, "tablet"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		stopped := make(chan error, 1)
		go func() { stopped <- second(w.SendTest(t.Context(), "tablet")) }()
		synctest.Wait()
		w.Close()
		wantStopping(t, <-stopped)

		wantIDs(t, ids(w.store.List()))
		w.wantPublished()
	})
}

func TestCanPush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		check := func(want bool, when string) {
			t.Helper()
			if got := w.CanPush(); got != want {
				t.Errorf("CanPush = %t %s", got, when)
			}
		}
		check(true, "with a subscribed device")
		w.networked = false
		check(false, "when not networked")
		w.networked = true
		must(t, w.push.Unsubscribe("phone"))
		check(false, "with no subscribed device")
	})
}
