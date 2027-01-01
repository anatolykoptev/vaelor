package callgraph

import (
	"context"
	"reflect"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func callEdgeHeuristic(e CallEdge) (heuristic, present bool) {
	field := reflect.ValueOf(e).FieldByName("Heuristic")
	if !field.IsValid() || field.Kind() != reflect.Bool {
		return false, false
	}
	return field.Bool(), true
}

func setCallImportNames(tb testing.TB, cs *parser.CallSite, imports map[string]string) {
	tb.Helper()
	field := reflect.ValueOf(cs).Elem().FieldByName("ImportNames")
	if !field.IsValid() {
		tb.Fatal("CallSite.ImportNames missing")
	}
	field.Set(reflect.ValueOf(imports))
}

func TestBuildCallGraph_PythonIssue971Acceptance(t *testing.T) {
	cg := pyResolveFixture(t)
	var selfAppend, listAppend int
	for _, edge := range cg.Edges {
		if edge.Callee != nil && edge.Callee.Name == "dumps" {
			t.Errorf("local dumps acquired edge %s", pyEdge(edge))
		}
		if edge.Callee != nil && edge.CalleeName == "append" && edge.Receiver == "items" {
			t.Errorf("list append bound to %s", pyEdge(edge))
		}
		if edge.Caller != nil && edge.Caller.Name == "record" && edge.CalleeName == "append" && edge.Receiver == "self" {
			selfAppend++
			if edge.Callee == nil {
				t.Error("self.append lost its real method edge")
			}
			heuristic, present := callEdgeHeuristic(edge)
			if !present {
				t.Error("CallEdge.Heuristic missing")
			} else if heuristic {
				t.Error("self.append must be exact, got heuristic")
			}
		}
		if edge.CalleeName == "append" && edge.Receiver == "items" {
			listAppend++
		}
	}
	if selfAppend == 0 {
		t.Error("fixture lost self.append call")
	}
	if listAppend == 0 {
		t.Error("fixture lost the unresolved list.append call site")
	}
}

func TestBuildCallGraph_PythonIssue971HeuristicAndTestBoundary(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/r/app.py", StartLine: 1, EndLine: 20, Language: "python"},
		{Name: "spin", Kind: parser.KindMethod, Receiver: "Service", File: "/r/service.py", StartLine: 1, EndLine: 5, Language: "python"},
		{Name: "probe", Kind: parser.KindMethod, Receiver: "Double", File: "/r/test_helper.py", StartLine: 1, EndLine: 5, Language: "python"},
		{Name: "st", Kind: parser.KindFunction, File: "/r/test_helper.py", StartLine: 7, EndLine: 9, Language: "python"},
	}
	importedTest := parser.CallSite{Name: "st", Receiver: "test_helper", ReceiverModule: "test_helper", File: "/r/app.py", Line: 5}
	setCallImportNames(t, &importedTest, map[string]string{"test_helper": "test_helper"})
	calls := []parser.CallSite{
		{Name: "spin", Receiver: "obj", File: "/r/app.py", Line: 3},
		{Name: "probe", Receiver: "obj", File: "/r/app.py", Line: 4},
		importedTest,
		{Name: "missing", File: "/r/app.py", Line: 6},
	}
	cg := BuildCallGraph(symbols, calls)

	spin := cg.Edges[0]
	if spin.Callee == nil {
		t.Fatal("unique unknown-receiver method did not resolve")
	}
	heuristic, present := callEdgeHeuristic(spin)
	if !present {
		t.Fatal("CallEdge.Heuristic missing")
	}
	if !heuristic {
		t.Error("unique unknown-receiver method must be heuristic")
	}

	if probe := cg.Edges[1]; probe.Callee != nil {
		t.Errorf("production file bound test method through an unknown receiver: %s", probe.Callee.File)
	}

	imported := cg.Edges[2]
	if imported.Callee == nil {
		t.Fatal("imported test module did not resolve")
	}
	heuristic, present = callEdgeHeuristic(imported)
	if !present {
		t.Fatal("CallEdge.Heuristic missing")
	}
	if heuristic {
		t.Error("import-based module call must be exact")
	}
}

