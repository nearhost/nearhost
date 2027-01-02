package link

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// Two linked cores share one history, one set of devices and the senders'
// tokens. Each tells the other all it has of its own, its State, and holds the
// other's as that one last gave it. A core learns from a digest whether the
// other's State has changed, and then takes it again whole, so catching up
// after an outage is the same as any other change. A new record is sent at once
// besides, as the list and the pushes depend on it, and nothing that the rest
// takes its time for holds it up: this core may be about to die.

// syncEvery is how often a core asks the other whether anything has changed.
// A change here is told without waiting for it. Tests shorten it.
var syncEvery = 30 * time.Second

const (
	// stateTimeout bounds taking the other core's State, which may be some
	// MiB, over a slow network.
	stateTimeout = 30 * time.Second
	// maxSingly is how many changed records are sent one by one. More are left
	// to the State.
	maxSingly = 20
	// stateTries is how many times in a row the State is taken anew because a
	// record came meanwhile.
	stateTries = 3
	// machinesEvery is how often the machines are listed though the config
	// hasn't changed: one's keys may have been missing, or be trusted by now.
	machinesEvery = 10 * time.Minute
)

// The most that a State may list, far beyond what any core has. maxListed is
// for the characters of a machine's name or key, or of a device's ID.
const (
	maxMachines = 1000
	maxHostKeys = 32
	maxDevices  = 1000
	maxTokens   = 1000
	maxListed   = 255
)

// State is what one core tells the other: all that is its own, and what it
// knows of the other's. Names are the sender's.
type State struct {
	// PushKey is the public key its devices subscribed with. The two cores
	// have one pair, or neither could push to the other's devices.
	PushKey string `json:"push_key"`
	// Machines are the sender's own machine, then its servers as its config
	// lists them: names go by that order (see Names).
	Machines []Machine                    `json:"machines,omitempty"`
	Records  []notify.Shared              `json:"records,omitempty"` // its own only, newest first
	Devices  map[string]notify.PushDevice `json:"devices,omitempty"` // its own only, by device ID
	Tokens   []notify.TokenHash           `json:"tokens,omitempty"`  // its own only
	Read     []string                     `json:"read,omitempty"`    // the receiver's records that are read here
	Pushed   map[string]int               `json:"pushed,omitempty"`  // the receiver's records pushed here, and to how many devices
	// Reached is the devices that are known here to have each of the receiver's
	// records, but for those that the receiver names itself.
	Reached map[string][]string `json:"reached,omitempty"`
	Gone    []notify.GoneSub    `json:"gone,omitempty"` // the receiver's subscriptions that ended here
}

// digestOf is the digest of a State, from the bytes it is sent as. So a core
// needs to understand no more of one than it uses.
func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// encodeState is st as it is sent, in at most limit bytes: the oldest records
// are left out for that, if they must be. What is the same comes out the same,
// as every list has an order of its own.
func encodeState(st State, limit int) ([]byte, error) {
	encode := func(v any) ([]byte, error) {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false) // it would take six bytes for a <
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
	}
	for {
		body, err := encode(st)
		if err != nil || len(body) <= limit {
			return body, err
		}
		if len(st.Records) == 0 {
			return nil, report.Errorf(report.LinkTooMuch, "Nearhost has more to share with the other core than the %d MiB that an answer holds, even without notifications.", limit>>20)
		}
		for over := len(body) - limit; over > 0 && len(st.Records) > 0; {
			last := len(st.Records) - 1
			data, err := encode(st.Records[last])
			if err != nil {
				return nil, err
			}
			over -= len(data) + 1 // and its comma
			st.Records = st.Records[:last]
		}
	}
}

