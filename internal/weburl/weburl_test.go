package weburl

import "testing"

func TestNormalize(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"", "", true},
		{"   ", "", true},
		{"www.wandernundtanzen.de", "https://www.wandernundtanzen.de", true},
		{"Kulturforum-Logenhaus.de", "https://Kulturforum-Logenhaus.de", true},
		{"x.de", "https://x.de", true},
		{"x.de/pfad?q=1", "https://x.de/pfad?q=1", true},
		{"http://x.de", "http://x.de", true},
		{"HTTPS://X.de/P?q", "https://X.de/P?q", true},
		{"https://x.de/p?q=1#frag", "https://x.de/p?q=1#frag", true},
		{"  https://example.org  ", "https://example.org", true},
		{"//example.org/a", "https://example.org/a", true},
		{"example.org:8080/a", "https://example.org:8080/a", true},
		{"https://müller-tanz.de", "https://müller-tanz.de", true},
		{"Kulturkreis -Mülheim.de", "", false},
		{"javascript:alert(1)", "", false},
		{"JavaScript:alert(1)", "", false},
		{"mailto:info@x.de", "", false},
		{"ftp://x.de", "", false},
		{"data:text/html,hi", "", false},
		{"http://localhost", "", false},
		{"localhost", "", false},
		{"https://", "", false},
		{"https://.de", "", false},
		{"https://user:pw@x.de", "", false},
	}
	for _, c := range cases {
		got, err := Normalize(c.in)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("Normalize(%q) = %q, %v; want %q, ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

func TestDisplay(t *testing.T) {
	if got := Display("www.x.de"); got != "https://www.x.de" {
		t.Errorf("Display(www.x.de) = %q", got)
	}
	for _, bad := range []string{"Kulturkreis -Mülheim.de", "javascript:alert(1)", ""} {
		if got := Display(bad); got != "" {
			t.Errorf("Display(%q) = %q, want empty", bad, got)
		}
	}
}
