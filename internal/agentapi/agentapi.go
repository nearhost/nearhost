// Package agentapi is the HTTP API a coding agent uses to reach nearhost: it
// reads the status of the projects on its machine, proposes a project to
// add, which the user reviews in the interface, asks the doctor what is wrong
// with a project or a directory, and has nearhost reload a project's
// .nearhostrc. It also takes the notifications agents and scripts send the
// user. GET /v1 lists which of these later calls a server has.
//
// It serves JSON on Unix sockets, one per origin: "local" for this machine's
// own socket, or a server's name for the socket nearhost forwards to that
// server. A request is attributed to the socket it arrives on, so a request
// from a server sees and proposes only that server's projects. Where ssh
// cannot forward to a Unix socket, as on Windows, a server's origin is
// served on a loopback port instead, and only to requests carrying its
// token, which nearhost leaves on the server beside the forwarded socket.
package agentapi

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/doctor"
	"github.com/nearhost/nearhost/internal/report"
)

// Version is the API version, reported by GET /v1.
const Version = 1

// tooManyPasses refuses a passthrough past maxPassthroughs. Its 429 differs
// from a refusal's, which says "refused; ask again in N s".
var tooManyPasses = fmt.Sprintf("%d passthroughs are open for this server; close one first", maxPassthroughs)

const (
	// maxBody bounds a request body, but for a media request's.
	maxBody = 4 << 10
	// maxPending is how many proposals one origin may have waiting, how
	// many passthrough requests, and how many document and media requests
	// together.
	maxPending = 3
	// maxPassthroughs is how many passthroughs one origin may have open or
	// opening. Each holds a listener and file descriptors in the process
	// that runs the proxy, and a token opens them without a prompt.
	maxPassthroughs = 16
	// expiry is how long a proposal waits for an answer.
	expiry = 10 * time.Minute
	// maxWait bounds one long poll.
	maxWait = 50 * time.Second
	// keep is how long an answered or expired proposal can still be asked
	// about.
	keep = 10 * time.Minute
	// doctorTimeout bounds one call to the doctor, which may read a
	// project's files over ssh.
	doctorTimeout = 45 * time.Second
	// reloadTimeout bounds one re-read of a project's .nearhostrc, which
	// may read it over ssh.
	reloadTimeout = 45 * time.Second
	// doctorBusy refuses a doctor run while another is going for the same
	// origin, as each starts an ssh login from the laptop. Its 429 differs
	// from a refusal's, which says "refused; ask again in N s".
	doctorBusy = "a doctor run is already going for this server"
	// reopenWindow is how long a document or media opened without a prompt
	// answers a request to open it again, from the same origin and
	// requester, with the same reply, so a loop can't open tab after tab.
	reopenWindow = 5 * time.Second
	// maxFreeOpens is how many documents and media one origin may open
	// without a prompt in any freeOpenWindow; past it the user is asked. A
	// repeat answered under reopenWindow, and an open the user approved,
	// don't count.
	maxFreeOpens   = 5
	freeOpenWindow = time.Minute
	// doctorGap is the least time between the starts of two doctor runs
	// for one origin. Its 429 says "a doctor run for this server started
	// moments ago; ask again in N s", which a refusal's does not match.
	doctorGap = 5 * time.Second
	// idleTimeout closes a connection left idle between requests.
	idleTimeout = 2 * time.Minute
	// backoff is how long, after the user says No to a passthrough, a
	// document or media, that origin's next request of the same kind is
	// refused without a prompt, so an agent can't wear the user down with
	// one prompt after another. Documents and media are one kind here.
	backoff = 30 * time.Second
)

// Route is one of a project's ports and what nearhost does with it.
type Route struct {
	Port    int    `json:"port"`
	Role    string `json:"role"`
	Label   string `json:"label"`
	Applied bool   `json:"applied"`
	// Hosts are the hosts a web route is served at, patterns as written.
	Hosts []string `json:"hosts,omitempty"`
}

