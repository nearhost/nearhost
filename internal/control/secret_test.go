package control

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

// A Secret reads every JSON string as encoding/json reads it into a string,
// escapes and all, and writes it back as the same string.
func TestSecretRoundTripsLikeAString(t *testing.T) {
	for _, raw := range []string{
		`""`,
		`"plain"`,
		`"quote \" backslash \\ slash \/ controls \b\f\n\r\t"`,
		`"é中😀"`,
		`"lone \uD800 half, \uDC00 other half, \uD800A not a pair"`,
		`"é and 中 as they are"`,
	} {
		var want string
		if err := json.Unmarshal([]byte(raw), &want); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		var s Secret
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if string(s.Bytes()) != want {
			t.Errorf("%s decoded to %q, want %q", raw, s.Bytes(), want)
		}
		out, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var back string
		if err := json.Unmarshal(out, &back); err != nil || back != want {
			t.Errorf("%s: marshalled to %s, which reads as %q, %v", raw, out, back, err)
		}
	}
}

// Bytes that are not valid UTF-8 are kept as they came, and written back as
// U+FFFD, so what MarshalJSON writes is always valid JSON.
func TestSecretKeepsInvalidUTF8(t *testing.T) {
	raw := []byte("\"a\xffb\xc3\"")
	var s Secret
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	if want := "a\xffb\xc3"; string(s.Bytes()) != want {
		t.Fatalf("decoded to %q, want the bytes kept, %q", s.Bytes(), want)
	}
	out, err := s.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(out) || !utf8.Valid(out) {
		t.Fatalf("MarshalJSON wrote %q, which is not valid UTF-8 JSON", out)
	}
	var back string
	if err := json.Unmarshal(out, &back); err != nil || back != "a\ufffdb\ufffd" {
		t.Fatalf("%s reads as %q, %v, want each bad byte as U+FFFD", out, back, err)
	}
}

// Anything but a JSON string is refused, in words that hold none of it.
func TestSecretRefusesWhatIsNotAString(t *testing.T) {
	for _, raw := range []string{`hunter2`, `12`, `"unended`, `"bad \x escape"`, `"short \u12"`, `"\u12zz"`, "\"raw \x01 control\"", `"trailing \"`} {
		var s Secret
		err := s.UnmarshalJSON([]byte(raw))
		if err == nil {
			t.Errorf("%s was taken", raw)
			continue
		}
		if err != errNotASecret || s.Bytes() != nil {
			t.Errorf("%s: %v, %q, want errNotASecret and no bytes", raw, err, s.Bytes())
		}
	}
	var s Secret
	if err := json.Unmarshal([]byte(`null`), &s); err != nil || s.Bytes() != nil {
		t.Errorf("null = %q, %v, want an empty Secret", s.Bytes(), err)
	}
}

// No fmt verb shows a Secret, alone or in a struct.
func TestSecretNeverPrints(t *testing.T) {
	const pw = "hunter2-never-print"
	s := NewSecret([]byte(pw))
	body := InstallKeyBody{SSHHost: "build", Fingerprint: "SHA256:abc", Password: s}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		for _, v := range []any{s, &s, body, &body} {
			if got := fmt.Sprintf(verb, v); strings.Contains(got, pw) || strings.Contains(got, fmt.Sprintf("%x", pw)) {
				t.Errorf("%s of %T shows the password: %s", verb, v, got)
			}
		}
	}
}

// Zero overwrites the bytes the Secret holds, which are the caller's.
func TestSecretZero(t *testing.T) {
	b := []byte("hunter2")
	s := NewSecret(b)
	s.Zero()
	if string(b) != "\x00\x00\x00\x00\x00\x00\x00" {
		t.Errorf("after Zero the bytes are %q", b)
	}
}

// An install-key body that is not the route's JSON is refused without
// quoting it, and reaches nothing.
func TestInstallKeyBadBodyIsNotQuoted(t *testing.T) {
	b := newActionFake()
	c := dial(t, serve(t, b))
	for _, body := range []string{
		`{"sshHost":"build","fingerprint":"SHA256:abc","password":hunter2-never-print}`,
		`{"sshHost":"build","fingerprint":"SHA256:abc","password":"hunter2-never-print\x"}`,
		`{"sshHost":"build","fingerprint":"SHA256:abc","password":"hunter2-never-print"`,
	} {
		code, resp, err := c.send(t.Context(), http.MethodPost, "/v1/setup/ssh/install-key", []byte(body), true)
		if err != nil || code != http.StatusBadRequest {
			t.Fatalf("%s = %d, %v, want 400", body, code, err)
		}
		if strings.Contains(string(resp), "hunter2") || strings.Contains(string(resp), "never") {
			t.Errorf("the refusal quotes the body: %s", resp)
		}
	}
	if got := b.recorded(); len(got) != 0 {
		t.Fatalf("the backend was called: %q", got)
	}
}

// readInstallKey refuses a body longer than an action takes.
func TestInstallKeyLongBody(t *testing.T) {
	long := `{"sshHost":"` + strings.Repeat("a", maxActionBody) + `"}`
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/setup/ssh/install-key", strings.NewReader(long))
	if _, ok := readInstallKey(rec, r); ok || rec.Code != http.StatusBadRequest {
		t.Fatalf("a long body = %v %d, want refused with 400", ok, rec.Code)
	}
}
