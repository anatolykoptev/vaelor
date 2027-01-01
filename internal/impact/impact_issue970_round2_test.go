package impact

import (
	"context"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func issue970Round2Sym(name, file string) *parser.Symbol {
	return &parser.Symbol{Name: name, Kind: parser.KindFunction, File: file, StartLine: 1, EndLine: 8}
}

func impactRound2HasCaller(callers []AffectedSymbol, name string) bool {
	for _, caller := range callers {
		if caller.Name == name {
			return true
		}
	}
	return false
}

func TestImpactIssue970Round2ReferenceCallersDoNotInflateBlastRadius(t *testing.T) {
	t.Parallel()
	target := issue970Round2Sym("target", "/r/target.py")
	registrar := issue970Round2Sym("registrar", "/r/refpkg/registrar.py")
	outer := issue970Round2Sym("outer", "/r/outerpkg/outer.py")
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, registrar, outer},
		Edges: []callgraph.CallEdge{
			{Caller: registrar, Callee: target, CalleeName: "target", Line: 3, IsArgRef: true},
			{Caller: outer, Callee: registrar, CalleeName: "registrar", Line: 4},
		},
	}
	result := Analyze(context.Background(), cg, "target", Options{})
	if len(result.ReferenceCallers) != 1 || result.ReferenceCallers[0].Name != "registrar" {
		t.Fatalf("ReferenceCallers = %+v, want registrar", result.ReferenceCallers)
	}
	if len(result.DirectCallers) != 0 || len(result.TransitiveCallers) != 0 {
		t.Errorf("call lists = direct %+v transitive %+v, want empty", result.DirectCallers, result.TransitiveCallers)
	}
	if result.TotalAffected != 0 {
		t.Errorf("TotalAffected = %d, want reference callers excluded (0)", result.TotalAffected)
	}
	if result.BlastRadius != "none" {
		t.Errorf("BlastRadius = %q, want none without true callers", result.BlastRadius)
	}
	if len(result.AffectedPackages) != 0 {
		t.Errorf("AffectedPackages = %+v, want none from reference callers", result.AffectedPackages)
	}
	for _, caller := range result.TransitiveCallers {
		if caller.Name == "outer" {
			t.Errorf("traversal continued upward through reference caller: %+v", caller)
		}
	}
}

func TestImpactIssue970Round2TrueCallBlastUnchangedByReference(t *testing.T) {
	t.Parallel()
	target := issue970Round2Sym("target", "/r/target.py")
	invoker := issue970Round2Sym("invoker", "/r/a/invoker.py")
	registrar := issue970Round2Sym("registrar", "/r/refpkg/registrar.py")
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, invoker, registrar},
		Edges: []callgraph.CallEdge{
			{Caller: invoker, Callee: target, CalleeName: "target", Line: 3},
			{Caller: registrar, Callee: target, CalleeName: "target", Line: 3, IsArgRef: true},
		},
	}
	result := Analyze(context.Background(), cg, "target", Options{})
	if result.TotalAffected != 1 {
		t.Errorf("TotalAffected = %d, want only the true caller (1)", result.TotalAffected)
	}
	if len(result.AffectedPackages) != 1 || result.AffectedPackages[0] != "/r/a" {
		t.Errorf("AffectedPackages = %+v, want only the true caller package", result.AffectedPackages)
	}
	if len(result.ReferenceCallers) != 1 {
		t.Errorf("ReferenceCallers = %+v, want the reference kept separately", result.ReferenceCallers)
	}
}

func TestImpactIssue970Round2ReferenceSightingDoesNotBlockTruePath(t *testing.T) {
	target := &parser.Symbol{Name: "target", Kind: parser.KindFunction, File: "/r/target.py", StartLine: 1, EndLine: 5}
	middle := &parser.Symbol{Name: "middle", Kind: parser.KindFunction, File: "/r/middle.py", StartLine: 1, EndLine: 8}
	shared := &parser.Symbol{Name: "shared", Kind: parser.KindFunction, File: "/r/shared.py", StartLine: 1, EndLine: 8}
	top := &parser.Symbol{Name: "top", Kind: parser.KindFunction, File: "/r/top.py", StartLine: 1, EndLine: 8}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, middle, shared, top},
		Edges: []callgraph.CallEdge{
			{Caller: shared, Callee: target, IsArgRef: true},
			{Caller: middle, Callee: target},
			{Caller: shared, Callee: middle},
			{Caller: top, Callee: shared},
		},
	}

	result := Analyze(context.Background(), cg, "target", Options{})
	if !impactRound2HasCaller(result.TransitiveCallers, "shared") {
		t.Fatalf("shared missing from true transitive callers: %+v", result.TransitiveCallers)
	}
	if !impactRound2HasCaller(result.TransitiveCallers, "top") {
		t.Fatalf("top missing from true transitive callers: %+v", result.TransitiveCallers)
	}
	if result.TotalAffected != 3 {
		t.Fatalf("TotalAffected = %d, want middle/shared/top true-call chain", result.TotalAffected)
	}
	if !impactRound2HasCaller(result.ReferenceCallers, "shared") {
		t.Fatalf("shared missing from reference evidence: %+v", result.ReferenceCallers)
	}
}

func TestImpactIssue970Round2ModuleCallerDoesNotJoinCommunities(t *testing.T) {
	module := &parser.Symbol{Name: parser.ModuleCallerName, Kind: parser.KindModule, File: "/r/mod.py", StartLine: 1, EndLine: 1}
	a := issue970Round2Sym("a", "/r/a.py")
	b := issue970Round2Sym("b", "/r/b.py")
	c := issue970Round2Sym("c", "/r/c.py")
	d := issue970Round2Sym("d", "/r/d.py")
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{module, a, b, c, d},
		Edges: []callgraph.CallEdge{
			{Caller: a, Callee: b},
			{Caller: c, Callee: d},
			{Caller: module, Callee: a, IsArgRef: true},
			{Caller: module, Callee: c, IsArgRef: true},
		},
	}
	communities := buildCommunityMap(cg)
	if _, ok := communities[module]; ok {
		t.Fatalf("module caller appears in impact communities: %+v", communities)
	}
	if communities[a] == communities[c] {
		t.Fatalf("module reference edges joined separate communities: a=%d c=%d", communities[a], communities[c])
	}
}
