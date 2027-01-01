package link

import (
	"slices"
	"testing"

	"github.com/nearhost/nearhost/internal/notify"
)

// machine is a machine called name with the host keys given.
func machine(name string, keys ...string) Machine { return Machine{Name: name, Keys: keys} }

// pair is the Names of two cores, A on apollo and B on leto.
func pair(a, b []Machine) (Names, Names) {
	return NewNames(a, b, "apollo", "leto"), NewNames(b, a, "leto", "apollo")
}

func from(name string) notify.Source { return notify.Source{Kind: notify.FromMachine, Name: name} }

func TestNamesTranslate(t *testing.T) {
	for _, c := range []struct {
		name string
		a, b []Machine
		// toOwn maps a name B uses to A's; toTheirs the other way.
		toOwn, toTheirs map[string]string
	}{
		{
			name:     "one machine under two names",
			a:        []Machine{machine("mini", "K1")},
			b:        []Machine{machine("build-mac", "K1", "K2")},
			toOwn:    map[string]string{"build-mac": "mini"},
			toTheirs: map[string]string{"mini": "build-mac"},
		},
		{
			name:     "two machines under one name",
			a:        []Machine{machine("mini", "K1")},
			b:        []Machine{machine("mini", "K3")},
			toOwn:    map[string]string{"mini": "mini (leto)", "mini (apollo)": "mini"},
			toTheirs: map[string]string{"mini": "mini (apollo)", "mini (leto)": "mini"},
		},
		{
			name:     "no keys on their side",
			a:        []Machine{machine("mini", "K1")},
			b:        []Machine{machine("mini")},
			toOwn:    map[string]string{"mini": "mini"},
			toTheirs: map[string]string{"mini": "mini"},
		},
		{
			name:     "names swapped",
			a:        []Machine{machine("mini", "K1"), machine("studio", "K2")},
			b:        []Machine{machine("studio", "K1"), machine("mini", "K2")},
			toOwn:    map[string]string{"studio": "mini", "mini": "studio"},
			toTheirs: map[string]string{"mini": "studio", "studio": "mini"},
		},
		{
			name:     "their namesake is another of our machines",
			a:        []Machine{machine("mini"), machine("studio", "K2")},
			b:        []Machine{machine("mini", "K2")},
			toOwn:    map[string]string{"mini": "studio", "mini (apollo)": "mini"},
			toTheirs: map[string]string{"mini": "mini (apollo)", "studio": "mini"},
		},
		{
			name:     "two names for one machine, one of them theirs",
			a:        []Machine{machine("leto", "KL"), machine("mini-ts", "K1"), machine("mini", "K1")},
			b:        []Machine{machine("apollo", "KA"), machine("mini", "K1")},
			toOwn:    map[string]string{"mini": "mini"},
			toTheirs: map[string]string{"mini": "mini", "mini-ts": "mini"},
		},
		{
			name:     "two names for one machine, neither theirs",
			a:        []Machine{machine("leto", "KL"), machine("mini", "K1"), machine("mini-ts", "K1")},
			b:        []Machine{machine("apollo", "KA"), machine("studio", "K1")},
			toOwn:    map[string]string{"studio": "mini"},
			toTheirs: map[string]string{"mini": "studio", "mini-ts": "studio"},
		},
		{
			name:     "the first listed of two names is the one used",
			a:        []Machine{machine("mini-ts", "K1"), machine("mini", "K1")},
			b:        []Machine{machine("studio", "K1")},
			toOwn:    map[string]string{"studio": "mini-ts"},
			toTheirs: map[string]string{"mini": "studio", "mini-ts": "studio"},
		},
		{
			name:     "names neither core made",
			a:        []Machine{machine("mini", "K1")},
			b:        []Machine{machine("mini", "K1")},
			toOwn:    map[string]string{"mini (apollo)": "mini (apollo)", "studio": "studio", "": ""},
			toTheirs: map[string]string{"mini (leto)": "mini (leto)", "studio (leto)": "studio (leto)"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			names, _ := pair(c.a, c.b)
			for _, kind := range []notify.SourceKind{notify.FromMachine, notify.FromNearhost} {
				for in, want := range c.toOwn {
					if got := names.ToOwn(notify.Source{Kind: kind, Name: in}); got != (notify.Source{Kind: kind, Name: want}) {
						t.Errorf("ToOwn(%s %q) = %+v, want %q", kind, in, got, want)
					}
				}
				for in, want := range c.toTheirs {
					if got := names.ToTheirs(notify.Source{Kind: kind, Name: in}); got != (notify.Source{Kind: kind, Name: want}) {
						t.Errorf("ToTheirs(%s %q) = %+v, want %q", kind, in, got, want)
					}
				}
			}
		})
	}
}

