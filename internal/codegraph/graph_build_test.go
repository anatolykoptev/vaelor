package codegraph

import (
	"reflect"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// TestBuildGraphSymbolComplexityProps verifies that buildGraph adds complexity
// and lines properties to function/method Symbol vertices, but not to structs.
func TestBuildGraphSymbolComplexityProps(t *testing.T) {
	t.Parallel()

	root := "/repo"
	files := []*ingest.File{
		{Path: "/repo/main.go", RelPath: "main.go", Language: "go", Size: 100},
	}
	symbols := []*parser.Symbol{
		{
			Name: "Foo", Kind: parser.KindFunction,
			File: "/repo/main.go", StartLine: 1, EndLine: 5,
			Body: "if x { for y { } }",
		},
		{
			Name: "Bar", Kind: parser.KindStruct,
			File: "/repo/main.go", StartLine: 7, EndLine: 10,
		},
	}
	cg := &callgraph.CallGraph{}
	vertices, _, _ := buildGraph(buildGraphInput{Root: root, Files: files, Symbols: symbols, CallGraph: cg})

	var fooFound, barFound bool
	for _, v := range vertices {
		if v.Label != "Symbol" {
			continue
		}
		switch v.Props["name"] {
		case "Foo":
			fooFound = true
			if v.Props["complexity"] == "" {
				t.Error("Foo: missing complexity prop")
			}
			if v.Props["lines"] != "5" {
				t.Errorf("Foo: lines = %q, want 5", v.Props["lines"])
			}
		case "Bar":
			barFound = true
			if _, ok := v.Props["complexity"]; ok {
				t.Error("Bar (struct): should not have complexity prop")
			}
			if _, ok := v.Props["lines"]; ok {
				t.Error("Bar (struct): should not have lines prop")
			}
		}
	}
	if !fooFound {
		t.Error("Foo symbol vertex not found")
	}
	if !barFound {
		t.Error("Bar symbol vertex not found")
	}
}

// TestBuildGraphInheritsEdges verifies that buildGraph creates INHERITS edges
// from type relationships when both subject and target are known symbols.
func TestBuildGraphInheritsEdges(t *testing.T) {
	t.Parallel()

	root := "/repo"
	files := []*ingest.File{
		{Path: "/repo/main.go", RelPath: "main.go", Language: "go", Size: 100},
	}
	symbols := []*parser.Symbol{
		{Name: "Reader", Kind: parser.KindInterface, File: "/repo/main.go", StartLine: 1, EndLine: 5},
		{Name: "MyReader", Kind: parser.KindStruct, File: "/repo/main.go", StartLine: 7, EndLine: 15},
	}
	rels := []parser.TypeRelationship{
		{Subject: "MyReader", Target: "Reader", Kind: parser.RelEmbeds, Line: 8, File: "/repo/main.go"},
	}
	cg := &callgraph.CallGraph{}
	_, edges, _ := buildGraph(buildGraphInput{Root: root, Files: files, Symbols: symbols, CallGraph: cg, Rels: rels})

	found := false
	wantFrom := "MyReader" + compositeKeyDelim + "main.go"
	wantTo := "Reader" + compositeKeyDelim + "main.go"
	for _, e := range edges {
		if e.EdgeLabel == "INHERITS" && e.FromKey == wantFrom && e.ToKey == wantTo {
			found = true
		}
	}
	if !found {
		t.Error("missing INHERITS edge: MyReader -> Reader")
	}
}

// TestBuildGraphImplementsEdges verifies that a RelImplements relationship (the
// kind produced by the go/types satisfaction pass) whose interface target resolves
// to a known Symbol yields an IMPLEMENTS Symbol→Symbol edge. This is the Go path
// tree-sitter cannot see: two concrete types satisfying one interface.
func TestBuildGraphImplementsEdges(t *testing.T) {
	t.Parallel()

	root := "/repo"
	files := []*ingest.File{
		{Path: "/repo/forge.go", RelPath: "forge.go", Language: "go", Size: 100},
	}
	symbols := []*parser.Symbol{
		{Name: "Forge", Kind: parser.KindInterface, File: "/repo/forge.go", StartLine: 1, EndLine: 5},
		{Name: "GitHubForge", Kind: parser.KindStruct, File: "/repo/forge.go", StartLine: 7, EndLine: 15},
		{Name: "GitLabForge", Kind: parser.KindStruct, File: "/repo/forge.go", StartLine: 17, EndLine: 25},
	}
	rels := []parser.TypeRelationship{
		{Subject: "GitHubForge", Target: "Forge", Kind: parser.RelImplements, File: "/repo/forge.go"},
		{Subject: "GitLabForge", Target: "Forge", Kind: parser.RelImplements, File: "/repo/forge.go"},
	}
	cg := &callgraph.CallGraph{}
	_, edges, _ := buildGraph(buildGraphInput{Root: root, Files: files, Symbols: symbols, CallGraph: cg, Rels: rels})

	wantTo := "Forge" + compositeKeyDelim + "forge.go"
	var gotGitHub, gotGitLab bool
	for _, e := range edges {
		if e.EdgeLabel != "IMPLEMENTS" || e.ToKey != wantTo {
			continue
		}
		switch e.FromKey {
		case "GitHubForge" + compositeKeyDelim + "forge.go":
			gotGitHub = true
		case "GitLabForge" + compositeKeyDelim + "forge.go":
			gotGitLab = true
		}
	}
	if !gotGitHub {
		t.Error("missing IMPLEMENTS edge: GitHubForge -> Forge")
	}
	if !gotGitLab {
		t.Error("missing IMPLEMENTS edge: GitLabForge -> Forge")
	}
}

// TestBuildGraphPageRankProps verifies that buildGraph attaches PageRank scores
// to Symbol vertices when there are CALLS edges in the call graph.
func TestBuildGraphPageRankProps(t *testing.T) {
	t.Parallel()

	root := "/repo"
	files := []*ingest.File{
		{Path: "/repo/main.go", RelPath: "main.go", Language: "go", Size: 100},
		{Path: "/repo/util.go", RelPath: "util.go", Language: "go", Size: 80},
	}
	symMain := &parser.Symbol{
		Name: "main", Kind: parser.KindFunction,
		File: "/repo/main.go", StartLine: 1, EndLine: 5, Body: "helper()",
	}
	symHelper := &parser.Symbol{
		Name: "helper", Kind: parser.KindFunction,
		File: "/repo/util.go", StartLine: 1, EndLine: 3, Body: "return",
	}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{symMain, symHelper},
		Edges: []callgraph.CallEdge{
			{Caller: symMain, Callee: symHelper, Line: 2},
		},
	}
	vertices, _, _ := buildGraph(buildGraphInput{Root: root, Files: files, Symbols: []*parser.Symbol{symMain, symHelper}, CallGraph: cg})

	var mainPR, helperPR string
	for _, v := range vertices {
		if v.Label != "Symbol" {
			continue
		}
		switch v.Props["name"] {
		case "main":
			mainPR = v.Props["pagerank"]
		case "helper":
			helperPR = v.Props["pagerank"]
		}
	}

	if mainPR == "" {
		t.Error("main: missing pagerank prop")
	}
	if helperPR == "" {
		t.Error("helper: missing pagerank prop")
	}
	// helper is called by main, so helper should have higher PageRank.
	if helperPR <= mainPR {
		t.Errorf("helper pagerank (%s) should be greater than main pagerank (%s)", helperPR, mainPR)
	}
}

