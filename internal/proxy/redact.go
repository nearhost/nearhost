package proxy

import "regexp"

// redacted stands in for a secret taken out of a log line.
const redacted = "REDACTED"

// Secrets that can sit in a request target, and so in any log line that
// carries one: the access log's request, an error line's request, a Referer
// header, or a message of Nearhost's own. Each pattern keeps what comes before
// the secret in its first group. A query value ends at &, #, a quote, a
// backslash (JSON escaping) or white space.
var secretPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// The one-time sign-in token of /.nearhost/auth?t=<token>&to=…, on a
	// site's host or the page's (see siteAuthPath).
	{regexp.MustCompile(`(/\.nearhost/auth\?(?:[^\s"&#\\]*&)*t=)[^\s"&#\\]*`), "${1}" + redacted},
	// The page key of the page's address, /?k=<secret> (see pageKeyParam).
	{regexp.MustCompile(`(/\?(?:[^\s"&#\\]*&)*` + pageKeyParam + `=)[^\s"&#\\]*`), "${1}" + redacted},
	// The pairing code of /pair/<code> (see pairCodePath), as a whole path:
	// after the start of a target, or a URL's host, and up to its end.
	{regexp.MustCompile(`((?:^|[\s"(]|//[^/\s"]+)/pair/)[^/\s"?#\\)]+([\s"?#\\)]|$)`), "${1}" + redacted + "${2}"},
}

// redactSecrets is line with every sign-in token, page key and pairing code
// replaced by REDACTED; the rest of the line is kept. Caddy already logs the
// values of credential headers, such as Cookie and Authorization, as
// REDACTED.
func redactSecrets(line string) string {
	for _, p := range secretPatterns {
		line = p.re.ReplaceAllString(line, p.repl)
	}
	return line
}
