package notify

import (
	"math"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

// A source may send this many notifications in any limitWindow, and each of
// its apps this many of them.
const (
	limitWindow    = 5 * time.Minute
	limitPerApp    = 30
	limitPerSource = 100
)

// RetryAfter is how many seconds the sender of a notification that err refused
// must wait before it tries again, or 0 when err isn't about a limit.
func RetryAfter(err error) int {
	m, ok := report.As(err)
	if !ok || m.Code != report.NotifyLimited {
		return 0
	}
	seconds, _ := m.Data["seconds"].(int)
	return max(seconds, 1)
}

// overLimit is the error for a notification that has to wait for so long.
func overLimit(left time.Duration) error {
	seconds := int(math.Ceil(left.Seconds()))
	return report.Errorf(report.NotifyLimited, "Too many notifications in 5 minutes; try again in %d s.", seconds).With("seconds", seconds)
}

// sender is what a limit counts by: one app of a source, or all of it.
type sender struct {
	source Source
	app    string
	all    bool // every app; app is then ""
}

// limiter counts what each sender sent, in sliding windows. It is not safe for
// concurrent use.
type limiter struct {
	sent  map[sender][]time.Time // oldest first
	swept time.Time
}

func newLimiter() *limiter { return &limiter{sent: map[sender][]time.Time{}} }

// allow counts a notification from app of src, made now. If a limit is reached
// it counts nothing and returns how long until the notification would pass;
// otherwise it returns 0.
func (l *limiter) allow(src Source, app string, now time.Time) time.Duration {
	l.sweep(now)
	one, all := sender{source: src, app: app}, sender{source: src, all: true}
	wait := max(l.wait(one, limitPerApp, now), l.wait(all, limitPerSource, now))
	if wait == 0 {
		l.sent[one] = append(l.sent[one], now)
		l.sent[all] = append(l.sent[all], now)
	}
	return wait
}

// wait is how long until who may send again under a limit of n, or 0 if it
// may now.
func (l *limiter) wait(who sender, n int, now time.Time) time.Duration {
	sent := inWindow(l.sent[who], now)
	if len(sent) < n {
		return 0
	}
	return sent[len(sent)-n].Add(limitWindow).Sub(now)
}

// sweep forgets what has left the window, and senders with nothing in it, at
// most once a minute.
func (l *limiter) sweep(now time.Time) {
	if now.Sub(l.swept) < time.Minute {
		return
	}
	l.swept = now
	for who, sent := range l.sent {
		if sent = inWindow(sent, now); len(sent) == 0 {
			delete(l.sent, who)
		} else {
			l.sent[who] = sent
		}
	}
}

// inWindow is the part of sent that still counts now.
func inWindow(sent []time.Time, now time.Time) []time.Time {
	for len(sent) > 0 && now.Sub(sent[0]) >= limitWindow {
		sent = sent[1:]
	}
	return sent
}