// Project is a configured project as an agent sees it.
type Project struct {
	Name string `json:"name"`
	Path string `json:"path"`
	URL  string `json:"url"`
	// URLs is every URL the project's web routes are served at, the alias
	// URL first, so an agent can tell a user where each service lives.
	URLs    []string        `json:"urls"`
	State   string          `json:"state"`
	Web     int             `json:"web"`
	Routes  []Route         `json:"routes"`
	Error   string          `json:"error,omitempty"`
	Problem *report.Message `json:"problem,omitempty"`
}

// Source answers the status calls.
type Source interface {
	// Projects lists the projects on origin's machine.
	Projects(origin string) []Project
}

// Doctor works out the findings for agents.
type Doctor interface {
	// Doctor checks the project called name, whose directory is dir on
	// origin's machine, or, when name is "", the directory dir as it would
	// be added. An error satisfying errors.Is(err, fs.ErrNotExist) means dir
	// is not a directory there.
	Doctor(ctx context.Context, origin, name, dir string) ([]doctor.Finding, error)
}

// Reloader re-reads a project's .nearhostrc for an agent.
type Reloader interface {
	Reload(ctx context.Context, name string) (Reloaded, error)
	// Waiting is the hash of the change of the project's .nearhostrc that
	// waits for approval, or "" when none does. It must not block.
	Waiting(name string) string
}

// Reloaded is what a reload found.
type Reloaded struct {
	Items    []string // what waits for approval, by Item.Name(); empty when nothing does
	SHA256   string   // the waiting change's hash
	Declined bool     // the file asks for a change the user declined; it stays declined until the file changes
	Problem  string   // why the file could not be taken into account
}

// Proposal is a project an agent asks to add.
type Proposal struct {
	ID     string
	Origin string
	Path   string // absolute, on the origin's machine
	Name   string // empty when the agent left it to discovery
	Web    int    // 0 when the agent did not say
	// Expires is when the proposal stops waiting for an answer.
	Expires time.Time
}

// Reviewer is shown each proposal, passthrough request, document request and
// media request as it arrives. None of its methods may block. Server calls
// them with its lock held, so that a request's Ended never reaches the
// reviewer before the request does; they must not call back into Server.
type Reviewer interface {
	Review(p Proposal)
	// ReviewPassthrough asks the user about a passthrough, answered with
	// Server.AnswerPassthrough.
	ReviewPassthrough(r PassRequest)
	// Opened tells the user of a passthrough that opened without asking,
	// with an Always allow token.
	Opened(p Passthrough)
	// ReviewDocument asks the user about showing a document, answered with
	// Server.AnswerDocument.
	ReviewDocument(r DocRequest)
	// Shown tells the user of a document opened in the browser without
	// asking: with an Always allow token, or in a tree already served for
	// its requester. doc is relative to its tree's root, and url its address
	// on Nearhost's page.
	Shown(origin, requester, doc, url string)
	// ReviewMedia asks the user about showing media, answered with
	// Server.AnswerMedia.
	ReviewMedia(r MediaRequest)
	// ShownMedia tells the user of media shown without asking: with an
	// Always allow token, or files already served for their requester.
	ShownMedia(m ShownMedia)
	// Ended is told once for every proposal, passthrough, document and media
	// request the reviewer was shown, when it stops waiting, however it ended:
	// answered, withdrawn, held, expired or the server closing.
	Ended(id string)
}

// State is where a proposal is.
type State string

const (
	StatePending  State = "pending"
	StateAccepted State = "accepted"
	StateDeclined State = "declined"
	StateExpired  State = "expired"
	// StateExists answers a proposal for a path a project already holds.
	StateExists State = "exists"
	// StateSuperseded ends a reload waiting on a change that no longer
	// waits: a newer reload found the file changed again, the user answered
	// a newer change, or the change stopped waiting some other way.
	StateSuperseded State = "superseded"
)

// ErrInUse is returned by Listen when another process answers on the socket.
var ErrInUse = errors.New("another process is serving on the socket")

