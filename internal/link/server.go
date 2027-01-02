package link

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/devices"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// Prefix is where a core's network host serves the routes in this file, which
// the other core calls. They are:
//
//	GET  /root    this core's root certificate, for anyone
//	POST /join    links the core that has a code from NewCode
//	POST /unlink  the other core has unlinked
//	POST /hello   tells the other core's digest, and answers this one's
//	GET  /state   this core's State, which the digest is of
//	POST /record  one record of the other core, new or changed
//	POST /push    pushes a notification that the other core can't push
//	POST /send    sends one for a machine whose own core doesn't answer
//	POST /leaving the other core stops, for good or to come back
//
// Every other one needs the link token. A field that a body has and this core
// doesn't know is ignored, as the other core may be of another release.
const Prefix = "/api/link/v1"

// maxSmall is the most that is read of a body that holds no State. A record
// with the longest fields there can be takes some 40 KiB.
const maxSmall = 64 << 10

// Self is this core, as the other one is told of it.
type Self struct {
	Machine string
	URL     string // where its network host is, as Peer.URL
	RootPEM string // "" when a system root signs its certificate
}

// Options are what a Service works with.
type Options struct {
	File *File
	Core string // this core's config.InstallID
	Push *notify.PushStore
	// Notes, Store and Tokens are what the two cores share besides Push, and
	// Paired gives the IDs of this core's paired devices. New has the stores
	// tell of their changes.
	Notes  *notify.Service
	Store  *notify.Store
	Tokens *notify.Tokens
	Paired func() ([]string, error)
	Now    func() time.Time
	// Self returns this core, or why it can't be linked now: it isn't
	// reachable on the network.
	Self func() (Self, error)
	// Log takes what is wrong on this core that the other one isn't told.
	Log func(*report.Message)
	// Joined, when set, is told of a core that joined this one with a code:
	// the name of its machine, which is "" when it has none but its address, and
	// the ID that the record in Store is to have. It is called once that core has
	// saved its half, as far as this one can know, and again with the same ID when
	// this core starts before Store has saved that record. It is called with a lock
	// held, so it must not use the service, nor take long.
	Joined func(machine, id string)
	// Changed, when set, is told that this core is linked with another core than
	// before, or with none any more, once that is saved and in force, and that the
	// other one says that it isn't linked with this one, or is after all. So it is
	// when an Unlink failed but has dropped the devices' subscriptions. It may
	// use the service, which holds no lock then.
	Changed func()
}

// Service is a core's link: it makes and ends it, answers the other core, and
// keeps what the two share in step.
// Its methods are safe for concurrent use.
type Service struct {
	o     Options
	tries *devices.Tries // wrong codes
	// running ends when Close is called, and under counts what Close waits
	// for: a join, and the loop.
	running context.Context
	stop    context.CancelFunc
	under   sync.WaitGroup

	// mu is held while the link, or what depends on it, is changed. No call
	// to another core is made with it held.
	mu      sync.Mutex
	joining bool // one core is joining another: this one, or one this one gave a code
	codes   map[string]*codeState
	seen    time.Time  // when the other core last called or answered
	lost    bool       // it didn't answer when it was last called, or refused this core, and hasn't been heard from since
	missed  int        // how many checks in a row it has missed: see checked
	usedFor *codeState // the code that the link was made with, if this core gave it
	untold  string     // the Peer.Tell of a join in this run while Joined has yet to be told, as nothing but an unlink may follow
	told    string     // the Peer.Tell that Joined was last told of in this run

	// What the user is told of the other core goes by this (see watch.go).
	runName  string    // this run of the core, as its calls say; never changes
	since    time.Time // when the other core was last heard from, or has been tried from
	looked   time.Time // when look was last called
	disowned bool      // it said that it isn't linked with this one, and nothing else since
	watch    Watch     // what is kept of how it went
	watchFor string    // the token of the link that watch is for
	unsaved  bool      // watch could not be saved

	how health // what How tells from

	// What Changed is told of goes by this: see lookAtLink.
	linkSeen   bool   // whether linkWas is known
	linkWas    string // the token of the link when it was last looked at, or "" for none
	linkChange bool   // it, the push key with it, or disowned has changed since Changed was last told

	// What the loop goes by (see sync.go).
	machines func(context.Context) ([]Machine, error) // from Start; nil before it
	first    *firstList                               // nil until a push waits for it
	came     int                                      // how many records the other core has sent singly
	applied  int                                      // what came was when its State last applied was asked for
	failedOn offer                                    // what it offered last, if this core has asked for it since and doesn't have it all
	refused  string                                   // the digest of that, if it never can be applied: it isn't valid

	listing  sync.Mutex                // held while machines is called; never taken with mu held
	listedAt time.Time                 // when it was called last; under listing
	own      atomic.Pointer[[]Machine] // what it returned last
	stale    atomic.Bool               // the config has changed since

	workMu    sync.Mutex // may be taken with mu or a store's lock held, and takes none
	waiting   work
	woken     chan struct{}      // of one: there is something in waiting
	unsent    []string           // this core's own records that are new or changed, by ID
	toSend    chan struct{}      // of one: there is something in unsent
	stopLoop  context.CancelFunc // nil while no loop runs
	loopEnded chan struct{}      // closed once the last loop started has ended

	logMu    sync.Mutex // may be taken with mu held
	logged   string     // what log logged last
	loggedAt time.Time
}

