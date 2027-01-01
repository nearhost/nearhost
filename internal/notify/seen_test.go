package notify

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	hereURL  = "https://nearhost.leto.example.dev"
	miniURL  = "https://nearhost.mini.example.dev:6327"
	thisCore = "core-1" // newWorld's
)

// linkedToMini is the other core of one on leto: mini, on which each machine
// has another name.
func linkedToMini() (OtherCore, bool) {
	return OtherCore{
		Core: other, Machine: "mini", URL: miniURL,
		Self: func() (string, string) { return "leto", hereURL },
		ToTheirs: func(s Source) Source {
			s.Name += " on mini"
			return s
		},
	}, true
}

// newLinkedWorld is newWorld for a core on leto that is linked as other says.
func newLinkedWorld(t *testing.T, other func() (OtherCore, bool), devices ...string) *world {
	t.Helper()
	w := newWorld(t, devices...)
	w.Close()
	w.other = other
	w.open()
	return w
}

// asking is n as a request that waits for the user.
func asking(n Notification) Notification {
	n.Link, n.Approval = "/approve/a1", "a1"
	return n
}

func TestSeenFrom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkedWorld(t, linkedToMini)
		now := time.Now()
		own := asking(Notification{ID: "own", Title: "own", Source: mini, Core: thisCore, Created: now})
		their := asking(theirs("their", now))
		linking := func(n Notification, link string) Notification {
			n.Link = link
			return n
		}
		translated := func(n Notification) Notification {
			n.Source.Name += " on mini"
			return n
		}
		answered := func(n Notification, link string) Notification {
			n.Approval = ""
			return linking(n, link)
		}
		for what, c := range map[string]struct {
			n      Notification
			viewer string
			want   Seen
		}{
			"own, here":    {own, thisCore, Seen{Notification: own}},
			"own, there":   {own, other, Seen{translated(answered(own, hereURL+"/approve/a1")), "leto"}},
			"their, here":  {their, thisCore, Seen{answered(their, miniURL+"/approve/a1"), "mini"}},
			"their, there": {their, other, Seen{Notification: translated(their)}},

			"their external link": {linking(their, "https://ci.example.dev/1?a=/b"), thisCore, Seen{answered(their, "https://ci.example.dev/1?a=/b"), "mini"}},
			"own external link":   {linking(own, "http://ci.example.dev/1"), other, Seen{translated(answered(own, "http://ci.example.dev/1")), "leto"}},
			"no link":             {linking(their, ""), thisCore, Seen{answered(their, ""), "mini"}},
			"query and fragment":  {linking(their, "/d/a%20b.md?at=/x&b=1#top"), thisCore, Seen{answered(their, miniURL+"/d/a%20b.md?at=/x&b=1#top"), "mini"}},
			"the home page":       {linking(their, "/"), thisCore, Seen{answered(their, miniURL+"/"), "mini"}},
			"no path":             {linking(their, "//hera.example.dev/x"), thisCore, Seen{answered(their, ""), "mini"}},
		} {
			if got := w.SeenFrom(c.n, c.viewer); got != c.want {
				t.Errorf("%s:\n got %+v\nwant %+v", what, got, c.want)
			}
		}
		// Clients of a core with no link are given what they were before.
		before, err := json.Marshal(own)
		must(t, err)
		if now, err := json.Marshal(w.SeenFrom(own, thisCore)); err != nil || string(now) != string(before) {
			t.Errorf("its own is given as %s, %v, want %s", now, err, before)
		}
	})
}

// The address a core gave may end in a slash or not. One that isn't known, or
// that no link may have, makes no link, and never one that opens here.
func TestSeenFromAnAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		url := ""
		w := newLinkedWorld(t, func() (OtherCore, bool) {
			o, linked := linkedToMini()
			o.URL = url
			return o, linked
		})
		n := asking(theirs("a", time.Now()))
		for given, want := range map[string]string{
			miniURL: miniURL + "/approve/a1", miniURL + "/": miniURL + "/approve/a1",
			"": "", "/": "", "nearhost.mini.example.dev": "", "javascript:": "", "https://leto@mini.example.dev": "",
		} {
			url = given
			if got := w.SeenFrom(n, thisCore); got.Link != want || got.Approval != "" || got.From != "mini" {
				t.Errorf("at %q: link %q, approval %q, from %q, want the link %q alone", given, got.Link, got.Approval, got.From, want)
			}
		}
	})
}

