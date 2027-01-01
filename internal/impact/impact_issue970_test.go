package impact

import (
	"context"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestImpactListsFunctionReferencesApartFromCalls(t *testing.T) {
	target := &parser.Symbol{Name: "target", Kind: parser.KindFunction, File: "/r/target.py", StartLine: 1, EndLine: 5}
	invoker := &parser.Symbol{Name: "invoker", Kind: parser.KindFunction, File: "/r/a.py", StartLine: 1, EndLine: 5}
	registrar := &parser.Symbol{Name: "registrar", Kind: parser.KindFunction, File: "/r/b.py", StartLine: 1, EndLine: 5}
	callEdge := callgraph.CallEdge{Caller: invoker, Callee: target, CalleeName: "target", Line: 3}
	refEdge := callgraph.CallEdge{Caller: registrar, Callee: target, CalleeName: "target", Line: 4, IsArgRef: true}

	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, invoker, registrar},
		Edges:   []callgraph.CallEdge{callEdge, refEdge},
	}
	result := Analyze(context.Background(), cg, "target", Options{})
	if len(result.DirectCallers) != 1 || result.DirectCallers[0].Name != "invoker" {
		t.Fatalf("DirectCallers = %+v, want only invoker", result.DirectCallers)
	}
	refs := result.ReferenceCallers
	if len(refs) != 1 || refs[0].Name != "registrar" {
		t.Fatalf("ReferenceCallers = %+v, want only registrar", refs)
	}
	if result.TotalAffected != 1 {
		t.Errorf("TotalAffected = %d, want 1 true call; reference callers stay separate", result.TotalAffected)
	}
}

func TestImpactTrueCallWinsOverReferenceForSameCaller(t *testing.T) {
	target := &parser.Symbol{Name: "target", Kind: parser.KindFunction, File: "/r/target.py", StartLine: 1, EndLine: 5}
	caller := &parser.Symbol{Name: "caller", Kind: parser.KindFunction, File: "/r/a.py", StartLine: 1, EndLine: 8}
	refEdge := callgraph.CallEdge{Caller: caller, Callee: target, CalleeName: "target", Line: 3, IsArgRef: true}
	callEdge := callgraph.CallEdge{Caller: caller, Callee: target, CalleeName: "target", Line: 4}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, caller},
		Edges:   []callgraph.CallEdge{refEdge, callEdge},
	}
	result := Analyze(context.Background(), cg, "target", Options{})
	if len(result.DirectCallers) != 1 || result.DirectCallers[0].Name != "caller" {
		t.Fatalf("DirectCallers = %+v, want caller", result.DirectCallers)
	}
	if refs := result.ReferenceCallers; len(refs) != 0 {
		t.Fatalf("ReferenceCallers = %+v, want none when a true call exists", refs)
	}
	if result.TotalAffected != 1 {
		t.Errorf("TotalAffected = %d, want 1 unique caller", result.TotalAffected)
	}
}