// CodeStatus is what became of a code NewCode gave.
type CodeStatus struct {
	Linked  bool   // a core joined with it
	Machine string // that core's
	Expired bool   // nobody did in time, or this core doesn't know the code
	// Failed is whether the core that joined with it then ended the link, as
	// one does that couldn't save its half.
	Failed bool
}

// codeState is a code NewCode gave.
type codeState struct {
	expires time.Time
	joining bool   // a core is joining with it just now
	linked  bool   // it was used
	machine string // by this one
	failed  bool   // which then ended the link
}

// New returns the service. Nothing is read until it is used.
func New(o Options) *Service {
	s := &Service{o: o, tries: devices.NewTries(o.Now), codes: map[string]*codeState{}, woken: make(chan struct{}, 1), toSend: make(chan struct{}, 1), runName: rand.Text()}
	s.running, s.stop = context.WithCancel(context.Background())
	o.Store.OnChange(s.recordsChanged)
	o.Push.OnChange(s.changed)
	o.Tokens.OnChange(s.changed)
	o.Notes.SetLinked(s)
	return s
}

// Close ends a join under way and the loop, and waits for them. Nothing is
// changed after.
func (s *Service) Close() {
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
	s.under.Wait()
}

// stopping is the error once Close has been called. The caller holds s.mu.
func (s *Service) stopping() error {
	if s.running.Err() == nil {
		return nil
	}
	return report.Errorf(report.CoreNotRunning, "Nearhost is stopping, so the link was left as it is.")
}

// Other returns the core this one is linked to and when it last called or
// answered, which is zero if it hasn't since this core started. linked is
// false when there is none.
func (s *Service) Other() (p Peer, seen time.Time, linked bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, linked, err = s.o.File.Peer()
	if err != nil || !linked {
		return Peer{}, time.Time{}, false, err
	}
	return p, s.seen, true, nil
}

// Through returns the machine whose app the notifications for the device come
// through, or "" when it may take pushes from this core: this core joined
// none, the other one says that it isn't linked with this one, or the device's
// user asked for them here anyway.
func (s *Service) Through(device string) (machine string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.through(device)
}

// through is Through for a caller that holds s.mu.
func (s *Service) through(device string) (machine string, err error) {
	p, linked, err := s.o.File.Peer()
	if err != nil || !linked || !p.Joined || s.disowned {
		return "", err
	}
	d, err := s.o.Push.Device(device)
	if err != nil || d.Anyway {
		return "", err
	}
	return p.Machine, nil
}

