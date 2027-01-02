package link

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
)

// joined are the machines that k has said have joined it, and the IDs it gave
// with them. One said again with its ID is left out, as by the notifications.
func (k *testCore) joined() (machines, ids []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, j := range k.joins {
		machine, id, _ := strings.Cut(j, " ")
		if !slices.Contains(ids, id) {
			machines, ids = append(machines, machine), append(ids, id)
		}
	}
	return machines, ids
}

func (k *testCore) wantJoined(when string, want ...string) {
	k.t.Helper()
	if got, ids := k.joined(); !slices.Equal(got, want) || slices.Contains(ids, "") {
		k.t.Errorf("%s: %s said that %q joined, with the IDs %q, want %q", when, k.self.Machine, got, ids, want)
	}
}

// The core whose code was used says once that the other has joined it, and the
// one that joined says nothing. Nor does either for what they do after.
func TestJoinedIsToldOnce(t *testing.T) {
	c, leto, mini := linkedCores(t, 5*time.Millisecond)
	check := func(when string) {
		t.Helper()
		c.checks(leto)
		c.checks(mini)
		leto.wantJoined(when, "mini")
		mini.wantJoined(when)
	}
	check("linked")
	leto.send("leto", notify.Input{ID: "a"})
	mini.send("mini", notify.Input{ID: "b"})
	inStep(t, leto, mini)
	check("in step")
	leto.restart(c)
	check("with leto started again")
	mini.restart(c)
	check("with mini started again")
	if err := leto.s.SetWatch(false); err != nil {
		t.Fatal(err)
	}
	if _, err := mini.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	leto.wantJoined("unlinked", "mini")
	mini.wantJoined("unlinked")

	// Another link is another one to tell of, whichever way it is made.
	if err := leto.join(mini.code()); err != nil {
		t.Fatal(err)
	}
	inStep(t, leto, mini)
	leto.wantJoined("linked the other way", "mini")
	mini.wantJoined("linked the other way", "leto")
}

// It is told as soon as the other core calls, which has then saved its half, and
// before anything else is asked of this one.
func TestJoinedIsToldAtTheFirstCall(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "ca"), c.add("mini", "acme")
	leto.start()
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	leto.wantJoined("before mini has called")
	mini.start()
	eventually(t, "leto tells", func() bool { got, _ := leto.joined(); return len(got) > 0 })
	inStep(t, leto, mini)
	leto.wantJoined("once mini has called", "mini")
}

// A core that used a code it shouldn't have can't keep that quiet by making no
// call: the next check tells, also after a restart.
func TestJoinedIsToldOfACoreThatNeverCalls(t *testing.T) {
	t.Run("at the next check", func(t *testing.T) {
		every(t, 50*time.Millisecond)
		c := newCores(t)
		leto, mini := c.add("leto", "ca"), c.add("mini", "acme")
		leto.start()
		if err := mini.join(leto.code()); err != nil {
			t.Fatal(err)
		}
		c.checks(mini)
		leto.wantJoined("after some checks", "mini")
	})
	t.Run("after a restart", func(t *testing.T) {
		c := newCores(t)
		leto, mini := c.add("leto", "ca"), c.add("mini", "acme")
		leto.start()
		if err := mini.join(leto.code()); err != nil {
			t.Fatal(err)
		}
		leto.wantJoined("linked")
		leto.restart(c)
		eventually(t, "leto tells", func() bool { got, _ := leto.joined(); return len(got) > 0 })
		leto.restart(c)
		c.checksOnce(mini)
		leto.wantJoined("after another restart", "mini")
	})
}

// checksOnce waits until k has been called for a check once more.
func (c *testCores) checksOnce(k *testCore) {
	c.t.Helper()
	asked := k.count("POST /hello")
	eventually(c.t, k.self.Machine+" is checked", func() bool { return k.count("POST /hello") > asked })
}

// A join that fails is none, also when the first core had its half by then.
func TestJoinedIsNotToldOfAJoinThatFails(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	leto.start()
	mini.start()
	link := leto.code()
	if err := mini.join(strings.Replace(link, CodeIn(link), "K7Q2MFXD", 1)); err == nil {
		t.Fatal("linked with a wrong code")
	}
	leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/join" {
			return false
		}
		rec := httptest.NewRecorder()
		leto.s.ServeHTTP(rec, r)
		public, _ := leto.keys()
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), public, "x", 1))
		return true
	})
	if err := mini.join(link); err == nil {
		t.Fatal("linked with push keys that can't be used")
	}
	leto.wantToldOf("after mini failed", "mini", "none")
	leto.wantJoined("after the joins that failed")
	mini.wantJoined("after the joins that failed")
}