// TestBuildGraphInheritsEdgesExternalTarget verifies that INHERITS edges are
// skipped when the target type is not a known symbol in the repository.
func TestBuildGraphInheritsEdgesExternalTarget(t *testing.T) {
	t.Parallel()

	root := "/repo"
	files := []*ingest.File{
		{Path: "/repo/main.go", RelPath: "main.go", Language: "go", Size: 100},
	}
	symbols := []*parser.Symbol{
		{Name: "MyReader", Kind: parser.KindStruct, File: "/repo/main.go", StartLine: 7, EndLine: 15},
	}
	rels := []parser.TypeRelationship{
		{Subject: "MyReader", Target: "ExternalInterface", Kind: parser.RelImplements, Line: 8, File: "/repo/main.go"},
	}
	cg := &callgraph.CallGraph{}
	_, edges, _ := buildGraph(buildGraphInput{Root: root, Files: files, Symbols: symbols, CallGraph: cg, Rels: rels})

	for _, e := range edges {
		if e.EdgeLabel == "INHERITS" || e.EdgeLabel == "IMPLEMENTS" {
			t.Errorf("unexpected %s edge: %s -> %s (target should be external)", e.EdgeLabel, e.FromKey, e.ToKey)
		}
	}
}

func TestBuildGraphCallEdgeHeuristicProp(t *testing.T) {
	t.Parallel()

	caller := &parser.Symbol{Name: "main", Kind: parser.KindFunction, File: "/repo/main.py", StartLine: 1, EndLine: 8}
	callee := &parser.Symbol{Name: "spin", Kind: parser.KindMethod, File: "/repo/service.py", StartLine: 1, EndLine: 5}
	edge := callgraph.CallEdge{Caller: caller, Callee: callee, CalleeName: "spin", Receiver: "obj", Line: 3}
	heuristic := reflect.ValueOf(&edge).Elem().FieldByName("Heuristic")
	if !heuristic.IsValid() {
		t.Fatal("CallEdge.Heuristic missing")
	}
	heuristic.SetBool(true)

	files := []*ingest.File{
		{Path: "/repo/main.py", RelPath: "main.py", Language: "python", Size: 100},
		{Path: "/repo/service.py", RelPath: "service.py", Language: "python", Size: 100},
	}
	_, edges, _ := buildGraph(buildGraphInput{
		Root:      "/repo",
		Files:     files,
		Symbols:   []*parser.Symbol{caller, callee},
		CallGraph: &callgraph.CallGraph{Edges: []callgraph.CallEdge{edge}},
	})
	for _, got := range edges {
		if got.EdgeLabel != "CALLS" {
			continue
		}
		if got.Props["heuristic"] != "true" {
			t.Fatalf("CALLS heuristic prop = %q, want true", got.Props["heuristic"])
		}
		return
	}
	t.Fatal("CALLS edge missing")
}