// Subscribe keeps sub as where the device takes this core's pushes. On a core
// that joined another it refuses until anyway is set, once: the app renews a
// lost subscription by itself, and a device that takes pushes from both cores
// would get each notification twice. While the other core says that there is no
// link, it is taken as with anyway: a restart forgets that, and must not turn the
// device away again.
func (s *Service) Subscribe(device string, sub notify.Subscription, anyway bool) error {
	// A join that ends meanwhile would have sub kept as one for its key.
	s.mu.Lock()
	defer s.mu.Unlock()
	through, err := s.through(device)
	switch {
	case err != nil:
		return err
	case s.disowned:
		if err := s.o.Push.SubscribeAnyway(device, sub); err != nil {
			return err
		}
		s.tellAgain()
		return nil
	case through == "":
		return s.o.Push.Subscribe(device, sub)
	case anyway:
		return s.o.Push.SubscribeAnyway(device, sub)
	}
	return report.Errorf(report.NotifyThroughLink, "Notifications come to this device through Nearhost on %s.", through).
		Because("The two are linked, so a device that takes them from both would get each one twice.")
}

// Unlink ends the link: the tokens and what is kept of the other core go, and
// this core gets a new push key, as the other one has the old one. Then it
// tells the other core, which keeps its key; told is false when that
// couldn't be reached and so still has its half. A link file that can't be
// understood is removed too, and nobody is told.
//
// The key is renewed first, so that when something fails there is still a
// link to end, and Unlink can be called again.
func (s *Service) Unlink() (told bool, err error) {
	s.keepJoined()
	p, err := s.end()
	s.tellOfLink() // first, as the other core may take long to answer
	if err != nil || p.Core == "" {
		return false, err
	}
	return s.tell(p), nil
}

// unusableLink is linkWas for a file that couldn't be used from the start. No token
// is that.
const unusableLink = "?"

// lookAtLink notes whether the link is another than when it was last looked at. A
// file that can't be used says nothing of it. It is to be called before the link
// is made or ended too, or the first change isn't known for one. The caller holds s.mu.
func (s *Service) lookAtLink() {
	p, _, err := s.o.File.Peer() // the token is "" without a link
	now := p.Token
	if err != nil {
		if s.linkSeen {
			return
		}
		now = unusableLink
	}
	s.linkChange = s.linkChange || s.linkSeen && now != s.linkWas
	s.linkSeen, s.linkWas = true, now
}

// tellOfLink tells Changed if the link has changed since it was last told. What
// was made and ended again under one hold of s.mu is no change. The caller holds
// no lock.
func (s *Service) tellOfLink() {
	s.mu.Lock()
	s.lookAtLink()
	changed := s.linkChange
	s.linkChange = false
	s.mu.Unlock()
	if changed && s.o.Changed != nil {
		s.o.Changed()
	}
}

// end is Unlink's part on this core. It returns the other one, which is empty
// when the file didn't say.
func (s *Service) end() (Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.stopping(); err != nil {
		return Peer{}, err
	}
	s.lookAtLink()
	p, linked, err := s.o.File.Peer()
	if err == nil && !linked {
		return Peer{}, report.Errorf(report.LinkNone, "This Nearhost is not linked with another.")
	}
	damaged := err != nil
	if err := s.o.Push.RenewKeys(); err != nil {
		return Peer{}, notRenewed(p, err)
	}
	if err := s.forget(); err != nil {
		s.linkChange = true // the subscriptions went with the old key
		m := report.Errorf(report.LinkFile, "Nearhost could not delete the link, so the two cores are still linked.").
			Because("%s", err)
		switch {
		case damaged:
			m.Because("This one has a new push key already, so its devices get no notifications from it until this succeeds.")
		case p.Joined:
			m.Because("This one has a new push key already, so its devices get none from this machine until the link has ended.")
		default:
			m.Because("This one has a new push key already, so its devices get notifications again once its app is next opened on them.")
		}
		return Peer{}, m.Step("Put that right, then try again:", "nearhost unlink").Wrap(err)
	}
	return p, nil
}

