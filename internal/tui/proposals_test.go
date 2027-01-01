package tui

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/transport"
)

// propose gives the model p, as an agent's proposal arriving, and runs what
// follows until the form waits for the user. The clock then moves past the
// guard, as the user reads the box.
func propose(m *Model, p Proposal) {
	if p.Expires.IsZero() {
		p.Expires = m.now().Add(10 * time.Minute)
	}
	settle(m, func() tea.Msg { return proposalMsg{p} })
	wait(m, askGuard)
}

func TestAProposalOpensTheAddFormFilledIn(t *testing.T) {
	m, f, files := projectFormModel(t)
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog", Name: "journal", Web: 5173})
	pf, ok := m.form.(*projectForm)
	if !ok || m.proposing == nil {
		t.Fatalf("no form: %T", m.form)
	}
	if len(f.forms.opened) != 1 || f.forms.opened[0].Name != "mini" {
		t.Fatalf("opened %+v", f.forms.opened)
	}
	wantScreen(t, m, "Proposed by an agent on mini", "Add project · routes", "server    mini", "path      /home/dev/code/blog",
		"[x] 5173    web           https://journal.test", "[ ] 80      ‹ ignore ›", "ignore: Nearhost opens nothing for port 80.")
	if !strings.Contains(logText(m, homeKey), "Agent on mini wants to add /home/dev/code/blog.") {
		t.Fatalf("log:\n%s", logText(m, homeKey))
	}
	press(m, "enter")
	wantScreen(t, m, "name      journal▏", "alias     https://journal.test")
	settle(m, press(m, "enter"))
	settle(m, press(m, "enter"))
	if len(f.forms.saved) != 1 || f.forms.saved[0].Name != "journal" || f.forms.saved[0].Path != "/home/dev/code/blog" {
		t.Fatalf("saved %+v", f.forms.saved)
	}
	if got := f.proposalAnswers(); !slices.Equal(got, []string{"accept p1 journal"}) {
		t.Fatalf("answers %v", got)
	}
	if m.proposing != nil || m.form != nil || files.closed != 1 {
		t.Fatalf("proposing %v, form %T, closed %d", m.proposing, m.form, files.closed)
	}
	_ = pf
}

// The user approves the folder by its path, so a character in it that isn't
// drawn is a code wherever it is named: in the log, as the form checks and
// reads it, and above each step. The folder opened and saved is the one the
// agent named.
func TestAProposalShowsHiddenCharactersOfItsPath(t *testing.T) {
	const dir, shown = "/work/bl\u200bo\u3164g", "/work/bl<U+200B>o<U+3164>g"
	m, f, files := projectFormModel(t)
	files.dirs[dir], files.drafts[dir] = true, files.drafts["/home/dev/code/blog"]
	p := Proposal{ID: "p1", Origin: "mini", Path: dir, Name: "journal", Web: 5173}

	pf, _ := newProposalForm(f, sampleConfig(), sampleConfig().Servers[0], p, newWorker())
	pf.files = files
	pf.resolve()
	if want := "Checking " + shown + "…"; pf.busy != want {
		t.Errorf("busy with %q, want %q", pf.busy, want)
	}
	pf.resolved = dir
	pf.discover()
	if want := "Reading " + shown + " on "; !strings.HasPrefix(pf.busy, want) {
		t.Errorf("busy with %q, want %q", pf.busy, want)
	}
	if pf.path.value != dir {
		t.Errorf("the field holds %q", pf.path.value)
	}

	propose(m, p)
	wantScreen(t, m, "Add project · routes", "path      "+shown)
	press(m, "enter")
	settle(m, press(m, "enter"))
	wantScreen(t, m, "path      "+shown, "https://journal.test")
	settle(m, press(m, "enter"))
	if len(f.forms.saved) != 1 || f.forms.saved[0].Path != dir {
		t.Fatalf("saved %+v", f.forms.saved)
	}

	p.ID = "p2"
	propose(m, p)
	settle(m, press(m, "esc"))
	for m.form != nil {
		settle(m, press(m, "esc"))
	}
	log := logText(m, homeKey)
	for _, want := range []string{"wants to add " + shown + ".", "Declined the proposal to add " + shown + " on mini."} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
	if got := (asked{prop: &p}).what(); got != "The proposal to add "+shown+" on mini" {
		t.Errorf("the request is called %q", got)
	}
}

