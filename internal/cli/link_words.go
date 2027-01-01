package cli

import (
	"strings"
	"time"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/report"
)

// linkNow is the time that how long ago is told from; tests stop it.
var linkNow = time.Now

// behindAfter is how long the two linked cores may take to share what there is
// before it is a fault: two checks.
const behindAfter = time.Minute

// answerHolds is how long an answer of the other core says how the link is: three
// checks.
const answerHolds = 90 * time.Second

// linkPlace is what the words call this core and its machine, by where they are
// read.
type linkPlace struct {
	machine string // "this machine" or its name
	on      string // after "Run `nearhost doctor`"
	from    string // after "its address leads to it"
}

// linkHere is for what is read on this machine, as status and doctor are.
var linkHere = linkPlace{machine: "this machine", on: "here", from: "from here"}

// linkOn is for what is read on any device, as LinkInfo.Problem is. This core's
// machine is called own.
func linkOn(own string) linkPlace {
	own = printable(own)
	return linkPlace{machine: own, on: "on " + own, from: "from " + own}
}

// linkUnwatched follows what is said of a link that the user isn't told about: it
// is easy to forget.
const linkUnwatched = "; the watch is off"

// linkWords is one thing to say of the link to another core, in the words that
// status, doctor and LinkInfo.Problem share: the check's detail and its fix.
type linkWords struct {
	check
	// wrong is the detail as a sentence with no time in it, or "" when nothing is
	// wrong.
	wrong string
}

// linkSays is what to say of l, which is linked, at the time now. How the two call
// each other comes first, in words that follow the other machine's name, and then
// what else is wrong. at is where it is read.
func linkSays(l control.LinkInfo, now time.Time, at linkPlace) []linkWords {
	other := printable(l.Machine)
	all := []linkWords{linkCalls(l, other, now, at)}
	if !l.Watch {
		all[0].detail += linkUnwatched
	}
	if l.KeysDiffer {
		says := at.machine + " and " + other + " have different push keys, so neither can push to the other's devices"
		all = append(all, linkWords{wrong: "the cores on " + says, check: problem("Link push keys", levelFail, report.LinkKeysDiffer, says,
			linkAgain(at))})
	}
	if ahead := time.Duration(l.ClockAhead) * time.Second; ahead != 0 {
		way := "ahead of"
		if ahead < 0 {
			ahead, way = -ahead, "behind"
		}
		rest := way + " " + at.machine + "'s, so an older notification can replace a newer one"
		all = append(all, linkWords{wrong: "the clock of " + other + " is " + rest, check: problem("Link clocks", levelWarn, report.LinkClocksDiffer,
			other+"'s clock is "+lasting(ahead)+" "+rest, "have both machines set their clocks from the internet")})
	}
	return all
}

// linkCalls is how this core and the other one, on the machine other, reach each
// other.
func linkCalls(l control.LinkInfo, other string, now time.Time, at linkPlace) linkWords {
	w := linkWords{check: check{name: "Link"}}
	switch link.Standing(l.State) {
	case link.Unchecked:
		w.level, w.code, w.detail = levelInfo, report.DoctorNotChecked, "not checked yet"
	case link.Restarting:
		w.level, w.code, w.detail = levelInfo, report.LinkOtherLeft, "it said "+secondsAgo(now.Sub(l.Since))+" that it is restarting"
	case link.Stopped:
		w.level, w.code, w.detail = levelInfo, report.LinkOtherLeft, "it was stopped "+secondsAgo(now.Sub(l.Since))
	case link.NotAnswering:
		code, why, fix := linkReason(l.Reason, other, at)
		w.level, w.code, w.fix = levelWarn, code, fix
		w.detail = "no answer for " + lasting(now.Sub(l.Since)) + ": " + why
		w.wrong = "the Nearhost on " + other + " doesn't answer: " + why
	case link.OneWay:
		code, why, fix := linkReason(l.Reason, other, at)
		if link.Reason(l.Reason) == link.Unreachable {
			fix = "check what stands in the way in that direction, such as a firewall on " + other + ", and that its address leads to it " + at.from
		}
		w.level, w.code, w.fix = levelWarn, code, fix
		w.detail = "it called " + at.machine + " " + secondsAgo(now.Sub(l.LastCalled)) + ", but " + at.machine + "'s calls to it have failed for " + lasting(now.Sub(l.Since)) + ": " + why
		w.wrong = "calls from " + at.machine + " to " + other + " fail, though " + other + "'s reach " + at.machine + ": " + why
	default:
		if age := now.Sub(l.LastAnswered); age > answerHolds {
			// The machine slept, or the loop that checks doesn't run.
			w.level, w.code, w.detail = levelInfo, report.DoctorNotChecked, "last answered "+secondsAgo(age)+", and not checked since"
			return w
		}
		w.detail = "answered " + secondsAgo(now.Sub(l.LastAnswered)) + ", notifications "
		switch {
		case l.InStep:
			w.detail += "in step"
		case !l.BehindSince.IsZero() && now.Sub(l.BehindSince) > behindAfter:
			why, fix := linkLag(l.BehindReason, other, at)
			w.level, w.code, w.fix = levelWarn, report.LinkBehind, fix
			w.detail += "out of step for " + lasting(now.Sub(l.BehindSince)) + ": " + why
			w.wrong = "the Nearhost on " + at.machine + " doesn't have all that " + other + " shares: " + why
		default:
			w.detail += "not in step yet"
		}
	}
	return w
}

