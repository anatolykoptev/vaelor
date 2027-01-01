package deadcode

import (
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
	gocodescip "github.com/anatolykoptev/vaelor/internal/scip"
	sciplib "github.com/scip-code/scip/bindings/go/scip"
)

func TestSCIPMergeIssue970KeepsModuleLevelValueReference(t *testing.T) {
	t.Parallel()

	const path = "/repo/app.py"
	source := []byte(`def entry():
    other()


def other():
    pass


def _prep_raw():
    pass


_PREP = {"raw": _prep_raw}
`)
	parsed, calls, err := parser.ParseFileWithCalls(path, source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFileWithCalls: %v", err)
	}
	tsGraph := callgraph.BuildCallGraph(parsed.Symbols, calls)
	const entrySym, otherSym = "python . repo entry().", "python . repo other()."
	def := int32(sciplib.SymbolRole_Definition)
	scipIndex := &gocodescip.Index{Documents: []*sciplib.Document{{
		RelativePath: "app.py",
		Occurrences: []*sciplib.Occurrence{
			{Range: []int32{0, 4, 9}, Symbol: entrySym, SymbolRoles: def},
			{Range: []int32{4, 4, 9}, Symbol: otherSym, SymbolRoles: def},
			{Range: []int32{1, 4, 9}, Symbol: otherSym},
		},
		Symbols: []*sciplib.SymbolInformation{
			{Symbol: entrySym, Kind: sciplib.SymbolInformation_Function, DisplayName: "entry"},
			{Symbol: otherSym, Kind: sciplib.SymbolInformation_Function, DisplayName: "other"},
		},
	}}}
	scipGraph := callgraph.ConvertToCallGraph(gocodescip.ConvertToEdges(scipIndex), parsed.Symbols)
	if len(scipGraph.Edges) != 1 {
		t.Fatalf("SCIP fixture produced %d edges, want the entry -> other call", len(scipGraph.Edges))
	}

	merged := callgraph.MergeCallGraphs(tsGraph, scipGraph)
	found := false
	for _, edge := range merged.Edges {
		if edge.Callee != nil && edge.Callee.Name == "_prep_raw" && edge.Caller != nil && edge.Caller.Name == parser.ModuleCallerName {
			found = true
			if !edge.IsArgRef {
				t.Errorf("module-level value reference lost IsArgRef: %+v", edge)
			}
		}
	}
	if !found {
		t.Fatalf("module-level value reference missing after SCIP merge; edges=%+v", merged.Edges)
	}

	result := Analyze(merged, Options{IncludeExported: true})
	for _, sym := range result.DeadSymbols {
		if sym.Name == "_prep_raw" {
			t.Fatalf("_prep_raw reported dead despite the merged value reference: %+v", sym)
		}
	}
}
