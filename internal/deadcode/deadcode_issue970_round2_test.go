package deadcode

import (
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestAnalyzeIssue970Round2SelfReferenceDoesNotKeepAlive(t *testing.T) {
	t.Parallel()
	selfRef := &parser.Symbol{Name: "selfref", Kind: parser.KindFunction, File: "/src/a.go", StartLine: 1, EndLine: 5}
	recursive := &parser.Symbol{Name: "recursive", Kind: parser.KindFunction, File: "/src/a.go", StartLine: 7, EndLine: 12}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{selfRef, recursive},
		Edges: []callgraph.CallEdge{
			{Caller: selfRef, Callee: selfRef, CalleeName: "selfref", IsArgRef: true},
			{Caller: recursive, Callee: recursive, CalleeName: "recursive"},
		},
	}
	result := Analyze(cg, Options{})
	dead := make(map[string]bool)
	for _, sym := range result.DeadSymbols {
		dead[sym.Name] = true
	}
	if !dead["selfref"] {
		t.Errorf("self value reference kept selfref live; dead symbols: %+v", result.DeadSymbols)
	}
	if dead["recursive"] {
		t.Errorf("direct recursive call no longer keeps recursive live; dead symbols: %+v", result.DeadSymbols)
	}
}
