package research

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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

// The entry from repository search can take the place before the one that
// carries the files is reached, also when the places are already full.
func TestPrivateTargetsKeepTheMatchedFiles(t *testing.T) {
	t.Parallel()
	code := func(repos ...string) (out []githubTarget) {
		for _, repo := range repos {
			out = append(out, githubTarget{repo: repo, matched: []string{repo + ".go"}})
		}
		return out
	}
	for name, hits := range map[string][]githubTarget{
		"free places": code("mine/a", "mine/x"),
		"full":        code("mine/a", "mine/b", "mine/c", "mine/x"),
	} {
		got := privateTargets(hits, []githubTarget{{repo: "Mine/X"}})
		at := slices.IndexFunc(got, func(g githubTarget) bool { return g.repo == "Mine/X" })
		if at < 0 || !slices.Equal(got[at].matched, []string{"mine/x.go"}) {
			t.Errorf("%s: targets = %+v", name, got)
		}
	}
}

// hangingSource answers everything but code search, which lasts as long as
// its context does.
type hangingSource struct{ searches *atomic.Int32 }

func (hangingSource) Authenticated() bool            { return true }
func (hangingSource) MayReadPrivate(string) bool     { return true }
func (hangingSource) PrivateOwnerGroups() [][]string { return [][]string{{"mine"}, {"team"}} }
func (hangingSource) ResearchNotes() []string        { return nil }
func (hangingSource) SharedCodeSearch() (bool, bool) { return false, false }

func (hangingSource) SearchPublicCode(context.Context, string) ([]forge.CodeHit, bool, error) {
	return nil, false, nil
}

func (s hangingSource) SearchPrivateCode(ctx context.Context, _ string, _ int) ([]forge.CodeHit, bool, error) {
	s.searches.Add(1)
	<-ctx.Done()
	return nil, false, ctx.Err()
}

func (hangingSource) SearchPrivateRepos(context.Context, string, int) (forge.RepoSearchPage, error) {
	return forge.RepoSearchPage{Results: []forge.RepoSearchResult{{FullName: "mine/secret", Private: true}}}, nil
}

func (hangingSource) SearchRepos(context.Context, string, string) (forge.RepoSearchPage, error) {
	return forge.RepoSearchPage{Results: []forge.RepoSearchResult{{FullName: "open/lib"}}}, nil
}

func (hangingSource) FetchRepoMeta(ctx context.Context, repo string) (*forge.RepoMeta, error) {
	meta := &forge.RepoMeta{FullName: repo, Visibility: "public"}
	if repo == "mine/secret" {
		meta.Private, meta.Visibility = true, "private"
	}
	return meta, ctx.Err()
}

func (hangingSource) SourceTree(ctx context.Context, _, _ string) (forge.SourceTree, error) {
	return forge.SourceTree{Commit: strings.Repeat("a", 40),
		Files: []forge.SourceFile{{Path: "relay.go", Type: "blob", Mode: "100644", Size: 80}}}, ctx.Err()
}

func (hangingSource) FileAtCommit(ctx context.Context, repo, _, _ string) (string, error) {
	return "package lib\nfunc EventRelay() { _ = \"" + repo + "\" }\n", ctx.Err()
}

func TestHangingCodeSearchLeavesTimeToRead(t *testing.T) {
	t.Parallel()
	var searches atomic.Int32
	model := func(context.Context, string) (string, error) { return `["message bus"]`, nil }
	out, err := GitHubReuse(t.Context(), Input{},
		GitHubQuery{Query: "event relay", Phrases: model, codeSearchLimit: 50 * time.Millisecond}, hangingSource{&searches})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Examples) != 1 || len(out.PrivateExamples) != 1 {
		t.Fatalf("results lost: %+v", out)
	}
	// Each group sends one search. The expired deadline sends nothing more and
	// every owner is named.
	want := []string{"private code search for mine: request timed out or cancelled",
		"private code search for team: request timed out or cancelled"}
	if searches.Load() != 2 || !slices.Equal(out.Warnings, want) {
		t.Fatalf("searches %d, warnings %q", searches.Load(), out.Warnings)
	}
}

// hangingRepoSource leaves the private repository search of the second group
// unanswered.
type hangingRepoSource struct{ hangingSource }

func (s hangingRepoSource) SearchPrivateRepos(ctx context.Context, query string, group int) (forge.RepoSearchPage, error) {
	if group == 1 {
		<-ctx.Done()
		return forge.RepoSearchPage{}, ctx.Err()
	}
	return s.hangingSource.SearchPrivateRepos(ctx, query, group)
}

func (hangingRepoSource) SearchPrivateCode(ctx context.Context, _ string, _ int) ([]forge.CodeHit, bool, error) {
	return nil, false, ctx.Err()
}

// Without a limit of its own the search would end with the research budget, and
// no file would be read.
func TestHangingPrivateRepoSearchLeavesTheResults(t *testing.T) {
	t.Parallel()
	out, err := GitHubReuse(t.Context(), Input{},
		GitHubQuery{Query: "event relay", privateSearchLimit: 50 * time.Millisecond}, hangingRepoSource{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Examples) != 1 || len(out.PrivateExamples) != 1 {
		t.Fatalf("results lost: %+v", out)
	}
	want := []string{"private search for team: request timed out or cancelled"}
	if !slices.Equal(out.Warnings, want) {
		t.Fatalf("warnings %q", out.Warnings)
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
