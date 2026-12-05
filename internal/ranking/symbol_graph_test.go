package ranking

import (
	"fmt"
	"math"
	"testing"
)

func TestBuildWeightedSymbolGraphSqrtNumRefs(t *testing.T) {
	t.Parallel()

	var nodes []SymbolNode
	var edges []SymbolCallEdge
	for i := range 100 {
		caller := fmt.Sprintf("bigCaller%d", i)
		nodes = append(nodes, SymbolNode{Name: caller, File: "big.go"})
		edges = append(edges, SymbolCallEdge{
			CallerName: caller, CallerFile: "big.go",
			CalleeName: "big", CalleeFile: "big.go",
		})
	}
	for i := range 4 {
		caller := fmt.Sprintf("smallCaller%d", i)
		nodes = append(nodes, SymbolNode{Name: caller, File: "small.go"})
		edges = append(edges, SymbolCallEdge{
			CallerName: caller, CallerFile: "small.go",
			CalleeName: "small", CalleeFile: "small.go",
		})
	}
	nodes = append(nodes,
		SymbolNode{Name: "big", File: "big.go"},
		SymbolNode{Name: "small", File: "small.go"},
	)

	graph := BuildWeightedSymbolGraph(nodes, edges, nil)
	bigWeight := graph[SymbolKey("bigCaller0", "big.go")][SymbolKey("big", "big.go")]
	smallWeight := graph[SymbolKey("smallCaller0", "small.go")][SymbolKey("small", "small.go")]
	if ratio := bigWeight / smallWeight; math.Abs(ratio-5.0) > 0.01 {
		t.Errorf("sqrt(num_refs) ratio = %.4f, want 5.0 (sqrt(100)/sqrt(4)), not 25.0", ratio)
	}
}

func TestBuildWeightedSymbolGraphAiderDiscountsAndSeedBoost(t *testing.T) {
	t.Parallel()

	nodes := []SymbolNode{
		{Name: "caller", File: "caller.go"},
		{Name: "_priv", File: "priv.go"},
		{Name: "public", File: "public.go"},
		{Name: "target", File: "target.go"},
	}
	edges := []SymbolCallEdge{
		{CallerName: "caller", CallerFile: "caller.go", CalleeName: "_priv", CalleeFile: "priv.go"},
		{CallerName: "caller", CallerFile: "caller.go", CalleeName: "public", CalleeFile: "public.go"},
		{CallerName: "caller", CallerFile: "caller.go", CalleeName: "target", CalleeFile: "target.go"},
	}

	graph := BuildWeightedSymbolGraph(nodes, edges, nil)
	caller := graph[SymbolKey("caller", "caller.go")]
	if got, want := caller[SymbolKey("_priv", "priv.go")], 0.1*caller[SymbolKey("public", "public.go")]; math.Abs(got-want) > 1e-9 {
		t.Errorf("private edge weight = %.6f, want 0.1x public %.6f", got, want)
	}

	targetKey := SymbolKey("target", "target.go")
	seeded := BuildWeightedSymbolGraph(nodes, edges, map[string]float64{targetKey: QuerySeedPersonalizationWeight})
	if got, want := seeded[SymbolKey("caller", "caller.go")][targetKey], 10.0*caller[targetKey]; math.Abs(got-want) > 1e-9 {
		t.Errorf("seeded edge weight = %.6f, want 10x unseeded %.6f", got, want)
	}
}

func TestBuildWeightedSymbolGraphCommonNameDiscount(t *testing.T) {
	t.Parallel()

	nodes := []SymbolNode{
		{Name: "caller", File: "caller.go"},
		{Name: "unique", File: "unique.go"},
	}
	for i := range 6 {
		nodes = append(nodes, SymbolNode{Name: "init", File: fmt.Sprintf("init%d.go", i)})
	}
	edges := []SymbolCallEdge{
		{CallerName: "caller", CallerFile: "caller.go", CalleeName: "init", CalleeFile: "init0.go"},
		{CallerName: "caller", CallerFile: "caller.go", CalleeName: "unique", CalleeFile: "unique.go"},
	}

	graph := BuildWeightedSymbolGraph(nodes, edges, nil)
	caller := graph[SymbolKey("caller", "caller.go")]
	if got, want := caller[SymbolKey("init", "init0.go")], 0.1*caller[SymbolKey("unique", "unique.go")]; math.Abs(got-want) > 1e-9 {
		t.Errorf("common-name edge weight = %.6f, want 0.1x unique %.6f", got, want)
	}
}

func TestSymbolKeyRoundTrip(t *testing.T) {
	t.Parallel()

	name, file := SplitSymbolKey(SymbolKey("Decode", "internal/codec/decode.go"))
	if name != "Decode" || file != "internal/codec/decode.go" {
		t.Errorf("SplitSymbolKey round trip = %q, %q", name, file)
	}
}

func TestCountSymbolDefinitionsCountsFilesNotDuplicateNodes(t *testing.T) {
	t.Parallel()

	var nodes []SymbolNode
	for range 6 {
		nodes = append(nodes, SymbolNode{Name: "init", File: "same.go"})
	}
	if got := countSymbolDefinitions(nodes)["init"]; got != 1 {
		t.Errorf("same-file duplicate nodes count = %d, want 1 file-level definition", got)
	}
}
