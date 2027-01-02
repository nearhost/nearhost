package link

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
)

// disowns is the end of whatIsLinked while the other core says that there is no
// link.
const disowns = ", which says it isn't linked"

// whatIsLinked is what an app would be told of k's link if it asked now: the
// other machine, and the one that a device's notifications come through.
func (k *testCore) whatIsLinked() string {
	got := make(chan string, 1)
	go func() {
		p, _, linked, err := k.s.Other()
		through, throughErr := k.s.Through("no-such-device")
		switch {
		case err != nil:
			got <- "a link file that can't be used"
		case !linked && (through != "" || throughErr != nil):
			got <- "no link, but through " + through
		case !linked:
			got <- "none"
		case p.Joined && through == "":
			got <- "joined " + p.Machine + disowns
		case p.Joined:
			got <- "joined " + p.Machine
		case k.s.How(p).Reason == NotLinked:
			got <- p.Machine + disowns
		default:
			got <- p.Machine
		}
	}()
	select {
	case what := <-got:
		return what
	case <-time.After(5 * time.Second):
		return "no answer: a lock is held"
	}
}

// wantToldOf waits until k has told of its link so many times, each with the new
// one in force, and checks that it does no more. A check made just as the other
// core ends the link may find that out before it is told, which doesn't count.
func (k *testCore) wantToldOf(when string, want ...string) {
	k.t.Helper()
	k.wantTellings(when, func(what string) bool { return !strings.HasSuffix(what, disowns) }, want)
}

// wantToldOfAll is wantToldOf where what the other core says of the link counts.
func (k *testCore) wantToldOfAll(when string, want ...string) {
	k.t.Helper()
	k.wantTellings(when, func(string) bool { return true }, want)
}