// withinLimits is st without what decodeState would refuse it for, so that a core
// that has too much of something still shares the rest. What is left out is the
// same each time, or the digest would change. st stays as it was, as this core
// goes by it too.
func withinLimits(st State) State {
	var machines []Machine
	for i, m := range st.Machines {
		if m.Name = listedName(m.Name); m.Name == "" && i == 0 {
			m.Name = unnamed // the first is always this machine
		}
		if m.Name == "" || len(machines) == maxMachines {
			continue
		}
		m.Keys = slices.DeleteFunc(slices.Clone(m.Keys), tooLong)
		m.Keys = m.Keys[:min(len(m.Keys), maxHostKeys)]
		machines = append(machines, m)
	}
	devices := make(map[string]notify.PushDevice, len(st.Devices))
	for _, id := range slices.Sorted(maps.Keys(st.Devices)) {
		if d := st.Devices[id]; id != "" && !tooLong(id) && len(devices) < maxDevices && notify.CheckPeerDevice(d) == nil {
			devices[id] = d
		}
	}
	tokens := slices.DeleteFunc(slices.Clone(st.Tokens), func(h notify.TokenHash) bool { return !h.Usable() })
	records := slices.DeleteFunc(slices.Clone(st.Records), func(n notify.Shared) bool {
		_, err := notify.CleanShared(n)
		return err != nil
	})
	st.Machines, st.Devices, st.Records = machines, devices, records
	st.Tokens = tokens[:min(len(tokens), maxTokens)]
	return st
}

// tooLong reports whether s is over maxListed.
func tooLong(s string) bool { return utf8.RuneCountInString(s) > maxListed }

// listedName is the name of a machine as the other core takes it, cut as the
// source of a record is, so that the two are one name.
func listedName(name string) string {
	name = safetext.Line(name)
	if tooLong(name) {
		name = strings.TrimSpace(string([]rune(name)[:maxListed]))
	}
	return name
}

// decodeState reads a State of the core p. One that isn't valid is refused
// whole, with an error that quotes nothing of it. A field that isn't known is
// ignored, and so is a record that isn't p's own. A record, a device, a mute or a
// token with a value that isn't known is left out alone, as p may have a later
// release.
func decodeState(p Peer, body []byte) (st State, err error) {
	if json.Unmarshal(body, &st) != nil {
		return State{}, errors.New("it is not JSON of the form this release knows")
	}
	if st.PushKey == "" {
		return State{}, errors.New("it has no push key")
	}
	if len(st.Machines) > maxMachines || len(st.Devices) > maxDevices || len(st.Tokens) > maxTokens {
		return State{}, errors.New("it has too many machines, devices or tokens")
	}
	for i := range st.Machines {
		m := &st.Machines[i]
		if m.Name = safetext.Line(m.Name); m.Name == "" || tooLong(m.Name) {
			return State{}, errors.New("a machine has no name, or one that is too long")
		}
		if len(m.Keys) > maxHostKeys || slices.ContainsFunc(m.Keys, tooLong) {
			return State{}, errors.New("a machine has too many host keys, or one that is too long")
		}
	}
	st.Records = slices.DeleteFunc(st.Records, func(n notify.Shared) bool { return n.Core != p.Core })
	var records []notify.Shared
	for _, n := range st.Records {
		switch n, err := notify.CleanShared(n); {
		case err == nil:
			records = append(records, n)
		case !errors.Is(err, notify.ErrUnknown):
			return State{}, err
		}
	}
	st.Records = records
	for id, d := range st.Devices {
		if id == "" || tooLong(id) {
			return State{}, errors.New("a device has no ID, or one that is too long")
		}
		d, err := notify.CleanPeerDevice(d)
		if errors.Is(err, notify.ErrUnknown) {
			delete(st.Devices, id)
			continue
		}
		if err != nil {
			return State{}, err
		}
		// What is signed with another key never reaches it, whatever it says.
		d.Key = st.PushKey
		st.Devices[id] = d
	}
	if slices.ContainsFunc(st.Tokens, func(h notify.TokenHash) bool { return h.Name == "" || h.Hash == "" }) {
		return State{}, errors.New("a sender's token has no name or no hash")
	}
	// A hash may be of another kind.
	st.Tokens = slices.DeleteFunc(st.Tokens, func(h notify.TokenHash) bool { return !h.Usable() })
	return st, nil
}

