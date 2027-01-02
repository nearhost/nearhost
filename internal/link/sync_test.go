package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// sharedFakes stand for what a core shares its notifications with: its paired
// devices, the browsers' push service and the open apps. testCore.mu covers
// them.
type sharedFakes struct {
	paired    []string
	pushes    []string              // each as "device id", of those taken
	ended     map[string]bool       // the endpoints of subscriptions that have ended
	shown     []notify.Notification // what each of pushes was
	published []notify.Notification
	read      []string
	machines  []Machine
	missing   error // what listing them gives besides
	pairedErr error // what reading the paired devices gives
	listed    int   // how many times machines was asked for
	// onPush, when set, is given each push first. Unless it says that it has
	// dealt with it, the push is made.
	onPush func(ctx context.Context, id string) (outcome notify.Outcome, done bool)
	// stuck are the devices whose pushes the push service never answers, and
	// tried is each push begun, as "device id".
	stuck map[string]bool
	tried []string
	// onList, when set, is waited for when the machines are listed.
	onList func(context.Context)
}

const pushBase = "https://web.push.apple.com/"

// openShared opens what k shares over its files, for the core with this ID.
func (k *testCore) openShared(c *testCores, core string) {
	now := func() time.Time { return c.now().Add(time.Duration(k.skew.Load())) }
	k.push = notify.OpenPushStore(k.pushPath, now)
	k.store = notify.OpenStore(k.historyPath(), now)
	k.tokens = notify.OpenTokens(k.tokensPath(), now)
	k.notes = notify.New(notify.Options{
		Store: k.store, Push: k.push, Pusher: fakePush{k}, Paired: k.pairedIDs, Networked: func() bool { return true },
		Core: core, Now: now, Other: func() (notify.OtherCore, bool) { return k.s.OtherCore() },
		Publish: func(n notify.Seen) {
			k.mu.Lock()
			defer k.mu.Unlock()
			k.shared.published = append(k.shared.published, n.Notification)
		},
		Read: func(ids []string) {
			k.mu.Lock()
			defer k.mu.Unlock()
			k.shared.read = append(k.shared.read, ids...)
		},
	})
}

func (k *testCore) historyPath() string { return filepath.Join(k.dir, "notifications.json") }
func (k *testCore) tokensPath() string  { return filepath.Join(k.dir, "notify-tokens.json") }

func (k *testCore) pairedIDs() ([]string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.shared.paired), k.shared.pairedErr
}

// fakePush takes the pushes of one core.
type fakePush struct{ k *testCore }

func (p fakePush) Push(ctx context.Context, sub notify.Subscription, n notify.Notification) (notify.Outcome, error) {
	device := strings.TrimPrefix(sub.Endpoint, pushBase)
	p.k.mu.Lock()
	onPush := p.k.shared.onPush
	if p.k.shared.stuck[device] {
		onPush = hangs
	}
	p.k.shared.tried = append(p.k.shared.tried, device+" "+n.ID)
	p.k.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second) // as NewPushClient's
	defer cancel()
	if onPush != nil {
		if outcome, done := onPush(ctx, n.ID); done && outcome != notify.Took {
			return outcome, errors.New("not pushed")
		}
	}
	p.k.mu.Lock()
	defer p.k.mu.Unlock()
	if p.k.shared.ended[sub.Endpoint] {
		return notify.Gone, errors.New("gone")
	}
	p.k.shared.pushes = append(p.k.shared.pushes, device+" "+n.ID)
	p.k.shared.shown = append(p.k.shared.shown, n)
	return notify.Took, nil
}

func (k *testCore) listMachines(ctx context.Context) ([]Machine, error) {
	k.mu.Lock()
	onList := k.shared.onList
	k.mu.Unlock()
	if onList != nil {
		onList(ctx)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.shared.listed++
	return slices.Clone(k.shared.machines), k.shared.missing
}

// start begins the sync, as a core does once it serves its page.
func (k *testCore) start() { k.s.Start(k.listMachines) }

// pair has a device paired with k that takes pushes at pushBase and its ID.
func (k *testCore) pair(ids ...string) {
	k.t.Helper()
	for _, id := range ids {
		k.mu.Lock()
		k.shared.paired = append(k.shared.paired, id)
		k.mu.Unlock()
		k.subscribe(id, pushBase+id)
	}
}

func (k *testCore) subscribe(id, endpoint string) {
	k.t.Helper()
	sub := browserSub(k.t)
	sub.Endpoint = endpoint
	if err := k.push.Subscribe(id, sub); err != nil {
		k.t.Fatal(err)
	}
}

// revoke unpairs a device, as the core does.
func (k *testCore) revoke(id string) {
	k.t.Helper()
	k.mu.Lock()
	k.shared.paired = slices.DeleteFunc(k.shared.paired, func(p string) bool { return p == id })
	k.mu.Unlock()
	if err := k.push.Forget(id); err != nil {
		k.t.Fatal(err)
	}
}

// send sends a notification from a machine, as k calls it.
func (k *testCore) send(machine string, in notify.Input) notify.Result {
	k.t.Helper()
	in.Title = "Title of " + in.ID
	r, err := k.notes.Send(k.t.Context(), notify.Source{Kind: notify.FromMachine, Name: machine}, in)
	if err != nil {
		k.t.Fatal(err)
	}
	return r
}

// list is what k lists, each as "id from source", with what became of it.
func (k *testCore) list() []string {
	var out []string
	for _, n := range k.store.List() {
		out = append(out, fmt.Sprintf("%s from %s read %v delivered %d%s", n.ID, n.Source.Name, n.Read, n.Delivered, n.Reason))
	}
	return out
}

func (k *testCore) ids() []string {
	var out []string
	for _, n := range k.store.List() {
		out = append(out, n.ID)
	}
	return out
}

func (k *testCore) pushed() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Sorted(slices.Values(k.shared.pushes))
}

// count is how many requests k has had for the route.
func (k *testCore) count(route string) int {
	n := 0
	for _, r := range k.requests() {
		if strings.HasPrefix(r, strings.Replace(route, " ", " "+Prefix, 1)+" ") {
			n++
		}
	}
	return n
}

// eventually waits until ok, and fails with what it says otherwise.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("still not: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// inStep waits until each core holds the other's State as it is now.
func inStep(t *testing.T, a, b *testCore) {
	t.Helper()
	holds := func(k, of *testCore) bool {
		p, _, linked, err := k.s.Other()
		_, digest, stateErr := of.s.state(t.Context())
		k.s.mu.Lock()
		defer k.s.mu.Unlock()
		return err == nil && stateErr == nil && linked && p.Digest == digest && k.s.came == k.s.applied
	}
	eventually(t, a.self.Machine+" and "+b.self.Machine+" are in step", func() bool { return holds(a, b) && holds(b, a) && holds(a, b) })
}

// cutOff has no core reach another, and returns once nothing from before is on
// its way between a and b. Each makes one call at a time, so one that has
// called twice since has dealt with what it was answered before. They must ask
// each other often.
func (c *testCores) cutOff(a, b *testCore) {
	c.t.Helper()
	c.cut.Store(true)
	hellos := [2]int{a.count("POST /hello"), b.count("POST /hello")}
	eventually(c.t, "both have called in vain", func() bool {
		return a.count("POST /hello") > hellos[0]+1 && b.count("POST /hello") > hellos[1]+1
	})
}

// toldRead is what k told its apps was read on the other core.
func (k *testCore) toldRead() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.shared.read)
}

// every has the cores ask each other so often.
func every(t *testing.T, d time.Duration) {
	was := syncEvery
	syncEvery = d
	t.Cleanup(func() { syncEvery = was })
}

// linkedCores are leto and mini, which has joined it, in step. leto knows mini's
// machine as build-mac. Without often, each is told of what changes and no more.
func linkedCores(t *testing.T, often time.Duration) (c *testCores, leto, mini *testCore) {
	t.Helper()
	every(t, often)
	c = newCores(t)
	leto, mini = c.add("leto", "ca"), c.add("mini", "acme")
	leto.shared.machines = []Machine{{Name: "leto", Keys: []string{"ssh-ed25519 L"}}, {Name: "build-mac", Keys: []string{"ssh-ed25519 M"}}, {Name: "hera"}}
	mini.shared.machines = []Machine{{Name: "mini", Keys: []string{"ssh-ed25519 M"}}, {Name: "leto", Keys: []string{"ssh-ed25519 L"}}}
	leto.start()
	mini.start()
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	return c, leto, mini
}

