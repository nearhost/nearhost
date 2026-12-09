package proxy

import (
	"regexp"
	"strings"
)

// redacted stands in for a secret taken out of a log line.
const redacted = "REDACTED"

// A secret pattern finds a secret that can sit in a request target, and so in
// any log line that carries one: the access log's request, an error line's
// request, a Referer header, or a message of Nearhost's own. A query ends at
// #, a quote, a backslash (JSON escaping) or white space, and a value at & as
// well.
type secretPattern struct {
	// literal is a part of every match: a line without it is skipped, so a
	// line with no secret, as most are, costs a substring search.
	literal string
	re      *regexp.Regexp
	// param, when set, makes re's match a query, in which every value of
	// param is redacted, however many times the parameter is given: a
	// handler reads the first, and a greedy match would find the last.
	param *regexp.Regexp
	// repl replaces re's match, or param's within it.
	repl string
}

// queryPattern is the pattern of a query, matched by re, whose every value
// of name is a secret.
func queryPattern(literal, re, name string) secretPattern {
	return secretPattern{
		literal: literal,
		re:      regexp.MustCompile(re),
		param:   regexp.MustCompile(`([?&])` + regexp.QuoteMeta(name) + `=[^&]*`),
		repl:    "${1}" + name + "=" + redacted,
	}
}

var secretPatterns = []secretPattern{
	// The one-time sign-in token of /.nearhost/auth?t=<token>&to=…, on a
	// site's host or the page's (see siteAuthPath).
	queryPattern("/.nearhost/auth?", `/\.nearhost/auth\?[^\s"#\\]*`, "t"),
	// The page key of the page's address, /?k=<secret> (see pageKeyParam).
	queryPattern("/?", `/\?[^\s"#\\]*`, pageKeyParam),
	// The pairing code of /pair/<code> (see pairCodePath), as a whole path:
	// after the start of a target, or a URL's host, and up to its end.
	{literal: "/pair/", re: regexp.MustCompile(`((?:^|[\s"(]|//[^/\s"]+)/pair/)[^/\s"?#\\)]+([\s"?#\\)]|$)`), repl: "${1}" + redacted + "${2}"},
}

// redactSecrets is line with every sign-in token, page key and pairing code
// replaced by REDACTED; the rest of the line is kept. Caddy already logs the
// values of credential headers, such as Cookie and Authorization, as
// REDACTED.
func redactSecrets(line string) string {
	for _, p := range secretPatterns {
		if !strings.Contains(line, p.literal) {
			continue
		}
		if p.param == nil {
			line = p.re.ReplaceAllString(line, p.repl)
			continue
		}
		line = p.re.ReplaceAllStringFunc(line, func(query string) string {
			return p.param.ReplaceAllString(query, p.repl)
		})
	}
	return line
}