// notRenewed is the error when this core could not renew its push key, with err,
// and so has not ended the link with p, which is empty when the file didn't say.
func notRenewed(p Peer, err error) error {
	code, why := report.LinkFile, err.Error()
	var fix []report.Step
	if m, ok := report.As(err); ok { // what is wrong with the file, and what to do about it
		code, why, fix = m.Code, m.Title, m.Fix
	}
	m := report.Errorf(code, "Nearhost could not renew its push key, so the two cores are still linked.").
		Because("%s", why).
		Because("Until this succeeds, %s keeps its access to this Nearhost.", cmp.Or(p.Machine, "the other machine"))
	m.Fix = append(m.Fix, fix...)
	return m.Step("Put that right, then try again:", "nearhost unlink").Wrap(err)
}

// tell tells p that this core has unlinked, and reports whether p is known to
// hold no link to this one any more.
func (s *Service) tell(p Peer) bool {
	c, err := NewClient(p)
	if err != nil {
		return false
	}
	err = c.Call(s.running, http.MethodPost, Prefix+"/unlink", struct{}{}, nil)
	return err == nil || isDisowned(err) // it had no such link
}

// dropShared drops what the files hold of another core, and writes none that
// holds nothing of one. What an earlier run had left to push ends, as only a
// core that is linked goes on with that. The caller holds s.mu.
func (s *Service) dropShared() error {
	s.o.Notes.Settle()
	return errors.Join(s.o.Notes.ApplyPeer("", nil, ""), s.o.Push.SetPeer(nil, ""), s.o.Tokens.SetPeer(nil, ""))
}

// forget drops the link and everything kept of the other core, when either
// core unlinks: the copies of its records, its devices and its tokens. What
// else a core comes to hold of the other must go here. The link goes last, so
// that when something fails there is still one to end. The caller holds s.mu.
func (s *Service) forget() error {
	alert := s.watch.Alert
	if p, linked, err := s.o.File.Peer(); err == nil && linked {
		alert = s.watchOf(p).Alert
	}
	err := s.dropShared()
	if err == nil {
		err = s.o.File.Clear()
	}
	if err != nil {
		s.came++ // what went is to be taken again if the link stays
		return err
	}
	// It is known to have ended, whether or not the file can be read after.
	s.linkChange = s.linkChange || s.linkSeen && s.linkWas != ""
	s.linkSeen, s.linkWas = true, ""
	s.halt()
	s.endAlert(alert)
	s.seen, s.usedFor = time.Time{}, nil
	s.lost, s.missed = false, 0
	s.watch, s.watchFor, s.unsaved, s.disowned = Watch{}, "", false, false
	s.how = health{}
	s.failedOn, s.refused = offer{}, ""
	return nil
}

// begin marks a join as under way, unless this core is linked or another join
// is. The caller calls done when it has ended. The caller holds s.mu.
func (s *Service) begin() (done func(), err error) {
	if err := s.stopping(); err != nil {
		return nil, err
	}
	p, linked, err := s.o.File.Peer()
	if err != nil {
		return nil, err
	}
	if linked {
		return nil, s.exists(p)
	}
	if s.joining {
		return nil, report.Errorf(report.LinkExists, "%s is being linked with another core just now.", s.name()).
			Then("Try again in a moment.")
	}
	s.lookAtLink()
	s.joining = true
	s.under.Add(1)
	return func() {
		s.mu.Lock()
		s.joining = false
		s.mu.Unlock()
		s.under.Done()
	}, nil
}

// exists is the error when this core is linked already, with p.
func (s *Service) exists(p Peer) error {
	name := s.name()
	return report.Errorf(report.LinkExists, "%s is already linked with %s, and a core links with one other.", name, p.Machine).
		Step("End that link, on "+name+":", "nearhost unlink")
}

