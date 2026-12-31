package research

import (
	"slices"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/forge"
)

type tokenSource struct{ researchClient }

func (tokenSource) Authenticated() bool        { return true }
func (tokenSource) MayReadPrivate(string) bool { return false }

func TestWithATokenOnlyAnExplicitPublicIsPublic(t *testing.T) {
	t.Parallel()
	for visibility, want := range map[string]bool{"public": false, "": true, "internal": true, "private": true} {
		if got := hidden(tokenSource{}, &forge.RepoMeta{FullName: "a/b", Visibility: visibility}); got != want {
			t.Errorf("visibility %q: hidden = %v", visibility, got)
		}
	}
}

func TestLocalRowLimitKeepsThePrivateTarget(t *testing.T) {
	t.Parallel()
	out := &GitHubReport{}
	var targets []string
	for _, file := range []string{"a.go", "b.go", "c.go", "d.go"} {
		m := LocalMatch{File: file, Line: 1, Symbol: "F"}
		out.Local = append(out.Local, m)
		targets = append(targets, m.Location())
	}
	out.Examples = []Example{{CompareWith: targets[0]}, {CompareWith: targets[1]}, {CompareWith: targets[2]}}
	out.PrivateExamples = []Example{{CompareWith: targets[3]}}
	out.limitLocalMatches()
	var kept []string
	for _, m := range out.Local {
		kept = append(kept, m.File)
	}
	if !slices.Equal(kept, []string{"a.go", "b.go", "d.go"}) {
		t.Fatalf("local rows = %v", kept)
	}
}
