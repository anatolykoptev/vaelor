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

func TestPrivateTargetsAlternate(t *testing.T) {
	t.Parallel()
	target := func(repo string) githubTarget { return githubTarget{repo: repo} }
	got := privateTargets([]githubTarget{target("a/c1"), target("a/c2"), target("a/c3")},
		[]githubTarget{target("A/C1"), target("a/named"), target("a/more")})
	var repos []string
	for _, g := range got {
		repos = append(repos, g.repo)
	}
	// A named match keeps a place when code search fills all three.
	if !slices.Equal(repos, []string{"a/c1", "a/c2", "a/named"}) {
		t.Fatalf("targets = %v", repos)
	}
}

func TestMatchedFileKeepsTheLastSlot(t *testing.T) {
	t.Parallel()
	var paths []sourcePath
	for _, name := range []string{"a/x.go", "b/x.go", "c/x.go", "d/x.go", "e/x.go", "f/x.go", "g/y.go"} {
		paths = append(paths, sourcePath{name: name, score: 1})
	}
	promoteMatched(paths, []string{"a/x.go", "b/x.go", "c/x.go", "d/x.go", "e/x.go", "f/x.go"})
	if got := sourceSelection(paths, GitHubQuery{}); got[sourceSample-1].name != "f/x.go" {
		t.Fatalf("selection = %v", got)
	}
}