// work is what waits for the loop.
type work struct {
	changed bool // something that the other core is told, besides records
	ask     bool // the other core has changed
}

// Start begins to keep this core and the other in step, for as long as they
// are linked, and now if they are. It is called once the core has begun.
// machines lists this machine, by the name that its notifications have, then
// the servers in the config. An error says that what it returned may lack keys
// that could be had later, of those with KeysUnknown. Without a link it isn't
// called, and nothing runs. What is still held of another core then goes, as when
// link.json was deleted by hand.
//
// What this core was pushing when it last stopped goes on once the other one has
// been asked what it pushed meanwhile. With a link that can't be read it goes on
// at once, and with none it has ended.
func (s *Service) Start(machines func(context.Context) ([]Machine, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.machines = machines
	s.lookAtLink()
	// A file that can't be used is no link. Once it is repaired, the other
	// core's next call starts the loop.
	_, linked, err := s.o.File.Peer()
	switch {
	case err != nil:
		s.o.Notes.TakeUp()
	case linked:
		s.run(0)
	default:
		// A file that can't be changed is for what uses it to report.
		_ = s.dropShared()
	}
}

// run starts the loop, and what sends the records beside it, unless it runs
// already or Start hasn't been called. The other core is first asked after
// delay. The caller holds s.mu.
func (s *Service) run(delay time.Duration) {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.machines == nil || s.stopLoop != nil || s.running.Err() != nil {
		return
	}
	ctx, end := context.WithCancel(s.running)
	s.startWatch()
	// One loop at a time: that of a link before this one may be ending.
	earlier, done := s.loopEnded, make(chan struct{})
	s.stopLoop, s.loopEnded = end, done
	s.under.Go(func() {
		defer close(done)
		if earlier != nil {
			<-earlier
		}
		var records sync.WaitGroup
		records.Go(func() { s.sendRecords(ctx) })
		s.loop(ctx, delay)
		records.Wait()
	})
}

// halt ends the loop, without waiting for it. The caller holds s.mu, so what
// the loop has under way changes nothing any more: see apply.
func (s *Service) halt() {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.stopLoop != nil {
		s.stopLoop()
		s.stopLoop, s.waiting, s.unsent = nil, work{}, nil
	}
}

// wake has the loop deal with what add notes. It never blocks, and does nothing
// while no loop runs: its first round covers all there is.
func (s *Service) wake(add func(*work)) {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.stopLoop == nil {
		return
	}
	add(&s.waiting)
	select {
	case s.woken <- struct{}{}:
	default: // it has yet to take what waits
	}
}

// changed notes that this core has changed, but for a record of its own.
func (s *Service) changed() { s.wake(func(w *work) { w.changed = true }) }

// recordsChanged notes that this core's own records with ids are new or have
// changed, or with none that something else has in the history.
func (s *Service) recordsChanged(ids []string) {
	if len(ids) == 0 {
		s.changed()
		return
	}
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.stopLoop == nil {
		return
	}
	for _, id := range ids {
		if len(s.unsent) <= maxSingly && !slices.Contains(s.unsent, id) {
			s.unsent = append(s.unsent, id)
		}
	}
	select {
	case s.toSend <- struct{}{}:
	default: // what sends them has yet to take what waits
	}
}

// sendRecords sends the other core this core's own records that are new or
// changed, as they are by then, one after another until ctx ends.
func (s *Service) sendRecords(ctx context.Context) {
	for {
		// What waits is looked at first: the loop before this one may have
		// taken the word of it.
		s.workMu.Lock()
		if ctx.Err() != nil { // what waits is for the next link's
			s.workMu.Unlock()
			return
		}
		ids := s.unsent
		s.unsent = nil
		s.workMu.Unlock()
		if len(ids) == 0 {
			select {
			case <-ctx.Done():
				return
			case <-s.toSend:
			}
			continue
		}
		if len(ids) > maxSingly {
			s.wake(func(w *work) { w.ask = true })
			continue
		}
		if err := s.send(ctx, ids); err != nil && ctx.Err() == nil {
			s.failed(err)
		}
	}
}

// send is sendRecords for the records with ids. One that the other core doesn't
// take keeps it from none of the rest, and is left to the State, as all are while
// that core can't be reached.
func (s *Service) send(ctx context.Context, ids []string) error {
	p, linked, err := s.o.File.Peer()
	if err != nil || !linked {
		return err
	}
	c, err := s.client(p)
	if err != nil {
		return err
	}
	for _, id := range ids {
		own := s.o.Store.Shared(s.o.Core)
		i := slices.IndexFunc(own, func(n notify.Shared) bool { return n.ID == id })
		if i < 0 {
			continue
		}
		err := c.Call(ctx, http.MethodPost, Prefix+"/record", recordBody{Record: own[i]}, nil)
		s.noteCall(ctx, p, err)
		if err != nil {
			if ctx.Err() != nil || report.From(err).Code == report.LinkUnreachable {
				return err
			}
			s.failed(err)
			s.changed()
		}
	}
	return nil
}

// ConfigChanged notes that the config has changed, and with it perhaps the
// machines this core knows.
func (s *Service) ConfigChanged() {
	s.stale.Store(true)
	s.changed()
}

// loop keeps the two cores in step until ctx ends. But for new records, it alone
// calls the other core for that, so there is one call at a time.
func (s *Service) loop(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	told := "" // the digest the other core was last told
	for {
		due := false
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			due = true
			timer.Reset(syncEvery)
		case <-s.woken:
		}
		s.workMu.Lock()
		w := s.waiting
		s.waiting = work{}
		s.workMu.Unlock()
		if ctx.Err() != nil {
			return
		}
		w.ask = w.ask || due
		s.mu.Lock()
		s.look() // a call may end a sleep before a check is due
		if p, linked, err := s.o.File.Peer(); due && err == nil && linked && s.running.Err() == nil {
			s.tellJoined(p)
		}
		s.mu.Unlock()
		s.tellOfLink() // someone may have changed the file
		var err error
		if told, err = s.round(ctx, w, told); err != nil && ctx.Err() == nil {
			s.failed(err)
		}
		if due && ctx.Err() == nil {
			// The other core has said what it pushed, or didn't answer.
			s.o.Notes.TakeUp()
			if s.checked() >= missedToAdopt {
				s.o.Notes.AdoptPending()
			}
			s.tellIfGone()
		}
	}
}

