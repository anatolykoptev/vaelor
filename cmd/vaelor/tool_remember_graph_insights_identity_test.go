package main

import (
	"context"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/learnings"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// spyGraphInsightStore is an in-memory stand-in for the learnings store: it
// records Upsert calls and answers Nearest the way the real store does —
// only records whose Repo matches the query key are returned. It satisfies
// both codegraph's narrow learningsStore interface (writer side) and
// compound.LearningsLookup (understand reader side).
type spyGraphInsightStore struct {
	records []learnings.Record
}

func (s *spyGraphInsightStore) Upsert(_ context.Context, r learnings.Record) error {
	s.records = append(s.records, r)
	return nil
}

func (s *spyGraphInsightStore) Nearest(_ context.Context, repo, symbol string, k int) ([]learnings.Record, error) {
	var out []learnings.Record
	for _, r := range s.records {
		if r.Repo != repo || r.Symbol != symbol {
			continue
		}
		out = append(out, r)
		if len(out) >= k {
			break
		}
	}
	return out, nil
}

func rememberTestSym(name string) *parser.Symbol {
	return &parser.Symbol{
		Name:      name,
		Kind:      parser.KindFunction,
		File:      "orphan.go",
		StartLine: 1,
		EndLine:   10,
	}
}

func rememberTestGraph(sym *parser.Symbol) *callgraph.CallGraph {
	return &callgraph.CallGraph{
		Symbols: []*parser.Symbol{sym},
		Tier:    "basic",
	}
}

// TestRememberGraphInsights_LearningsKeyRoundTrip verifies that a graph insight
// stored by the remember_graph_insights writer is readable back through the
// understand lookup under the normalised owner/repo key — in both directions:
//
//   - Direction A: the writer is handed a GitHub URL ("https://github.com/owner/repo")
//     and the understand lookup is handed the bare "owner/repo" form.
//   - Direction B (reverse): the writer is handed the bare form and the
//     understand lookup is handed the URL.
//
// Mutation: reverting the writer to the raw input.Repo (dropping the
// forge.RepoKey normalisation in persistRememberInsights) turns Direction A
// red — the URL-keyed record is invisible to the bare-key understand lookup.
func TestRememberGraphInsights_LearningsKeyRoundTrip(t *testing.T) {
	ctx := context.Background()
	const symbol = "OrphanedHelper"
	rows := [][]string{{symbol}}

	// Direction A: writer input is the URL, reader input is the bare form.
	storeA := &spyGraphInsightStore{}
	n := persistRememberInsights(ctx, storeA, "https://github.com/owner/repo", codegraph.TemplateInsightDeadCode, rows)
	if n != 1 {
		t.Fatalf("writer persisted %d records, want 1", n)
	}
	if len(storeA.records) != 1 || storeA.records[0].Repo != "owner/repo" {
		t.Fatalf("writer stored under %q, want owner/repo", storeA.records)
	}

	symA := rememberTestSym(symbol)
	resultA := compound.Understand(ctx, symA, rememberTestGraph(symA), compound.UnderstandOpts{
		Repo:      "owner/repo",
		Learnings: storeA,
	})
	if !priorLearningsHas(resultA.PriorLearnings, symbol) {
		t.Error("understand (bare owner/repo) did not surface the URL-stored graph insight")
	}

	// Direction B: writer input is the bare form, reader input is the URL.
	storeB := &spyGraphInsightStore{}
	n = persistRememberInsights(ctx, storeB, "owner/repo", codegraph.TemplateInsightDeadCode, rows)
	if n != 1 {
		t.Fatalf("writer persisted %d records, want 1", n)
	}
	if len(storeB.records) != 1 || storeB.records[0].Repo != "owner/repo" {
		t.Fatalf("writer stored under %q, want owner/repo", storeB.records)
	}

	symB := rememberTestSym(symbol)
	resultB := compound.Understand(ctx, symB, rememberTestGraph(symB), compound.UnderstandOpts{
		Repo:      "https://github.com/owner/repo",
		Learnings: storeB,
	})
	if !priorLearningsHas(resultB.PriorLearnings, symbol) {
		t.Error("understand (GitHub URL) did not surface the bare-owner/repo-stored graph insight")
	}
}

func priorLearningsHas(recs []learnings.Record, symbol string) bool {
	for _, r := range recs {
		if r.Symbol == symbol {
			return true
		}
	}
	return false
}