// linkAgain is what to do about a link that can't be mended.
func linkAgain(at linkPlace) string {
	return "run `nearhost unlink` " + at.on + ", then link the two again"
}

// linkLag is why this core lacks some of what the one on other shares, as
// LinkInfo.BehindReason gives it, with what to do.
func linkLag(reason, other string, at linkPlace) (why, fix string) {
	switch link.Lag(reason) {
	case link.CutOff:
		return "not all that it shares arrives",
			"check the network between the two and any proxy in front of " + other + ", as long answers are cut off or come too slowly"
	case link.TheirState:
		return "it can't read all that it shares", "run `nearhost doctor` on " + other + ". If it names no file, core.log there says why"
	case link.Unusable:
		return at.machine + " can't use what " + other + " shares", "update Nearhost " + at.on + " and on " + other + " to the same release"
	case link.NotSaved:
		return at.machine + " can't save what " + other + " shares", "run `nearhost doctor` " + at.on + ", and check that the disk isn't full"
	case link.OwnState:
		return at.machine + " can't read all that it shares itself", "run `nearhost doctor` " + at.on + ". If it names no file, core.log " + at.on + " says why"
	case link.TooLong:
		return "its answer is longer than " + at.machine + " takes",
			"check that no other server answers at the address of " + other + ", and update Nearhost " + at.on + " and on " + other + " to the same release"
	case link.TheirSize:
		return "it shares more than fits in an answer, without any notifications", linkLess("on "+other)
	case link.OwnSize:
		return at.machine + " shares more than fits in an answer, without any notifications", linkLess(at.on)
	case link.Busy:
		return "more comes each time it is taken", "find what sends notifications on " + other + " without a pause, and stop it"
	}
	return "not all of it can be taken", "run `nearhost doctor` " + at.on + " and on " + other
}

// linkLess is what to do when a core shares too much: only its notifications are
// left out by themselves.
func linkLess(on string) string {
	return "remove what is no longer used " + on + ": paired devices, senders' tokens and servers"
}

// linkReason is why calls to the machine other fail, as LinkInfo.Reason gives it,
// with what to do. One that a newer core gives is not known here.
func linkReason(reason, other string, at linkPlace) (code report.Code, why, fix string) {
	switch link.Reason(reason) {
	case link.Unreachable:
		return report.LinkUnreachable, "it can't be reached",
			"check that " + other + " is on, that Nearhost runs there and that its address leads to it " + at.from
	case link.Certificate:
		return report.LinkCertificate, "its certificate can't be verified",
			"run `nearhost doctor` on " + other + ". If it has a new certificate authority since the two were linked, run `nearhost unlink` " + at.on + ", then link them again"
	case link.NotLinked:
		return report.LinkNotLinked, "it says that it isn't linked with " + at.machine + " any more", linkAgain(at)
	case link.NotKnown:
		return report.LinkRefused, "what answers at its address doesn't know " + at.machine + "'s Nearhost",
			"check that its address leads to " + other + ", and that Nearhost there is as new as " + at.on
	case link.TheirFile:
		return report.LinkRefused, "it can't use the file that holds its link",
			"run `nearhost doctor` on " + other + ", which names the file"
	case link.Refused:
		return report.LinkRefused, "what answers at its address isn't its Nearhost, or can't do what it is asked",
			"run `nearhost doctor` on " + other + ", and check that no other server answers at its address"
	}
	return report.LinkRefused, "the calls fail", "run `nearhost doctor` on " + other
}

// linkProblem is LinkInfo.Problem for l, which is linked, from the core on the
// machine own. The app on a phone shows it, so it names the machine.
func linkProblem(l control.LinkInfo, own string) string {
	var out []string
	for _, w := range linkSays(l, linkNow(), linkOn(own)) {
		if w.wrong != "" {
			out = append(out, upperFirst(w.wrong)+". "+upperFirst(w.fix)+".")
		}
	}
	return strings.Join(out, " ")
}

// linkFileProblem is LinkInfo.Problem when the file of the core on the machine own
// can't be used.
func linkFileProblem(own string) string { return linkFileSays(linkOn(own)) }

func linkFileSays(at linkPlace) string {
	return "Nearhost " + at.on + " can't read or understand the file that holds the link to another core. " +
		"Run `nearhost doctor` " + at.on + ", which names the file to repair, or `nearhost unlink` and then link the two again."
}

// linkLine is the line of status that says how the link is. One that isn't linked
// has a file that can't be used.
func linkLine(l *control.LinkInfo) string {
	if !l.Linked {
		return "Link: not known (" + linkFileSays(linkHere) + ")"
	}
	all := linkSays(*l, linkNow(), linkHere)
	line := "Link: " + printable(l.Machine) + " (" + all[0].detail + ")"
	for _, w := range all[1:] {
		line += " (warning: " + w.detail + ")"
	}
	return line
}

// lasting is how long d is, in the largest whole unit, and a second at least.
func lasting(d time.Duration) string {
	if d < time.Minute {
		return plural(max(int(d/time.Second), 1), "second")
	}
	return strings.TrimSuffix(ago(d), " ago")
}

// secondsAgo is ago, to the second within a minute.
func secondsAgo(d time.Duration) string {
	if d < time.Second {
		return "just now"
	}
	return lasting(d) + " ago"
}
