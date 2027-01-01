package link

import (
	"slices"
	"strings"

	"github.com/nearhost/nearhost/internal/notify"
)

// Machine is a machine as one core knows it. Keys are those of its SSH host
// keys that the core knows, which may not be all of them, each as its type and
// SHA256 fingerprint: "ssh-ed25519 SHA256:…".
type Machine struct {
	Name string   `json:"name"`
	Keys []string `json:"keys,omitempty"`
	// KeysUnknown is that the keys couldn't be had this time, so that those it had
	// before hold. It is for this core alone.
	KeysUnknown bool `json:"-"`
}

// Names translates the names of machines between this core and the other one,
// each of which names them in its own config. A list holds its core's own
// machine too.
//
// Machines sharing any key are one, and have the other list's name for it:
// the same name if that is one of the machine's, and otherwise the first
// listed. So a name comes back as it left, except where two names of one list
// are for machines that share a key with one of the other list's, even when
// they share none with each other: it may then come back as the other of them.
//
// Machines of one name that share no key are two when both have a key of one
// type, or when the namesake shares a key with some other machine of the
// name's own list. Keys of different types say nothing: a server has several,
// and each core may know another of them. The name of two such gains the
// machine it came from, as in "mini (leto)", and loses it on the way back.
// Otherwise a name stays as it is.
//
// A machine the user called "mini (leto)" is taken for itself, and a made-up
// name spelled the same is read as it.
type Names struct {
	own, theirs        []Machine
	ownHost, theirHost string
}

// NewNames translates between own, the machines of this core, which is on
// ownHost, and theirs, those of the core on theirHost.
func NewNames(own, theirs []Machine, ownHost, theirHost string) Names {
	return Names{own: own, theirs: theirs, ownHost: ownHost, theirHost: theirHost}
}

// ToOwn is a source the other core names, as this core has it.
func (n Names) ToOwn(s notify.Source) notify.Source {
	return translate(s, n.theirs, n.own, n.theirHost, n.ownHost)
}

// ToTheirs is a source this core names, as the other core has it: what its
// ToOwn makes of it.
func (n Names) ToTheirs(s notify.Source) notify.Source {
	return translate(s, n.own, n.theirs, n.ownHost, n.theirHost)
}

// translate takes s from the names of from, the list of the core on fromHost,
// to those of to. A token's name is not a machine's, and stays.
func translate(s notify.Source, from, to []Machine, fromHost, toHost string) notify.Source {
	if s.Kind == notify.FromToken {
		return s
	}
	if name, ok := across(s.Name, from, to, fromHost); ok {
		s.Name = name
		return s
	}
	// Not a name from's core has: it may be one made up there for a machine of
	// to, which goes back to being that machine's.
	if base, cut := strings.CutSuffix(s.Name, " ("+toHost+")"); cut {
		if made, ok := across(base, to, from, toHost); ok && made == s.Name {
			s.Name = base
		}
	}
	return s
}

// across is what the core with the list to calls the machine that from, the
// list of the core on fromHost, calls name; false when from has no such name.
func across(name string, from, to []Machine, fromHost string) (string, bool) {
	m, ok := named(from, name)
	if !ok {
		return "", false
	}
	namesake, taken := named(to, name)
	if taken && shareKey(m, namesake) {
		return name, true
	}
	if i := slices.IndexFunc(to, func(o Machine) bool { return shareKey(m, o) }); i >= 0 {
		return to[i].Name, true
	}
	another := func(o Machine) bool { return shareKey(namesake, o) }
	if taken && (shareKeyType(m, namesake) || slices.ContainsFunc(from, another)) {
		return name + " (" + fromHost + ")", true
	}
	return name, true
}

// named is the machine in list called name.
func named(list []Machine, name string) (Machine, bool) {
	i := slices.IndexFunc(list, func(m Machine) bool { return m.Name == name })
	if i < 0 {
		return Machine{}, false
	}
	return list[i], true
}

// shareKey is whether a and b have a host key in common.
func shareKey(a, b Machine) bool {
	return slices.ContainsFunc(a.Keys, func(k string) bool { return slices.Contains(b.Keys, k) })
}

// shareKeyType is whether a and b each have a key of one type.
func shareKeyType(a, b Machine) bool {
	return slices.ContainsFunc(a.Keys, func(k string) bool {
		kind, _, _ := strings.Cut(k, " ")
		return slices.ContainsFunc(b.Keys, func(o string) bool { return strings.HasPrefix(o, kind+" ") })
	})
}