func TestTrace_PythonHeuristicReportedSeparately(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/r/app.py", StartLine: 1, EndLine: 20, Language: "python"},
		{Name: "spin", Kind: parser.KindMethod, Receiver: "Service", File: "/r/service.py", StartLine: 1, EndLine: 5, Language: "python"},
		{Name: "st", Kind: parser.KindFunction, File: "/r/test_helper.py", StartLine: 7, EndLine: 9, Language: "python"},
	}
	importedTest := parser.CallSite{Name: "st", Receiver: "test_helper", ReceiverModule: "test_helper", File: "/r/app.py", Line: 4}
	setCallImportNames(t, &importedTest, map[string]string{"test_helper": "test_helper"})
	calls := []parser.CallSite{
		{Name: "spin", Receiver: "obj", File: "/r/app.py", Line: 3},
		importedTest,
		{Name: "missing", File: "/r/app.py", Line: 5},
	}
	cg := BuildCallGraph(symbols, calls)
	result := Trace(context.Background(), cg, "main", TraceOpts{Direction: "callees", MaxDepth: 1})
	if result.Resolved != 1 {
		t.Errorf("Resolved = %d, want 1 exact edge", result.Resolved)
	}
	heuristic := reflect.ValueOf(result).FieldByName("Heuristic")
	if !heuristic.IsValid() {
		t.Fatal("TraceResult.Heuristic missing")
	}
	if heuristic.Int() != 1 {
		t.Errorf("Heuristic = %d, want 1", heuristic.Int())
	}
	if result.Unresolved != 1 {
		t.Errorf("Unresolved = %d, want 1", result.Unresolved)
	}
}

func TestBuildCallGraph_PythonLocalArgumentShadowsFunction(t *testing.T) {
	source := []byte(`def st():
    pass

def run(st):
    helper(st)
`)
	parsed, err := parser.ParseFile("/r/app.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/app.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	cg := BuildCallGraph(parsed.Symbols, calls)
	for _, edge := range cg.Edges {
		if edge.CalleeName == "st" {
			t.Fatalf("local parameter st became a function reference: %s", pyEdge(edge))
		}
	}
}

func TestBuildCallGraph_GoProductionTestBoundary(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 10, Language: "go"},
		{Name: "Close", Kind: parser.KindMethod, Receiver: "Double", File: "/src/main_test.go", StartLine: 1, EndLine: 5, Language: "go"},
	}
	calls := []parser.CallSite{{Name: "Close", Receiver: "x", File: "/src/main.go", Line: 3}}
	cg := BuildCallGraph(symbols, calls)
	if cg.Edges[0].Callee != nil {
		t.Fatalf("production Go file bound a test-only method: %s", cg.Edges[0].Callee.File)
	}

	// test_execution.go is production Go despite its Python-style prefix: the
	// prefix alone is not a Go test boundary. That real same-package edge must
	// survive the boundary.
	symbols = []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 10, Language: "go"},
		{Name: "matchedGaps", Kind: parser.KindFunction, File: "/src/test_execution.go", StartLine: 1, EndLine: 5, Language: "go"},
	}
	calls = []parser.CallSite{{Name: "matchedGaps", File: "/src/main.go", Line: 3}}
	cg = BuildCallGraph(symbols, calls)
	if cg.Edges[0].Callee == nil {
		t.Fatal("Go production file test_execution.go was treated as test-only code")
	}

	// The prefix carveout does not exempt files in shared test directories.
	symbols = []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 10, Language: "go"},
		{Name: "helper", Kind: parser.KindFunction, File: "/src/tests/test_helper.go", StartLine: 1, EndLine: 5, Language: "go"},
	}
	calls = []parser.CallSite{{Name: "helper", File: "/src/main.go", Line: 3}}
	cg = BuildCallGraph(symbols, calls)
	if cg.Edges[0].Callee != nil {
		t.Fatalf("production Go file bound a helper in a test directory: %s", cg.Edges[0].Callee.File)
	}
}