// A record made on either is listed on both, by each one's name for its
// sender, and told to the apps open on both.
func TestSyncOneHistory(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	inStep(t, leto, mini)
	if r := mini.send("mini", notify.Input{ID: "from-mini"}); r.Delivered != 1 {
		t.Errorf("mini's own = %+v, want it pushed to leto's phone", r)
	}
	eventually(t, "leto lists mini's", func() bool {
		return slices.Equal(leto.list(), []string{"from-mini from build-mac read false delivered 1"})
	})
	leto.send("leto", notify.Input{ID: "from-leto"})
	want := []string{"from-leto from leto read false delivered 1", "from-mini from mini read false delivered 1"}
	eventually(t, "mini lists leto's", func() bool { return slices.Equal(mini.list(), want) })
	for _, k := range []*testCore{leto, mini} {
		// The apps are told once the list has changed.
		eventually(t, k.self.Machine+" has told its apps of both", func() bool {
			k.mu.Lock()
			defer k.mu.Unlock()
			told := map[string]bool{}
			for _, n := range k.shared.published {
				told[n.ID] = true
			}
			return told["from-leto"] && told["from-mini"]
		})
	}
	// Each was sent by itself, though a State may have brought it first.
	eventually(t, "each has sent its record", func() bool { return leto.count("POST /record") > 0 && mini.count("POST /record") > 0 })
	// Last, when each has dealt with the other's.
	if got := append(leto.pushed(), mini.pushed()...); !slices.Equal(got, []string{"phone from-leto", "phone from-mini"}) {
		t.Errorf("the pushes are %v, want one of each", got)
	}
}

func TestSyncRecoveryOnTheOtherCore(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.send("build-mac", notify.Input{ID: "down", Key: "disk"})
	eventually(t, "mini has it as delivered", func() bool {
		return slices.Equal(mini.list(), []string{"down from mini read false delivered 1"})
	})
	if r := mini.send("mini", notify.Input{ID: "recovered", Key: "disk", Priority: notify.Low}); r.Delivered != 1 {
		t.Errorf("recovered = %+v, want it pushed", r)
	}
	eventually(t, "both list the recovery alone", func() bool {
		return slices.Equal(leto.ids(), []string{"recovered"}) && slices.Equal(mini.ids(), []string{"recovered"})
	})
}

// Read on one is read on both, and never the reverse.
func TestSyncRead(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.send("leto", notify.Input{ID: "a"})
	mini.send("mini", notify.Input{ID: "b"})
	read := func(k *testCore, want ...string) bool {
		var got []string
		for _, n := range k.store.List() {
			if n.Read {
				got = append(got, n.ID)
			}
		}
		slices.Sort(got)
		return slices.Equal(got, want)
	}
	inStep(t, leto, mini)
	mark := func(k *testCore, id string) {
		t.Helper()
		if _, err := k.store.MarkRead([]string{id}); err != nil {
			t.Fatal(err)
		}
	}
	mark(mini, "a")
	eventually(t, "leto's own is read there", func() bool { return read(leto, "a") })
	// The apps are told once the list has changed.
	eventually(t, "leto has told its apps", func() bool { return len(leto.toldRead()) > 0 })
	if told := leto.toldRead(); !slices.Equal(told, []string{"a"}) {
		t.Errorf("leto told its apps that %v are read", told)
	}

	c.cutOff(leto, mini)
	leto.send("leto", notify.Input{ID: "c"})
	mark(leto, "b")
	mark(leto, "c")
	c.cut.Store(false)
	eventually(t, "all are read on both", func() bool { return read(leto, "a", "b", "c") && read(mini, "a", "b", "c") })
	inStep(t, leto, mini)
	if !read(leto, "a", "b", "c") || !read(mini, "a", "b", "c") {
		t.Error("one is unread again")
	}
	// b and c were read on leto itself, so its apps need no telling.
	if told := leto.toldRead(); !slices.Equal(told, []string{"a"}) {
		t.Errorf("in the end leto has told its apps that %v are read", told)
	}
	// What was told is forgotten. A record from before, still on its way when
	// the two were in step, has it told once more.
	for _, k := range []*testCore{leto, mini} {
		eventually(t, k.self.Machine+" tells of none that are read", func() bool { ids, _ := k.store.ReadAndPushed(); return len(ids) == 0 })
	}
}

// A device mutes a sender by the name its own core has for it.
func TestSyncMuted(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.pair("phone", "tablet")
	mute := notify.Settings{Muted: []notify.Mute{{Source: notify.Source{Kind: notify.FromMachine, Name: "build-mac"}, All: true}}}
	if err := leto.push.SetSettings("phone", mute); err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	mini.send("mini", notify.Input{ID: "a"})
	if got := mini.pushed(); !slices.Equal(got, []string{"tablet a"}) {
		t.Errorf("mini pushed %v, want it to the tablet alone", got)
	}
}

func TestSyncAfterAnOutage(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone", "lost")
	removed, err := leto.tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	if name, ok := mini.tokens.Check(removed); !ok || name != "ci" {
		t.Fatalf("leto's token on mini = %q, %v", name, ok)
	}

	c.cutOff(leto, mini)
	for i := range 20 {
		leto.send("leto", notify.Input{ID: fmt.Sprint("leto-", i), App: "backup"})
		began := time.Now()
		mini.send("mini", notify.Input{ID: fmt.Sprint("mini-", i), App: "backup"})
		if took := time.Since(began); took > 3*time.Second {
			t.Errorf("a send took %v with the other core down", took)
		}
	}
	leto.revoke("lost")
	if err := leto.tokens.Remove("ci"); err != nil {
		t.Fatal(err)
	}
	c.cut.Store(false)
	inStep(t, leto, mini)
	if a, b := leto.ids(), mini.ids(); len(a) != 40 || !slices.Equal(a, b) {
		t.Errorf("leto lists %v\nmini lists %v", a, b)
	}
	if _, ok := mini.tokens.Check(removed); ok {
		t.Error("the token that was removed still passes on mini")
	}
	mini.send("mini", notify.Input{ID: "after"})
	for _, p := range mini.pushed() {
		if p == "lost after" {
			t.Error("the revoked device was pushed to")
		}
	}
	if !slices.Contains(mini.pushed(), "phone after") {
		t.Error("the other device was not pushed to")
	}
}

// A subscription that mini finds to have ended is dropped by leto, whose it is,
// but not one the device has made since.
func TestSyncSubscriptionEnded(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone", "tablet")
	inStep(t, leto, mini)
	mini.mu.Lock()
	mini.shared.ended = map[string]bool{pushBase + "phone": true, pushBase + "tablet": true}
	mini.mu.Unlock()
	c.cutOff(leto, mini)
	mini.send("mini", notify.Input{ID: "a"})
	leto.subscribe("tablet", pushBase+"tablet-new")
	c.cut.Store(false)
	inStep(t, leto, mini)
	phone, err := leto.push.Device("phone")
	tablet, err2 := leto.push.Device("tablet")
	if err != nil || err2 != nil || phone.Sub != nil || tablet.Sub == nil || tablet.Sub.Endpoint != pushBase+"tablet-new" {
		t.Errorf("leto has the phone's %v and the tablet's %v", phone.Sub != nil, tablet.Sub != nil)
	}
	if r := mini.send("mini", notify.Input{ID: "b"}); r.Delivered != 1 || !slices.Contains(mini.pushed(), "tablet-new b") {
		t.Errorf("mini's next = %+v, pushed %v", r, mini.pushed())
	}
	if _, _, gone, err := mini.push.Own(nil); err != nil || len(gone) != 0 {
		t.Errorf("mini still tells of %d subscriptions, %v", len(gone), err)
	}
}

