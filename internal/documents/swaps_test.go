package documents

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// swapState is a moment of an attack on compareOpened's checks, for a path of
// some folders and a file.
type swapState struct {
	phase int  // the phase under way
	left  uint // its lookups still to answer, a bit each
	links uint // the folders, and the file, that are links outside now, a bit each
}

// fewestSwaps returns how few swaps let the file outside through a check of a
// path with so many folders, over every order of the answers within each
// phase, and the steps that do it. A swap turns a folder into a link to an
// outside copy of it, or the file into a link to the one outside, or either
// back, and may come between any two answers. The open follows links. No
// change in a folder's attributes is seen, as SFTP's times are whole seconds,
// but the open file is told from the one in the tree.
//
// A phase is the set of what it looks up: a bit for each folder, from the root
// down, and the next for the file.
func fewestSwaps(folders int, phases []uint) (int, string) {
	file := uint(1) << folders
	// Everything reached with n swaps, then with n+1. The first phase
	// begins once the file is open, so its state is phase -1.
	now := map[swapState]string{{phase: -1, left: file}: ""}
	seen := map[swapState]bool{}
	for swaps := 0; len(now) > 0; swaps++ {
		next := map[swapState]string{}
		todo := make([]swapState, 0, len(now))
		for s := range now {
			todo = append(todo, s)
		}
		for len(todo) > 0 {
			s := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			if seen[s] {
				continue
			}
			seen[s] = true
			steps := now[s]
			if s.left == 0 {
				if s.phase+1 == len(phases) {
					return swaps, steps
				}
				s.phase++
				s.left = phases[s.phase]
				now[s] = steps
				todo = append(todo, s)
				continue
			}
			for i := range folders + 1 {
				to := s
				to.links ^= 1 << i
				if _, ok := next[to]; !ok {
					next[to] = steps + " swap-" + stepName(folders, i)
				}
			}
			for i := range folders + 1 {
				bit := uint(1) << i
				if s.left&bit == 0 {
					continue
				}
				// Below a link everything is the outside copy's.
				outside := s.links&(bit-1) != 0
				linked := s.links&bit != 0
				step := stepName(folders, i)
				var passes bool
				switch {
				case s.phase < 0:
					step, passes = "open", outside || linked
				case bit == file:
					passes = outside
				default:
					passes = outside || !linked
				}
				if !passes {
					continue
				}
				to := s
				to.left &^= bit
				if _, ok := now[to]; !ok {
					now[to] = steps + " " + step
				}
				todo = append(todo, to)
			}
		}
		now = next
	}
	return -1, ""
}

// stepName names element i of a path with so many folders.
func stepName(folders, i int) string {
	if i == folders {
		return "file"
	}
	return fmt.Sprintf("folder%d", i+1)
}

// modelPhases gives fewestSwaps' form of phases, for a path with so many
// folders. The open file's stat asks nothing about the path, but it is
// compared with what a look at the file gave, so one must come before it.
func modelPhases(t *testing.T, folders int, phases []checkPhase) []uint {
	t.Helper()
	all := uint(1)<<(folders+1) - 1
	var sets []uint
	if at := slices.Index(phases, statOpened); at < 0 || !slices.Contains(phases[:at], lookAll) {
		t.Fatalf("phases %v: the open file's stat doesn't come after a look at the file", phases)
	}
	for _, p := range phases {
		switch p {
		case lookFolders:
			sets = append(sets, all>>1)
		case lookAll:
			sets = append(sets, all)
		case statOpened:
		default:
			t.Fatalf("the model doesn't know phase %d", p)
		}
	}
	return sets
}

// The checks take each phase's answers in any order. They must be no easier to
// beat than a walk that asks for one element at a time, from the root down:
// the folders, the file, and the folders again.
func TestNoFewerSwapsBeatTheChecks(t *testing.T) {
	for folders := 1; folders <= 3; folders++ {
		var walk []uint
		for i := range folders + 1 {
			walk = append(walk, 1<<i)
		}
		walk = append(walk, walk[:folders]...)
		want, how := fewestSwaps(folders, walk)
		if want < 1 {
			t.Fatalf("%d folders: the walk is beaten by %d swaps, want some number", folders, want)
		}
		t.Logf("%d folders, the walk: %d swaps:%s", folders, want, how)
		got, how := fewestSwaps(folders, modelPhases(t, folders, checkPhases))
		t.Logf("%d folders, the checks: %d swaps:%s", folders, got, how)
		if got >= 0 && got < want {
			t.Errorf("%d folders: %d swaps beat the checks, fewer than the walk's %d:%s", folders, got, want, how)
		}
		// The model finds the hole in a check that looks up the file along
		// with the folders the first time.
		if got, how := fewestSwaps(folders, modelPhases(t, folders, []checkPhase{lookAll, statOpened, lookFolders})); got >= want || !strings.Contains(how, "file") {
			t.Errorf("%d folders: %d swaps beat one look before the stat, want fewer than %d", folders, got, want)
		}
	}
}