func (k *testCore) wantTellings(when string, counts func(string) bool, want []string) {
	k.t.Helper()
	got := func() []string {
		k.mu.Lock()
		defer k.mu.Unlock()
		return slices.DeleteFunc(slices.Clone(k.toldOf), func(what string) bool { return !counts(what) })
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(got()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if now := got(); !slices.Equal(now, want) {
		k.t.Fatalf("%s: %s told of %q, want %q", when, k.self.Machine, now, want)
	}
}

// Both cores tell of a link that is made, and of its end whichever ended it, and
// of nothing that the two do while they are linked.
func TestToldOfALink(t *testing.T) {
	for _, by := range []string{"leto", "mini"} {
		for _, running := range []bool{true, false} {
			t.Run("ended by "+by+map[bool]string{true: "", false: ", before they have started"}[running], func(t *testing.T) {
				every(t, 5*time.Millisecond)
				c := newCores(t)
				leto, mini := c.add("leto", "ca"), c.add("mini", "acme")
				if running {
					leto.start()
					mini.start()
				}
				if err := mini.join(leto.code()); err != nil {
					t.Fatal(err)
				}
				leto.wantToldOf("linked", "mini")
				mini.wantToldOf("linked", "joined leto")
				if running {
					leto.pair("phone")
					mini.send("mini", notify.Input{ID: "a"})
					inStep(t, leto, mini)
					if err := mini.s.SetWatch(false); err != nil {
						t.Fatal(err)
					}
					c.checks(leto)
					c.checks(mini)
					leto.restart(c)
					c.checks(leto)
					c.checks(mini)
				}
				leto.wantToldOf("in step", "mini")
				mini.wantToldOf("in step", "joined leto")
				runs := leto
				if by == "mini" {
					runs = mini
				}
				if told, err := runs.s.Unlink(); err != nil || !told {
					t.Fatalf("Unlink = %v, %v", told, err)
				}
				leto.wantToldOf("unlinked", "mini", "none")
				mini.wantToldOf("unlinked", "joined leto", "none")
				if _, err := runs.s.Unlink(); err == nil {
					t.Fatal("unlinked twice")
				}
				runs.wantToldOf("with nothing to unlink", map[string][]string{"leto": {"mini", "none"}, "mini": {"joined leto", "none"}}[by]...)
			})
		}
	}
}

// A join that fails is told of by nobody that it left as it was.
func TestToldOfNoJoinThatFails(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	link := leto.code()
	if err := mini.join(strings.Replace(link, CodeIn(link), "K7Q2MFXD", 1)); err == nil {
		t.Fatal("linked with a wrong code")
	}
	leto.setBefore(hangUp)
	if err := mini.join(link); err == nil {
		t.Fatal("linked with a core that is down")
	}
	leto.setBefore(nil)
	var unblock func()
	mini.setBefore(func(http.ResponseWriter, *http.Request) bool {
		unblock = block(t, leto.linkPath)
		return false
	})
	if err := mini.join(link); err == nil {
		t.Fatal("linked with a core that couldn't save it")
	}
	mini.setBefore(nil)
	unblock()
	leto.wantToldOf("after joins that failed")
	mini.wantToldOf("after joins that failed")

	// leto was linked for as long as it took mini to fail, and says so.
	leto.setBefore(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != Prefix+"/join" {
			return false
		}
		rec := httptest.NewRecorder()
		leto.s.ServeHTTP(rec, r)
		public, _ := leto.keys()
		io.WriteString(w, strings.Replace(rec.Body.String(), public, "x", 1))
		return true
	})
	if err := mini.join(leto.code()); err == nil {
		t.Fatal("linked with push keys that can't be used")
	}
	leto.wantToldOf("after mini failed", "mini", "none")
	mini.wantToldOf("after mini failed")
}

// An Unlink that fails once the push keys are new has ended the subscriptions, so
// it is told of, each time. One that fails before that has ended nothing.
func TestToldOfAnUnlink(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	was := removeFile
	t.Cleanup(func() { removeFile = was })
	removeFile = func(string) error { return os.ErrPermission }
	if _, err := mini.s.Unlink(); err == nil {
		t.Fatal("unlinked")
	}
	mini.wantToldOf("after an Unlink that failed", "joined leto", "joined leto")
	if _, err := mini.s.Unlink(); err == nil {
		t.Fatal("unlinked")
	}
	mini.wantToldOf("after another", "joined leto", "joined leto", "joined leto")
	removeFile = was
	push := mini.s.o.Push
	broken := filepath.Join(t.TempDir(), "push.json")
	if err := os.WriteFile(broken, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	mini.s.o.Push = notify.OpenPushStore(broken, c.now)
	if _, err := mini.s.Unlink(); err == nil {
		t.Fatal("unlinked without new push keys")
	}
	mini.s.o.Push = push
	mini.wantToldOf("with the keys as they were", "joined leto", "joined leto", "joined leto")
	leto.setBefore(hangUp)
	if told, err := mini.s.Unlink(); err != nil || told {
		t.Fatalf("Unlink = %v, %v, want leto not told", told, err)
	}
	mini.wantToldOf("unlinked", "joined leto", "joined leto", "joined leto", "none")
	leto.wantToldOf("not told", "mini")
}

// The end of a link is told of though what its file says can't be read then.
func TestToldOfAnEndThatCannotBeRead(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "acme"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	was := removeFile
	t.Cleanup(func() { removeFile = was })
	removeFile = func(path string) error {
		if err := was(path); err != nil {
			return err
		}
		return os.Mkdir(path, 0o700) // which is no file that can be read
	}
	if told, err := mini.s.Unlink(); err != nil || !told {
		t.Fatalf("Unlink = %v, %v", told, err)
	}
	mini.wantToldOf("unlinked", "joined leto", "a link file that can't be used")
	leto.wantToldOf("unlinked by mini", "mini", "a link file that can't be used")
}

// A link file that goes, or comes to name another link, while the core runs is
// told of at the next check. One that can't be used is neither, until it is
// unlinked or names a link again.
func TestToldOfWhatTheFileSays(t *testing.T) {
	_, leto, mini := linkedCores(t, 5*time.Millisecond)
	mini.wantToldOf("linked", "joined leto")
	p := mini.peer()
	write := func(data []byte) {
		t.Helper()
		eventually(t, "the file is written", func() bool { return os.WriteFile(mini.linkPath, data, 0o600) == nil })
	}
	held, err := os.ReadFile(mini.linkPath)
	if err != nil {
		t.Fatal(err)
	}
	leto.close() // so that no call of its has mini save the link meanwhile
	leto.setBefore(hangUp)
	eventually(t, "mini's calls fail", func() bool { return mini.how().Reason == Unreachable })

	write([]byte("{broken"))
	asked := leto.count("POST /hello")
	time.Sleep(50 * time.Millisecond)
	if n := leto.count("POST /hello"); n > asked+1 {
		t.Fatalf("leto was asked %d times with a file that can't be used", n-asked)
	}
	write(held)
	mini.checksOf(leto)
	mini.wantToldOf("with the file as it was", "joined leto")

	p.Token, p.Machine, p.Joined = "another", "apollo", false
	if err := mini.s.o.File.Save(p); err != nil {
		t.Fatal(err)
	}
	mini.wantToldOf("with another link", "joined leto", "apollo")
	mini.checksOf(leto)
	if err := mini.s.o.File.Clear(); err != nil {
		t.Fatal(err)
	}
	mini.wantToldOf("with the file gone", "joined leto", "apollo", "none")
}

// checksOf waits until k has made some checks of other, which doesn't answer.
func (k *testCore) checksOf(other *testCore) {
	k.t.Helper()
	asked := other.count("POST /hello")
	eventually(k.t, k.self.Machine+" makes checks", func() bool { return other.count("POST /hello") >= asked+3 })
}

// A core that starts with a file that can't be used tells once that is unlinked,
// and one that starts with a link or none says nothing of it.
func TestToldOfNothingAtTheStart(t *testing.T) {
	c, leto, mini := linkedCores(t, 5*time.Millisecond)
	mini.wantToldOf("linked", "joined leto")
	mini.restart(c)
	c.checks(leto)
	mini.wantToldOf("started again", "joined leto")
	mini.close()
	if err := os.WriteFile(mini.linkPath, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	mini.open(c, "mini")
	mini.start()
	mini.wantToldOf("started with a broken file", "joined leto")
	if _, err := mini.s.Unlink(); err != nil {
		t.Fatal(err)
	}
	mini.wantToldOf("unlinked", "joined leto", "none")
}
