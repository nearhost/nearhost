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
// what else is wrong.
func linkSays(l control.LinkInfo, now time.Time) []linkWords {
	other := printable(l.Machine)
	all := []linkWords{linkCalls(l, other, now)}
	if !l.Watch {
		all[0].detail += linkUnwatched
	}
	if l.KeysDiffer {
		says := "this machine and " + other + " have different push keys, so neither can push to the other's devices"
		all = append(all, linkWords{wrong: says, check: problem("Link push keys", levelFail, report.LinkKeysDiffer, says,
			"run `nearhost unlink` here, then link the two again")})
	}
	if ahead := time.Duration(l.ClockAhead) * time.Second; ahead != 0 {
		way := "ahead of"
		if ahead < 0 {
			ahead, way = -ahead, "behind"
		}
		rest := way + " this machine's, so an older notification can replace a newer one"
		all = append(all, linkWords{wrong: "the clock of " + other + " is " + rest, check: problem("Link clocks", levelWarn, report.LinkClocksDiffer,
			other+"'s clock is "+lasting(ahead)+" "+rest, "have both machines set their clocks from the internet")})
	}
	return all
}

// linkCalls is how this core and the other one, on the machine other, reach each
// other.
func linkCalls(l control.LinkInfo, other string, now time.Time) linkWords {
	w := linkWords{check: check{name: "Link"}}
	switch link.Standing(l.State) {
	case link.Unchecked:
		w.level, w.code, w.detail = levelInfo, report.DoctorNotChecked, "not checked yet, as Nearhost has just started"
	case link.Restarting:
		w.level, w.code, w.detail = levelInfo, report.LinkOtherLeft, "it said "+secondsAgo(now.Sub(l.Since))+" that it is restarting"
	case link.Stopped:
		w.level, w.code, w.detail = levelInfo, report.LinkOtherLeft, "it was stopped "+secondsAgo(now.Sub(l.Since))
	case link.NotAnswering:
		code, why, fix := linkReason(l.Reason, other)
		w.level, w.code, w.fix = levelWarn, code, fix
		w.detail = "no answer for " + lasting(now.Sub(l.Since)) + ": " + why
		w.wrong = "the Nearhost on " + other + " doesn't answer: " + why
	case link.OneWay:
		code, why, fix := linkReason(l.Reason, other)
		if link.Reason(l.Reason) == link.Unreachable {
			fix = "check what stands in the way in that direction, such as a firewall on " + other + ", and that its address leads to it from here"
		}
		w.level, w.code, w.fix = levelWarn, code, fix
		w.detail = "it called this machine " + secondsAgo(now.Sub(l.LastCalled)) + ", but this machine's calls to it have failed for " + lasting(now.Sub(l.Since)) + ": " + why
		w.wrong = "this machine's calls to " + other + " fail, though " + other + "'s reach this one: " + why
	default:
		w.detail = "answered " + secondsAgo(now.Sub(l.LastAnswered)) + ", notifications "
		switch {
		case l.InStep:
			w.detail += "in step"
		case !l.BehindSince.IsZero() && now.Sub(l.BehindSince) > behindAfter:
			w.level, w.code = levelWarn, report.LinkBehind
			w.detail += "out of step for " + lasting(now.Sub(l.BehindSince))
			w.wrong = "this machine doesn't have all that " + other + " shares"
			w.fix = "see why in core.log, here and on " + other
		default:
			w.detail += "not in step yet"
		}
	}
	return w
}

// linkReason is why calls to the machine other fail, as LinkInfo.Reason gives it,
// with what to do. One that a newer core gives is not known here.
func linkReason(reason, other string) (code report.Code, why, fix string) {
	switch link.Reason(reason) {
	case link.Unreachable:
		return report.LinkUnreachable, "it can't be reached",
			"check that " + other + " is on, that Nearhost runs there and that its address leads to it from here"
	case link.Certificate:
		return report.LinkCertificate, "its certificate can't be verified",
			"run `nearhost doctor` on " + other + ". If it has a new certificate authority since the two were linked, run `nearhost unlink` here, then link them again"
	case link.NotLinked:
		return report.LinkNotLinked, "it says that it isn't linked with this one any more",
			"run `nearhost unlink` here, then link the two again"
	case link.NotKnown:
		return report.LinkRefused, "what answers at its address doesn't know this Nearhost",
			"check that its address leads to " + other + ", and that Nearhost there is as new as this one"
	case link.TheirFile:
		return report.LinkRefused, "it can't use the file that holds its link",
			"run `nearhost doctor` on " + other + ", which names the file"
	case link.Refused:
		return report.LinkRefused, "what answers at its address isn't its Nearhost, or can't do what it is asked",
			"run `nearhost doctor` on " + other + ", and check that no other server answers at its address"
	}
	return report.LinkRefused, "the calls fail", "run `nearhost doctor` on " + other
}

// linkProblem is LinkInfo.Problem for l, which is linked.
func linkProblem(l control.LinkInfo) string {
	var out []string
	for _, w := range linkSays(l, linkNow()) {
		if w.wrong != "" {
			out = append(out, upperFirst(w.wrong)+". "+upperFirst(w.fix)+".")
		}
	}
	return strings.Join(out, " ")
}

// linkLine is the line of status that says how the link is. An error says that the
// file which holds it can't be used.
func linkLine(l *control.LinkInfo) string {
	if !l.Linked {
		return "Link: not known (" + printable(l.Problem) + ")"
	}
	all := linkSays(*l, linkNow())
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
