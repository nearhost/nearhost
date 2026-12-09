package proxy

import "testing"

// A typical access line, with no secret in it: most lines are like this.
const benchAccessLine = `{"level":"info","ts":1796816850.2141,"logger":"http.log.access.nearhost","msg":"handled request",` +
	`"request":{"remote_ip":"127.0.0.1","remote_port":"51234","client_ip":"127.0.0.1","proto":"HTTP/2.0","method":"GET",` +
	`"host":"snoozel.test","uri":"/assets/app-3f2a9c.js?v=12","headers":{"User-Agent":["Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"],` +
	`"Accept":["*/*"],"Accept-Encoding":["gzip, deflate, br"],"Referer":["https://snoozel.test/dashboard"],"Cookie":["REDACTED"]},` +
	`"tls":{"resumed":false,"version":772,"cipher_suite":4865,"proto":"h2","server_name":"snoozel.test","ech":false}},` +
	`"bytes_read":0,"user_id":"","duration":0.0123,"size":18234,"status":200,` +
	`"resp_headers":{"Content-Type":["text/javascript; charset=utf-8"],"Via":["2.0 nearhost"],"Cache-Control":["max-age=31536000"]},"nearhost_alias":"snoozel.test"}`

func BenchmarkRedactSecrets(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_ = redactSecrets(benchAccessLine)
	}
}
