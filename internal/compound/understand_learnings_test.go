package compound_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/learnings"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// fakeLearnings implements compound.LearningsLookup for tests.
type fakeLearnings struct {
	records []learnings.Record
	gotRepo string
	gotSym  string
	gotK    int
}

func (f *fakeLearnings) Nearest(_ context.Context, repo, symbol string, k int) ([]learnings.Record, error) {
	f.gotRepo = repo
	f.gotSym = symbol
	f.gotK = k
	return f.records, nil
}

func testSymFoo() *parser.Symbol {
	return &parser.Symbol{
		Name:      "Foo",
		Kind:      parser.KindFunction,
		File:      "foo.go",
		StartLine: 1,
		EndLine:   10,
	}
}

func testCallGraphFoo(target *parser.Symbol) *callgraph.CallGraph {
	return &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target},
		Edges:   nil,
		Tier:    "basic",
	}
}

func TestUnderstand_PriorLearnings_EmptyOmitsField(t *testing.T) {
	t.Parallel()
	target := testSymFoo()
	cg := testCallGraphFoo(target)

	result := compound.Understand(context.Background(), target, cg, compound.UnderstandOpts{Repo: "r"})
	assertNoPriorLearnings(t, result)
}

func TestUnderstand_PriorLearnings_StoreReturnsNoRecords(t *testing.T) {
	t.Parallel()
	target := testSymFoo()
	cg := testCallGraphFoo(target)

	result := compound.Understand(context.Background(), target, cg, compound.UnderstandOpts{
		Repo:      "r",
		Learnings: &fakeLearnings{records: nil},
	})
	assertNoPriorLearnings(t, result)
}

func TestUnderstand_PriorLearnings_OneRecord(t *testing.T) {
	t.Parallel()
	const wantNote = "previous review flagged missing input validation"
	target := testSymFoo()
	cg := testCallGraphFoo(target)
	store := &fakeLearnings{records: []learnings.Record{
		{
			Repo:          "r",
			Symbol:        "Foo",
			ReviewOutcome: "bad",
			Flag:          "missing-input-validation",
			Note:          wantNote,
			PRURL:         "https://github.com/o/r/pull/42",
		},
	}}

	result := compound.Understand(context.Background(), target, cg, compound.UnderstandOpts{
		Repo:      "r",
		Learnings: store,
	})

	if len(result.PriorLearnings) != 1 {
		t.Fatalf("expected 1 prior learning, got %d", len(result.PriorLearnings))
	}
	if result.PriorLearnings[0].Note != wantNote {
		t.Errorf("note mismatch: want %q, got %q", wantNote, result.PriorLearnings[0].Note)
	}
	if store.gotRepo != "r" {
		t.Errorf("want Nearest repo=r, got %q", store.gotRepo)
	}
	if store.gotSym != "Foo" {
		t.Errorf("want Nearest symbol=Foo, got %q", store.gotSym)
	}
	if store.gotK != 3 {
		t.Errorf("want Nearest k=3, got %d", store.gotK)
	}

	body := jsonBody(t, result)
	if !strings.Contains(body, wantNote) {
		t.Errorf("expected JSON to contain note %q; got %s", wantNote, body)
	}
	if !strings.Contains(body, `"prior_learnings"`) {
		t.Errorf("expected JSON to contain prior_learnings key; got %s", body)
	}
}

func assertNoPriorLearnings(t *testing.T, result *compound.UnderstandResult) {
	t.Helper()
	if len(result.PriorLearnings) != 0 {
		t.Errorf("expected no prior learnings, got %d", len(result.PriorLearnings))
	}
	body := jsonBody(t, result)
	if strings.Contains(body, "prior_learnings") {
		t.Errorf("expected JSON to omit prior_learnings key when empty; got %s", body)
	}
}

func jsonBody(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

// TestUnderstand_PriorLearnings_NormalisesRepoURL: a raw URL input must
// resolve to the same key the review_pr writers persist, so records written
// under the normalised key are found on the read path.
func TestUnderstand_PriorLearnings_NormalisesRepoURL(t *testing.T) {
	t.Parallel()
	target := testSymFoo()
	cg := testCallGraphFoo(target)
	store := &fakeLearnings{records: []learnings.Record{
		{Repo: "owner/repo", Symbol: "Foo", ReviewOutcome: "good"},
	}}

	result := compound.Understand(context.Background(), target, cg, compound.UnderstandOpts{
		Repo:      "https://github.com/owner/repo",
		Learnings: store,
	})

	if store.gotRepo != "owner/repo" {
		t.Errorf("Nearest repo = %q, want owner/repo (normalised from URL)", store.gotRepo)
	}
	if len(result.PriorLearnings) != 1 {
		t.Fatalf("expected 1 prior learning, got %d", len(result.PriorLearnings))
	}
}

// TestUnderstand_PriorLearnings_GitLabKeepsForge: a GitLab URL resolves to
// the forge-prefixed key, distinct from the GitHub repo with the same path.
func TestUnderstand_PriorLearnings_GitLabKeepsForge(t *testing.T) {
	t.Parallel()
	target := testSymFoo()
	cg := testCallGraphFoo(target)
	store := &fakeLearnings{}

	compound.Understand(context.Background(), target, cg, compound.UnderstandOpts{
		Repo:      "https://gitlab.com/owner/repo",
		Learnings: store,
	})

	if store.gotRepo != "gitlab.com/owner/repo" {
		t.Errorf("Nearest repo = %q, want gitlab.com/owner/repo", store.gotRepo)
	}
}
