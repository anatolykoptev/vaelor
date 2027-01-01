package explore

import (
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestCountIncomingCallsIssue970Round2ModuleReferencesDoNotCount(t *testing.T) {
	t.Parallel()
	module := &parser.Symbol{Name: parser.ModuleCallerName, Kind: parser.KindModule, File: "/repo/app.py"}
	callback := &parser.Symbol{Name: "callback", Kind: parser.KindFunction, File: "/repo/app.py"}
	caller := &parser.Symbol{Name: "caller", Kind: parser.KindFunction, File: "/repo/app.py"}
	cg := &callgraph.CallGraph{Edges: []callgraph.CallEdge{
		{Caller: module, Callee: callback, IsArgRef: true},
		{Caller: caller, Callee: callback},
	}}
	counts := countIncomingCalls(cg)
	if counts[callback] != 1 {
		t.Errorf("callback incoming count = %d, want only the real call (1)", counts[callback])
	}
}

func TestBuildTopSymbolsIssue970Round2ModuleReferencesDoNotRank(t *testing.T) {
	t.Parallel()
	module := &parser.Symbol{Name: parser.ModuleCallerName, Kind: parser.KindModule, File: "/repo/app.py"}
	callback := &parser.Symbol{Name: "callback", Kind: parser.KindFunction, File: "/repo/app.py"}
	caller := &parser.Symbol{Name: "caller", Kind: parser.KindFunction, File: "/repo/app.py"}
	other := &parser.Symbol{Name: "other", Kind: parser.KindFunction, File: "/repo/app.py"}
	cg := &callgraph.CallGraph{Edges: []callgraph.CallEdge{
		{Caller: module, Callee: callback, IsArgRef: true},
		{Caller: module, Callee: callback, IsArgRef: true},
		{Caller: caller, Callee: other},
	}}
	top := buildTopSymbols([]*parser.Symbol{module, callback, caller, other}, countIncomingCalls(cg), "/repo")
	if len(top) != 1 || top[0].Name != "other" || top[0].CallCount != 1 {
		t.Fatalf("top symbols = %+v, want only other with one real call", top)
	}
}

func TestBuildCommunityOverviewIssue970Round2ModuleVerticesExcluded(t *testing.T) {
	t.Parallel()
	g1 := []*parser.Symbol{mkSym("g1a", "g1.go"), mkSym("g1b", "g1.go"), mkSym("g1c", "g1.go"), mkSym("g1d", "g1.go")}
	g2 := []*parser.Symbol{mkSym("g2a", "g2.go"), mkSym("g2b", "g2.go"), mkSym("g2c", "g2.go"), mkSym("g2d", "g2.go")}
	module := &parser.Symbol{Name: parser.ModuleCallerName, Kind: parser.KindModule, File: "/repo/g1.go"}
	all := append(append([]*parser.Symbol{}, g1...), g2...)
	all = append(all, module)
	edges := append(connect(g1), connect(g2)...)
	for _, sym := range g1 {
		edges = append(edges, callgraph.CallEdge{Caller: module, Callee: sym, IsArgRef: true})
	}
	overview := buildCommunityOverview(t.Context(), &callgraph.CallGraph{Symbols: all, Edges: edges}, "/repo")
	if overview == nil {
		t.Fatal("expected community overview")
	}
	for _, cluster := range overview.Clusters {
		for _, name := range cluster.Symbols {
			if name == parser.ModuleCallerName+":g1.go" || name == parser.ModuleCallerName {
				t.Errorf("module vertex appears in community %d: %+v", cluster.ID, cluster)
			}
		}
	}
}
