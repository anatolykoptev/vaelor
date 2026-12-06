package embeddings

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/ranking"
)

func TestGraphSubArmPageRankQuerySeedChangesNeighborhoodRank(t *testing.T) {
	t.Parallel()

	row := func(name, file, calleeName, calleeFile, pagerank string) []string {
		return []string{name, file, "function", calleeName, calleeFile, pagerank}
	}
	rows := [][]string{
		row("handlerA", "handler_a.go", "helperA", "helper_a.go", "0.1"),
		row("handlerA", "handler_a.go", "core", "core.go", "0.1"),
		row("handlerB", "handler_b.go", "helperB", "helper_b.go", "0.1"),
		row("handlerB", "handler_b.go", "core", "core.go", "0.1"),
		row("helperA", "helper_a.go", "null", "null", "0.1"),
		row("helperB", "helper_b.go", "null", "null", "0.1"),
		row("core", "core.go", "null", "null", "1.0"),
	}
	for i := range 8 {
		caller := fmt.Sprintf("caller%d", i)
		rows = append(rows, row(caller, caller+".go", "core", "core.go", "0.1"))
	}

	exp := &Expander{execCypherFn: func(_ context.Context, _, cypher, colDefs string) [][]string {
		if !strings.Contains(cypher, "OPTIONAL MATCH") || !strings.Contains(colDefs, "callee_name") {
			return nil
		}
		return rows
	}}

	contains := func(hits []GraphHit, symbol string) bool {
		for _, hit := range hits {
			if hit.SymbolName == symbol {
				return true
			}
		}
		return false
	}

	handlerASeeded := exp.graphSubArmPageRank(context.Background(), "g", []string{"handlera"}, map[string]bool{}, 20)
	handlerBSeeded := exp.graphSubArmPageRank(context.Background(), "g", []string{"handlerb"}, map[string]bool{}, 20)

	if !contains(handlerASeeded, "helperA") {
		t.Fatalf("helperA missing when its caller handlerA is the query seed: %+v", handlerASeeded)
	}
	if contains(handlerBSeeded, "helperA") {
		t.Fatalf("helperA must not be reachable when only handlerB is seeded; query seed had no effect: %+v", handlerBSeeded)
	}
	if !contains(handlerBSeeded, "helperB") {
		t.Fatalf("helperB missing when its caller handlerB is the query seed: %+v", handlerBSeeded)
	}
}

func TestSymbolQuerySeedsMatchNameAndFile(t *testing.T) {
	t.Parallel()

	nodes := []ranking.SymbolNode{
		{Name: "Pipeline", File: "internal/embeddings/pipeline.go"},
		{Name: "Embedder", File: "internal/embed/client.go"},
		{Name: "Writer", File: "internal/util/writer.go"},
	}
	seeds := symbolQuerySeeds(nodes, []string{"embed"})
	for _, node := range nodes[:2] {
		key := ranking.SymbolKey(node.Name, node.File)
		if seeds[key] != ranking.QuerySeedPersonalizationWeight {
			t.Errorf("%s/%s should be a query seed at weight %.1f; seeds=%+v",
				node.Name, node.File, ranking.QuerySeedPersonalizationWeight, seeds)
		}
	}
	if _, ok := seeds[ranking.SymbolKey("Writer", "internal/util/writer.go")]; ok {
		t.Errorf("unmatched Writer must not be a seed: %+v", seeds)
	}
}

func TestParseGraphAdjacencyRowsTreatsStringifiedSQLNullAsNoCallee(t *testing.T) {
	t.Parallel()

	adj := parseGraphAdjacencyRows([][]string{
		{"leaf", "leaf.go", "function", "<nil>", "<nil>", "0.1"},
	})
	if len(adj.edges) != 0 {
		t.Fatalf("stringified SQL NULL callee produced an edge: %+v", adj.edges)
	}
	if len(adj.nodes) != 1 || adj.nodes[0].Name != "leaf" {
		t.Fatalf("leaf node was not retained: %+v", adj.nodes)
	}
}

func TestGraphCandidatesMergedOutputIncludesPPRNeighbors(t *testing.T) {
	t.Parallel()

	row := func(name, file, calleeName, calleeFile, pagerank string) []string {
		return []string{name, file, "function", calleeName, calleeFile, pagerank}
	}
	rows := [][]string{
		row("handlerA", "handler_a.go", "helperA", "helper_a.go", "0.1"),
		row("helperA", "helper_a.go", "null", "null", "0.1"),
		row("unrelatedFoo", "unrelated.go", "null", "null", "0.1"),
	}

	exp := &Expander{execCypherFn: func(_ context.Context, _, cypher, colDefs string) [][]string {
		if !strings.Contains(cypher, "OPTIONAL MATCH") || !strings.Contains(colDefs, "callee_name") {
			return nil
		}
		return rows
	}}

	seeds := []SearchResult{{
		FilePath:   "unrelated.go",
		SymbolName: "unrelatedFoo",
		SymbolKind: "function",
	}}

	contains := func(hits []GraphHit, symbol string) bool {
		for _, hit := range hits {
			if hit.SymbolName == symbol {
				return true
			}
		}
		return false
	}

	merged := exp.GraphCandidates(context.Background(), "g", []string{"handlera"}, seeds, nil, nil)
	if !contains(merged, "helperA") {
		t.Fatalf("helperA (callee of the query-matched seed handlerA) missing from merged output: %+v", merged)
	}
	if contains(merged, "unrelatedFoo") {
		t.Fatalf("unrelated dense seed must not appear in merged output: %+v", merged)
	}
}
