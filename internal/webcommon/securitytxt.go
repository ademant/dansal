package webcommon

import (
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
)

var telRe = regexp.MustCompile(`^\+?[0-9][0-9().-]*$`)

// NormalizeSecurityContact validates a security.txt Contact value as an
// RFC 9116 URI (#2019): mailto:, tel: or https:. A bare email address
// becomes mailto:; anything else — http:, other schemes, malformed values —
// is an error. An http URL is not rewritten to https: whether the https
// address exists is the operator's to say. Empty input returns "".
func NormalizeSecurityContact(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if strings.ContainsAny(s, " \t\r\n") {
		return "", fmt.Errorf("contact %q contains whitespace", s)
	}
	scheme, rest, ok := strings.Cut(s, ":")
	if !ok || strings.Contains(scheme, "@") {
		// No scheme: accept a plain email address.
		if a, err := mail.ParseAddress(s); err == nil && a.Address == s {
			return "mailto:" + s, nil
		}
		return "", fmt.Errorf("contact %q is neither an email address nor a mailto:, tel: or https: URI", s)
	}
	switch strings.ToLower(scheme) {
	case "mailto":
		addr, _, _ := strings.Cut(rest, "?")
		if a, err := mail.ParseAddress(addr); err != nil || a.Address != addr {
			return "", fmt.Errorf("contact %q: invalid email address", s)
		}
		return "mailto:" + rest, nil
	case "tel":
		if !telRe.MatchString(rest) {
			return "", fmt.Errorf("contact %q: invalid telephone number", s)
		}
		return "tel:" + rest, nil
	case "https":
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.User != nil {
			return "", fmt.Errorf("contact %q: invalid https URL", s)
		}
		return s, nil
	case "http":
		return "", fmt.Errorf("contact %q: web contact URIs must use https (RFC 9116)", s)
	default:
		return "", fmt.Errorf("contact %q: unsupported scheme %q (use mailto:, tel: or https:)", s, scheme)
	}
}
