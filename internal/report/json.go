package report

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
)

// wire is a message as JSON. A nested message (in a `warnings` list, an
// event or the state) has no `error` key: only a top-level error body
// (WriteProblem) has one.
type wire struct {
	Code     Code           `json:"code,omitempty"`
	Level    Level          `json:"level"`
	Title    string         `json:"title,omitempty"`
	Context  string         `json:"context,omitempty"`
	Detail   string         `json:"detail,omitempty"`
	Verbatim []string       `json:"verbatim,omitempty"`
	Fix      []Step         `json:"fix,omitempty"`
	Doctor   bool           `json:"doctor,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
}

// MarshalJSON writes the message as
// {"code","level","title","context","detail","verbatim":[…],"fix":[{"text","command"}],"doctor","data"},
// leaving out empty fields. The context is what wrappers added ("start
// web"), so a client can show it as the core would. The cause and the exit
// status are not sent. JSON escaping keeps any text in it inert.
func (m *Message) MarshalJSON() ([]byte, error) {
	return json.Marshal(wire{
		Code: m.Code, Level: m.Level, Title: m.Title, Context: m.Context, Detail: m.Why, Verbatim: m.Verbatim,
		Fix: m.Fix, Doctor: m.Doctor, Data: m.Data,
	})
}

// UnmarshalJSON reads what MarshalJSON writes, and a problem details body,
// whose extra keys (type, status, error, warnings) it ignores.
func (m *Message) UnmarshalJSON(b []byte) error {
	var w wire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*m = Message{
		Level: w.Level, Code: w.Code, Title: w.Title, Context: w.Context, Why: w.Detail, Verbatim: w.Verbatim,
		Fix: w.Fix, Doctor: w.Doctor, Data: w.Data,
	}
	return nil
}

// Problem returns an error as RFC 9457 problem details: the message's
// fields, plus `type` (typeBase + "#" + code), `status`, and `error`, which
// holds the title for clients that read only that. `context`, when there is
// one, is what wrappers added in front of the title.
func Problem(m *Message, status int, typeBase string) map[string]any {
	p := map[string]any{
		"type":   typeBase + "#" + string(m.Code),
		"title":  m.Title,
		"status": status,
		"code":   m.Code,
		"level":  m.Level.String(),
		"error":  m.Title,
	}
	if m.Context != "" {
		p["context"] = m.Context
	}
	if m.Why != "" {
		p["detail"] = m.Why
	}
	if len(m.Verbatim) > 0 {
		p["verbatim"] = m.Verbatim
	}
	if len(m.Fix) > 0 {
		p["fix"] = m.Fix
	}
	if m.Doctor {
		p["doctor"] = true
	}
	if len(m.Data) > 0 {
		p["data"] = m.Data
	}
	return p
}

// problemOrder is the order of a problem body's keys. `error` comes first,
// as the agent skill takes the first "error" in a body; keys a body lacks
// are skipped.
var problemOrder = []string{"error", "type", "title", "status", "context", "detail", "verbatim", "code", "level", "fix", "doctor", "data"}

// WriteProblem answers a request with m as problem details
// (application/problem+json), with the HTTP status from m's catalog entry
// (500 for a code without one), and warnings, if any, last. A caller that
// needs a header, such as Retry-After, sets it first.
func WriteProblem(w http.ResponseWriter, m *Message, warnings []*Message) {
	WriteProblemStatus(w, m, HTTPStatus(m), warnings)
}

// HTTPStatus is the HTTP status of an answer with the error m: that of its
// catalog entry, or 500 when that has none.
func HTTPStatus(m *Message) int {
	if m != nil {
		if e, ok := Lookup(m.Code); ok && e.Status >= 400 && e.Status <= 599 {
			return e.Status
		}
	}
	return http.StatusInternalServerError
}

// WriteProblemStatus is WriteProblem with the HTTP status given, for an
// API that must keep the status it has always answered with.
func WriteProblemStatus(w http.ResponseWriter, m *Message, status int, warnings []*Message) {
	WriteProblemExt(w, m, status, nil, warnings)
}

// WriteProblemExt is WriteProblemStatus with extension members: keys an API
// has always sent beside its error, such as the control API's "ended". They
// follow the problem's own keys, in order of name, before the warnings; a
// key the problem has already is left out, as is one whose value does not
// marshal.
func WriteProblemExt(w http.ResponseWriter, m *Message, status int, ext map[string]any, warnings []*Message) {
	if m == nil {
		m = Errorf(Unexpected, "Something went wrong.")
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	w.Write(safeProblemBody(m, status, ext, warnings))
}

// safeProblemBody returns m and warnings as a problem body that always has
// m's title under `error`. A value in some Data that does not marshal, or a
// warning with a level outside the three, would fail the body, so it is
// tried again without any message's data, then without the warnings, and
// at last as the error and title alone.
func safeProblemBody(m *Message, status int, ext map[string]any, warnings []*Message) []byte {
	problem := func(m *Message) map[string]any {
		p := Problem(m, status, DocsBase)
		for _, k := range slices.Sorted(maps.Keys(ext)) {
			if _, taken := p[k]; taken || k == "warnings" {
				continue
			}
			if _, err := json.Marshal(ext[k]); err == nil {
				p[k] = ext[k]
			}
		}
		return p
	}
	if body, err := problemBody(problem(m), warnings); err == nil {
		return body
	}
	bare := *m
	bare.Data = nil
	var plain []*Message
	for _, wm := range warnings {
		if wm == nil {
			continue
		}
		c := *wm
		c.Data = nil
		plain = append(plain, &c)
	}
	if body, err := problemBody(problem(&bare), plain); err == nil {
		return body
	}
	if body, err := problemBody(problem(&bare), nil); err == nil {
		return body
	}
	title, _ := json.Marshal(m.Title)
	return []byte(`{"error":` + string(title) + `,"title":` + string(title) + "}\n")
}

// problemBody writes p's keys in problemOrder, then any others in order of
// name, then warnings.
func problemBody(p map[string]any, warnings []*Message) ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	first := true
	field := func(k string, v any) error {
		val, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		key, _ := json.Marshal(k)
		b.Write(key)
		b.WriteByte(':')
		b.Write(val)
		return nil
	}
	for _, k := range problemOrder {
		v, ok := p[k]
		if !ok {
			continue
		}
		if err := field(k, v); err != nil {
			return nil, err
		}
	}
	for _, k := range slices.Sorted(maps.Keys(p)) {
		if slices.Contains(problemOrder, k) {
			continue
		}
		if err := field(k, p[k]); err != nil {
			return nil, err
		}
	}
	if len(warnings) > 0 {
		if err := field("warnings", warnings); err != nil {
			return nil, err
		}
	}
	b.WriteString("}\n")
	return b.Bytes(), nil
}
