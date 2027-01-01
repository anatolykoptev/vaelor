package research

import (
	"slices"
	"testing"
)

func TestCodeSearchQueriesAreShortAndFew(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		text string
		n    int
		want []string
	}{
		{"event relay", 3, []string{"event relay"}},
		{"agent is replying viewing ticket conversation collision", 3, []string{"agent replying", "viewing ticket", "conversation collision"}},
		{"multipart mixed attachment writer", 3, []string{"multipart mixed", "attachment writer"}},
		{"multipart mixed attachment writer", 1, []string{"multipart attachment"}},
		{"parse the DNS zone", 3, []string{"parse dns", "dns zone"}},
		{"-exclude NOT c++ a in", 3, []string{"exclude c++"}},
		{"is it a", 3, nil},
	} {
		if got := codeSearchQueries(c.text, c.n); !slices.Equal(got, c.want) {
			t.Errorf("codeSearchQueries(%q, %d) = %q, want %q", c.text, c.n, got, c.want)
		}
	}
}