// Options configures a Server.
type Options struct {
	// Laptop names this machine to agents, as user@host.
	Laptop string
	// Machine is this machine's short host name, for messages that name the
	// machine the core runs on, and as the source of notifications sent from
	// it; "" reads as "this machine".
	Machine string
	// Attached reports whether a client follows the core, so an interface
	// is open on it, for GET /v1 to say; nil, or false, reads as none. It is
	// asked on each request.
	Attached func() bool
	Source   Source
	// Doctor answers GET /v1/doctor; nil means no doctor.
	Doctor Doctor
	// Reload answers POST /v1/projects/reload; nil means no reload.
	Reload Reloader
	// Notifier answers POST /v1/notifications; nil means no notifications.
	Notifier Notifier
	// ID is this install's id, reported by GET /v1 with passthroughs,
	// documents or media so a tool keeps its tokens for each laptop apart.
	ID string
	// Networked reports whether the core is on a network, where a passthrough
	// of this machine's own port is served at a name of its own; without it,
	// or while it says false, the laptop's own socket cannot ask for one.
	Networked func() bool
	// Passer opens the forwards behind passthroughs. Passthroughs need it
	// and Grants; without both there are none.
	Passer Passer
	// Grants keeps the grants given with Always allow.
	Grants Grants
	// Shower serves the documents agents ask to show. Documents need it
	// and DocGrants; without both there are none.
	Shower Shower
	// DocGrants keeps the documents grants given with Always allow, apart
	// from the passthrough grants in Grants.
	DocGrants DocGrants
	// Media serves the media agents ask to show. Media needs it and
	// MediaGrants; without both there is none.
	Media MediaShower
	// MediaGrants keeps the media grants given with Always allow, apart from
	// the others.
	MediaGrants MediaGrants
	// PageURL is the address of Nearhost's page, such as
	// https://nearhost.localhost:6327, or "" while it is not served.
	PageURL func() string
	// NetworkPageURL is the address of Nearhost's page on the network, such
	// as https://nearhost.lab.example.dev, while the core is networked and
	// serves it there, and otherwise "" or nil. Links to the page are given
	// at it, for a paired device, which can't open PageURL's, with PageURL's
	// in local_* keys.
	NetworkPageURL func() string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Server is the API on every socket it listens on. Its methods are safe for
// concurrent use.
type Server struct {
	windows bool // whether this machine opens files by Windows' rules; tests set it

	opts    Options
	handler http.Handler

	mu        sync.Mutex
	reviewer  Reviewer
	listeners map[string]*listener    // by origin
	proposals map[string]*proposal    // by ID
	accepting map[change]int          // changes being accepted, by holds on each
	passes    map[string]*passRecord  // passthrough requests, by ID
	passGen   uint64                  // counts opens: see syncLocked
	passSeq   uint64                  // counts requests, for their order
	docs      map[string]*docRecord   // document requests, by ID
	media     map[string]*mediaRecord // media requests, by ID
	showSeq   uint64                  // counts document and media requests, for their order
	showOpens uint64                  // counts document and media requests that opened
	refused   map[refusal]time.Time   // when the user last said No, by origin and kind
	doctoring map[string]bool         // origins with a doctor run going
	doctored  map[string]time.Time    // when each origin's last doctor run started
	freeOpens map[string][]time.Time  // when each origin's recent opens without a prompt began
	// reopenWaiting, when set, is called as a document or media request
	// starts waiting for another to be shown. Tests set it.
	reopenWaiting func()
	closed        bool
}

// change is one change of a project's .nearhostrc: the project's name and
// the change's hash.
type change struct{ name, sha string }

// listener is where one origin is served: a Unix socket at path, or a
// loopback port at addr, whose requests must carry token.
type listener struct {
	path string
	addr string
	// token is what a request to a loopback listener must carry. It is
	// swapped by RenewLoopback while the listener serves, so requireToken
	// reads it on each request.
	token atomic.Pointer[string]
	srv   *http.Server
	l     net.Listener
}

// proposal is a Proposal and what became of it. done is closed when it is
// answered or expires.
//
// A reload waiting on a change of a project's .nearhostrc is one too, with
// reload set, so an agent polls it as it polls a proposal. Its Name is the
// project's and its Path the project's directory, and sha is the hash of the
// change it waits on. The user answers the change, not the reload, so a
// reload is never shown to the Reviewer, and it does not count against
// maxPending: an agent waiting on its .nearhostrc may still propose.
type proposal struct {
	Proposal
	state   State
	reason  string
	project string // the name it was saved as, when accepted
	ended   time.Time
	done    chan struct{}
	reload  bool
	sha     string
	// shown is set while the reviewer has been shown it and not yet told
	// it ended.
	shown bool
}

// refusal is an origin and the kind of request the user said No to:
// kindPassthrough, or kindDocument for a document or media.
type refusal struct{ origin, kind string }

// refuseLocked records that the user said No to origin's request of kind
// now.
func (s *Server) refuseLocked(origin, kind string) {
	s.refused[refusal{origin, kind}] = s.opts.Now()
}

// holdLeftLocked is how many whole seconds, rounded up, are left of the
// hold the user's last No to origin's request of kind put on that kind, or 0
// when none is.
func (s *Server) holdLeftLocked(origin, kind string) int {
	at, ok := s.refused[refusal{origin, kind}]
	if !ok {
		return 0
	}
	left := at.Add(backoff).Sub(s.opts.Now())
	if left <= 0 {
		return 0
	}
	return int((left + time.Second - 1) / time.Second)
}

// backingOffLocked answers origin's request of kind with 429 while the
// user's last No to that kind from origin is under backoff old, and reports
// whether it answered. The wait is given in whole seconds, rounded up, in
// Retry-After and the error.
func (s *Server) backingOffLocked(w http.ResponseWriter, origin, kind string) bool {
	secs := s.holdLeftLocked(origin, kind)
	if secs == 0 {
		delete(s.refused, refusal{origin, kind})
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	fail(w, http.StatusTooManyRequests, report.Errorf(report.AgentRefused, "refused; ask again in %d s", secs).With("seconds", secs))
	return true
}

// readTimeout bounds reading a request, its headers and body. net/http
// lifts the read deadline once the body is in, so it does not end a long
// poll or a doctor run that lasts longer. A var so tests can shorten it.
// The write deadline stays unset, as a long poll writes only at its end.
var readTimeout = 15 * time.Second

type originKey struct{}

// New creates a server that listens nowhere yet.
func New(opts Options) *Server {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	s := &Server{opts: opts, windows: runtime.GOOS == "windows", listeners: map[string]*listener{}, proposals: map[string]*proposal{}, passes: map[string]*passRecord{}, docs: map[string]*docRecord{}, media: map[string]*mediaRecord{}, refused: map[refusal]time.Time{}, doctoring: map[string]bool{}, doctored: map[string]time.Time{}, freeOpens: map[string][]time.Time{}}
	s.handler = s.routes()
	return s
}

// SetReviewer sets who reviews proposals. Without one (nil, as under
// `nearhost up`) proposals are refused. The new reviewer is not told of
// requests shown to the one it replaces ending.
func (s *Server) SetReviewer(r Reviewer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reviewer = r
	for _, p := range s.proposals {
		p.shown = false
	}
	for _, p := range s.passes {
		p.shown = false
	}
	for _, d := range s.docs {
		d.shown = false
	}
	for _, m := range s.media {
		m.shown = false
	}
}

// endedLocked tells the reviewer that the request id, which *shown says it
// was shown, has ended, once.
func (s *Server) endedLocked(shown *bool, id string) {
	if !*shown {
		return
	}
	*shown = false
	if s.reviewer != nil {
		s.reviewer.Ended(id)
	}
}

// noReviewer is the error for a request that needs the user's answer when
// nothing can ask for it. The skill matches "has no page or window to ask
// you in" in it.
func (s *Server) noReviewer() *report.Message {
	return report.Errorf(report.AgentNoReviewer, "Nearhost on %s has no page or window to ask you in; open nearhost there, then ask again.", s.laptop())
}

// pages are the addresses of Nearhost's page: local, on this machine, and
// network, on the network for paired devices. Either is "" when the page
// isn't served there.
type pages struct{ local, network string }

// pageURL is where Nearhost's page is, locally and on the network. It is
// asked without s.mu held. With no local page there is no network link
// either.
func (s *Server) pageURL() pages {
	var p pages
	if s.opts.PageURL != nil {
		p.local = s.opts.PageURL()
	}
	if s.opts.NetworkPageURL != nil && p.local != "" {
		p.network = s.opts.NetworkPageURL()
	}
	return p
}

// withLink adds to out, the 202 for a request, the link to answer it on
// Nearhost's page at page, as path under it, when there is a page: at
// approve_url, at the network address on a networked core, as
// preferNetwork puts it.
func withLink(out map[string]any, page pages, path string) map[string]any {
	if page.local != "" {
		out["approve_url"] = page.local + path
	}
	if page.network != "" {
		out["network_approve_url"] = page.network + path
	}
	return preferNetwork(out)
}

// preferNetwork puts the network address first in out, a reply to an
// agent: when out has network_approve_url or network_url, approve_url or
// url becomes that address, the local one moves to local_approve_url or
// local_url, and the network_* key goes. A networked core is often read
// from another device, where only the network address opens, and an agent
// passes on the main link. Leaving no network_* key keeps an older skill,
// which gives that key as a second link, from giving the same address
// twice. It returns out.
func preferNetwork(out map[string]any) map[string]any {
	for _, k := range [][2]string{{"approve_url", "network_approve_url"}, {"url", "network_url"}} {
		if net, _ := out[k[1]].(string); net != "" {
			out["local_"+k[0]], out[k[0]] = out[k[0]], net
			delete(out, k[1])
		}
	}
	return out
}

// networkURL is u, the address of a document or collection on the page, at
// the page's network address network instead: the same path and query on
// another origin. It is "" when either is.
func networkURL(u, network string) string {
	if u == "" || network == "" {
		return ""
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return network + parsed.RequestURI()
}

// Listen serves the API for origin on a Unix socket at path, creating its
// directory with mode 0700. A socket left at path by a process that has gone
// is removed first; one that still answers is left alone and ErrInUse
// returned. A path longer than the OS allows for a socket is refused with a
// message that says so. Listening again for an origin moves it to the new path.
func (s *Server) Listen(origin, path string) error {
	s.mu.Lock()
	same := s.listeners[origin] != nil && s.listeners[origin].path == path
	s.mu.Unlock()
	if same {
		return nil
	}
	if n := len(path); n > maxSocketPath {
		return fmt.Errorf("socket path is too long (%d bytes; the limit is %d): %s", n, maxSocketPath, path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if Answers(path) {
		return ErrInUse
	}
	os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		l.Close()
		return err
	}
	return s.serve(origin, l, &listener{path: path}, s.handler)
}

// TokenHeader is the header a request to a loopback listener carries its
// token in.
const TokenHeader = "X-Nearhost-Token"

// noToken is what a request to a loopback listener without its token is
// told. Only the skill's script reads the token file, so an old copy of it
// is the likely reason.
const noToken = "this request has no valid Nearhost token: update the Nearhost skill on this machine"

// ListenLoopback serves the API for origin on a port of 127.0.0.1, for
// where ssh cannot forward a server's socket to a Unix socket here, and
// returns its address and the token every request on it must carry in the
// X-Nearhost-Token header. Any process on this machine can connect to the
// port, so a request without the token is refused: only one that came
// through nearhost's own forward has it. Listening again for an origin
// already on a loopback port returns the same address and its current
// token; one on a socket moves to a port.
//
// Each origin has a listener and token of its own, so the requests on a
// port are always that origin's, and renewing one origin's token leaves
// every other server's alone.
func (s *Server) ListenLoopback(origin string) (addr, token string, err error) {
	return s.listenLoopback(origin, false)
}

// RenewLoopback is ListenLoopback with a fresh token: the one it returns
// replaces the origin's last, which is refused from then on. It is called
// on each connect to a Windows server. Its port is the forward's only
// while the forward is up: once it drops, another account on the server
// can bind the port and catch the token the skill sends there, and that
// token must be no use after the reconnect.
func (s *Server) RenewLoopback(origin string) (addr, token string, err error) {
	return s.listenLoopback(origin, true)
}

func (s *Server) listenLoopback(origin string, renew bool) (addr, token string, err error) {
	token, err = newToken()
	if err != nil {
		return "", "", err
	}
	s.mu.Lock()
	if cur := s.listeners[origin]; cur != nil && cur.addr != "" {
		if renew {
			cur.token.Store(&token)
		}
		addr, token = cur.addr, *cur.token.Load()
		s.mu.Unlock()
		return addr, token, nil
	}
	s.mu.Unlock()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	addr = l.Addr().String()
	ln := &listener{addr: addr}
	ln.token.Store(&token)
	if err := s.serve(origin, l, ln, requireToken(ln, s.handler)); err != nil {
		return "", "", err
	}
	return addr, token, nil
}

// newToken is a loopback listener's token: 32 random bytes in hex.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// requireToken serves next only to requests that carry ln's current token,
// compared in constant time so the time taken tells nothing of it.
func requireToken(ln *listener, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := []byte(*ln.token.Load())
		if subtle.ConstantTimeCompare([]byte(r.Header.Get(TokenHeader)), want) != 1 {
			fail(w, http.StatusUnauthorized, report.Errorf(report.AgentNoToken, "%s", noToken))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serve serves h for origin on l, as ln, in place of whatever served origin
// before.
func (s *Server) serve(origin string, l net.Listener, ln *listener, h http.Handler) error {
	ln.l = l
	ln.srv = &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       readTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext: func(net.Listener) context.Context {
			return context.WithValue(context.Background(), originKey{}, origin)
		},
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		l.Close()
		return errors.New("the agent API is closed")
	}
	old := s.listeners[origin]
	s.listeners[origin] = ln
	s.mu.Unlock()
	if old != nil {
		old.close()
	}
	go ln.srv.Serve(l)
	return nil
}

// Unlisten stops serving origin and removes its socket, or closes its
// loopback port.
func (s *Server) Unlisten(origin string) {
	s.mu.Lock()
	l := s.listeners[origin]
	delete(s.listeners, origin)
	s.mu.Unlock()
	if l != nil {
		l.close()
	}
}

// Listening reports the origins served, for tests and the interface.
func (s *Server) Listening(origin string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listeners[origin] != nil
}

// Close stops serving everywhere, removes the sockets and closes the
// loopback ports. Proposals still waiting end their long polls: the
// connections close with the servers. The reviewer is told that every
// request it was shown and that still waits has ended.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	for _, p := range s.proposals {
		s.endedLocked(&p.shown, p.ID)
	}
	for _, p := range s.passes {
		s.endedLocked(&p.shown, p.ID)
	}
	for _, d := range s.docs {
		s.endedLocked(&d.shown, d.ID)
	}
	for _, m := range s.media {
		s.endedLocked(&m.shown, m.ID)
	}
	ls := s.listeners
	s.listeners = map[string]*listener{}
	s.mu.Unlock()
	for _, l := range ls {
		l.close()
	}
}

// close stops serving. The listener is closed here as well as by the
// server, which closes it only once Serve has started.
func (l *listener) close() {
	l.srv.Close()
	l.l.Close()
	if l.path != "" {
		os.Remove(l.path)
	}
}

// Answers reports whether something accepts connections on the socket at
// path, as a running Nearhost does on the one it Listens on.
func Answers(path string) bool {
	c, err := net.DialTimeout("unix", path, 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// Accept answers a proposal: the user saved it as the project called name.
// An answer to a proposal that has already ended, or was never made, is
// dropped, and Accept reports false; true when it answered the proposal.
func (s *Server) Accept(id, name string) bool {
	return s.end(id, StateAccepted, "", name)
}

// Decline answers a proposal: the user dismissed it, for reason when there
// is one.
func (s *Server) Decline(id, reason string) {
	s.end(id, StateDeclined, reason, "")
}

// declinedReason is why a reload ends declined, whether the user declined
// the change while it waited or before it was asked for.
const declinedReason = "the user declined this change; change .nearhostrc to ask again"

// ChangeAnswered ends the reloads waiting on the change with hash sha of
// the project called name: accepted when approved, declined otherwise. The
// user answered the change the file asks for now, so a reload waiting on
// another change of the project ends superseded.
func (s *Server) ChangeAnswered(name, sha string, approved bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.proposals {
		switch {
		case !p.reload || p.Name != name:
		case p.sha != sha:
			s.endLocked(p, StateSuperseded, "", "")
		case approved:
			s.endLocked(p, StateAccepted, "", name)
		default:
			s.endLocked(p, StateDeclined, declinedReason, "")
		}
	}
}

// Accepting holds the change with hash sha of the project called name
// while the user's approval of it is saved. Saving re-reads nothing, but a
// re-read meanwhile, for an agent's doctor or reload, can find the change
// no longer waiting before the save returns, and an agent polling then
// would see its reload superseded although the user approved it. While
// held, no reload waiting on the change ends superseded. done(true) ends
// them accepted. Unlike ChangeAnswered it leaves the project's reloads of
// other changes alone: a newer change found during the save still waits
// for the user, and an older one ends superseded when its agent next polls.
// done(false), for a save that failed or a change that no longer waits,
// releases the hold and leaves them as they are. Only the first call of
// done counts.
func (s *Server) Accepting(name, sha string) (done func(saved bool)) {
	c := change{name, sha}
	s.mu.Lock()
	if s.accepting == nil {
		s.accepting = map[change]int{}
	}
	s.accepting[c]++
	s.mu.Unlock()
	var once sync.Once
	return func(saved bool) {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.accepting[c]--; s.accepting[c] <= 0 {
				delete(s.accepting, c)
			}
			if !saved {
				return
			}
			for _, p := range s.proposals {
				if p.reload && p.Name == name && p.sha == sha {
					s.endLocked(p, StateAccepted, "", name)
				}
			}
		})
	}
}

// supersedeStale ends p superseded when it is a reload whose change no
// longer waits for approval, so an agent is not left waiting on a change
// nobody can answer. Waiting is asked without s.mu held, as the engine
// takes its own lock for it; an answer that ends p meanwhile stands, as
// endLocked leaves an ended record alone, and so does a hold Accepting put
// on its change.
func (s *Server) supersedeStale(p *proposal) {
	if !p.reload || s.opts.Reload == nil || s.opts.Reload.Waiting(p.Name) == p.sha {
		return
	}
	s.mu.Lock()
	if s.accepting[change{p.Name, p.sha}] == 0 {
		s.endLocked(p, StateSuperseded, "", "")
	}
	s.mu.Unlock()
}

// end answers the proposal id, as state, and reports whether it did: not
// for one that has ended, a reload, or one never made.
func (s *Server) end(id string, state State, reason, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.proposals[id]; p != nil && !p.reload {
		return s.endLocked(p, state, reason, name)
	}
	return false
}

// endLocked answers p, unless it has already ended, and reports whether it
// did.
func (s *Server) endLocked(p *proposal, state State, reason, name string) bool {
	s.expireLocked(p)
	if p.state != StatePending {
		return false
	}
	p.state, p.reason, p.project, p.ended = state, reason, name, s.opts.Now()
	close(p.done)
	s.endedLocked(&p.shown, p.ID)
	return true
}

// expireLocked ends a pending proposal whose time has passed.
func (s *Server) expireLocked(p *proposal) {
	if p.state == StatePending && !s.opts.Now().Before(p.Expires) {
		p.state, p.ended = StateExpired, p.Expires
		close(p.done)
		s.endedLocked(&p.shown, p.ID)
	}
}

// sweepLocked forgets proposals that ended long enough ago.
func (s *Server) sweepLocked() {
	now := s.opts.Now()
	for id, p := range s.proposals {
		s.expireLocked(p)
		if p.state != StatePending && now.Sub(p.ended) >= keep {
			delete(s.proposals, id)
		}
	}
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}