// failed logs why a round failed. The other core being down is no news here.
// A round that failed is made good by the next one.
func (s *Service) failed(err error) {
	m := report.From(err)
	if m.Code == report.LinkUnreachable {
		return
	}
	s.log(report.Warnf(m.Code, "Nearhost couldn't share notifications with the other core.").Because("%s", err).Wrap(err))
}

// round deals with w. told is the digest the other core was
// last told, and what it returns is the one it is told now. Why it is behind one
// that answers is logged by noteStep, and why it can't say what it shares by that
// or noteOwn, and neither is an error here.
func (s *Service) round(ctx context.Context, w work, told string) (string, error) {
	p, linked, err := s.o.File.Peer()
	if err != nil || !linked {
		return told, err
	}
	c, err := s.client(p)
	if err != nil {
		s.noteCall(ctx, p, err) // that is how every call to it would end
		return told, err
	}
	if !w.ask && !w.changed {
		return told, nil
	}
	s.refreshMachines(ctx)
	_, digest, err := s.state(ctx)
	if err != nil {
		// Whether the other core is there is to be known all the same.
		if w.ask && s.ping(ctx, c, p) {
			s.noteStep(p, ownLag(err), err)
		} else {
			s.noteOwn(p, err)
		}
		return told, nil
	}
	if !w.ask && digest == told {
		return told, nil
	}
	out, err := s.hello(ctx, c, p, digest)
	if err != nil {
		if isThere(err) && ctx.Err() == nil {
			s.noteStep(p, lagOf(err), err)
			return "", nil
		}
		return "", err
	}
	why, err := s.catchUp(ctx, c, p, out)
	if ctx.Err() == nil {
		s.noteStep(p, why, err)
	}
	return digest, nil
}