// name is what messages call this core, which either machine may show.
func (s *Service) name() string {
	if self, err := s.o.Self(); err == nil && self.Machine != "" {
		return self.Machine
	}
	return "this core"
}

// ServeHTTP answers the other core's calls, below Prefix.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxSmall)
	// A page on another site can't send JSON without asking first.
	isJSON := func() bool {
		t, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		return err == nil && t == "application/json"
	}
	route := r.Method + " " + strings.TrimPrefix(r.URL.EscapedPath(), Prefix)
	switch route {
	case "GET /root":
		s.serveRoot(w)
		return
	case "POST /join":
		if !isJSON() {
			s.refuse(w, report.Errorf(report.ProxyAPIWriteRefused, "The link was refused: it must be asked for as JSON."))
			return
		}
		s.serveJoin(w, r)
		return
	case "POST /unlink":
		s.serveUnlink(w, r)
		return
	}
	// What a machine sends says nothing of its core, which may be dead.
	p, err := s.called(r, route != "POST /send", route == "POST /leaving")
	if err != nil {
		s.refuse(w, err)
		return
	}
	switch route {
	case "POST /hello":
		s.serveHello(w, r, p)
		return
	case "GET /state":
		s.serveState(w)
		return
	case "POST /record":
		s.serveRecord(w, r, p)
		return
	case "POST /push":
		s.servePush(w, r, p)
		return
	case "POST /send":
		s.serveSend(w, r, p)
		return
	case "POST /leaving":
		s.serveLeaving(w, r, p)
		return
	}
	s.refuse(w, report.Errorf(report.ControlNoRoute, "no such route: %s", r.URL.Path))
}

// notLinked is the error for a caller without the link token. Its code is the
// link's alone, as the caller goes by it: see isDisowned.
func notLinked() error {
	return report.Errorf(report.LinkNotLinked, "Only the core linked with this one can ask for this.")
}

// called returns the other core if r has the token it calls with, and notes
// that it called if it was the core itself, which has come back with that if it
// had left, unless it says that it leaves. While the link can't be read, that is
// the error for any token, as the other core may have the right one: it is not to
// take this one for unlinked, nor for one that it can rely on.
func (s *Service) called(r *http.Request, itself, leaves bool) (Peer, error) {
	defer s.tellOfLink() // once s.mu is free
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok, err := s.accepts(r)
	switch {
	case err != nil:
		return Peer{}, err
	case !ok:
		return Peer{}, notLinked()
	}
	// Whoever calls has the token of a link that was saved there, also when it is
	// a machine that only sends.
	p = s.tellJoined(p)
	if itself {
		s.heard()
		s.how.calls(s.clock())
		if !leaves {
			if s.how.callBack(s.clock(), runOf(r)) {
				s.wake(func(w *work) { w.ask = true })
			}
			s.alive(p, runOf(r))
		}
	}
	s.run(0) // in case the link file couldn't be read when this core started
	return p, nil
}

// accepts returns the other core, and whether r has the token it calls with. A
// link file that can't be used accepts none, and is the error. The caller holds
// s.mu.
func (s *Service) accepts(r *http.Request) (Peer, bool, error) {
	token := bearer(r)
	if token == "" {
		return Peer{}, false, nil
	}
	p, linked, err := s.o.File.Peer()
	return p, err == nil && linked && subtle.ConstantTimeCompare([]byte(hashToken(token)), []byte(p.Accepts)) == 1, err
}

// bearer is the token in r's one Authorization header, or "".
func bearer(r *http.Request) string {
	auth := r.Header.Values("Authorization")
	if len(auth) != 1 {
		return ""
	}
	token, ok := strings.CutPrefix(auth[0], "Bearer ")
	if !ok {
		return ""
	}
	return token
}