// Without a link that can be read, what is the other core's still isn't taken
// for this one's. What this core made under an ID it had before is its own.
func TestSeenWithoutALink(t *testing.T) {
	for what, none := range map[string]func() (OtherCore, bool){"never linked": nil, "none": func() (OtherCore, bool) { return OtherCore{}, false }} {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newLinkedWorld(t, none)
				now := time.Now()
				earlier := asking(Notification{ID: "earlier", Title: "x", Source: leto, Core: "core-0", Created: now})
				must(t, w.store.Add(earlier))
				their := asking(theirs("their", now.Add(time.Second)))
				must(t, w.ApplyPeer(other, shared(their), "digest"))
				external := their
				external.Link = "https://ci.example.dev/1"

				if got := w.SeenFrom(earlier, thisCore); got != (Seen{Notification: earlier}) {
					t.Errorf("its own from before = %+v, want it as it is", got)
				}
				if got := w.SeenFrom(their, thisCore); got.Link != "" || got.Approval != "" || got.From != "" {
					t.Errorf("the other core's = %+v, want no link, approval or machine", got)
				}
				if got := w.SeenFrom(external, thisCore); got.Link != external.Link {
					t.Errorf("an external link = %q", got.Link)
				}
				// Nor once its copy has gone, as when the link ends while it is pushed.
				must(t, w.ApplyPeer("", nil, ""))
				if got := w.SeenFrom(their, thisCore); got.Link != "" || got.Approval != "" {
					t.Errorf("with no copy = %+v, want no link or approval", got)
				}
			})
		})
	}
}

// The list goes through SeenFrom. The link is looked up once for all of it, and
// not at all while every record is this core's.
func TestSeenList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		looked := 0
		w := newLinkedWorld(t, func() (OtherCore, bool) {
			looked++
			return linkedToMini()
		})
		if list := w.List(); list != nil {
			t.Errorf("an empty list = %v", list)
		}
		now := time.Now()
		own := asking(Notification{ID: "own", Title: "own", Source: leto, Core: thisCore, Created: now})
		must(t, w.store.Add(own))
		if list := w.List(); len(list) != 1 || list[0] != (Seen{Notification: own}) || looked != 0 {
			t.Errorf("its own alone = %+v, after the link was looked up %d times", list, looked)
		}
		a, b := asking(theirs("a", now.Add(time.Second))), asking(theirs("b", now.Add(2*time.Second)))
		must(t, w.ApplyPeer(other, shared(b, a), "digest"))
		looked = 0
		var got []string
		for _, n := range w.List() {
			got = append(got, strings.Join([]string{n.ID, n.From, n.Link, n.Approval}, " "))
		}
		want := []string{"b mini " + miniURL + "/approve/a1 ", "a mini " + miniURL + "/approve/a1 ", "own  /approve/a1 a1"}
		if !slices.Equal(got, want) || looked != 1 {
			t.Errorf("the list is %q after the link was looked up %d times, want %q after one", got, looked, want)
		}
		if kept := w.store.List(); !same(kept[0], b) || kept[2] != own {
			t.Errorf("what is kept has changed: %+v", kept)
		}
	})
}

