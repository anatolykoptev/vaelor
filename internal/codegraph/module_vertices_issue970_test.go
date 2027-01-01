package codegraph

import (
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestBuildGraphIssue970ModuleCallerSymbolEndpointsResolve(t *testing.T) {
	t.Parallel()

	source := []byte("def callback():\n    pass\n\nHANDLERS = {'raw': callback}\n")
	parsed, calls, err := parser.ParseFileWithCalls("/repo/app.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFileWithCalls: %v", err)
	}
	cg := callgraph.BuildCallGraph(parsed.Symbols, calls)
	files := []*ingest.File{{Path: "/repo/app.py", RelPath: "app.py", Language: "python", Size: 100}}
	vertices, edges, _ := buildGraph(buildGraphInput{
		Root:      "/repo",
		Files:     files,
		Symbols:   cg.Symbols,
		CallGraph: cg,
	})

	moduleVertex := false
	vertexKeys := make(map[string]bool, len(vertices))
	for _, vertex := range vertices {
		if vertex.Label == "Module" {
			t.Errorf("module caller uses the unknown Module label: %+v", vertex)
		}
		vertexKeys[vertex.Label+compositeKeyDelim+vertexKey(vertex)] = true
		if vertex.Label == "Symbol" && vertex.Props["name"] == parser.ModuleCallerName && vertex.Props["kind"] == "module" {
			moduleVertex = true
		}
	}
	if !moduleVertex {
		t.Fatal("module caller missing as a Symbol vertex with kind module")
	}
	for _, got := range edges {
		if !vertexKeys[got.FromLabel+compositeKeyDelim+got.FromKey] {
			t.Errorf("edge %s %s->%s has an unresolved source endpoint", got.EdgeLabel, got.FromKey, got.ToKey)
		}
		if !vertexKeys[got.ToLabel+compositeKeyDelim+got.ToKey] {
			t.Errorf("edge %s %s->%s has an unresolved target endpoint", got.EdgeLabel, got.FromKey, got.ToKey)
		}
	}

	wantFrom := parser.ModuleCallerName + compositeKeyDelim + "app.py"
	wantTo := "callback" + compositeKeyDelim + "app.py"
	found := false
	for _, got := range edges {
		if got.EdgeLabel == "CALLS" && got.FromKey == wantFrom && got.ToKey == wantTo {
			found = true
			if got.FromLabel != "Symbol" || got.ToLabel != "Symbol" {
				t.Errorf("reference edge labels = %s -> %s, want Symbol -> Symbol", got.FromLabel, got.ToLabel)
			}
			if got.Props["reference"] != "true" {
				t.Errorf("reference prop = %q, want true", got.Props["reference"])
			}
		}
	}
	if !found {
		t.Fatalf("module reference edge missing; edges=%+v", edges)
	}

	orphanQueries := map[string]string{
		"scoring":  buildDeadCodeScoringQuery(10),
		"template": templates["dead_code"].Cypher,
	}
	for name, query := range orphanQueries {
		if !strings.Contains(query, "OPTIONAL MATCH (caller:Symbol)-[:CALLS]->(s)") {
			t.Errorf("%s orphan query does not match every Symbol caller: %s", name, query)
		}
		if strings.Contains(query, "caller.kind") || strings.Contains(query, "reference") {
			t.Errorf("%s orphan query excludes module or reference callers: %s", name, query)
		}
	}
}

func TestCountNonModuleSymbolsIssue970ExcludesModuleKind(t *testing.T) {
	t.Parallel()
	function := &parser.Symbol{Name: "run", Kind: parser.KindFunction}
	module := &parser.Symbol{Name: parser.ModuleCallerName, Kind: parser.KindModule}
	if got := parser.CountNonModuleSymbols([]*parser.Symbol{function, module}); got != 1 {
		t.Fatalf("non-module symbol count = %d, want 1", got)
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

func TestInjectCommunitiesIssue970ModuleVerticesExcluded(t *testing.T) {
	t.Parallel()

	vertex := func(name, kind string) vertexData {
		return vertexData{Label: "Symbol", Props: map[string]string{"name": name, "kind": kind, "file": name + ".py"}}
	}
	edge := func(from, to string) edgeData {
		return edgeData{
			FromLabel: "Symbol", FromKey: from + compositeKeyDelim + from + ".py",
			ToLabel: "Symbol", ToKey: to + compositeKeyDelim + to + ".py",
			EdgeLabel: "CALLS", Props: map[string]string{},
		}
	}
	vertices := []vertexData{vertex("a", "function"), vertex("b", "function"), vertex("c", "function"), vertex("d", "function"), vertex(parser.ModuleCallerName, "module")}
	edges := []edgeData{edge("a", "b"), edge("c", "d"), edge(parser.ModuleCallerName, "a"), edge(parser.ModuleCallerName, "c")}
	injectCommunities(vertices, edges)

	communities := make(map[string]string, len(vertices))
	for _, v := range vertices {
		communities[v.Props["name"]] = v.Props["community"]
	}
	if communities[parser.ModuleCallerName] != "" {
		t.Fatalf("module caller received community %q", communities[parser.ModuleCallerName])
	}
	if communities["a"] == "" || communities["c"] == "" || communities["a"] == communities["c"] {
		t.Fatalf("module reference edges joined distinct communities: %+v", communities)
	}
}
