package control

import (
	"errors"
	"fmt"
	"io"
	"unicode/utf16"
	"unicode/utf8"
)

// Secret is a password as a request body carries it: a JSON string, held as
// bytes so that it can be zeroed once used, which a Go string cannot be. It
// never prints: fmt shows any Secret as [secret]. Only MarshalJSON gives its
// value, for the client that sends it.
type Secret struct{ b []byte }

// errNotASecret is what decoding a value that is not a JSON string as a
// Secret gives. It says nothing of the value.
var errNotASecret = errors.New("the password is not a JSON string")

// secretShown is how a Secret prints.
const secretShown = "[secret]"

// NewSecret returns a Secret that holds b itself, not a copy, so zeroing b
// zeroes the Secret too.
func NewSecret(b []byte) Secret { return Secret{b} }

// Bytes returns the password. The slice is the Secret's own: zeroing it
// zeroes the Secret.
func (s Secret) Bytes() []byte { return s.b }

// Zero overwrites the password with zeros.
func (s Secret) Zero() { clear(s.b) }

// String returns [secret], never the password.
func (s Secret) String() string { return secretShown }

// GoString returns [secret], never the password.
func (s Secret) GoString() string { return secretShown }

// Format prints [secret] for every verb, so no fmt verb shows the password.
func (s Secret) Format(f fmt.State, _ rune) { io.WriteString(f, secretShown) }

// MarshalJSON returns the password as a JSON string, which is always valid
// UTF-8: a byte that is not part of valid UTF-8 is written as \ufffd, as
// encoding/json writes a string's. Such a password cannot be sent whole;
// one typed in a form, the only kind a client sends, is valid UTF-8.
func (s Secret) MarshalJSON() ([]byte, error) {
	const hex = "0123456789abcdef"
	out := make([]byte, 0, len(s.b)+2)
	out = append(out, '"')
	for i := 0; i < len(s.b); {
		c := s.b[i]
		switch {
		case c == '"' || c == '\\':
			out = append(out, '\\', c)
		case c < 0x20:
			out = append(out, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		case c < utf8.RuneSelf:
			out = append(out, c)
		default:
			r, n := utf8.DecodeRune(s.b[i:])
			if r == utf8.RuneError && n == 1 {
				out = append(out, `\ufffd`...)
			} else {
				out = append(out, s.b[i:i+n]...)
			}
			i += n
			continue
		}
		i++
	}
	return append(out, '"'), nil
}

// UnmarshalJSON decodes a JSON string into the Secret's bytes, without
// making a Go string of it on the way. The bytes are a new slice, never
// longer than data, so they are not copied as they grow. Escapes are read
// as encoding/json reads them, but bytes that are not valid UTF-8 are kept
// as they are, where encoding/json would make them U+FFFD: the password is
// the bytes the client sent. JSON null leaves the Secret empty. An error
// says nothing of the value.
func (s *Secret) UnmarshalJSON(data []byte) error {
	s.Zero()
	s.b = nil
	if string(data) == "null" {
		return nil
	}
	if len(data) < 2 || data[0] != '"' || data[len(data)-1] != '"' {
		return errNotASecret
	}
	in := data[1 : len(data)-1]
	out := make([]byte, 0, len(in))
	fail := func() error {
		clear(out[:cap(out)])
		return errNotASecret
	}
	for i := 0; i < len(in); i++ {
		c := in[i]
		switch {
		case c == '"' || c < 0x20:
			return fail()
		case c != '\\':
			out = append(out, c)
			continue
		}
		i++
		if i >= len(in) {
			return fail()
		}
		switch in[i] {
		case '"', '\\', '/':
			out = append(out, in[i])
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			r, ok := hex4(in[i+1:])
			if !ok {
				return fail()
			}
			i += 4
			if utf16.IsSurrogate(r) {
				// A pair is \uD8xx\uDCxx; a lone half is U+FFFD, as
				// encoding/json reads it.
				lo, ok := rune(-1), false
				if len(in) > i+2 && in[i+1] == '\\' && in[i+2] == 'u' {
					lo, ok = hex4(in[i+3:])
				}
				if both := utf16.DecodeRune(r, lo); ok && both != utf8.RuneError {
					r = both
					i += 6
				} else {
					r = utf8.RuneError
				}
			}
			out = utf8.AppendRune(out, r)
		default:
			return fail()
		}
	}
	s.b = out
	return nil
}

// hex4 reads the four hex digits that b begins with.
func hex4(b []byte) (rune, bool) {
	if len(b) < 4 {
		return 0, false
	}
	var r rune
	for _, c := range b[:4] {
		switch {
		case '0' <= c && c <= '9':
			c -= '0'
		case 'a' <= c && c <= 'f':
			c = c - 'a' + 10
		case 'A' <= c && c <= 'F':
			c = c - 'A' + 10
		default:
			return 0, false
		}
		r = r<<4 | rune(c)
	}
	return r, true
}
