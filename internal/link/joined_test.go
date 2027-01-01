package link

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/notify"
)

// joined are the machines that k has said have joined it, and the IDs it gave
// with them.
func (k *testCore) joined() (machines, ids []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, j := range k.joins {
		machine, id, _ := strings.Cut(j, " ")
		machines, ids = append(machines, machine), append(ids, id)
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

// When it can't be saved that it was told, it is told again with the ID it had, by
// which it is known for the same.
func TestJoinedIsToldWithOneID(t *testing.T) {
	c := newCores(t)
	leto, mini := c.add("leto", "ca"), c.add("mini", "acme")
	if err := mini.join(leto.code()); err != nil {
		t.Fatal(err)
	}
	write := leto.s.o.File.write
	leto.s.o.File.write = func(string, []byte) error { return errors.New("the disk is full") }
	for range 2 {
		if code, _ := leto.call(mini, "POST", "/hello", `{}`); code != http.StatusOK {
			t.Fatalf("POST /hello = %d", code)
		}
	}
	leto.s.o.File.write = write
	if code, _ := leto.call(mini, "POST", "/hello", `{}`); code != http.StatusOK {
		t.Fatalf("POST /hello = %d", code)
	}
	got, ids := leto.joined()
	if len(got) != 3 || ids[0] == "" || ids[1] != ids[0] || ids[2] != ids[0] {
		t.Errorf("leto said that %q joined, with the IDs %q, want one ID", got, ids)
	}
	leto.call(mini, "POST", "/hello", `{}`)
	if got, _ := leto.joined(); len(got) != 3 {
		t.Errorf("leto said it %d times, want no more once that is saved", len(got))
	}
}