// still reports whether p is the core this one is linked with yet, by the same
// link. The caller holds s.mu.
func (s *Service) still(p Peer) bool {
	now, linked, err := s.o.File.Peer()
	return err == nil && linked && now.Core == p.Core && now.Token == p.Token
}

// catchUp takes the State of p if it isn't the one that is held, as p answered
// in says. why is why all of it isn't held then, or "" when it is.
func (s *Service) catchUp(ctx context.Context, c *Client, p Peer, says helloAnswer) (why Lag, err error) {
	if says.Machine != "" {
		p.Machine = machineName(says.Machine, p.URL)
	}
	named := s.namedBy(ctx, p)
	s.mu.Lock()
	held, refused := s.holds(p, named, says.Digest), says.Digest == s.refused
	if held && s.still(p) {
		s.failedOn = offer{} // whatever p offers next is news
	}
	s.mu.Unlock()
	switch {
	case held:
		return "", nil
	case refused: // and it would be again
		return Unusable, nil
	}
	long := *c
	long.timeout = stateTimeout
	for range stateTries {
		s.mu.Lock()
		came := s.came
		s.mu.Unlock()
		status, body, err := long.ask(ctx, http.MethodGet, Prefix+"/state", nil)
		if err == nil && !success(status) {
			err = long.problem(status, body)
		}
		if err != nil || !json.Valid(body) {
			s.mu.Lock()
			if s.still(p) {
				s.failedOn = says.offer() // as in apply
			}
			s.mu.Unlock()
		}
		if err != nil {
			return lagOf(err), err
		}
		if !json.Valid(body) {
			return CutOff, nil // no core gives that: it is a proxy's, or was cut
		}
		switch done, err := s.apply(ctx, p, body, says.offer(), came); {
		case err != nil && unusable(err):
			return Unusable, err
		case err != nil:
			return NotSaved, err
		case done:
			return "", nil
		}
	}
	return Busy, nil // records keep coming; the next round asks again
}

// holds reports whether all of the State of p with digest is held: it is the one
// last applied, the names it was given are the same, and no record has come since,
// which may have been older than that State. What is held of it is in three files,
// each with the State's digest. One that has another, or none, lost its part, or
// the State was applied or dropped only in part. The caller holds s.mu.
func (s *Service) holds(p Peer, named, digest string) bool {
	// With a file that can't be read this core's own State can't be had
	// either, which is said then.
	push, pushErr := s.o.Push.PeerDigest()
	tokens, tokensErr := s.o.Tokens.PeerDigest()
	return digest == p.Digest && named == p.Named && s.came == s.applied &&
		s.o.Store.PeerDigest() == digest && pushErr == nil && push == digest && tokensErr == nil && tokens == digest
}