func TestAWebPortDiscoveryDidNotFindIsLeftToTheUser(t *testing.T) {
	m, _, _ := projectFormModel(t)
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog", Web: 9999})
	wantScreen(t, m, "[x] 80      ‹ web ›", "https://blog.test")
}

func TestLeavingAProposalDeclinesIt(t *testing.T) {
	m, f, _ := projectFormModel(t)
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	press(m, "esc") // routes -> path
	wantScreen(t, m, "Add project · path")
	settle(m, press(m, "esc"))
	if got := f.proposalAnswers(); !slices.Equal(got, []string{"decline p1"}) {
		t.Fatalf("answers %v", got)
	}
	if m.form != nil || m.proposing != nil {
		t.Fatalf("form %T", m.form)
	}
	if !strings.Contains(logText(m, homeKey), "Declined the proposal to add /home/dev/code/blog on mini.") {
		t.Fatalf("log:\n%s", logText(m, homeKey))
	}
}

func TestAProposalForAMissingPathDeclinesWithTheReason(t *testing.T) {
	m, f, _ := projectFormModel(t)
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/nope"})
	wantScreen(t, m, "Add project · path", "/home/dev/nope: no such directory")
	settle(m, press(m, "esc"))
	if got := f.proposalAnswers(); !slices.Equal(got, []string{"decline p1 /home/dev/nope: no such directory"}) {
		t.Fatalf("answers %v", got)
	}
}

func TestAProposalWaitsForTheOpenFormThenOpens(t *testing.T) {
	m, f, _ := projectFormModel(t)
	press(m, "s") // the add-server form
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	propose(m, Proposal{ID: "p2", Origin: config.LocalServer, Path: "/work/here"})
	if _, isServer := m.form.(*serverForm); !isServer || len(m.waiting) != 2 {
		t.Fatalf("form %T, waiting %d", m.form, len(m.waiting))
	}
	m.form = nil
	wantScreen(t, m, "agents    ! 2 requests waiting · p to review")
	settle(m, press(m, "p"))
	wait(m, askGuard)
	wantScreen(t, m, "Proposed by an agent on mini")
	settle(m, press(m, "esc"))
	settle(m, press(m, "esc"))
	// The next one opens once the first has gone.
	_, cmd := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	settle(m, cmd)
	wantScreen(t, m, "Proposed by an agent on this machine", "path      /work/here")
	if got := f.proposalAnswers(); !slices.Equal(got, []string{"decline p1"}) {
		t.Fatalf("answers %v", got)
	}
}

func TestAProposalThatExpiredUnreviewedIsDropped(t *testing.T) {
	m, f, _ := projectFormModel(t)
	press(m, "s")
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	m.now = func() time.Time { return time.Now().Add(time.Hour) }
	m.form = nil
	settle(m, press(m, "p"))
	wait(m, askGuard)
	if m.form != nil || len(m.waiting) != 0 || len(f.proposalAnswers()) != 0 {
		t.Fatalf("form %T, waiting %d, answers %v", m.form, len(m.waiting), f.proposalAnswers())
	}
	if !strings.Contains(logText(m, homeKey), "expired before it was reviewed") {
		t.Fatalf("log:\n%s", logText(m, homeKey))
	}
}

func TestAProposalFromAServerNoLongerConfiguredIsDeclined(t *testing.T) {
	m, f, _ := projectFormModel(t)
	propose(m, Proposal{ID: "p1", Origin: "gone", Path: "/srv/x"})
	if got := f.proposalAnswers(); !slices.Equal(got, []string{"decline p1 gone is no longer in Nearhost's config"}) {
		t.Fatalf("answers %v", got)
	}
}

func TestAProposalWaitsWhileTheFilterIsTyped(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "/")
	typeText(m, "my")
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	if m.form != nil || len(m.waiting) != 1 {
		t.Fatalf("form %T, waiting %d", m.form, len(m.waiting))
	}
	press(m, "esc") // stops typing the filter
	settle(m, press(m, "p"))
	wait(m, askGuard)
	if m.proposing == nil {
		t.Fatal("p did not open it")
	}
}

func TestPOpensAProposalFromTheLogView(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "l")
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	if m.form != nil {
		t.Fatal("a proposal opened over the log view")
	}
	settle(m, press(m, "p"))
	wait(m, askGuard)
	if m.logView != nil || m.proposing == nil {
		t.Fatalf("log view %v, proposing %v", m.logView, m.proposing)
	}
}