// keepWithin sets how long the end of a link waits for the history.
func keepWithin(t *testing.T, d time.Duration) {
	was := keptWithin
	keptWithin = d
	t.Cleanup(func() { keptWithin = was })
}

// joinOf links mini with leto, which tells as a core does. No loop runs on
// either, so only the calls of the test are made.
func joinOf(t *testing.T) (c *testCores, leto, mini *testCore) {
	t.Helper()
	c = newCores(t)
	keepWithin(t, 10*time.Second)
	leto, mini = c.add("leto", "ca"), c.add("mini", "acme")
	leto.tells = true
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	return c, leto, mini
}

// kept is how many records of k's history on disk have the ID that it gave with
// the one join there was.
func (k *testCore) kept() int {
	k.t.Helper()
	_, ids := k.joined()
	if len(ids) != 1 {
		k.t.Fatalf("%s said that %d joined, want one", k.self.Machine, len(ids))
	}
	data, err := os.ReadFile(k.historyPath())
	if err != nil {
		return 0
	}
	return strings.Count(string(data), `"id":"`+ids[0]+`"`)
}

// breakHistory has every save of k's history fail until mend is called.
func (k *testCore) breakHistory() (mend func()) {
	k.t.Helper()
	if err := os.RemoveAll(k.historyPath()); err != nil {
		k.t.Fatal(err)
	}
	if err := os.Mkdir(k.historyPath(), 0o700); err != nil {
		k.t.Fatal(err)
	}
	return func() {
		if err := os.Remove(k.historyPath()); err != nil {
			k.t.Error(err)
		}
	}
}

func (k *testCore) hello(from *testCore) {
	k.t.Helper()
	if code, body := k.call(from, "POST", "/hello", `{}`); code != http.StatusOK {
		k.t.Fatalf("POST /hello = %d %s", code, body)
	}
}

// Whoever joined with a code they shouldn't have can't send alerts and leave
// before the first check without the user hearing of the link.
func TestJoinedIsToldOfOneThatSendsAndLeaves(t *testing.T) {
	_, leto, mini := joinOf(t)
	token := mini.peer().Token
	if code, body := leto.call(mini, "POST", "/send", `{"machine":"mini","input":{"id":"s","title":"x"}}`); code != http.StatusOK {
		t.Fatalf("POST /send = %d %s", code, body)
	}
	if code, body := leto.unlinkWith(token); code != http.StatusNoContent {
		t.Fatalf("POST /unlink = %d %s", code, body)
	}
	leto.wantJoined("after a send and an unlink", "mini")
	if n := leto.kept(); n != 1 {
		t.Errorf("leto's history has it %d times, want once", n)
	}
}

// One that only unlinks may be an honest core that couldn't save its half.
func TestJoinedIsNotToldOfOneThatOnlyLeaves(t *testing.T) {
	_, leto, mini := joinOf(t)
	if code, body := leto.unlinkWith(mini.peer().Token); code != http.StatusNoContent {
		t.Fatalf("POST /unlink = %d %s", code, body)
	}
	leto.wantJoined("after an unlink alone")
}

// Until the history has it, a core that starts again tells again, with the same
// ID. Once it has, that is the end of it.
func TestJoinedIsToldAgainUntilItIsKept(t *testing.T) {
	c, leto, mini := joinOf(t)
	mend := leto.breakHistory()
	leto.hello(mini)
	eventually(t, "leto lists it", func() bool { return len(leto.ids()) == 1 })
	leto.hello(mini)
	if leto.peer().Tell == "" {
		t.Fatal("leto takes it for told, and its history has no record of it")
	}
	leto.close()
	mend()
	leto.open(c, "leto")
	if got := leto.ids(); len(got) != 0 {
		t.Fatalf("leto lists %q after a restart, want what couldn't be saved gone", got)
	}
	leto.hello(mini)
	leto.wantJoined("after a restart", "mini")
	eventually(t, "leto takes it for told", func() bool {
		leto.hello(mini)
		return leto.peer().Tell == ""
	})
	if n := leto.kept(); n != 1 {
		t.Errorf("leto's history has it %d times, want once", n)
	}
	said := func() int {
		leto.mu.Lock()
		defer leto.mu.Unlock()
		return len(leto.joins)
	}
	was := said()
	leto.hello(mini)
	leto.close()
	leto.open(c, "leto")
	leto.hello(mini)
	if said() != was || was != 2 {
		t.Errorf("leto said it %d times, then %d, want 2: once in each run until it was kept", was, said())
	}
}