// apply makes body, the State of p, all that is held of it. said is what p
// offered before, whose digest body need not have, as p may have changed since.
// came is s.came from before body was asked for: when a record has come since,
// body may lack it, and done is false, with nothing changed.
//
// An entry in it about what is this core's own counts only if it says that a
// record was read or pushed, or that a subscription ended.
func (s *Service) apply(ctx context.Context, p Peer, body []byte, said offer, came int) (done bool, err error) {
	digest := digestOf(body)
	st, err := decodeState(p, body)
	p.Machines, p.PushKey = st.Machines, st.PushKey
	names, named := s.names(ctx, p), s.namedBy(ctx, p)
	for i := range st.Records {
		st.Records[i].Source = names.ToOwn(st.Records[i].Source)
	}
	for _, d := range st.Devices {
		for i := range d.Settings.Muted {
			d.Settings.Muted[i].Source = names.ToOwn(d.Settings.Muted[i].Source)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running.Err() != nil || !s.still(p) {
		return true, nil
	}
	s.failedOn = said // until all of it is done
	if err != nil {
		if digest == said.digest {
			s.refused = digest
		}
		return true, report.Errorf(report.LinkRefused, "Nearhost could not use what %s has to share, so it keeps what it had.", p.Machine).Because("%s", err)
	}
	if s.came != came {
		return false, nil
	}
	errs := []error{
		s.o.Notes.ApplyPeer(p.Core, st.Records, digest),
		s.o.Notes.ApplyOwn(st.Read, st.Pushed, st.Reached),
		s.o.Push.SetPeer(st.Devices, digest),
		s.o.Tokens.SetPeer(st.Tokens, digest),
	}
	for _, g := range st.Gone {
		errs = append(errs, s.o.Push.Gone(g.Device, g.Endpoint))
	}
	if err := errors.Join(errs...); err != nil {
		return true, err
	}
	// The digest here is kept last: without it all is taken again. What else the
	// file holds may have changed since p was read.
	held, _, err := s.o.File.Peer()
	now := held
	now.Machine, now.Machines, now.PushKey, now.Digest, now.Named = p.Machine, p.Machines, p.PushKey, digest, named
	if err == nil && !reflect.DeepEqual(held, now) {
		err = s.o.File.Save(now)
	}
	if err != nil {
		return true, err
	}
	s.applied, s.refused = came, ""
	if digest == said.digest {
		s.failedOn = offer{}
	}
	return true, nil
}

// state is this core's State as it is sent now, and its digest. An error means
// that some of it can't be had, which isn't for the other core to take for
// nothing.
func (s *Service) state(ctx context.Context) (body []byte, digest string, err error) {
	paired, err := s.o.Paired()
	if err != nil {
		return nil, "", err
	}
	st := State{Machines: s.ownMachines(ctx), Records: s.o.Store.Shared(s.o.Core)}
	if st.PushKey, st.Devices, st.Gone, err = s.o.Push.Own(paired); err != nil {
		return nil, "", err
	}
	if st.Tokens, err = s.o.Tokens.Hashes(); err != nil {
		return nil, "", err
	}
	st.Read, st.Pushed = s.o.Store.ReadAndPushed()
	st.Reached = s.o.Store.Reached()
	if body, err = encodeState(withinLimits(st), maxAnswer); err != nil {
		return nil, "", err
	}
	return body, digestOf(body), nil
}

// ownMachines is this machine and the servers in the config, as last listed.
func (s *Service) ownMachines(ctx context.Context) []Machine {
	if list := s.own.Load(); list != nil {
		return *list
	}
	s.listing.Lock()
	defer s.listing.Unlock()
	if list := s.own.Load(); list != nil {
		return *list // they were listed while this waited
	}
	return s.listMachines(ctx)
}

// listWithin is how long a push waits for the machines to be listed.
const listWithin = 2 * time.Second

// firstList is the first listing of the machines, as pushes wait for it.
type firstList struct {
	done  chan struct{}
	until time.Time // when they wait no more
}

// machinesSoon is ownMachines for a push. It gives up when ctx ends, and once
// listWithin has passed since a push first waited, so that one which needs them
// twice waits no longer. The listing goes on, for later ones. ok is false while
// they aren't known.
func (s *Service) machinesSoon(ctx context.Context) (list []Machine, ok bool) {
	if list := s.own.Load(); list != nil {
		return *list, true
	}
	s.mu.Lock()
	first := s.first
	if first == nil && s.machines != nil && s.running.Err() == nil {
		first = &firstList{done: make(chan struct{}), until: time.Now().Add(listWithin)}
		s.first = first
		s.under.Go(func() {
			defer close(first.done)
			s.ownMachines(s.running)
		})
	}
	s.mu.Unlock()
	if first == nil {
		return nil, false
	}
	wait := time.NewTimer(time.Until(first.until))
	defer wait.Stop()
	select {
	case <-first.done:
	case <-wait.C:
	case <-ctx.Done():
	}
	if list := s.own.Load(); list != nil {
		return *list, true
	}
	return nil, false
}

// refreshMachines lists the machines anew if the config has changed or the list
// is old.
func (s *Service) refreshMachines(ctx context.Context) {
	s.listing.Lock()
	age := s.o.Now().Sub(s.listedAt)
	s.listing.Unlock()
	if s.stale.Load() || age < 0 || age >= machinesEvery {
		s.listing.Lock()
		defer s.listing.Unlock()
		s.listMachines(ctx)
	}
}

// listMachines lists the machines anew. It asks ssh about each server, which
// takes a while, so it is done for each change of the config, and otherwise
// only every machinesEvery, also while some of the keys can't be had. A server
// whose keys can't then keeps those it had: names would change for the while. The
// caller holds s.listing.
func (s *Service) listMachines(ctx context.Context) []Machine {
	s.mu.Lock()
	machines := s.machines
	s.mu.Unlock()
	if machines == nil {
		return nil
	}
	changed := s.stale.Swap(false) // before, so that a change meanwhile isn't missed
	list, _ := machines(ctx)
	if ctx.Err() != nil {
		s.stale.Store(true)
		return list // cut short
	}
	s.listedAt = s.o.Now()
	if old := s.own.Load(); old != nil && !changed {
		for i := range list {
			from := *old
			if i > 0 && len(from) > 0 {
				from = from[1:] // a server may have this machine's name, and not its keys
			}
			if had, ok := named(from, list[i].Name); ok && list[i].KeysUnknown {
				list[i].Keys = had.Keys
			}
		}
	}
	s.own.Store(&list)
	return list
}

// names translates between this core's names and those of p.
func (s *Service) names(ctx context.Context, p Peer) Names {
	return s.namesOf(s.ownMachines(ctx), p)
}

// namesSoon is names for a push or for a caller that waits, and false while this
// core's machines aren't known: see machinesSoon.
func (s *Service) namesSoon(ctx context.Context, p Peer) (names Names, ok bool) {
	own, ok := s.machinesSoon(ctx)
	if !ok {
		return Names{}, false
	}
	return s.namesOf(own, p), true
}

func (s *Service) namesOf(own []Machine, p Peer) Names {
	return NewNames(own, p.Machines, s.host(own), p.Machine)
}

// namedBy is a digest of what translating the names of p depends on here. Its
// own list is in its State.
func (s *Service) namedBy(ctx context.Context, p Peer) string {
	own := s.ownMachines(ctx)
	data, _ := json.Marshal([]any{own, s.host(own), p.Machine}) // it always marshals
	return digestOf(data)
}

// host is what the other core calls this one's machine.
func (s *Service) host(own []Machine) string {
	if self, err := s.o.Self(); err == nil && self.Machine != "" {
		return machineName(self.Machine, self.URL)
	}
	if len(own) > 0 {
		return own[0].Name
	}
	return ""
}

// OtherCore is the other core as showing a notification takes it, and false when
// there is none or the link can't be read.
func (s *Service) OtherCore() (notify.OtherCore, bool) {
	p, linked, err := s.o.File.Peer()
	if err != nil || !linked {
		return notify.OtherCore{}, false
	}
	return notify.OtherCore{
		Core: p.Core, Machine: p.Machine, URL: p.URL,
		Self: func() (machine, url string) {
			self, err := s.o.Self()
			if err != nil {
				return "", ""
			}
			return machineName(self.Machine, self.URL), self.URL
		},
		ToTheirs: func(src notify.Source) notify.Source {
			if names, ok := s.namesSoon(s.running, p); ok {
				return names.ToTheirs(src)
			}
			return src
		},
	}, true
}

// KeysDiffer reports whether p, the other core, has another push key than this
// one, as its last State said. Neither can then push to the other's devices.
func (s *Service) KeysDiffer(p Peer) bool {
	if p.PushKey == "" {
		return false
	}
	own, err := s.o.Push.PublicKey()
	return err == nil && own != p.PushKey
}

type helloBody struct {
	Digest string    `json:"digest"`        // of the caller's State; "" only asks whether the core is there
	Time   time.Time `json:"time,omitzero"` // by the caller's clock
}

type helloAnswer struct {
	Digest  string    `json:"digest"` // of the answering core's State; "" when it was given none
	Core    string    `json:"core"`
	Machine string    `json:"machine,omitempty"`
	Run     string    `json:"run,omitempty"` // as runHeader
	Time    time.Time `json:"time,omitzero"` // by the answering core's clock
}

// offer is what a core says that it has to share: the digest of its State, and
// the run that said so.
type offer struct{ run, digest string }

func (a helloAnswer) offer() offer { return offer{run: a.Run, digest: a.Digest} }

// again reports whether o is what earlier was. A core that has started again may
// give what it couldn't before.
func (o offer) again(earlier offer) bool {
	return o.digest == earlier.digest && !otherRun(o.run, earlier.run)
}

// otherRun reports whether a and b are two runs of a core. One that it doesn't
// name may be any, and is taken for the same.
func otherRun(a, b string) bool { return a != "" && b != "" && a != b }

type recordBody struct {
	Record notify.Shared `json:"record"`
}

// serveHello answers whether this core has changed, and has the loop ask the
// other one in turn when its digest is a new one. p is the other core.
func (s *Service) serveHello(w http.ResponseWriter, r *http.Request, p Peer) {
	var in helloBody
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the body is not the JSON this route takes"))
		return
	}
	s.heardTime(p, in.Time)
	out := helloAnswer{Core: s.o.Core, Run: s.runName, Time: s.o.Now().UTC()}
	if in.Digest != "" {
		var err error
		if _, out.Digest, err = s.state(s.running); err != nil {
			s.refuse(w, err)
			return
		}
		named := s.namedBy(s.running, p)
		s.mu.Lock()
		// What was asked for in vain is asked for again every syncEvery, and not
		// each time the other core says so: two that can't have it, or whose
		// answers are lost, would never rest.
		said := offer{run: runOf(r), digest: in.Digest}
		// Nor is it asked for if the link has ended meanwhile.
		ask := s.still(p) && !said.again(s.failedOn) && in.Digest != s.refused && !s.holds(p, named, in.Digest)
		if ask {
			s.failedOn = said // until all of it is had
		}
		s.mu.Unlock()
		if ask {
			s.wake(func(w *work) { w.ask = true })
		}
	}
	if self, err := s.o.Self(); err == nil {
		out.Machine = self.Machine
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// serveState answers with this core's State.
func (s *Service) serveState(w http.ResponseWriter) {
	body, _, err := s.state(s.running)
	if err != nil {
		s.refuse(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// serveRecord takes one record of the other core p, new or changed.
func (s *Service) serveRecord(w http.ResponseWriter, r *http.Request, p Peer) {
	var in recordBody
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Record.Core != p.Core {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the body is not a record of the core that calls"))
		return
	}
	n, err := notify.CleanShared(in.Record)
	if err != nil {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the record can't be used: %s", err))
		return
	}
	// Otherwise it has the name that p has until p's State is next taken.
	if names, ok := s.namesSoon(r.Context(), p); ok {
		n.Source = names.ToOwn(n.Source)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.stopping(); err != nil {
		s.refuse(w, err)
		return
	}
	if !s.still(p) {
		s.refuse(w, notLinked())
		return
	}
	s.came++
	if err := s.o.Notes.ApplyPeerRecord(p.Core, n); err != nil {
		// It is listed all the same, and saved with the next State.
		s.log(report.Warnf(report.From(err).Code, "Nearhost could not save a notification from %s.", p.Machine).Because("%s", err).Wrap(err))
	}
	w.WriteHeader(http.StatusNoContent)
}