// A p typed into the log's search is text: the log stays open, the search
// holds what was typed, and the request keeps waiting, even when the rest
// of the word comes after the request box's guard would have ended.
func TestPInTheLogSearchStaysInTheSearch(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "l")
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	press(m, "/")
	typeText(m, "p")
	wait(m, askGuard)
	typeText(m, "ending")
	if m.logView == nil || m.form != nil || m.proposing != nil || len(m.waiting) != 1 {
		t.Fatalf("log view %v, form %T, proposing %v, waiting %d", m.logView, m.form, m.proposing, len(m.waiting))
	}
	if got := m.logView.search.Value(); got != "pending" {
		t.Errorf("search %q, want pending", got)
	}
	press(m, "enter") // the search is kept and no longer typed
	settle(m, press(m, "p"))
	wait(m, askGuard)
	if m.logView != nil || m.proposing == nil {
		t.Fatalf("p after the search: log view %v, proposing %v", m.logView, m.proposing)
	}
}

// p from the log with its help open closes the help too, so the request
// box does not open over a help screen whose keys cannot act.
func TestPFromTheLogClosesItsHelp(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "l")
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	press(m, "?")
	if !m.showHelp {
		t.Fatal("? did not open the log's help")
	}
	settle(m, press(m, "p"))
	wait(m, askGuard)
	if m.logView != nil || m.proposing == nil || m.showHelp {
		t.Fatalf("log view %v, proposing %v, help %v", m.logView, m.proposing, m.showHelp)
	}
}

// A p while the log asks whether to send a replay keeps the replay unsent
// and the log open, as any other key there does.
func TestPWhileTheLogConfirmsAReplayKeepsTheLog(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "l")
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	m.logView.confirm = 1
	press(m, "p")
	if m.logView == nil || m.logView.confirm != 0 || m.proposing != nil || len(m.waiting) != 1 {
		t.Fatalf("log view %v, proposing %v, waiting %d", m.logView, m.proposing, len(m.waiting))
	}
}

func TestTheServerPanelSaysWhetherAgentsReachNearhost(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.servers["mini"] = transport.StatusConnected
	f.health["mini"] = engine.ServerHealth{Health: transport.Health{AgentPath: "/home/dev/.nearhost/k3f9q2.sock"}}
	m := sized(f)
	m.sel = rowKey(rowServer, "mini")
	wantScreen(t, m, "agents    ● reach Nearhost at /home/dev/.nearhost/k3f9q2.sock")

	f.health["mini"] = engine.ServerHealth{Health: transport.Health{AgentErr: "the server refused to forward it"}}
	wantScreen(t, m, "agents    ! unavailable the server refused to forward it", "AllowStreamLocalForwarding yes")
	m.sel = homeKey
	wantScreen(t, m, "mini  agents unavailable", "AllowStreamLocalForwarding yes")
}

// A Windows server has no socket: agents there reach Nearhost on a loopback
// port, and the panel names that, not the address file.
func TestTheServerPanelNamesAWindowsServersLoopbackPort(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.servers["mini"] = transport.StatusConnected
	f.health["mini"] = engine.ServerHealth{Health: transport.Health{AgentPath: "C:/Users/dev/.nearhost/k3f9q2.addr", AgentAddr: "127.0.0.1:50885"}}
	m := sized(f)
	m.sel = rowKey(rowServer, "mini")
	wantScreen(t, m, "agents    ● reach Nearhost through ~/.nearhost (loopback", "127.0.0.1:50885)")
	if strings.Contains(m.View().Content, ".addr") {
		t.Errorf("the panel shows the address file:\n%s", m.View().Content)
	}
}

func TestRetryingOnHomeLeavesAServerWhoseAgentsAloneConnected(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.servers["mini"] = transport.StatusConnected
	f.health["mini"] = engine.ServerHealth{Health: transport.Health{AgentErr: "the server refused to forward it"}}
	m := sized(f)
	settle(m, press(m, "r"))
	if len(f.edit.reconnected) != 0 {
		t.Fatalf("r on Home reconnected %v, whose projects were serving", f.edit.reconnected)
	}
	wantScreen(t, m, "mini  agents unavailable")
}

