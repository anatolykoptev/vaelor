package embeddings

import (
	"context"
	"strings"
	"testing"
)

func TestGraphSubArmPageRank_QuerySeededPPRReordersCandidates(t *testing.T) {
	t.Parallel()

	exp := &Expander{execCypherFn: func(_ context.Context, _ string, cypher string, _ string) [][]string {
		if strings.Contains(cypher, "-[:CALLS]->") {
			return [][]string{
				{"DomainLeaf", "internal/embed/leaf.go", "DomainHub", "internal/embed/hub.go"},
			}
		}
		return [][]string{
			{"DomainLeaf", "internal/embed/leaf.go"},
			{"DomainHub", "internal/embed/hub.go"},
		}
	}}

	hits := exp.graphSubArmPageRank(context.Background(), "graph", []string{"embed"}, make(map[string]bool), 10)
	if len(hits) < 2 {
		t.Fatalf("expected both query-matched candidates, got %+v", hits)
	}
	if hits[0].SymbolName != "DomainHub" {
		t.Fatalf("query-seeded personalized PageRank should rank DomainHub first, got %+v", hits)
	}
}
