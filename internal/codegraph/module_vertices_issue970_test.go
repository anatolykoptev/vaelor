package codegraph

import (
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestBuildGraphIssue970Round2ModuleVertexIsNotASymbol(t *testing.T) {
	t.Parallel()

	module := &parser.Symbol{Name: parser.ModuleCallerName, Kind: parser.KindModule, File: "/repo/app.py", StartLine: 1, EndLine: 1}
	callback := &parser.Symbol{Name: "callback", Kind: parser.KindFunction, File: "/repo/app.py", StartLine: 2, EndLine: 4}
	edge := callgraph.CallEdge{Caller: module, Callee: callback, CalleeName: "callback", Line: 8, IsArgRef: true}
	files := []*ingest.File{{Path: "/repo/app.py", RelPath: "app.py", Language: "python", Size: 100}}
	vertices, edges, _ := buildGraph(buildGraphInput{
		Root:      "/repo",
		Files:     files,
		Symbols:   []*parser.Symbol{module, callback},
		CallGraph: &callgraph.CallGraph{Edges: []callgraph.CallEdge{edge}},
	})

	for _, vertex := range vertices {
		if vertex.Label == "Symbol" && vertex.Props["name"] == parser.ModuleCallerName {
			t.Errorf("module caller persisted as a Symbol vertex: %+v", vertex)
		}
	}
	moduleVertex := false
	for _, vertex := range vertices {
		if vertex.Label == "Module" && vertex.Props["name"] == parser.ModuleCallerName {
			moduleVertex = true
		}
	}
	if !moduleVertex {
		t.Error("module caller auxiliary vertex missing")
	}

	wantFrom := parser.ModuleCallerName + compositeKeyDelim + "app.py"
	wantTo := "callback" + compositeKeyDelim + "app.py"
	found := false
	for _, got := range edges {
		if got.EdgeLabel == "CALLS" && got.FromKey == wantFrom && got.ToKey == wantTo {
			found = true
			if got.FromLabel != "Module" || got.ToLabel != "Symbol" {
				t.Errorf("reference edge labels = %s -> %s, want Module -> Symbol", got.FromLabel, got.ToLabel)
			}
			if got.Props["reference"] != "true" {
				t.Errorf("reference prop = %q, want true", got.Props["reference"])
			}
		}
	}
	if !found {
		t.Fatalf("module reference edge missing; edges=%+v", edges)
	}
}

func TestComputeSymbolPageRankIssue970Round2ModuleVerticesDoNotChangeScores(t *testing.T) {
	t.Parallel()

	const root = "/repo"
	foo := &parser.Symbol{Name: "foo", Kind: parser.KindFunction, File: "/repo/a.py", StartLine: 1, EndLine: 3}
	bar := &parser.Symbol{Name: "bar", Kind: parser.KindFunction, File: "/repo/b.py", StartLine: 1, EndLine: 3}
	module := &parser.Symbol{Name: parser.ModuleCallerName, Kind: parser.KindModule, File: "/repo/b.py", StartLine: 1, EndLine: 1}
	baseEdge := callgraph.CallEdge{Caller: foo, Callee: bar, CalleeName: "bar", Line: 2}
	base := computeSymbolPageRank(root, []*parser.Symbol{foo, bar}, &callgraph.CallGraph{Edges: []callgraph.CallEdge{baseEdge}})
	withModule := computeSymbolPageRank(root, []*parser.Symbol{foo, bar, module}, &callgraph.CallGraph{Edges: []callgraph.CallEdge{
		baseEdge,
		{Caller: module, Callee: bar, CalleeName: "bar", Line: 4, IsArgRef: true},
	}})

	for _, sym := range []*parser.Symbol{foo, bar} {
		key := sym.Name + "\x00" + relPath(sym.File, root)
		if base[key] == 0 || withModule[key] != base[key] {
			t.Errorf("%s pagerank changed by module vertex: base=%v with=%v", key, base[key], withModule[key])
		}
	}
	for key := range withModule {
		if key == parser.ModuleCallerName+"\x00b.py" {
			t.Errorf("module vertex participates in pagerank scores: %v", withModule)
		}
	}
}
