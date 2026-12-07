package webcommon

import "testing"

func TestNormalizeSecurityContact(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"  ", ""},
		{"security@example.org", "mailto:security@example.org"},
		{"mailto:security@example.org", "mailto:security@example.org"},
		{"MAILTO:security@example.org", "mailto:security@example.org"},
		{"mailto:security@example.org?subject=Report", "mailto:security@example.org?subject=Report"},
		{"tel:+49-30-1234567", "tel:+49-30-1234567"},
		{"https://example.org/security", "https://example.org/security"},
	} {
		got, err := NormalizeSecurityContact(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("%q → (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}
	for _, in := range []string{
		"http://example.org/security", // must be https, not rewritten
		"ftp://example.org",
		"javascript:alert(1)",
		"mailto:not an email",
		"mailto:",
		"tel:call-me",
		"https://",
		"https://user:pw@example.org/",
		"security at example.org",
		"example.org/security",
	} {
		if got, err := NormalizeSecurityContact(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}
