package venuehint

import "testing"

func TestFromDescription(t *testing.T) {
	cases := map[string]string{
		"19:30 h Skandia-Tanz, Musik: Duo Kördeböf & Gäste, Ort: Wasserturm Kreuzberg, 10 €": "Wasserturm Kreuzberg",
		"Ort: Kulturhaus Saal\nEintritt frei":                                                "Kulturhaus Saal",
		"Eintritt 8 €; Veranstaltungsort: Alte Mühle; Musik: Trio":                           "Alte Mühle",
		"ORT:Tanzhaus": "Tanzhaus",
		// prose and look-alike words are not a venue field
		`18 h Tänze im Nachbarschaftshaus am Lietzensee, Spenden willkommen`: "",
		"Sport: Tanz, Wort: frei": "",
		"":                        "",
	}
	for in, want := range cases {
		if got := FromDescription(in); got != want {
			t.Errorf("FromDescription(%q) = %q, want %q", in, got, want)
		}
	}
}