// wantShown checks what the push to device of the record with id was.
func (w *world) wantShown(device, id, link, approval, source string) {
	w.t.Helper()
	w.pusher.mu.Lock()
	defer w.pusher.mu.Unlock()
	i := slices.IndexFunc(w.pusher.pushes, func(p sentPush) bool { return p.device == device && p.id == id })
	if i < 0 {
		w.t.Errorf("%s was not pushed to %s", id, device)
		return
	}
	if n := w.pusher.shown[i]; n.Link != link || n.Approval != approval || n.Source.Name != source {
		w.t.Errorf("%s on %s has the link %q, approval %q and source %q, want %q, %q and %q", id, device, n.Link, n.Approval, n.Source.Name, link, approval, source)
	}
}

// A push is as its device's own core would show it, whichever core made the
// record and whichever pushes it.
func TestSeenPushes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, linked := range []bool{true, false} { // the pusher is then another
			w := newLinkedWorld(t, linkedToMini, "phone")
			w.linkTo(&fakeLinked{none: !linked})
			key, err := w.push.PublicKey()
			must(t, err)
			must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))

			own := Notification{ID: "own", Title: "own", Link: "/approve/a1", Approval: "a1", Source: Source{Name: "leto"}}
			w.SendOwn(own)
			synctest.Wait()
			w.wantShown("phone", "own", "/approve/a1", "a1", "leto")
			w.wantShown("tablet", "own", hereURL+"/approve/a1", "", "leto on mini")
			if got, _ := w.store.Get("own"); got.Link != own.Link || got.Approval != "a1" || got.Source.Name != "leto" {
				t.Errorf("what is kept has changed: %+v", got)
			}
		}
	})
}

func TestSeenPushesForTheOtherCore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkedWorld(t, linkedToMini, "phone")
		w.linkTo(&fakeLinked{})
		key, err := w.push.PublicKey()
		must(t, err)
		must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))

		// The other core has died, and this one pushes what it left.
		adopted := asking(pendingCopy("adopted"))
		must(t, w.ApplyPeer(other, shared(adopted), "digest"))
		w.Adopt("adopted")
		synctest.Wait()
		// It can't push, and asks this one to: a record of either core.
		kept := asking(Notification{ID: "own", Title: "own", Source: leto, Core: thisCore, Created: time.Now()})
		must(t, w.store.Add(kept))
		relayed := asking(theirs("relayed", time.Now()))
		own := kept // which the other core may have another idea of
		own.Link, own.Approval, own.Source.Name = "/approve/b2", "b2", "apollo"
		gone := own // from the history
		gone.ID = "gone"
		for _, device := range []string{"phone", "tablet"} {
			for _, n := range []Notification{relayed, own, gone} {
				if got, err := w.pushFor(device, n); got != Took {
					t.Errorf("%s to %s: %v, %v", n.ID, device, got, err)
				}
			}
		}
		for _, id := range []string{"adopted", "relayed"} {
			w.wantShown("phone", id, miniURL+"/approve/a1", "", "leto")
			w.wantShown("tablet", id, "/approve/a1", "a1", "leto on mini")
		}
		w.wantShown("phone", "own", "/approve/a1", "a1", "leto")
		w.wantShown("tablet", "own", hereURL+"/approve/a1", "", "leto on mini")
		w.wantShown("phone", "gone", "", "", "apollo")
		w.wantShown("tablet", "gone", "", "", "apollo on mini")
	})
}

// What the other core is asked to push is the record as it is kept: that core
// makes of it what the device is to see.
func TestSeenIsNotRelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkedWorld(t, linkedToMini)
		key, err := w.push.PublicKey()
		must(t, err)
		must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))
		var relayed []Notification
		w.linkTo(&fakeLinked{relay: func(_ context.Context, _ Subscription, n Notification) (Outcome, error) {
			relayed = append(relayed, n)
			return Took, nil
		}})
		w.pusher.answer = retrying(-1)
		w.SendOwn(Notification{ID: "own", Title: "own", Link: "/approve/a1", Approval: "a1", Source: Source{Name: "leto"}})
		synctest.Wait()
		if len(relayed) != 1 || relayed[0].Link != "/approve/a1" || relayed[0].Approval != "a1" || relayed[0].Source.Name != "leto" {
			t.Errorf("relayed %+v, want the record once, as it is kept", relayed)
		}
	})
}

