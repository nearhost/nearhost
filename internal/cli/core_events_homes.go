package cli

import (
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// homes finds home folders in text, to hide them: a notification shows on a
// locked phone, and passes a push service. The first pattern that matches a
// whole folder counts. Each matches at the start of what it is given.
type homes []*regexp.Regexp

// slash matches one separator of a Windows path, which %q doubles.
const slash = `(?:\\\\|[\\/])`

// commonHomes are where the systems of servers keep their users' homes. A name
// may hold a space only between quotes: elsewhere nothing says where it ends.
var commonHomes = homes{
	regexp.MustCompile(`^/root`),
	regexp.MustCompile(`^(?:/home|/Users)/` + folderName),
	regexp.MustCompile(`^(?i:[a-z]:` + slash + `Users)` + slash + folderName),
}

const folderName = `[^/\\\s:;,"'` + "`" + `()<>\[\]{}|]+`

// quotedHomes are commonHomes with a space in the name.
var quotedHomes = homes{
	regexp.MustCompile(`^(?:/home|/Users)/[^/\\:"'` + "`" + `\n]+`),
	regexp.MustCompile(`^(?i:[a-z]:` + slash + `Users)` + slash + `[^/\\:"'` + "`" + `\n]+`),
}

// newHomes finds home, this machine's home folder, and the usual ones of
// others.
func newHomes(home string) homes {
	known := []string{home}
	if r, err := filepath.EvalSymlinks(home); err == nil {
		known = append(known, r)
	}
	// The longer first, which may only go on where the other seems to end.
	slices.SortFunc(known, func(a, b string) int { return len(b) - len(a) })
	var out homes
	for _, h := range slices.Compact(known) {
		h = strings.TrimRight(h, `/\`)
		if h == "" || len(h) == 2 && h[1] == ':' {
			continue // unknown, or a root, which would match every path
		}
		if len(h) > 1 && h[1] == ':' || strings.HasPrefix(h, `\\`) {
			parts := strings.FieldsFunc(h, func(r rune) bool { return r == '\\' || r == '/' })
			for i := range parts {
				parts[i] = regexp.QuoteMeta(parts[i])
			}
			start := "" // of a share: two separators
			if h[1] != ':' {
				start = slash + slash
			}
			out = append(out, regexp.MustCompile(`^(?i:`+start+strings.Join(parts, slash)+`)`))
			continue
		}
		out = append(out, regexp.MustCompile(`^`+regexp.QuoteMeta(h)))
		if in := (&url.URL{Path: h}).EscapedPath(); in != h { // as a file URL has it
			out = append(out, regexp.MustCompile(`^`+regexp.QuoteMeta(in)))
		}
	}
	return out
}

// hide is text with each home folder in it as ~.
func (h homes) hide(text string) string {
	var out strings.Builder
	last := rune(-1) // the one before i
	for i := 0; i < len(text); {
		if n := h.at(text, i, last); n > 0 {
			out.WriteByte('~')
			i, last = i+n, '~'
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		out.WriteString(text[i : i+size])
		i, last = i+size, r
	}
	return out.String()
}

// at is the length of the home folder that starts at i in text, after the
// character last, or 0.
func (h homes) at(text string, i int, last rune) int {
	c := text[i]
	if c != '/' && c != '\\' && (i+1 >= len(text) || text[i+1] != ':') {
		return 0
	}
	// Inside a path or a name it is no start, but for a file URL's: its path
	// begins after two slashes, and a Windows one after a third.
	if last == '/' || last == '\\' || last == '~' || inName(last) || last == '.' {
		before := strings.TrimSuffix(text[:i], "/")
		if last != '/' || !strings.HasSuffix(text[:i], "file://") && (c == '/' || !strings.HasSuffix(before, "file://")) {
			return 0
		}
	}
	patterns := slices.Concat(h, commonHomes)
	if last == '"' || last == '\'' || last == '`' {
		patterns = slices.Concat(h, quotedHomes, commonHomes)
	}
	for _, p := range patterns {
		if m := p.FindString(text[i:]); m != "" && folderEnds(text[i+len(m):]) {
			return len(m)
		}
	}
	return 0
}

// folderEnds reports whether the name of a folder has ended where rest follows
// it: at a separator, or at what is no part of a path. A dot is part of a name
// unless it ends the sentence.
func folderEnds(rest string) bool {
	after := strings.TrimLeft(rest, ".")
	r, _ := utf8.DecodeRuneInString(after)
	if after == rest {
		return after == "" || !inName(r)
	}
	return after == "" || !inName(r) && r != '/' && r != '\\'
}

// inName reports whether r is taken as part of a name, beside a dot.
func inName(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r > 0 && strings.ContainsRune("_-+@%$~", r)
}
