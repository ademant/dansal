package hashtags

import (
	"strings"
	"testing"
)

func TestFromSlug(t *testing.T) {
	for slug, want := range map[string]string{
		"bal-folk": "BalFolk", "fest-noz": "FestNoz", "open-air": "OpenAir", "festival": "Festival", "a_b": "AB",
	} {
		if got := FromSlug(slug); got != want {
			t.Errorf("FromSlug(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestBuild(t *testing.T) {
	extra := func(slug string) []string {
		if slug == "bal-folk" {
			return []string{"Balfolk", "Folkbal"}
		}
		return nil
	}
	var names []string
	for _, h := range Build([]string{"bal-folk", "fest-noz"}, extra) {
		names = append(names, h.Name)
	}
	if got := strings.Join(names, " "); got != "BalFolk FestNoz Folkbal" {
		t.Errorf("Build = %q", got)
	}
	if n := len(Build(strings.Fields("a b c d e f g h i j"), nil)); n != Max {
		t.Errorf("got %d, want cap %d", n, Max)
	}
}
