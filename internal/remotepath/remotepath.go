// Package remotepath handles paths on a remote server, where a Windows host's
// SFTP names a drive path as /C:/Users/x. It never uses path/filepath, so it
// behaves the same on every machine Nearhost runs on.
package remotepath

import (
	"path"
	"strings"
)

// split returns the upper-cased drive ("C:") and the rest of p after it, or
// "" and false when p is not a drive path. A drive must be followed by a
// separator or nothing, so "C:rel" (relative to the drive's current directory)
// is not one and callers keep refusing it as relative.
func split(p string) (drive, rest string, ok bool) {
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
		p = p[1:]
	}
	if len(p) < 2 || p[1] != ':' || !isLetter(p[0]) {
		return "", "", false
	}
	if len(p) > 2 && p[2] != '/' && p[2] != '\\' {
		return "", "", false
	}
	return strings.ToUpper(p[:2]), p[2:], true
}

func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// Drive returns the upper-cased drive of p ("C:") when p is a Windows drive
// path in any form (C:\x, C:/x, /C:/x, /C:, C:), and "" otherwise.
func Drive(p string) string {
	d, _, _ := split(p)
	return d
}

// ToSFTP turns a drive path into the /C:/... form with slash separators,
// cleaned so ".." stops at the drive root. Any other path is returned as is.
func ToSFTP(p string) string {
	d, rest, ok := split(p)
	if !ok {
		return p
	}
	rest = path.Clean("/" + strings.ReplaceAll(rest, `\`, "/"))
	if rest == "/" {
		rest = ""
	}
	return "/" + d + rest
}

// Clean cleans p: path.Clean for a non-drive path, ToSFTP for a drive path.
func Clean(p string) string {
	if Drive(p) != "" {
		return ToSFTP(p)
	}
	return path.Clean(p)
}

// Within reports whether p is dir or below it, both cleaned. Drive paths
// compare case-insensitively and only on the same drive; other paths stay
// case-sensitive.
func Within(p, dir string) bool {
	p, dir = Clean(p), Clean(dir)
	if Drive(p) != "" || Drive(dir) != "" {
		if Drive(p) != Drive(dir) {
			return false
		}
		p, dir = strings.ToLower(p), strings.ToLower(dir)
	}
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// Display shows a drive path the way Windows users write it: /C:/Users/x
// becomes C:\Users\x and /C: becomes C:\. Anything else is unchanged.
func Display(p string) string {
	d, _, ok := split(p)
	if !ok {
		return p
	}
	rest := strings.TrimPrefix(ToSFTP(p), "/"+d)
	if rest == "" {
		return d + `\`
	}
	return d + strings.ReplaceAll(rest, "/", `\`)
}

// ExpandHome joins a leading ~ (alone, or before / or \) onto home, which may
// be a drive path. It reports false when p does not start with such a ~.
func ExpandHome(p, home string) (string, bool) {
	if p != "~" && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return p, false
	}
	rest := strings.ReplaceAll(p[1:], `\`, "/")
	return Clean(strings.TrimSuffix(home, "/") + "/" + rest), true
}
