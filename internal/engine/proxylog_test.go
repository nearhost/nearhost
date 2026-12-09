package engine

import (
	"testing"

	"github.com/nearhost/nearhost/internal/config"
)

// A proxy log line's event keeps the raw line in Message, for the TUI and
// core.log, and carries the plain form and the level for clients that show
// the line as it is.
func TestProxyLogEventsCarryPlainLine(t *testing.T) {
	h := newHarness(t, &config.Config{})
	events, unsubscribe := h.eng.Events().Subscribe(16)
	defer unsubscribe()

	access := `{"level":"info","ts":1.5,"logger":"http.log.access.nearhost","msg":"handled request",` +
		`"request":{"method":"GET","host":"web.test","uri":"/a?b=1"},"duration":0.0123,"size":18,"status":200,"nearhost_alias":"web.test"}`
	failed := `{"level":"error","ts":1.5,"logger":"http.handlers.nearhost_down","msg":"dial tcp [::1]:7480: connect: connection refused",` +
		`"request":{"method":"GET","host":"web.test","uri":"/"},"status":502}`
	h.eng.proxyLog("web.test", access)
	h.eng.proxyLog("", failed)
	h.eng.proxyLog("", "127.0.0.1:5174: bind: address already in use")

	want := []Event{
		{Project: "web.test", Message: access, Plain: "GET /a?b=1 200 in 12ms", Level: "info"},
		{Message: failed, Plain: "error: dial tcp [::1]:7480: connect: connection refused (GET / 502)", Level: "error"},
		{Message: "127.0.0.1:5174: bind: address already in use", Plain: "127.0.0.1:5174: bind: address already in use"},
	}
	for _, w := range want {
		ev := <-events
		if ev.Project != w.Project || ev.Message != w.Message || ev.Plain != w.Plain || ev.Level != w.Level {
			t.Errorf("event = %+v, want Project %q Message %q Plain %q Level %q", ev, w.Project, w.Message, w.Plain, w.Level)
		}
	}
}
