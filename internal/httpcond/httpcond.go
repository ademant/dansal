// Package httpcond holds HTTP conditional-request helpers shared by the dansal
// binaries (#1974): matching an If-None-Match / If-Match header value against
// a resource ETag per RFC 9110 §8.8.3 and §13.1.
package httpcond

import "strings"

// ETagMatches reports whether an If-None-Match / If-Match header value matches
// etag. Per RFC 9110 the header is a comma-separated list, may be the wildcard
// "*", and uses weak comparison for If-None-Match (a "W/" prefix on either
// side is ignored). This matters in practice because a reverse proxy (nginx
// gzip) rewrites a strong ETag to a weak one, so the client replays W/"x"
// against our "x" — an exact string compare would miss it and defeat the
// conditional GET, re-sending the full body every time.
//
// etag is the server's current validator (e.g. `"1733432101"` or `W/"abc"`).
// An empty header never matches.
func ETagMatches(headerValue, etag string) bool {
	headerValue = strings.TrimSpace(headerValue)
	if headerValue == "" {
		return false
	}
	if headerValue == "*" {
		return true
	}
	want := unweak(etag)
	for _, part := range strings.Split(headerValue, ",") {
		if unweak(strings.TrimSpace(part)) == want {
			return true
		}
	}
	return false
}

// unweak strips an optional leading weak indicator ("W/") so weak and strong
// forms of the same opaque-tag compare equal.
func unweak(tag string) string {
	tag = strings.TrimSpace(tag)
	if strings.HasPrefix(tag, "W/") {
		return strings.TrimSpace(tag[2:])
	}
	return tag
}