func TestBuildGraphDeduplicatesSameTargetExtendsEdges(t *testing.T) {
	t.Parallel()

	root := "/repo"
	files := []*ingest.File{
		{Path: "/repo/c.py", RelPath: "c.py", Language: "python", Size: 100},
		{Path: "/repo/a.py", RelPath: "a.py", Language: "python", Size: 100},
	}
	symbols := []*parser.Symbol{
		{Name: "C", Kind: parser.KindClass, File: "/repo/c.py", StartLine: 1, EndLine: 4},
		{Name: "Base", Kind: parser.KindClass, File: "/repo/a.py", StartLine: 1, EndLine: 4},
	}
	rels := []parser.TypeRelationship{
		{Subject: "C", Target: "Base", TargetPath: "a.Base", TargetModule: "a", Kind: parser.RelExtends, File: "/repo/c.py"},
		{Subject: "C", Target: "Base", TargetPath: "b.Base", TargetModule: "b", Kind: parser.RelExtends, File: "/repo/c.py"},
	}
	_, edges, _ := buildGraph(buildGraphInput{
		Root: root, Files: files, Symbols: symbols,
		CallGraph: &callgraph.CallGraph{}, Rels: rels,
	})

	wantFrom := "C" + compositeKeyDelim + "c.py"
	wantTo := "Base" + compositeKeyDelim + "a.py"
	count := 0
	for _, e := range edges {
		if e.EdgeLabel == edgeLabelInherits && e.FromKey == wantFrom && e.ToKey == wantTo {
			count++
		}
	}
	if count != 1 {
		t.Errorf("INHERITS edges for C -> Base = %d, want 1", count)
	}
}

func TestBuildGraphFunctionReferenceEdgeIsMarkedCall(t *testing.T) {
	t.Parallel()

	module := &parser.Symbol{Name: "<module>", Kind: parser.KindModule, File: "/repo/app.py", StartLine: 1, EndLine: 1}
	callback := &parser.Symbol{Name: "callback", Kind: parser.KindFunction, File: "/repo/app.py", StartLine: 2, EndLine: 4}
	edge := callgraph.CallEdge{Caller: module, Callee: callback, CalleeName: "callback", Line: 8}
	isArgRef := reflect.ValueOf(&edge).Elem().FieldByName("IsArgRef")
	if !isArgRef.IsValid() {
		t.Fatal("CallEdge.IsArgRef missing")
	}
	isArgRef.SetBool(true)

	files := []*ingest.File{{Path: "/repo/app.py", RelPath: "app.py", Language: "python", Size: 100}}
	vertices, edges, _ := buildGraph(buildGraphInput{
		Root:      "/repo",
		Files:     files,
		Symbols:   []*parser.Symbol{module, callback},
		CallGraph: &callgraph.CallGraph{Edges: []callgraph.CallEdge{edge}},
	})

	wantFrom := "<module>" + compositeKeyDelim + "app.py"
	wantTo := "callback" + compositeKeyDelim + "app.py"
	found := false
	for _, got := range edges {
		if got.FromKey == wantFrom && got.ToKey == wantTo {
			found = true
			if got.EdgeLabel != "CALLS" {
				t.Fatalf("edge label = %q, want existing CALLS kind", got.EdgeLabel)
			}
			if got.Props["reference"] != "true" {
				t.Fatalf("reference prop = %q, want true", got.Props["reference"])
			}
		}
	}
	if !found {
		t.Fatalf("reference edge %s -> %s missing; edges=%+v", wantFrom, wantTo, edges)
	}
	moduleVertex := false
	for _, vertex := range vertices {
		if vertex.Label == "Symbol" && vertex.Props["name"] == "<module>" && vertex.Props["file"] == "app.py" {
			moduleVertex = true
		}
	}
	if !moduleVertex {
		t.Error("synthetic module caller vertex missing")
	}
}
