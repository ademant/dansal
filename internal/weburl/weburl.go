// Package weburl normalizes user-entered website addresses (#1951). The API
// uses it to validate and canonicalize website fields on save; dansal_web uses
// it at render time so older rows that predate the validation never turn into
// relative links or invalid JSON-LD.
package weburl

import (
	"errors"
	"net/url"
	"strings"
)

// ErrInvalid is returned for a value that is not a usable http(s) website.
var ErrInvalid = errors.New("not a valid website address (expected e.g. https://example.org)")

// Normalize trims raw and returns it as an absolute http(s) URL. An empty
// value is valid and returned as "". A value without a scheme
// ("www.example.org", "example.org/path") gets "https://". Anything else —
// another scheme (javascript:, mailto:, ftp:), whitespace inside, or a host
// without a dot — is ErrInvalid.
func Normalize(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", ErrInvalid
	}
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		// A scheme other than http(s) is rejected rather than prefixed:
		// "javascript:alert(1)" must not become "https://javascript:alert(1)".
		if i := strings.IndexByte(s, ':'); i >= 0 && !strings.ContainsAny(s[:i], "./") {
			if _, err := url.Parse(s); err == nil && isSchemeLike(s[:i]) && !isPortAfter(s[i+1:]) {
				return "", ErrInvalid
			}
		}
		if strings.HasPrefix(s, "//") {
			s = "https:" + s
		} else {
			s = "https://" + s
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", ErrInvalid
	}
	scheme := strings.ToLower(u.Scheme)
	host := u.Hostname()
	if (scheme != "http" && scheme != "https") || host == "" || !strings.Contains(host, ".") ||
		strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") || u.User != nil {
		return "", ErrInvalid
	}
	// Keep the address as entered (no re-encoding of IDN hosts or paths);
	// only the scheme is canonicalized.
	return scheme + s[len(u.Scheme):], nil
}

// Display returns the normalized URL, or "" when raw is empty or invalid —
// for templates, where an invalid value must hide the link, not render it.
func Display(raw string) string {
	u, err := Normalize(raw)
	if err != nil {
		return ""
	}
	return u
}

func isSchemeLike(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// isPortAfter reports whether the text after a "host:" looks like a port
// ("8080" or "8080/path"), i.e. "localhost:8080" is a host, not a scheme.
func isPortAfter(rest string) bool {
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	if rest == "" {
		return false
	}
	for _, c := range rest {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