// hashToken is a token as Peer.Accepts holds it.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// serveRoot answers with this core's root certificate, which is public. A
// core with none answers 204, so that the caller can tell it from a server
// that isn't Nearhost.
func (s *Service) serveRoot(w http.ResponseWriter) {
	self, err := s.o.Self()
	switch {
	case err != nil:
		s.refuse(w, err)
	case self.RootPEM == "":
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Write([]byte(self.RootPEM))
	}
}

// serveUnlink drops the link that the other core has ended. This core keeps
// its push key: the one that ended it has a new one.
//
// A token that isn't the link's gets 401, which tells the caller that there is
// no such link here. While this core can't know that, as a link is being made
// or its file can't be read, it says so instead, and nothing else.
//
// Nobody hears of a core that joined and then only unlinked, whoever had it do
// so: it looks like an honest one that couldn't save its half. It has had
// nothing but the push key, which is no use without the devices' addresses.
func (s *Service) serveUnlink(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	_, known, _ := s.accepts(r)
	s.mu.Unlock()
	if known {
		s.keepJoined()
	}
	defer s.tellOfLink() // once s.mu is free
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok, err := s.accepts(r)
	switch {
	case err != nil:
		s.refuse(w, err)
		return
	case !ok && s.joining && bearer(r) != "":
		s.refuse(w, report.Errorf(report.LinkExists, "The other core is being linked just now.").Then("Try again in a moment."))
		return
	case !ok:
		s.refuse(w, notLinked())
		return
	}
	if err := s.stopping(); err != nil {
		s.refuse(w, err)
		return
	}
	code := s.usedFor
	s.lookAtLink()
	if err := s.forget(); err != nil {
		s.refuse(w, report.Errorf(report.LinkFile, "Nearhost could not delete the link, which the other core has ended.").Because("%s", err).Wrap(err))
		return
	}
	if code != nil {
		code.failed = true
	}
	w.WriteHeader(http.StatusNoContent)
}

// joinRequest is what the joining core sends. Token is the one the first core
// is to call it with.
type joinRequest struct {
	Code    string `json:"code"`
	Core    string `json:"core"`
	Machine string `json:"machine"`
	URL     string `json:"url"`
	Root    string `json:"root,omitempty"`
	Token   string `json:"token"`
}

// joinAnswer is what the first core answers. Token is the one the joining core
// is to call it with.
type joinAnswer struct {
	Core    string `json:"core"`
	Machine string `json:"machine"`
	Token   string `json:"token"`
	VAPID   struct {
		Public  string `json:"public"`
		Private string `json:"private"`
	} `json:"vapid"`
}