func TestTheFixSuitsWhyAgentsCannotReachNearhost(t *testing.T) {
	f := newFake(t, sampleConfig())
	f.servers["mini"] = transport.StatusConnected
	m := sized(f)
	m.sel = rowKey(rowServer, "mini")
	f.health["mini"] = engine.ServerHealth{Health: transport.Health{AgentErr: "make /home/dev/.nearhost: permission denied", AgentProblem: transport.AgentNotReady}}
	if s := screen(m); !strings.Contains(s, "can write ~/.nearhost") || strings.Contains(s, "AllowStreamLocalForwarding") {
		t.Fatalf("not ready:\n%s", s)
	}
	f.health["mini"] = engine.ServerHealth{Health: transport.Health{AgentErr: "the socket path is 120 bytes", AgentProblem: transport.AgentTooLong}}
	if s := screen(m); !strings.Contains(s, "home directory is too long") || strings.Contains(s, "AllowStreamLocalForwarding") {
		t.Fatalf("too long:\n%s", s)
	}
	f.health["mini"] = engine.ServerHealth{Health: transport.Health{AgentErr: "refused", AgentProblem: transport.AgentRefused}}
	wantScreen(t, m, "AllowStreamLocalForwarding yes")
}

func TestAProposalDeclinedAfterAFailedSaveSaysWhy(t *testing.T) {
	m, f, _ := projectFormModel(t)
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/home/dev/code/blog"})
	press(m, "enter")            // routes -> name
	settle(m, press(m, "enter")) // name -> confirm
	f.forms.saveErr = errors.New(`project "blog" uses unknown server "mini"`)
	settle(m, press(m, "enter")) // the save fails
	for range 4 {
		settle(m, press(m, "esc")) // confirm, name, routes, path, then closed
	}
	if got := f.proposalAnswers(); !slices.Equal(got, []string{`decline p1 project "blog" uses unknown server "mini"`}) {
		t.Fatalf("answers %v", got)
	}
}

func TestProposalsReachTheInterfaceInTheOrderTheyCame(t *testing.T) {
	var s Proposals
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	for i := range 20 {
		s.Propose(Proposal{ID: fmt.Sprint(i)})
	}
	s.attach(func(msg tea.Msg) {
		mu.Lock()
		got = append(got, msg.(proposalMsg).p.ID)
		if len(got) == 40 {
			close(done)
		}
		mu.Unlock()
	})
	for i := 20; i < 40; i++ {
		s.Propose(Proposal{ID: fmt.Sprint(i)})
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("not all proposals arrived")
	}
	for i, id := range got {
		if id != fmt.Sprint(i) {
			t.Fatalf("out of order: %v", got)
		}
	}
}

func TestHomeCountsOnlyProposalsStillWaiting(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "s")
	propose(m, Proposal{ID: "p1", Origin: "mini", Path: "/srv/a", Expires: m.now().Add(time.Minute)})
	propose(m, Proposal{ID: "p2", Origin: "mini", Path: "/srv/b", Expires: m.now().Add(time.Hour)})
	m.now = func() time.Time { return time.Now().Add(30 * time.Minute) }
	m.form = nil
	m.filtering = true // keeps the proposal from opening, so Home shows the count
	wantScreen(t, m, "agents    ! 1 request waiting · p to review")
}

func TestHelpListsP(t *testing.T) {
	m, _, _ := projectFormModel(t)
	press(m, "?")
	wantScreen(t, m, "p      review request ")
}

func TestPassRequestsAndNoticesKeepTheOrderWithProposals(t *testing.T) {
	var s Proposals
	s.Propose(Proposal{ID: "p1"})
	s.Pass(PassRequest{ID: "r1", Remote: 3000})
	s.Opened("mini", "claude-code", 5173)
	var mu sync.Mutex
	var got []tea.Msg
	done := make(chan struct{})
	s.attach(func(msg tea.Msg) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, msg)
		if len(got) == 3 {
			close(done)
		}
	})
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("not all arrived")
	}
	mu.Lock()
	defer mu.Unlock()
	if m, ok := got[0].(proposalMsg); !ok || m.p.ID != "p1" {
		t.Fatalf("first %#v", got[0])
	}
	if m, ok := got[1].(passMsg); !ok || m.r.ID != "r1" || m.r.Remote != 3000 {
		t.Fatalf("second %#v", got[1])
	}
	if m, ok := got[2].(passOpenedMsg); !ok || m.origin != "mini" || m.requester != "claude-code" || m.remote != 5173 {
		t.Fatalf("third %#v", got[2])
	}
}