func TestBuildCallGraph_PythonBareFromImportIsExact(t *testing.T) {
	source := []byte(`from utils import util_fn
from wild import *

def main():
    util_fn()
    wild_fn()
`)
	parsed, err := parser.ParseFile("/r/main.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/main.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	symbols := append(parsed.Symbols,
		&parser.Symbol{Name: "util_fn", Kind: parser.KindFunction, File: "/r/utils.py", StartLine: 1, EndLine: 3, Language: "python"},
		&parser.Symbol{Name: "wild_fn", Kind: parser.KindFunction, File: "/r/wild.py", StartLine: 1, EndLine: 3, Language: "python"},
	)
	cg := BuildCallGraph(symbols, calls)
	for _, name := range []string{"util_fn", "wild_fn"} {
		var edge *CallEdge
		for i := range cg.Edges {
			if cg.Edges[i].CalleeName == name {
				edge = &cg.Edges[i]
			}
		}
		if edge == nil || edge.Callee == nil {
			t.Fatalf("from-imported %s did not resolve", name)
		}
		heuristic, present := callEdgeHeuristic(*edge)
		if !present {
			t.Fatal("CallEdge.Heuristic missing")
		}
		if heuristic {
			t.Errorf("from-imported %s must be exact", name)
		}
	}
}

func TestBuildCallGraph_PythonUniqueInheritedSelfMethodIsHeuristic(t *testing.T) {
	caller := &parser.Symbol{Name: "run", Kind: parser.KindMethod, Receiver: "Service", File: "/r/service.py", StartLine: 1, EndLine: 8, Language: "python"}
	base := &parser.Symbol{Name: "inherited", Kind: parser.KindMethod, Receiver: "Base", File: "/r/base.py", StartLine: 3, EndLine: 6, Language: "python"}
	classes := []*parser.Symbol{
		{Name: "Service", Kind: parser.KindClass, File: "/r/service.py", StartLine: 1, EndLine: 8, Language: "python"},
		{Name: "Base", Kind: parser.KindClass, File: "/r/base.py", StartLine: 1, EndLine: 6, Language: "python"},
	}
	rels := []parser.TypeRelationship{{Subject: "Service", Target: "Base", Kind: parser.RelExtends, File: "/r/service.py"}}
	calls := []parser.CallSite{{Name: "inherited", Receiver: "self", File: "/r/service.py", Line: 4}}
	cg := BuildCallGraphWithOpts(append(classes, caller, base), calls, BuildOpts{TypeRels: rels})
	if cg.Edges[0].Callee != base {
		t.Fatalf("unique inherited self method did not resolve: %+v", cg.Edges[0].Callee)
	}
	heuristic, present := callEdgeHeuristic(cg.Edges[0])
	if !present {
		t.Fatal("CallEdge.Heuristic missing")
	}
	if !heuristic {
		t.Error("inherited self method with class-hierarchy evidence must be heuristic")
	}
}

func TestBuildCallGraph_PythonFunctionLocalImportIsExact(t *testing.T) {
	source := []byte(`def main():
    import utils
    utils.util_fn()
`)
	parsed, err := parser.ParseFile("/r/main.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/main.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	symbols := append(parsed.Symbols, &parser.Symbol{Name: "util_fn", Kind: parser.KindFunction, File: "/r/utils.py", StartLine: 1, EndLine: 3, Language: "python"})
	cg := BuildCallGraph(symbols, calls)
	if len(cg.Edges) != 1 || cg.Edges[0].Callee == nil {
		t.Fatalf("function-local imported util_fn did not resolve: %+v", cg.Edges)
	}
	heuristic, present := callEdgeHeuristic(cg.Edges[0])
	if !present {
		t.Fatal("CallEdge.Heuristic missing")
	}
	if heuristic {
		t.Error("function-local import must be exact")
	}
}