// The address in front can make a link too long for a push.
func TestPayloadOfALinkMadeTooLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkedWorld(t, linkedToMini)
		n := theirs("a", time.Now())
		n.Link = "/"
		data, err := payload(n)
		must(t, err)
		n.Link += strings.Repeat("x", maxPayload-len(data))
		read := func(n Notification) (p Payload) {
			t.Helper()
			data, err := payload(n)
			must(t, err)
			must(t, json.Unmarshal(data, &p))
			return p
		}
		if p := read(n); p.Link != n.Link || p.Cut {
			t.Fatalf("its own core's payload has a link of %d, cut %v", len(p.Link), p.Cut)
		}
		if p := read(w.SeenFrom(n, thisCore).Notification); p.Link != "" || !p.Cut {
			t.Errorf("the payload has a link of %d, cut %v, want it left out and said so", len(p.Link), p.Cut)
		}
	})
}

// oddLinks are links that one client or another could take for a path in its app,
// as browsers and Go trim and mend what they are given in ways of their own.
var oddLinks = []string{
	" /approve/x", "\t/approve/x", "\n/approve/x", "\r/approve/x", "\r\n /approve/x", "\x00/approve/x", "\u00a0/approve/x",
	"\u200b/approve/x", "\ufeff/approve/x", "\u2028/approve/x", "/approve/x ", "/approve/x\n", "/app\trove/x", "/approve/\x00x",
	"//hera.example.dev/x", " //hera.example.dev/x", "/\\hera.example.dev/x", "\\/hera.example.dev/x", "\\\\hera.example.dev",
	"./x", "../x", "?q", "#f", "x", "approve/x", " ", "https:/approve/x", "https:approve/x", "https:///approve/x", "HTTPS:/approve/x",
	"JavaScript:alert(1)", "FILE:///etc/passwd", "HtTpS://ci.example.dev/1", " HTTP://ci.example.dev/1", "https://ci.example.dev/1\n",
}

// Whatever the other core's link is, and however it was kept, no client here can
// take what is shown for a path: it is a whole address, as it will be opened, or
// none.
func TestSeenLinkIsNeverAPathHere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkedWorld(t, linkedToMini)
		for _, link := range append([]string{"/approve/x"}, oddLinks...) {
			n := asking(theirs("a", time.Now()))
			n.Link = link
			got := w.SeenFrom(n, thisCore).Link
			lower := strings.ToLower(got)
			if got != "" && !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") || got != strings.TrimSpace(got) || got != "" && !goodLink(got) {
				t.Errorf("%q is shown as %q", link, got)
			}
			if path := strings.TrimSpace(link); isPath(path) && got != miniURL+path {
				t.Errorf("%q is shown as %q, want it on mini", link, got)
			}
			// What is kept of it is what is judged.
			if clean, err := CleanCopy(n); err != nil || clean.Link != "" && !goodLink(clean.Link) {
				t.Errorf("%q is kept as %q, %v", link, clean.Link, err)
			}
		}
	})
}

// Of many records that come at once the link is read once.
func TestPublishReadsTheLinkOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		looked := 0
		w := newLinkedWorld(t, func() (OtherCore, bool) {
			looked++
			return linkedToMini()
		})
		now := time.Now()
		must(t, w.ApplyPeer(other, shared(asking(theirs("c", now)), asking(theirs("b", now)), asking(theirs("a", now))), "digest"))
		w.mu.Lock()
		defer w.mu.Unlock()
		if len(w.published) != 3 || looked != 1 {
			t.Errorf("published %d after the link was read %d times, want 3 after one", len(w.published), looked)
		}
		for _, n := range w.published {
			if n.Link != miniURL+"/approve/a1" {
				t.Errorf("published with the link %q", n.Link)
			}
		}
	})
}

