package notify

import (
	"regexp"
	"strings"
	"testing"

	"github.com/nearhost/nearhost/internal/report"
)

// wantInvalid fails the test unless err is a notify.invalid report.
func wantInvalid(t *testing.T, err error) {
	t.Helper()
	m, ok := report.As(err)
	if !ok || m.Code != report.NotifyInvalid {
		t.Fatalf("err = %v, want a %s error", err, report.NotifyInvalid)
	}
}

func TestClean(t *testing.T) {
	long := func(s string, n int) string { return strings.Repeat(s, n) }
	tests := []struct {
		name string
		in   Input
		// want checks the cleaned input; nil means Clean must refuse it.
		want func(Input) bool
	}{
		{"empty title", Input{Title: ""}, nil},
		{"title of spaces and controls", Input{Title: " \t\x00\x1b\r\n "}, nil},
		{"title of only joiners", Input{Title: "\u200d\u200c \u200d"}, nil},
		{"title of only invisible characters", Input{Title: "\ufe0f\u034f\u3164\u115f\u1160\uffa0"}, nil},
		{"title with a variation selector", Input{Title: "\u2764\ufe0f"}, func(o Input) bool { return o.Title == "\u2764\ufe0f" }},
		{"title with a joined emoji", Input{Title: "👩\u200d💻"}, func(o Input) bool { return o.Title == "👩\u200d💻" }},
		{"long title", Input{Title: long("a", 201)}, func(o Input) bool { return o.Title == long("a", 199)+"…" }},
		{"title at the limit", Input{Title: long("é", 200)}, func(o Input) bool { return o.Title == long("é", 200) }},
		{"long body", Input{Title: "t", Body: long("é", 4001)}, func(o Input) bool { return o.Body == long("é", 3999)+"…" }},
		{"body at the limit", Input{Title: "t", Body: long("é", 4000)}, func(o Input) bool { return o.Body == long("é", 4000) }},
		{"escape in title", Input{Title: "a\x1b[31mb"}, func(o Input) bool { return o.Title == "a[31mb" }},
		{"body keeps lines", Input{Title: "t", Body: "one\r\ntwo\n\tthree\x1b"}, func(o Input) bool { return o.Body == "one\ntwo\n\tthree" }},
		{"one-line app and key", Input{Title: "t", App: " back\nup ", Key: " a\x00b "}, func(o Input) bool { return o.App == "back up" && o.Key == "ab" }},
		{"long app and key", Input{Title: "t", App: long("é", 65), Key: long("k", 65)}, func(o Input) bool { return o.App == long("é", 64) && o.Key == long("k", 64) }},
		{"https link", Input{Title: "t", Link: "https://x.dev/a"}, func(o Input) bool { return o.Link == "https://x.dev/a" }},
		{"http link with port", Input{Title: "t", Link: "http://192.168.77.5:8080/"}, func(o Input) bool { return o.Link == "http://192.168.77.5:8080/" }},
		{"app path", Input{Title: "t", Link: "/projects/shop"}, func(o Input) bool { return o.Link == "/projects/shop" }},
		{"link of 2048", Input{Title: "t", Link: "/" + long("a", 2047)}, func(o Input) bool { return len(o.Link) == 2048 }},
		{"link over 2048", Input{Title: "t", Link: "/" + long("a", 2048)}, nil},
		{"javascript link", Input{Title: "t", Link: "javascript:alert(1)"}, nil},
		{"protocol-relative link", Input{Title: "t", Link: "//evil.dev"}, nil},
		{"backslash link", Input{Title: "t", Link: `/\evil.dev`}, nil},
		{"tab hiding a second slash", Input{Title: "t", Link: "/\t/evil.dev"}, nil},
		{"link with a user", Input{Title: "t", Link: "https://user:pw@x.dev"}, nil},
		{"ftp link", Input{Title: "t", Link: "ftp://x"}, nil},
		{"bare host", Input{Title: "t", Link: "x.dev"}, nil},
		{"link with no host", Input{Title: "t", Link: "https:///a"}, nil},
		{"Cyrillic host", Input{Title: "t", Link: "https://\u0430pple.com/"}, nil},
		{"dotted capital I in host", Input{Title: "t", Link: "https://g\u0130thub.com/"}, nil},
		{"percent-encoded Cyrillic host", Input{Title: "t", Link: "https://%D0%B0pple.com/"}, nil},
		{"percent-encoded dotted I host", Input{Title: "t", Link: "https://g%C4%B0thub.com/"}, nil},
		{"punycode host", Input{Title: "t", Link: "https://xn--pple-43d.com/"}, func(o Input) bool { return o.Link == "https://xn--pple-43d.com/" }},
		{"IPv4 host and port", Input{Title: "t", Link: "http://127.0.0.1:80/"}, func(o Input) bool { return o.Link == "http://127.0.0.1:80/" }},
		{"IPv6 host", Input{Title: "t", Link: "http://[::1]/a"}, func(o Input) bool { return o.Link == "http://[::1]/a" }},
		{"host and port", Input{Title: "t", Link: "https://X.dev:8443/"}, func(o Input) bool { return o.Link == "https://X.dev:8443/" }},
		{"non-ASCII path", Input{Title: "t", Link: "https://x.dev/café"}, func(o Input) bool { return o.Link == "https://x.dev/café" }},
		{"no priority", Input{Title: "t"}, func(o Input) bool { return o.Priority == Normal }},
		{"low priority", Input{Title: "t", Priority: Low}, func(o Input) bool { return o.Priority == Low }},
		{"high priority", Input{Title: "t", Priority: High}, func(o Input) bool { return o.Priority == High }},
		{"unknown priority", Input{Title: "t", Priority: "urgent"}, nil},
		{"app nearhost", Input{Title: "t", App: "nearhost"}, nil},
		{"app NEARHOST", Input{Title: "t", App: "NEARHOST"}, nil},
		{"app Nearhost with spaces", Input{Title: "t", App: " Nearhost "}, nil},
		{"app Nearhost with a joiner", Input{Title: "t", App: "Near\u200dhost"}, nil},
		{"app Nearhost with a non-joiner", Input{Title: "t", App: "\u200cNearhost"}, nil},
		{"app Nearhost spaced out", Input{Title: "t", App: "Near \u00a0host"}, nil},
		{"app Nearhost with a variation selector", Input{Title: "t", App: "Near\ufe0fhost"}, nil},
		{"app Nearhost with a grapheme joiner", Input{Title: "t", App: "Near\u034fhost"}, nil},
		{"app Nearhost with a Hangul filler", Input{Title: "t", App: "Near\u3164host"}, nil},
		{"app Nearhost with a choseong filler", Input{Title: "t", App: "Near\u115fhost"}, nil},
		{"app Nearhost with a jungseong filler", Input{Title: "t", App: "Near\u1160host"}, nil},
		{"app Nearhost with a halfwidth filler", Input{Title: "t", App: "Near\uffa0host"}, nil},
		{"app like Nearhost", Input{Title: "t", App: "nearhost-ci"}, func(o Input) bool { return o.App == "nearhost-ci" }},
		{"given id", Input{Title: "t", ID: "a.B_c:9-z"}, func(o Input) bool { return o.ID == "a.B_c:9-z" }},
		{"id of 64", Input{Title: "t", ID: long("a", 64)}, func(o Input) bool { return o.ID == long("a", 64) }},
		{"id of 65", Input{Title: "t", ID: long("a", 65)}, nil},
		{"id with a space", Input{Title: "t", ID: "a b"}, nil},
		{"id with a slash", Input{Title: "t", ID: "a/b"}, nil},
		{"id with a newline", Input{Title: "t", ID: "a\n"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Clean(tt.in)
			if tt.want == nil {
				wantInvalid(t, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !tt.want(got) {
				t.Errorf("Clean(%+v) = %+v", tt.in, got)
			}
		})
	}
}

func TestCleanMakesAnID(t *testing.T) {
	a, err := Clean(Input{Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Clean(Input{Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	hex32 := regexp.MustCompile(`^[0-9a-f]{32}$`)
	if !hex32.MatchString(a.ID) || !hex32.MatchString(b.ID) || a.ID == b.ID {
		t.Errorf("IDs %q and %q, want two different 32-hex IDs", a.ID, b.ID)
	}
}