// A later check saves what a full disk kept from the history.
func TestJoinedIsKeptOnceTheHistoryCanBe(t *testing.T) {
	_, leto, mini := joinOf(t)
	mend := leto.breakHistory()
	leto.hello(mini)
	eventually(t, "leto lists it", func() bool { return len(leto.ids()) == 1 })
	mend()
	leto.hello(mini)
	if n := leto.kept(); n != 1 || leto.peer().Tell != "" {
		t.Errorf("leto's history has it %d times, and it has yet to tell %q, want once and nothing", n, leto.peer().Tell)
	}
}

// When it can't be saved that it was told, a core that starts again finds the
// record and tells nothing.
func TestJoinedIsToldOnceWhenTheLinkCannotBeSaved(t *testing.T) {
	c, leto, mini := joinOf(t)
	leto.s.o.File.write = func(string, []byte) error { return errors.New("the disk is full") }
	leto.hello(mini)
	eventually(t, "leto keeps it", func() bool { return leto.kept() == 1 })
	leto.hello(mini)
	leto.close()
	leto.open(c, "leto")
	leto.hello(mini)
	leto.wantJoined("after a restart", "mini")
	if leto.peer().Tell != "" || len(leto.ids()) != 1 {
		t.Errorf("leto has yet to tell %q and lists %q, want nothing and one", leto.peer().Tell, leto.ids())
	}
}

// The link goes only once the history has what was told of it, whoever ends it.
func TestJoinedOutlivesTheLink(t *testing.T) {
	for _, tc := range []struct {
		by  string
		end func(leto *testCore, token string) error
	}{
		{"the other core", func(leto *testCore, token string) error {
			if code, body := leto.unlinkWith(token); code != http.StatusNoContent {
				return errors.New(body)
			}
			return nil
		}},
		{"this one", func(leto *testCore, _ string) error {
			_, err := leto.s.Unlink()
			return err
		}},
	} {
		t.Run(tc.by, func(t *testing.T) {
			_, leto, mini := joinOf(t)
			token := mini.peer().Token
			mend := leto.breakHistory()
			leto.hello(mini)
			eventually(t, "leto lists it", func() bool { return len(leto.ids()) == 1 })
			mend() // and nothing has saved it since
			if err := tc.end(leto, token); err != nil {
				t.Fatal(err)
			}
			if _, linked, err := leto.s.o.File.Peer(); linked || err != nil {
				t.Errorf("leto is linked %v, %v", linked, err)
			}
			if n := leto.kept(); n != 1 {
				t.Errorf("leto's history has it %d times, want once", n)
			}
		})
	}
	t.Run("on its way to the history", func(t *testing.T) {
		_, leto, mini := joinOf(t)
		token := mini.peer().Token
		unlinking := make(chan struct{})
		leto.slow = unlinking
		leto.setBefore(func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path == Prefix+"/unlink" {
				time.AfterFunc(50*time.Millisecond, func() { close(unlinking) })
			}
			return false
		})
		leto.hello(mini)
		if code, body := leto.unlinkWith(token); code != http.StatusNoContent {
			t.Fatalf("POST /unlink = %d %s", code, body)
		}
		if n := leto.kept(); n != 1 {
			t.Errorf("leto's history has it %d times, want once", n)
		}
	})
	t.Run("after a restart", func(t *testing.T) {
		c, leto, mini := joinOf(t)
		token := mini.peer().Token
		mend := leto.breakHistory()
		leto.hello(mini)
		leto.close()
		mend()
		leto.open(c, "leto")
		if code, body := leto.unlinkWith(token); code != http.StatusNoContent {
			t.Fatalf("POST /unlink = %d %s", code, body)
		}
		if n := leto.kept(); n != 1 {
			t.Errorf("leto's history has it %d times, want once", n)
		}
	})
	t.Run("but not for ever", func(t *testing.T) {
		_, leto, mini := joinOf(t)
		keepWithin(t, 50*time.Millisecond)
		leto.breakHistory()
		leto.hello(mini)
		token := mini.peer().Token
		if code, body := leto.unlinkWith(token); code == http.StatusNoContent || leto.peer().Tell == "" {
			t.Errorf("POST /unlink = %d %s, and leto takes it for told, want the link kept with what it has yet to tell", code, body)
		}
	})
}