// The longest history a core can have fits into one State.
func TestSyncAFullHistory(t *testing.T) {
	every(t, time.Hour)
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	now := c.now()
	var full []notify.Notification
	for i := range notify.MaxRecords {
		full = append(full, notify.Notification{
			ID: fmt.Sprint("n", i), Title: "Full", Body: strings.Repeat("<é\n𝄞", 1000), Priority: notify.Normal,
			Source: notify.Source{Kind: notify.FromMachine, Name: "leto"}, Core: "core-leto", Created: now.Add(-time.Duration(i) * time.Second),
		})
	}
	// Saved as one, which 500 calls of Add would not be.
	data, err := json.Marshal(map[string]any{"notifications": full})
	if err != nil {
		t.Fatal(err)
	}
	leto.close()
	if err := os.WriteFile(filepath.Join(leto.dir, "notifications.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	leto.open(c, "leto")
	leto.start()
	mini.start()
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	got := mini.store.List()
	if len(got) != notify.MaxRecords || got[0].ID != "n0" || got[499].Body != full[499].Body {
		t.Errorf("mini has %d records", len(got))
	}
}

func TestEncodeStateDropsTheOldest(t *testing.T) {
	st := State{PushKey: "k"}
	for i := range 50 {
		st.Records = append(st.Records, notify.Shared{Notification: notify.Notification{ID: fmt.Sprint("n", i), Body: strings.Repeat("x", 1000)}})
	}
	whole, err := encodeState(st, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 20_000
	body, err := encodeState(st, limit)
	if err != nil || len(body) > limit || len(body) < limit-1200 {
		t.Fatalf("%d bytes, %v, want nearly %d", len(body), err, limit)
	}
	var out State
	if err := json.Unmarshal(body, &out); err != nil || len(out.Records) == 0 || out.Records[0].ID != "n0" || out.Records[len(out.Records)-1].ID != fmt.Sprint("n", len(out.Records)-1) {
		t.Errorf("%d records are left, %v, want the newest", len(out.Records), err)
	}
	if again, _ := encodeState(st, 1<<20); !bytes.Equal(again, whole) || len(st.Records) != 50 {
		t.Error("the state given was changed")
	}
	if _, err := encodeState(State{PushKey: strings.Repeat("k", limit)}, limit); err == nil {
		t.Error("a state that can't fit was made")
	}
}

// What a core has beyond the limits that the other one refuses a State for is
// left out as it is sent, the same each time.
func TestStateWithinTheLimits(t *testing.T) {
	made := time.Now().UTC()
	record := func(change func(*notify.Notification)) notify.Shared {
		n := notify.Notification{ID: "a", Title: "a", Core: "core-leto", Created: made, Priority: notify.Normal, Source: notify.Source{Kind: notify.FromMachine, Name: "leto"}}
		change(&n)
		return notify.Shared{Notification: n}
	}
	sub := browserSub(t)
	device := notify.PushDevice{Sub: &sub}
	mute := notify.Mute{Source: notify.Source{Kind: notify.FromMachine, Name: "hera"}, All: true}
	over := func() State {
		st := State{
			PushKey: "k", Devices: map[string]notify.PushDevice{
				"": device, strings.Repeat("d", maxListed+1): device, "no-subscription": {},
				"many-mutes": {Sub: &sub, Settings: notify.Settings{Muted: slices.Repeat([]notify.Mute{mute}, 101)}},
			},
			Machines: []Machine{{Name: "\x07", Keys: []string{"ssh-ed25519 L"}}, {Name: "\x07"}, {Name: strings.Repeat("é", maxListed-1) + " mini"}},
			Tokens:   []notify.TokenHash{{Name: "no hash"}},
			Records: []notify.Shared{
				record(func(*notify.Notification) {}), record(func(n *notify.Notification) { n.ID = "no such ID" }),
				record(func(n *notify.Notification) { n.Title = " " }), record(func(n *notify.Notification) { n.Created = time.Time{} }),
			},
		}
		hera := Machine{Name: "hera", Keys: []string{strings.Repeat("k", maxListed+1)}}
		for i := range maxHostKeys + 1 {
			hera.Keys = append(hera.Keys, fmt.Sprintf("ssh-ed25519 %02d", i))
		}
		st.Machines = append(st.Machines, hera)
		for i := range maxMachines {
			st.Machines = append(st.Machines, Machine{Name: fmt.Sprintf("m%04d", i)})
		}
		for i := range maxDevices + 1 {
			st.Devices[fmt.Sprintf("phone%04d", i)] = device
		}
		for i := range maxTokens + 1 {
			st.Tokens = append(st.Tokens, notify.TokenHash{Name: fmt.Sprintf("t%04d", i), Hash: hashToken("t")})
		}
		return st
	}
	given := over()
	body, err := encodeState(withinLimits(given), maxAnswer)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(given, over()) {
		t.Error("what was given is changed, which may be what the core goes by itself")
	}
	if again, err := encodeState(withinLimits(over()), maxAnswer); err != nil || digestOf(again) != digestOf(body) {
		t.Errorf("another time it has another digest, %v", err)
	}
	st, err := decodeState(Peer{Core: "core-leto"}, body)
	if err != nil {
		t.Fatalf("it is refused: %v", err)
	}
	if len(st.Machines) != maxMachines || len(st.Devices) != maxDevices || len(st.Tokens) != maxTokens || len(st.Records) != 1 {
		t.Errorf("it has %d machines, %d devices, %d tokens and %d records", len(st.Machines), len(st.Devices), len(st.Tokens), len(st.Records))
	}
	// This machine stays the first. A name is cut as a record's source is.
	n, err := notify.CleanCopy(record(func(n *notify.Notification) { n.Source.Name = given.Machines[2].Name }).Notification)
	if err != nil {
		t.Fatal(err)
	}
	if m := st.Machines; m[0].Name != unnamed || len(m[0].Keys) != 1 || m[1].Name != n.Source.Name ||
		m[2].Name != "hera" || len(m[2].Keys) != maxHostKeys || m[2].Keys[0] != "ssh-ed25519 00" || m[3].Name != "m0000" {
		t.Errorf("the first machines are %+v", m[:4])
	}
	for i, id := range []string{"phone0000", "phone0999"} {
		if _, ok := st.Devices[id]; !ok || st.Tokens[i*999].Name != fmt.Sprintf("t%04d", i*999) {
			t.Errorf("%s is left out, or a token before one that isn't", id)
		}
	}
}

// A core that holds all that the other has lacks nothing of it, so what it once
// asked for in vain is asked for at once when the other core has that again.
func TestHoldingAllForgetsWhatFailed(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.s.mu.Lock()
	leto.s.failedOn = offer{run: mini.s.runName, digest: "had for a while"}
	leto.s.mu.Unlock()
	leto.s.wake(func(w *work) { w.ask = true })
	eventually(t, "leto lacks nothing", func() bool {
		leto.s.mu.Lock()
		defer leto.s.mu.Unlock()
		return leto.s.failedOn == offer{}
	})
}

// Two cores stay in step though one has more than the other takes.
func TestSyncPastTheLimits(t *testing.T) {
	_, leto, mini := linkedCores(t, 5*time.Millisecond)
	hera := Machine{Name: "hera"}
	for i := range maxHostKeys + 1 {
		hera.Keys = append(hera.Keys, fmt.Sprintf("ssh-ed25519 %02d", i))
	}
	leto.mu.Lock()
	leto.shared.machines = append(leto.shared.machines[:2:2], hera)
	leto.mu.Unlock()
	leto.s.ConfigChanged()
	eventually(t, "mini has hera's keys", func() bool {
		m := mini.peer().Machines
		return len(m) == 3 && len(m[2].Keys) == maxHostKeys
	})
	inStep(t, leto, mini)
}

// restart ends k's services and opens them again over the same files.
func (k *testCore) restart(c *testCores) {
	k.close()
	k.open(c, k.self.Machine)
	k.start()
}

// A restart changes nothing, and with nothing changed no State is taken.
func TestSyncRestart(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	if _, err := leto.tokens.Add("ci"); err != nil {
		t.Fatal(err)
	}
	leto.send("build-mac", notify.Input{ID: "a"})
	mini.send("mini", notify.Input{ID: "b"})
	inStep(t, leto, mini)
	asked := func() {
		t.Helper()
		hellos := [2]int{leto.count("POST /hello"), mini.count("POST /hello")}
		eventually(t, "each has asked the other again", func() bool {
			return leto.count("POST /hello") > hellos[0]+2 && mini.count("POST /hello") > hellos[1]+2
		})
	}
	states := func() int { return leto.count("GET /state") + mini.count("GET /state") }
	// A record that is on its way yet has the State taken once more. Once both
	// have asked twice over and taken none, there is no such record.
	before := -1
	eventually(t, "nothing is on its way", func() bool {
		before = states()
		asked()
		asked()
		return states() == before
	})
	lists := [][]string{leto.list(), mini.list()}
	for _, k := range []*testCore{leto, mini} {
		k.restart(c)
		asked()
	}
	if got := states(); got != before {
		t.Errorf("a State was taken %d times with nothing changed", got-before)
	}
	if got := [][]string{leto.list(), mini.list()}; !slices.Equal(got[0], lists[0]) || !slices.Equal(got[1], lists[1]) {
		t.Errorf("the lists are %v, want %v", got, lists)
	}
	if r := mini.send("mini", notify.Input{ID: "c"}); r.Delivered != 1 {
		t.Errorf("mini's next = %+v, want it pushed to leto's phone", r)
	}
}

// Names translate after a restart with the other core down.
func TestSyncNamesAreKept(t *testing.T) {
	c, leto, mini := linkedCores(t, time.Hour)
	c.cut.Store(true)
	leto.restart(c)
	p := leto.peer()
	got := leto.s.names(t.Context(), p).ToOwn(notify.Source{Kind: notify.FromMachine, Name: "mini"})
	if got.Name != "build-mac" || len(p.Machines) != 2 {
		t.Errorf("mini is %q with %v", got.Name, p.Machines)
	}
	if info, err := os.ReadFile(mini.linkPath); err != nil || !bytes.Contains(info, []byte("build-mac")) {
		t.Errorf("mini's link.json lacks leto's machines: %v", err)
	}
}

// A server renamed in the config gets its new name in what was copied before.
func TestSyncMachinesChange(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	mini.send("mini", notify.Input{ID: "a"})
	eventually(t, "leto lists it", func() bool { return len(leto.ids()) == 1 })
	calls := func(name string) {
		t.Helper()
		eventually(t, "the sender is "+name, func() bool {
			list := leto.store.List()
			return len(list) == 1 && list[0].Source.Name == name
		})
	}
	calls("build-mac")
	leto.mu.Lock()
	leto.shared.machines = []Machine{{Name: "leto", Keys: []string{"ssh-ed25519 L"}}, {Name: "studio", Keys: []string{"ssh-ed25519 M"}}}
	leto.mu.Unlock()
	leto.s.ConfigChanged()
	calls("studio")
	eventually(t, "mini has the new list", func() bool { return len(mini.peer().Machines) == 2 && mini.peer().Machines[1].Name == "studio" })
}

// call gives k's route a body with the token the other core calls with.
func (k *testCore) call(from *testCore, method, route, body string) (int, string) {
	k.t.Helper()
	r, err := http.NewRequest(method, k.url+Prefix+route, strings.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+from.peer().Token)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: insecureTLS(), DisableKeepAlives: true}}
	resp, err := client.Do(r)
	if err != nil {
		k.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

// A State that isn't valid is refused whole, and what is held stays. One with
// fields this release doesn't know is taken, and so is the rest of one that
// claims what is this core's own.
func TestSyncStates(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	token, err := leto.tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	leto.send("leto", notify.Input{ID: "a"})
	mini.send("mini", notify.Input{ID: "own"})
	inStep(t, leto, mini)
	c.cutOff(leto, mini) // only this test speaks for leto
	body, _, err := leto.s.state(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	give := func(change func(map[string]any)) error {
		t.Helper()
		var st map[string]any
		if err := json.Unmarshal(body, &st); err != nil {
			t.Fatal(err)
		}
		change(st)
		data, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		mini.s.mu.Lock()
		came := mini.s.came
		mini.s.mu.Unlock()
		done, err := mini.s.apply(t.Context(), mini.peer(), data, offer{digest: digestOf(data)}, came)
		if !done {
			t.Error("the State was not dealt with")
		}
		return err
	}
	record := func(st map[string]any) map[string]any { return st["records"].([]any)[0].(map[string]any) }
	device := func(st map[string]any) map[string]any {
		return st["devices"].(map[string]any)["phone"].(map[string]any)
	}
	before := mini.list()
	held := mini.peer().Digest
	for what, spoil := range map[string]func(map[string]any){
		"no key":       func(st map[string]any) { delete(st, "push_key") },
		"another form": func(st map[string]any) { st["records"] = "none" },
		"no title":     func(st map[string]any) { record(st)["title"] = "" },
		"any address": func(st map[string]any) {
			device(st)["sub"].(map[string]any)["endpoint"] = "http://mini.example.dev/secret"
		},
		"no subscription": func(st map[string]any) { delete(device(st), "sub") },
		"no hash":         func(st map[string]any) { st["tokens"] = []any{map[string]any{"name": "x"}} },
		"no machine":      func(st map[string]any) { st["machines"] = []any{map[string]any{"name": ""}} },
		"too many machines": func(st map[string]any) {
			st["machines"] = slices.Repeat([]any{map[string]any{"name": "hera"}}, maxMachines+1)
		},
		"a long machine name": func(st map[string]any) {
			st["machines"] = []any{map[string]any{"name": strings.Repeat("m", maxListed+1)}}
		},
		"too many host keys": func(st map[string]any) {
			st["machines"] = []any{map[string]any{"name": "hera", "keys": slices.Repeat([]any{"ssh-ed25519 H"}, maxHostKeys+1)}}
		},
		"a long host key": func(st map[string]any) {
			st["machines"] = []any{map[string]any{"name": "hera", "keys": []any{strings.Repeat("k", maxListed+1)}}}
		},
		"too many devices": func(st map[string]any) {
			for i := range maxDevices {
				st["devices"].(map[string]any)[fmt.Sprint(i)] = device(st)
			}
		},
		"a long device ID": func(st map[string]any) {
			st["devices"].(map[string]any)[strings.Repeat("d", maxListed+1)] = device(st)
		},
		"too many mutes": func(st map[string]any) {
			device(st)["settings"] = map[string]any{"muted": slices.Repeat([]any{map[string]any{"source": map[string]any{"kind": "machine", "name": "hera"}, "all": true}}, 101)}
		},
		"too many tokens": func(st map[string]any) {
			st["tokens"] = slices.Repeat([]any{map[string]any{"name": "x", "hash": strings.Repeat("ab", 32)}}, maxTokens+1)
		},
	} {
		err := give(func(st map[string]any) {
			st["records"] = append(st["records"].([]any), map[string]any{"id": "new", "title": "New", "priority": "normal", "core": "core-leto",
				"created": time.Now(), "source": map[string]any{"kind": "machine", "name": "leto"}})
			spoil(st)
		})
		wantCode(t, err, report.LinkRefused)
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: the error quotes the State: %v", what, err)
		}
		if _, ok := mini.tokens.Check(token); !ok || !slices.Equal(mini.list(), before) || mini.peer().Digest != held {
			t.Errorf("%s: what is held changed", what)
		}
	}

	if err := give(func(st map[string]any) {
		st["later"] = map[string]any{"x": 1}
		record(st)["later"] = true
		device(st)["later"] = []int{1}
		own := map[string]any{"id": "own", "title": "Changed", "priority": "high", "core": "core-mini", "created": time.Now(), "source": map[string]any{"kind": "machine", "name": "leto"}}
		st["records"] = append(st["records"].([]any), own)
	}); err != nil {
		t.Errorf("fields that aren't known: %v", err)
	}
	if got := mini.list(); !slices.Equal(got, before) {
		t.Errorf("mini lists %v, want %v", got, before)
	}
	if n, _ := mini.store.Get("own"); n.Title != "Title of own" {
		t.Errorf("leto changed mini's own record: %+v", n)
	}
}

// What a later release has and this one doesn't know is left out alone, or taken
// as what is nearest. The rest is held, by the digest of the State as it was sent,
// so that it isn't asked for again and again.
func TestSyncStateOfALaterRelease(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone", "watch")
	known, err := leto.tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leto.tokens.Add("later"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "urgent", "satellite"} {
		leto.send("leto", notify.Input{ID: id})
	}
	inStep(t, leto, mini)
	c.cutOff(leto, mini) // only this test speaks for leto
	body, _, err := leto.s.state(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var st map[string]any
	if err := json.Unmarshal(body, &st); err != nil {
		t.Fatal(err)
	}
	for _, r := range st["records"].([]any) {
		switch r := r.(map[string]any); r["id"] {
		case "urgent":
			r["priority"] = "urgent"
		case "satellite":
			r["source"].(map[string]any)["kind"] = "satellite"
		}
	}
	devices := st["devices"].(map[string]any)
	devices["watch"].(map[string]any)["sub"].(map[string]any)["endpoint"] = "https://push.example.dev/s3cret"
	devices["phone"].(map[string]any)["settings"] = map[string]any{"muted": []any{
		map[string]any{"source": map[string]any{"kind": "satellite", "name": "x"}, "all": true},
		map[string]any{"source": map[string]any{"kind": "machine", "name": "hera"}, "all": true},
	}}
	for _, h := range st["tokens"].([]any) {
		if h := h.(map[string]any); h["name"] == "later" {
			h["hash"] = "argon2:s3cret"
		}
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	mini.s.mu.Lock()
	came := mini.s.came
	mini.s.mu.Unlock()
	if done, err := mini.s.apply(t.Context(), mini.peer(), data, offer{digest: digestOf(data)}, came); !done || err != nil {
		t.Fatalf("apply = %v, %v", done, err)
	}
	if got := slices.Sorted(slices.Values(mini.ids())); !slices.Equal(got, []string{"a", "urgent"}) {
		t.Errorf("mini lists %q", got)
	}
	if n, _ := mini.store.Get("urgent"); n.Priority != notify.Normal {
		t.Errorf("the urgent one is %+v, want it normal", n)
	}
	held, err := mini.push.Subscribed(nil)
	if err != nil || len(held) != 1 || held[0].DeviceID != "phone" || len(held[0].Settings.Muted) != 1 || held[0].Settings.Muted[0].Source.Name != "hera" {
		t.Errorf("mini pushes to %+v, %v, want the phone, with one mute", held, err)
	}
	if _, ok := mini.tokens.Check(known); !ok {
		t.Error("the token that is known doesn't pass")
	}
	p := mini.peer()
	named := mini.s.namedBy(t.Context(), p)
	mini.s.mu.Lock()
	holds := mini.s.holds(p, named, digestOf(data))
	mini.s.mu.Unlock()
	if !holds {
		t.Error("mini would ask for the same State again")
	}
	if strings.Contains(mini.logs(), "s3cret") {
		t.Error("the log holds a secret")
	}
}

// With a push key each, neither core pushes to the other's devices, until they
// have one again.
func TestSyncPushKeysDiffer(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	inStep(t, leto, mini)
	if leto.s.KeysDiffer(leto.peer()) || mini.s.KeysDiffer(mini.peer()) {
		t.Fatal("the keys differ at first")
	}
	public, private := leto.keys()
	if err := leto.push.RenewKeys(); err != nil {
		t.Fatal(err)
	}
	leto.subscribe("phone", pushBase+"phone-2")
	inStep(t, leto, mini)
	if !leto.s.KeysDiffer(leto.peer()) || !mini.s.KeysDiffer(mini.peer()) {
		t.Error("nobody noticed that the keys differ")
	}
	if r := mini.send("mini", notify.Input{ID: "a"}); r.Reason != notify.ReasonNoDevices {
		t.Errorf("mini's = %+v, want it pushed to nobody", r)
	}
	if err := leto.push.AdoptKeys(public, private); err != nil {
		t.Fatal(err)
	}
	leto.subscribe("phone", pushBase+"phone-3")
	inStep(t, leto, mini)
	if leto.s.KeysDiffer(leto.peer()) || mini.s.KeysDiffer(mini.peer()) {
		t.Error("the keys still differ")
	}
	if r := mini.send("mini", notify.Input{ID: "b"}); r.Delivered != 1 {
		t.Errorf("mini's next = %+v, want it pushed", r)
	}
}

// Unlinking drops on both sides what came from the other, and nothing else.
func TestUnlinkDropsWhatIsShared(t *testing.T) {
	for _, by := range []string{"leto", "mini"} {
		t.Run("by "+by, func(t *testing.T) {
			_, leto, mini := linkedCores(t, 20*time.Millisecond)
			leto.pair("phone")
			tokens := map[*testCore]string{}
			for _, k := range []*testCore{leto, mini} {
				token, err := k.tokens.Add(k.self.Machine)
				if err != nil {
					t.Fatal(err)
				}
				tokens[k] = token
				k.send(k.self.Machine, notify.Input{ID: k.self.Machine})
			}
			inStep(t, leto, mini)
			runs, other := leto, mini
			if by == "mini" {
				runs, other = mini, leto
			}
			if told, err := runs.s.Unlink(); err != nil || !told {
				t.Fatalf("Unlink = %v, %v", told, err)
			}
			for k, of := range map[*testCore]*testCore{runs: other, other: runs} {
				name := k.self.Machine
				k.wantUnlinked(name)
				if got := k.ids(); !slices.Equal(got, []string{name}) {
					t.Errorf("%s lists %v, want its own", name, got)
				}
				_, own := k.tokens.Check(tokens[k])
				if _, others := k.tokens.Check(tokens[of]); !own || others {
					t.Errorf("on %s its own token passes: %v, and the other's: %v", name, own, others)
				}
				for _, file := range []string{k.pushPath, filepath.Join(k.dir, "notify-tokens.json"), filepath.Join(k.dir, "notifications.json")} {
					if data, err := os.ReadFile(file); err != nil || bytes.Contains(data, []byte(`"peer"`)) || bytes.Contains(data, []byte(`"copies"`)) {
						t.Errorf("%s still has the other core's part: %v", filepath.Base(file), err)
					}
				}
			}
			if r := mini.send("mini", notify.Input{ID: "after"}); r.Reason != notify.ReasonNoDevices {
				t.Errorf("mini's = %+v, want it pushed to nobody", r)
			}
			// The loops have ended, and calls nobody makes don't come.
			for _, k := range []*testCore{leto, mini} {
				k.s.workMu.Lock()
				running, ended := k.s.stopLoop != nil, k.s.loopEnded
				k.s.workMu.Unlock()
				if running {
					t.Errorf("%s still asks the other", k.self.Machine)
				}
				select {
				case <-ended:
				case <-time.After(10 * time.Second):
					t.Errorf("the loop of %s goes on", k.self.Machine)
				}
			}
			if err := mini.join(leto.code()); err != nil {
				t.Fatalf("linking again: %v", err)
			}
			inStep(t, leto, mini)
			if got := leto.ids(); len(got) != 3 {
				t.Errorf("leto lists %v once linked again", got)
			}
		})
	}
}

// What can't be dropped keeps the link, so that unlinking can be tried again.
func TestUnlinkCannotDropTheTokens(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	path := filepath.Join(mini.dir, "notify-tokens.json")
	if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := mini.s.Unlink()
	wantCode(t, err, report.LinkFile)
	mini.peer()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if told, err := mini.s.Unlink(); err != nil || !told {
		t.Errorf("once it can: %v, %v", told, err)
	}
	leto.wantUnlinked("leto")
}

// A core with no link runs nothing and makes no file.
func TestNoLinkNoLoop(t *testing.T) {
	every(t, time.Millisecond)
	c := newCores(t)
	leto := c.add("leto", "acme")
	leto.start()
	leto.s.ConfigChanged()
	leto.send("leto", notify.Input{ID: "a"})
	leto.s.workMu.Lock()
	if leto.s.loopEnded != nil || leto.s.waiting.changed || len(leto.s.unsent) != 0 {
		t.Error("a loop was started, or something waits for one")
	}
	leto.s.workMu.Unlock()
	if leto.shared.listed != 0 {
		t.Error("the machines were listed")
	}
	if files, err := filepath.Glob(filepath.Join(leto.dir, "*")); err != nil || len(files) != 1 {
		t.Errorf("the files are %v, %v, want the history alone", files, err)
	}
}

// Two cores that can use nothing of each other's rest between rounds.
func TestSyncRefusedStatesMakeNoStorm(t *testing.T) {
	every(t, time.Hour)
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	spoil := func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/state" {
			return false
		}
		io.WriteString(w, "{}")
		return true
	}
	leto.setBefore(spoil)
	mini.setBefore(spoil)
	leto.start()
	mini.start()
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "both have been refused", func() bool {
		return strings.Contains(leto.logs(), "what mini has to share") && strings.Contains(mini.logs(), "what leto has to share")
	})
	// The digest that is said is never that of what is served, so each would
	// have a reason to ask again whenever it is asked.
	last, since := 0, time.Now()
	eventually(t, "the two have stopped asking", func() bool {
		if n := leto.count("POST /hello") + mini.count("POST /hello"); n != last {
			last, since = n, time.Now()
		}
		return time.Since(since) > 200*time.Millisecond
	})
	// Nor do they ask when they hear the same digest again. Each loop takes
	// things in turn: a hello would come before its second record.
	for k, from := range map[*testCore]*testCore{leto: mini, mini: leto} {
		_, digest, err := from.s.state(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if status, got := k.call(from, http.MethodPost, "/hello", fmt.Sprintf(`{"digest": %q}`, digest)); status != http.StatusOK {
			t.Fatalf("/hello = %d %s", status, got)
		}
	}
	for k, to := range map[*testCore]*testCore{leto: mini, mini: leto} {
		for _, id := range []string{"first", "second"} {
			id = k.self.Machine + "-" + id
			k.send(k.self.Machine, notify.Input{ID: id})
			eventually(t, id+" has come", func() bool { return slices.Contains(to.ids(), id) })
		}
	}
	// The two of the calls above are this test's.
	if n := leto.count("POST /hello") + mini.count("POST /hello"); n != last+2 {
		t.Errorf("the two asked %d times more", n-last-2)
	}
}

// Only the other core's own records come in by /record.
func TestRecordRoute(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	body := func(core string) string {
		data, _ := json.Marshal(recordBody{Record: notify.Shared{Notification: notify.Notification{
			ID: "r", Title: strings.Repeat("𝄞", 200), Body: strings.Repeat("\u2028", 4000), Link: "/" + strings.Repeat("é", 2047),
			Priority: notify.Normal, Core: core, Created: time.Now(), Source: notify.Source{Kind: notify.FromMachine, Name: "mini"},
		}}})
		return string(data[:len(data)-1]) + `, "later": 1}`
	}
	if status, got := leto.call(mini, http.MethodPost, "/record", body("core-leto")); status != http.StatusBadRequest {
		t.Errorf("a record of leto's own = %d %s", status, got)
	}
	if status, got := leto.call(mini, http.MethodPost, "/record", body("core-mini")); status != http.StatusNoContent {
		t.Errorf("one of mini's with the longest fields = %d %s", status, got)
	}
	if got := leto.list(); len(got) != 1 || !strings.HasPrefix(got[0], "r from build-mac") {
		t.Errorf("leto lists %v", got)
	}
}

// A record with a priority that only a later release knows comes in by /record as a
// normal one, so that this core can still see to it if the other one goes.
func TestRecordRouteOfALaterRelease(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	body := func(id, priority, kind string) string {
		return fmt.Sprintf(`{"record":{"id":%q,"title":"T","priority":%q,"core":"core-mini","created":%q,"reason":"pending","source":{"kind":%q,"name":"mini"}}}`,
			id, priority, time.Now().UTC().Format(time.RFC3339Nano), kind)
	}
	if status, got := leto.call(mini, http.MethodPost, "/record", body("a", "urgent", "machine")); status != http.StatusNoContent {
		t.Errorf("an urgent one = %d %s", status, got)
	}
	if n, ok := leto.store.Get("a"); !ok || n.Priority != notify.Normal {
		t.Errorf("leto holds %+v, %v, want it normal", n, ok)
	}
	// It can't say whom a sender of another kind is.
	if status, got := leto.call(mini, http.MethodPost, "/record", body("b", "normal", "satellite")); status != http.StatusBadRequest {
		t.Errorf("one of another sender = %d %s", status, got)
	}
}

// Nothing secret is in a log, and the private push key is not in a State.
func TestSyncKeepsSecrets(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	token, err := leto.tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	_, private := leto.keys()
	status, body := leto.call(mini, http.MethodGet, "/state", "")
	if status != http.StatusOK || strings.Contains(body, private) || strings.Contains(body, token) || strings.Contains(body, leto.peer().Token) || strings.Contains(body, leto.peer().Accepts) {
		t.Errorf("GET /state = %d, or it holds a secret", status)
	}
	// What can't be read on leto is for its own log.
	if err := os.WriteFile(filepath.Join(leto.dir, "notify-tokens.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "leto logs its token file", func() bool { return strings.Contains(leto.logs(), "notify-tokens.json") })
	eventually(t, "mini hears that leto can't", func() bool { return strings.Contains(mini.logs(), "senders' tokens") })
	if _, ok := mini.tokens.Check(token); !ok {
		t.Error("mini took what leto can't read for nothing")
	}
	for _, k := range []*testCore{leto, mini} {
		for _, s := range []string{private, token, leto.peer().Token, mini.peer().Token, pushBase} {
			if strings.Contains(k.logs(), s) {
				t.Errorf("%s's log holds a secret", k.self.Machine)
			}
		}
	}
	if strings.Contains(mini.logs(), leto.dir) {
		t.Errorf("mini was told of leto's files: %s", mini.logs())
	}
}

// A record that comes while the State is on its way may not be in it, so that
// State isn't used.
func TestSyncRecordDuringAState(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	first := true
	leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/state" || !first {
			return false
		}
		first = false
		body, _, err := leto.s.state(context.Background())
		if err != nil {
			t.Error(err)
		}
		leto.send("leto", notify.Input{ID: "meanwhile"})
		eventually(t, "mini has the record", func() bool { return len(mini.ids()) == 1 })
		w.Write(body)
		return true
	})
	if _, err := leto.tokens.Add("ci"); err != nil { // so that there is a State to take
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	if first {
		t.Fatal("no State was taken")
	}
	mini.mu.Lock()
	defer mini.mu.Unlock()
	n := 0
	for _, p := range mini.shared.published {
		if p.Reason != notify.ReasonPending {
			n++
		}
	}
	if got := mini.ids(); !slices.Equal(got, []string{"meanwhile"}) || n > 1 {
		t.Errorf("mini lists %v, and told its apps %d times", got, n)
	}
}

// Close ends the loop, with a call under way.
func TestCloseEndsTheLoop(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	asked := make(chan struct{})
	leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
		close(asked)
		<-r.Context().Done()
		return true
	})
	mini.s.changed()
	if _, err := mini.tokens.Add("ci"); err != nil {
		t.Fatal(err)
	}
	<-asked
	closed := make(chan struct{})
	go func() {
		mini.s.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(4 * time.Second): // sooner than the call would end by itself
		t.Fatal("Close waits for the call")
	}
	mini.s.mu.Lock()
	mini.s.run(0)
	mini.s.mu.Unlock()
	mini.s.workMu.Lock()
	defer mini.s.workMu.Unlock()
	select {
	case <-mini.s.loopEnded:
	default:
		t.Error("a closed core began to sync")
	}
}

// dropPeer rewrites a file of k's without what an earlier release doesn't
// know, as that one does.
func dropPeer(t *testing.T, path string, keep ...string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	old := map[string]json.RawMessage{}
	for _, name := range keep {
		if v, ok := all[name]; ok {
			old[name] = v
		}
	}
	if data, err = json.Marshal(old); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// What leto shares is held by mini in three files besides link.json. Any that
// loses it gets it again, though leto has not changed.
func TestSyncFetchesWhatWasLost(t *testing.T) {
	for what, lose := range map[string]func(t *testing.T, mini *testCore){
		"history set aside": func(t *testing.T, mini *testCore) {
			if err := os.WriteFile(mini.historyPath(), []byte("{broken"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"history of an earlier release": func(t *testing.T, mini *testCore) { dropPeer(t, mini.historyPath(), "notifications") },
		"push.json of an earlier release": func(t *testing.T, mini *testCore) {
			dropPeer(t, mini.pushPath, "public", "private", "devices")
		},
		"tokens deleted": func(t *testing.T, mini *testCore) {
			if err := os.Remove(mini.tokensPath()); err != nil {
				t.Fatal(err)
			}
		},
		"tokens of an earlier release": func(t *testing.T, mini *testCore) { dropPeer(t, mini.tokensPath(), "tokens") },
	} {
		t.Run(what, func(t *testing.T) {
			c, leto, mini := linkedCores(t, 20*time.Millisecond)
			leto.pair("phone")
			token, err := leto.tokens.Add("ci")
			if err != nil {
				t.Fatal(err)
			}
			leto.send("leto", notify.Input{ID: "a"})
			inStep(t, leto, mini)
			mini.close()
			lose(t, mini)
			mini.open(c, "mini")
			mini.start()
			eventually(t, "mini has all of it again", func() bool {
				_, ok := mini.tokens.Check(token)
				return ok && slices.Equal(mini.ids(), []string{"a"}) && mini.notes.CanPush()
			})
		})
	}
}

// The tokens' file may be deleted while the core runs, as its own message says.
func TestSyncTokensDeletedMeanwhile(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	token, err := leto.tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	// Windows refuses while mini reads the file, as each round does.
	eventually(t, "the file is deleted", func() bool { return os.Remove(mini.tokensPath()) == nil })
	eventually(t, "leto's token passes again", func() bool { _, ok := mini.tokens.Check(token); return ok })
}

// A State that could be applied only in part is no reason to take the one that
// was held before for complete.
func TestSyncAfterAPartialApply(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.send("leto", notify.Input{ID: "a"})
	if _, err := leto.tokens.Add("ci"); err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	c.cutOff(leto, mini)
	tokens, err := os.ReadFile(mini.tokensPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mini.tokensPath(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another State, without the record, which leto then takes back.
	body, err := encodeState(State{PushKey: mini.peer().PushKey}, maxAnswer)
	if err != nil {
		t.Fatal(err)
	}
	mini.s.mu.Lock()
	came := mini.s.came
	mini.s.mu.Unlock()
	if _, err := mini.s.apply(t.Context(), mini.peer(), body, offer{digest: digestOf(body)}, came); err == nil {
		t.Fatal("the State was applied whole")
	}
	if len(mini.ids()) != 0 {
		t.Fatal("nothing of the State was applied")
	}
	mini.close()
	if err := os.WriteFile(mini.tokensPath(), tokens, 0o600); err != nil {
		t.Fatal(err)
	}
	mini.open(c, "mini")
	mini.start()
	c.cut.Store(false)
	eventually(t, "mini lists leto's record again", func() bool { return slices.Equal(mini.ids(), []string{"a"}) })
}

// An unlink that failed partway has dropped some of it, and the link stays.
func TestSyncAfterAFailedUnlink(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.send("leto", notify.Input{ID: "a"})
	if _, err := leto.tokens.Add("ci"); err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	c.cutOff(leto, mini)
	tokens, err := os.ReadFile(mini.tokensPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mini.tokensPath(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mini.s.Unlink(); err == nil {
		t.Fatal("mini unlinked")
	}
	mini.close()
	if err := os.WriteFile(mini.tokensPath(), tokens, 0o600); err != nil {
		t.Fatal(err)
	}
	mini.open(c, "mini")
	mini.start()
	c.cut.Store(false)
	eventually(t, "mini lists leto's record again", func() bool { return slices.Equal(mini.ids(), []string{"a"}) })
}

// One script runs on leto and on mini, and gives its alerts the same ID. Each
// is an alert of its own on both cores, by one ID on both, and is read by it.
func TestSyncOneIDTwoAlerts(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	inStep(t, leto, mini)
	c.cutOff(leto, mini)
	leto.send("leto", notify.Input{ID: "cron"})
	mini.send("mini", notify.Input{ID: "cron"})
	c.cut.Store(false)
	inStep(t, leto, mini)
	both := leto.ids()
	if len(both) != 2 || both[0] == both[1] || both[1] != "cron" || !slices.Equal(mini.ids(), both) {
		t.Fatalf("leto lists %v and mini %v, want both alerts, the earlier as it was sent", both, mini.ids())
	}
	if s := leto.store.List(); s[0].Source.Name != "build-mac" || s[1].Source.Name != "leto" {
		t.Errorf("leto lists %v", leto.list())
	}
	unread := func(k *testCore) string {
		var out []string
		for _, n := range k.store.List() {
			if !n.Read {
				out = append(out, n.ID)
			}
		}
		return strings.Join(out, " ")
	}
	// Each is read on the core that it isn't of.
	for i, by := range []*testCore{leto, mini} {
		if changed, err := by.store.MarkRead([]string{both[i]}); err != nil || !slices.Equal(changed, []string{both[i]}) {
			t.Fatalf("MarkRead = %v, %v", changed, err)
		}
		want := strings.Join(both[i+1:], " ")
		eventually(t, fmt.Sprintf("only %q is unread on both", want), func() bool { return unread(leto) == want && unread(mini) == want })
	}
	inStep(t, leto, mini)
	if unread(leto)+unread(mini) != "" || leto.store.Unread()+mini.store.Unread() != 0 {
		t.Error("one is unread again")
	}
}

// Both are of one sender, so they are one alert, sent twice.
func TestSyncOneIDOneAlert(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	inStep(t, leto, mini)
	c.cutOff(leto, mini)
	leto.send("build-mac", notify.Input{ID: "cron"})
	mini.send("mini", notify.Input{ID: "cron"})
	c.cut.Store(false)
	inStep(t, leto, mini)
	if a, b := leto.ids(), mini.ids(); !slices.Equal(a, []string{"cron"}) || !slices.Equal(b, a) {
		t.Errorf("leto lists %v and mini %v, want one alert", a, b)
	}
}

// A recovery on a core whose clock is behind still replaces the failure.
func TestSyncWithAClockBehind(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	mini.skew.Store(int64(-5 * time.Minute))
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.send("build-mac", notify.Input{ID: "down", Key: "disk"})
	inStep(t, leto, mini)
	mini.send("mini", notify.Input{ID: "recovered", Key: "disk", Priority: notify.Low})
	inStep(t, leto, mini)
	if a, b := leto.ids(), mini.ids(); !slices.Equal(a, []string{"recovered"}) || !slices.Equal(b, a) {
		t.Errorf("leto lists %v and mini %v, want the recovery alone", a, b)
	}
}

// Without link.json nothing of the other core may stay.
func TestStartDropsWhatIsLeft(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	token, err := leto.tokens.Add("ci")
	if err != nil {
		t.Fatal(err)
	}
	leto.send("leto", notify.Input{ID: "a"})
	inStep(t, leto, mini)
	mini.close()
	if err := os.Remove(mini.linkPath); err != nil {
		t.Fatal(err)
	}
	mini.open(c, "mini")
	mini.start()
	if _, ok := mini.tokens.Check(token); ok || len(mini.ids()) != 0 || mini.notes.CanPush() {
		t.Errorf("mini lists %v, leto's token passes: %v, and it can push: %v", mini.ids(), ok, mini.notes.CanPush())
	}
	// The next start finds nothing to write.
	mini.close()
	times := func() (out []time.Time) {
		for _, path := range []string{mini.historyPath(), mini.pushPath, mini.tokensPath()} {
			old := time.Now().Add(-time.Hour).Truncate(time.Second)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if out = append(out, info.ModTime()); out[len(out)-1].After(old) {
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
		}
		return out
	}
	times()
	mini.open(c, "mini")
	mini.start()
	for _, at := range times() {
		if time.Since(at) < 30*time.Minute {
			t.Error("a file was written again")
		}
	}
}

// A record that the other core doesn't take keeps it from nothing else.
func TestSyncRecordRefused(t *testing.T) {
	_, leto, mini := linkedCores(t, time.Hour)
	leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/record" {
			return false
		}
		http.Error(w, "no", http.StatusInternalServerError)
		return true
	})
	mini.send("mini", notify.Input{ID: "a"})
	eventually(t, "leto has it from the State", func() bool { return slices.Equal(leto.ids(), []string{"a"}) })
}

// Listing the machines asks ssh about each server, so it is rare, also while
// one of them gives an error. A key that is trusted later is found by it.
func TestSyncListsMachinesRarely(t *testing.T) {
	c, leto, mini := linkedCores(t, 10*time.Millisecond)
	listed := func() int {
		leto.mu.Lock()
		defer leto.mu.Unlock()
		return leto.shared.listed
	}
	rounds := func() {
		t.Helper()
		n := mini.count("POST /hello")
		eventually(t, "leto has asked a few times", func() bool { return mini.count("POST /hello") > n+5 })
	}
	leto.mu.Lock()
	leto.shared.missing = errors.New("ssh -G hera failed")
	leto.mu.Unlock()
	leto.s.ConfigChanged()
	rounds()
	before := listed()
	rounds()
	if n := listed(); n != before {
		t.Errorf("the machines were listed %d times more", n-before)
	}
	leto.mu.Lock()
	leto.shared.missing = nil
	leto.shared.machines[2].Keys = []string{"ssh-ed25519 H"}
	leto.mu.Unlock()
	c.ahead.Store(int64(11 * time.Minute))
	eventually(t, "mini has the new key", func() bool {
		m := mini.peer().Machines
		return len(m) == 3 && len(m[2].Keys) == 1
	})
	rounds()
	if n := listed(); n != before+1 {
		t.Errorf("the machines were listed %d times more, want once", n-before)
	}
}

// A server whose keys can't be had keeps those it had, and no other waits for it.
// Once the config has changed its name may be another machine's.
func TestSyncKeepsTheKeysOfOneThatFails(t *testing.T) {
	c, leto, mini := linkedCores(t, 10*time.Millisecond)
	list := func(err error, machines ...Machine) {
		leto.mu.Lock()
		defer leto.mu.Unlock()
		leto.shared.machines, leto.shared.missing = machines, err
	}
	wantKeys := func(when string, want ...[]string) {
		t.Helper()
		var got [][]string
		if !testutil.Eventually(10*time.Second, func() bool {
			got = nil
			for _, m := range mini.peer().Machines {
				got = append(got, m.Keys)
			}
			return slices.EqualFunc(got, want, slices.Equal)
		}) {
			t.Fatalf("%s: leto's machines have the keys %q, want %q", when, got, want)
		}
	}
	failed := errors.New("ssh -G hera failed")
	self := Machine{Name: "leto", Keys: []string{"ssh-ed25519 L"}}
	list(nil, self, Machine{Name: "build-mac", Keys: []string{"ssh-ed25519 M"}}, Machine{Name: "hera", Keys: []string{"ssh-ed25519 H"}})
	leto.s.ConfigChanged()
	wantKeys("at first", []string{"ssh-ed25519 L"}, []string{"ssh-ed25519 M"}, []string{"ssh-ed25519 H"})

	list(failed, self, Machine{Name: "build-mac", Keys: []string{"ssh-rsa M2"}}, Machine{Name: "hera", KeysUnknown: true})
	c.ahead.Add(int64(11 * time.Minute))
	wantKeys("with hera's unknown", []string{"ssh-ed25519 L"}, []string{"ssh-rsa M2"}, []string{"ssh-ed25519 H"})
	list(failed, self, Machine{Name: "build-mac"}, Machine{Name: "hera", KeysUnknown: true})
	c.ahead.Add(int64(11 * time.Minute))
	wantKeys("with build-mac's gone too", []string{"ssh-ed25519 L"}, nil, []string{"ssh-ed25519 H"})
	leto.s.ConfigChanged()
	wantKeys("with another config", []string{"ssh-ed25519 L"}, nil, nil)
}

// A server with this machine's name has no claim to this machine's keys, but
// keeps its own.
func TestSyncKeysOfAServerWithThisMachinesName(t *testing.T) {
	c := newCores(t)
	leto := c.add("leto", "ca")
	list := func(machines ...Machine) []Machine {
		leto.s.listing.Lock()
		defer leto.s.listing.Unlock()
		leto.mu.Lock()
		leto.shared.machines = machines
		leto.mu.Unlock()
		return leto.s.listMachines(t.Context())
	}
	leto.start()
	self, unknown := Machine{Name: "leto", Keys: []string{"ssh-ed25519 L"}}, Machine{Name: "leto", KeysUnknown: true}
	list(self, unknown)
	if got := list(self, unknown); len(got) != 2 || got[1].Keys != nil {
		t.Errorf("leto lists %+v, want the server without keys", got)
	}
	list(self, Machine{Name: "leto", Keys: []string{"ssh-ed25519 S"}})
	if got := list(self, unknown); len(got) != 2 || !slices.Equal(got[1].Keys, []string{"ssh-ed25519 S"}) {
		t.Errorf("leto lists %+v, want the server with the keys it had", got)
	}
}

// A record that was held up, and is older than the State that came since,
// takes nothing back.
func TestSyncLateRecord(t *testing.T) {
	_, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.pair("phone")
	inStep(t, leto, mini)
	leto.send("leto", notify.Input{ID: "a"})
	inStep(t, leto, mini)
	if _, err := leto.store.MarkRead(nil); err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	want := []string{"a from leto read true delivered 1"}
	late := leto.store.Shared("core-leto")[0]
	late.Read, late.Delivered, late.Reason = false, 0, notify.ReasonPending
	body, err := json.Marshal(recordBody{Record: late})
	if err != nil {
		t.Fatal(err)
	}
	if status, got := mini.call(leto, http.MethodPost, "/record", string(body)); status != http.StatusNoContent {
		t.Fatalf("/record = %d %s", status, got)
	}
	if got := mini.list(); !slices.Equal(got, want) {
		t.Errorf("mini lists %v, want %v", got, want)
	}
	inStep(t, leto, mini)
	eventually(t, "mini tells of none that are read or pushed", func() bool {
		read, pushed := mini.store.ReadAndPushed()
		return len(read)+len(pushed) == 0
	})
	if got := mini.list(); !slices.Equal(got, want) {
		t.Errorf("in the end mini lists %v, want %v", got, want)
	}
}

// A State or a record that was on its way when the link ended changes nothing.
func TestSyncAfterTheLinkEnded(t *testing.T) {
	c, leto, mini := linkedCores(t, 20*time.Millisecond)
	leto.send("leto", notify.Input{ID: "a"})
	inStep(t, leto, mini)
	p := mini.peer()
	body, _, err := leto.s.state(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(recordBody{Record: leto.store.Shared("core-leto")[0]})
	if err != nil {
		t.Fatal(err)
	}
	c.cutOff(leto, mini)
	if _, err := mini.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	mini.s.mu.Lock()
	came := mini.s.came
	mini.s.mu.Unlock()
	if _, err := mini.s.apply(t.Context(), p, body, offer{digest: digestOf(body)}, came); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	mini.s.serveRecord(w, httptest.NewRequest(http.MethodPost, Prefix+"/record", bytes.NewReader(record)), p)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("/record = %d, want 401", w.Code)
	}
	mini.wantUnlinked("mini")
	if got := mini.ids(); len(got) != 0 {
		t.Errorf("mini lists %v", got)
	}
}