func TestNamesNeverRenameATokenSource(t *testing.T) {
	a, _ := pair([]Machine{machine("mini", "K1")}, []Machine{machine("build-mac", "K1"), machine("mini", "K3")})
	for _, name := range []string{"mini", "build-mac", "mini (leto)"} {
		s := notify.Source{Kind: notify.FromToken, Name: name}
		if got := a.ToOwn(s); got != s {
			t.Errorf("ToOwn(%+v) = %+v", s, got)
		}
		if got := a.ToTheirs(s); got != s {
			t.Errorf("ToTheirs(%+v) = %+v", s, got)
		}
	}
}

// What one core sends out is what the other would have made of it, and it
// comes back under the same name, or, where a core has two names for one
// machine, under one of that machine's.
func TestNamesOfTwoCoresAgree(t *testing.T) {
	apollo, leto := machine("apollo", "KA"), machine("leto", "KL")
	for _, c := range []struct {
		name string
		a, b []Machine
	}{
		{
			name: "shared keys, shared names and no keys at once",
			a: []Machine{apollo, leto, machine("mini", "K1"), machine("studio", "K2"),
				machine("build-mac", "K3"), machine("box"), machine("only-a", "K4"), machine("pi", "K5")},
			b: []Machine{leto, apollo, machine("studio", "K1"), machine("mini", "K2"),
				machine("build-mac", "K6"), machine("box", "K7"), machine("only-b"), machine("pi")},
		},
		{
			name: "a name another of their machines uses, no keys here",
			a:    []Machine{apollo, machine("mini"), machine("studio", "K2")},
			b:    []Machine{leto, machine("mini", "K2")},
		},
		{
			name: "a name another of their machines uses, keys here",
			a:    []Machine{apollo, machine("mini", "K1"), machine("studio", "K2")},
			b:    []Machine{leto, machine("mini", "K2")},
		},
		{
			name: "a name another of their machines uses, no keys there",
			a:    []Machine{apollo, machine("mini", "K1"), machine("studio")},
			b:    []Machine{leto, machine("studio", "K1"), machine("mini")},
		},
		{
			name: "aliases",
			a:    []Machine{leto, machine("mini", "K1"), machine("mini-ts", "K1")},
			b:    []Machine{apollo, machine("mini", "K1")},
		},
		{
			name: "aliases with no name in common",
			a:    []Machine{leto, machine("mini", "K1"), machine("mini-ts", "K1")},
			b:    []Machine{apollo, machine("studio", "K1")},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, b := pair(c.a, c.b)
			check := func(side string, here, there Names, list []Machine) {
				for _, m := range list {
					s := from(m.Name)
					out := here.ToTheirs(s)
					if theirs := there.ToOwn(s); out != theirs {
						t.Errorf("%s: %q goes out as %q, but the other core makes %q of it", side, m.Name, out.Name, theirs.Name)
					}
					back := here.ToOwn(out).Name
					if back != m.Name && !sameMachine(list, back, m) {
						t.Errorf("%s: %q goes out as %q and comes back as %q", side, m.Name, out.Name, back)
					}
				}
			}
			check("A", a, b, c.a)
			check("B", b, a, c.b)
		})
	}
}

// sameMachine is whether list's machine called name shares a key with m.
func sameMachine(list []Machine, name string, m Machine) bool {
	return slices.ContainsFunc(list, func(o Machine) bool {
		return o.Name == name && slices.ContainsFunc(o.Keys, func(k string) bool { return slices.Contains(m.Keys, k) })
	})
}