// slowNames is linkedToMini, with names that take so long.
func slowNames(takes time.Duration) func() (OtherCore, bool) {
	return func() (OtherCore, bool) {
		o, linked := linkedToMini()
		name := o.ToTheirs
		o.ToTheirs = func(s Source) Source {
			time.Sleep(takes)
			return name(s)
		}
		return o, linked
	}
}

// The wait for a name is part of the time that a push has, and holds up no other
// device.
func TestPushWaitsForNamesInItsOwnTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newLinkedWorld(t, slowNames(2*time.Second), "phone")
		w.linkTo(&fakeLinked{})
		key, err := w.push.PublicKey()
		must(t, err)
		must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))
		left := map[string]time.Duration{}
		w.pusher.answer = func(ctx context.Context, device string, _ int) (Outcome, error) {
			if at, ok := ctx.Deadline(); ok {
				left[device] = time.Until(at)
			}
			return Took, nil
		}
		w.SendOwn(Notification{ID: "a", Title: "a"})
		synctest.Wait()
		w.wantPushes("phone a")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		w.wantPushes("phone a", "tablet a")
		if left["tablet"] != 8*time.Second {
			t.Errorf("the push has %v left, want 8s of its 10", left["tablet"])
		}
	})
}

// What was ended or replaced while its push waited for a name isn't pushed.
func TestPushIsOverWhileItWaitsForNames(t *testing.T) {
	for what, over := range map[string]func(w *world){
		"ended": func(w *world) { w.End("a") },
		"replaced": func(w *world) {
			w.SendOwn(Notification{ID: "b", Title: "b", Key: "k", Priority: Low, Reason: ReasonLow})
		},
	} {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newLinkedWorld(t, slowNames(2*time.Second))
				w.linkTo(&fakeLinked{})
				key, err := w.push.PublicKey()
				must(t, err)
				must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))
				w.SendOwn(Notification{ID: "a", Title: "a", Key: "k"})
				time.Sleep(time.Second)
				over(w)
				time.Sleep(10 * time.Minute)
				if sent := w.pusher.sent(); slices.Contains(sent, "tablet a") {
					t.Errorf("pushed %v", sent)
				}
			})
		})
	}
}

// The same of a push made for the other core: it may give up, or the record be
// replaced.
func TestPushForIsOverWhileItWaitsForNames(t *testing.T) {
	for _, what := range []string{"given up", "replaced", "neither"} {
		t.Run(what, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newLinkedWorld(t, slowNames(2*time.Second))
				w.linkTo(&fakeLinked{})
				key, err := w.push.PublicKey()
				must(t, err)
				must(t, w.push.SetPeer(subs(t, key, "tablet"), "digest"))
				n := theirs("a", time.Now())
				n.Key = "k"
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go w.PushFor(ctx, endpointBase+"tablet", n)
				time.Sleep(time.Second)
				want := []string(nil)
				switch what {
				case "given up":
					cancel()
				case "replaced":
					newer := theirs("b", time.Now())
					newer.Key = "k"
					must(t, w.ApplyPeer(other, shared(newer), "digest"))
				default:
					want = []string{"tablet a"}
				}
				time.Sleep(time.Minute)
				if sent := w.pusher.sent(); !slices.Equal(sent, want) {
					t.Errorf("pushed %v, want %v", sent, want)
				}
			})
		})
	}
}

// An alert that ends while the other core is asked to push it has that core hear
// of it.
func TestRelayIsGivenUpWithTheAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t, "phone")
		var gaveUp error
		w.linkTo(&fakeLinked{relay: func(ctx context.Context, _ Subscription, _ Notification) (Outcome, error) {
			<-ctx.Done()
			gaveUp = context.Cause(ctx)
			return Retry, ctx.Err()
		}})
		w.pusher.answer = retrying(-1)
		w.SendOwn(Notification{ID: "a", Title: "a"})
		time.Sleep(time.Second)
		w.End("a")
		synctest.Wait()
		if gaveUp == nil || errors.Is(gaveUp, ErrNoAnswer) {
			t.Errorf("the call ended with %v, want it given up at once", gaveUp)
		}
	})
}