// serveJoin links the core that sent a good code. Nothing is asked of that
// core before its code has been accepted, and nothing is kept before this
// one has called it back. Until then the code stays good.
func (s *Service) serveJoin(w http.ResponseWriter, r *http.Request) {
	client := r.RemoteAddr
	if a, err := netip.ParseAddrPort(client); err == nil {
		client = a.Addr().Unmap().WithZone("").String()
	}
	if !s.tries.Allow(client) {
		s.refuse(w, report.Errorf(report.PairTooManyTries, "Too many wrong link codes came from this machine.").
			Because("Wait ten minutes and try again."))
		return
	}
	var in joinRequest
	// Why it can't be decoded is left out: that may quote it.
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the body is not the JSON this route takes"))
		return
	}
	code, done, err := s.take(in, client)
	if err != nil {
		s.refuse(w, err)
		return
	}
	defer done()
	self, err := s.o.Self()
	if err != nil {
		s.refuse(w, err)
		return
	}
	p := Peer{Core: in.Core, Machine: machineName(in.Machine, in.URL), URL: strings.TrimSuffix(in.URL, "/"), RootPEM: in.Root, Token: in.Token}
	if !p.whole() {
		s.refuse(w, report.Errorf(report.ControlBadRequest, "the body lacks the core, its url or its token"))
		return
	}
	if p.RootPEM != "" {
		if _, err := parseRoot([]byte(p.RootPEM)); err != nil {
			s.refuse(w, report.Errorf(report.ControlBadRequest, "the root in the body can't be used: %s", err))
			return
		}
	}
	var out joinAnswer
	out.Core, out.Machine, out.Token = s.o.Core, self.Machine, rand.Text()
	if out.VAPID.Public, out.VAPID.Private, err = s.o.Push.Keys(); err != nil {
		s.refuse(w, err)
		return
	}
	// The call ends when the joining core gives up, or this one stops.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(s.running, cancel)()
	if err := callBack(ctx, self, p); err != nil {
		s.refuse(w, err)
		return
	}
	p.Accepts, p.Linked, p.Tell = hashToken(out.Token), s.clock(), rand.Text()
	if err := s.keep(ctx, code, p); err != nil {
		s.refuse(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	// An answer that is lost leaves only this core linked: the joining one
	// says to unlink it.
	_ = json.NewEncoder(w).Encode(out)
}

// take accepts the code in a join from client for the time until done is
// called, or says why not. A wrong code counts against the client, and is
// told nothing else, this core's name included.
func (s *Service) take(in joinRequest, client string) (code *codeState, done func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	code, ok := s.codes[devices.NormaliseCode(in.Code)]
	if !ok || code.linked || s.o.Now().After(code.expires) {
		s.tries.Fail(client)
		return nil, nil, report.Errorf(report.LinkCodeInvalid, "That link is wrong, has been used or has expired.").
			Step("Get a new one on the other machine:", "nearhost link")
	}
	if in.Core == s.o.Core {
		return nil, nil, report.Errorf(report.LinkSameCore, "The link is from this same core: there is no other to link with.").
			Then("Run the command on the other machine.")
	}
	end, err := s.begin()
	if err != nil {
		return nil, nil, err
	}
	code.joining = true
	return code, func() {
		s.mu.Lock()
		code.joining = false
		s.mu.Unlock()
		end()
	}, nil
}

// keep saves p as the core that joined this one with code, unless ctx has
// ended: then nobody waits for the answer.
func (s *Service) keep(ctx context.Context, code *codeState, p Peer) error {
	defer s.tellOfLink() // once s.mu is free
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.o.File.Save(p); err != nil {
		// What was saved in part is no link. A file that can't be deleted
		// either was not replaced.
		_ = s.o.File.Clear()
		return report.Errorf(report.Unexpected, "%s could not save the link, so the two cores aren't linked.", s.name()).
			Because("%s", err).Wrap(err)
	}
	code.linked, code.machine, s.usedFor, s.seen = true, p.Machine, code, p.Linked
	s.untold = p.Tell
	s.how.answers(p.Linked) // it has just been called back
	// That core has yet to save its half. It calls once it has.
	s.run(syncEvery)
	return nil
}

// tellJoined tells Joined of p, which was read since s.mu was taken, if the
// history has yet to keep that, and returns p as it then is. The core that
// joined ends the link at once if it can't save its half, and that is no link to
// tell of. So this waits for its first call, but no longer than until the first
// check: one that stays quiet may have used a code that it shouldn't have.
//
// Joined only has it sent, and p.Tell stays until a later call finds it saved. A
// core that stops before then tells again when it next runs. The caller holds
// s.mu.
func (s *Service) tellJoined(p Peer) Peer {
	if p.Tell == "" {
		return p
	}
	if s.o.Joined != nil && !s.o.Store.Saved(p.Tell) {
		if s.told != p.Tell {
			s.told, s.untold = p.Tell, ""
			s.o.Joined(alertName(p.Machine, p.URL, ""), p.Tell)
		}
		return p
	}
	told := p
	told.Tell = ""
	if err := s.o.File.Save(told); err != nil {
		s.log(report.Warnf(report.LinkFile, "Nearhost could not save that it told you of the link with %s.", p.Machine).Because("%s", err).Wrap(err))
		return p
	}
	return told
}

// keptWithin is how long the end of a link waits for the history to keep that it
// was made: some moments, unless the disk is in trouble. Tests shorten it.
var keptWithin = time.Second

// keepJoined waits until the history has what tells of the other core's join, as
// the link that is about to end is all that could have it told again. It waits
// for nothing when nobody is to be told: see untold. The caller holds no lock.
func (s *Service) keepJoined() {
	late := time.After(keptWithin)
	for {
		s.mu.Lock()
		p, _, err := s.o.File.Peer()
		wait := err == nil && p.Tell != "" && p.Tell != s.untold && s.o.Joined != nil && s.running.Err() == nil
		if wait && s.told != p.Tell {
			s.tellJoined(p) // an earlier run may not have got to it
		}
		wait = wait && !s.o.Store.Saved(p.Tell)
		s.mu.Unlock()
		if !wait {
			return
		}
		select {
		case <-late:
			return
		case <-s.running.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// callBackLimit bounds the call back to a joining core. It is shorter than
// callTimeout, which that core waits for its answer, so that it hears why.
const callBackLimit = 3 * time.Second

// callBack checks that this core can reach p, which is joining it: that p
// answers at its address as Nearhost does, with the root it gave. p is sent
// nothing.
func callBack(ctx context.Context, self Self, p Peer) error {
	cannot := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m := report.From(err)
		out := report.Errorf(m.Code, "%s can't reach %s at %s, so the two aren't linked.", self.Machine, p.Machine, p.URL)
		if m.Why != "" {
			return out.Because("%s", m.Why)
		}
		return out.Because("%s", m.Title)
	}
	p.Token = ""
	c, err := NewClient(p)
	if err != nil {
		// The address is left out, as it may hold anything.
		return report.Errorf(report.LinkUnreachable, "%s can't reach %s, so the two aren't linked: its address must be https://, then a host and perhaps a port.", self.Machine, p.Machine)
	}
	c.timeout = callBackLimit
	status, answer, err := c.ask(ctx, http.MethodGet, Prefix+"/root", nil)
	if err != nil {
		return cannot(err)
	}
	same := status == http.StatusNoContent
	if p.RootPEM != "" {
		want, err := parseRoot([]byte(p.RootPEM))
		got, gotErr := parseRoot(answer)
		same = status == http.StatusOK && err == nil && gotErr == nil && printOf(want) == printOf(got)
	}
	if !same {
		return cannot(report.Errorf(report.LinkRefused, "What answers there is not %s's Nearhost.", p.Machine))
	}
	return nil
}

// refuse answers with err as problem details. What only this core's user can
// put right is logged here, and the other core is told no more than that: the
// reason may name this machine's files.
func (s *Service) refuse(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) {
		err = report.Errorf(report.Interrupted, "The join was given up.")
	}
	m, ok := report.As(err)
	code, says := report.Unexpected, "The other core could not do that."
	if ok {
		code = m.Code
	}
	switch code {
	case report.CAUnreadable:
		says = "The other core can't read its root certificate."
	case report.LinkFile:
		says = "The other core can't use the file that holds its link."
	case report.NotifyPushFile:
		says = "The other core can't use the file that holds its push keys."
	case report.NotifyTokenFile:
		says = "The other core can't use the file that holds its senders' tokens."
	case report.Unexpected:
		if ok {
			says = m.Title // one that this package's caller or keep wrote
		}
	default:
		report.WriteProblem(w, m, nil)
		return
	}
	s.log(report.From(err))
	report.WriteProblem(w, report.Errorf(code, "%s", says).Then("Its log, on that machine, says why."), nil)
}

// logAgain is how long the same message isn't logged again for: anyone on the
// network can have a core refuse.
const logAgain = 10 * time.Minute

// log logs m, unless it is the one logged last.
func (s *Service) log(m *report.Message) {
	text, now := report.LogText(m), s.o.Now()
	s.logMu.Lock()
	again := text == s.logged && now.Sub(s.loggedAt) < logAgain
	if !again {
		s.logged, s.loggedAt = text, now
	}
	s.logMu.Unlock()
	if !again {
		s.o.Log(m)
	}
}
