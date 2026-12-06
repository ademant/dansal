package httpcond

import "testing"

func TestETagMatches(t *testing.T) {
	cases := []struct {
		header, etag string
		want         bool
	}{
		{`"abc"`, `"abc"`, true},
		{``, `"abc"`, false},
		{`*`, `"abc"`, true},
		{`W/"abc"`, `"abc"`, true},   // weak header vs strong etag (nginx gzip case)
		{`"abc"`, `W/"abc"`, true},   // strong header vs weak etag
		{`W/"abc"`, `W/"abc"`, true}, // both weak
		{`"x", "abc", "y"`, `"abc"`, true},
		{`"x", W/"abc"`, `"abc"`, true},
		{`"nope"`, `"abc"`, false},
		{`"x","y"`, `"abc"`, false},
	}
	for _, c := range cases {
		if got := ETagMatches(c.header, c.etag); got != c.want {
			t.Errorf("ETagMatches(%q, %q) = %v, want %v", c.header, c.etag, got, c.want)
		}
	}
}
