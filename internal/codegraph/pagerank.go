package codegraph

import (
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/anatolykoptev/vaelor/internal/ranking"
)

const (
	// pagerankIterations is raised from the old unpersonalized 20 to the
	// Aider/NetworkX convergence range (30-50) for larger call graphs.
	pagerankIterations = 40
	pagerankDamping    = 0.85
)

// computeSymbolPageRank runs weighted PageRank on the CALLS graph and returns
// scores keyed by symbol key ("name\x00relFile"). Edge weights use Aider's
// repomap.py heuristics (sqrt(num_refs) plus private/common-name discounts).
// Query-time personalization is applied in the embeddings graph arm, where a
// query context exists; index time is weighted but unpersonalized.
func computeSymbolPageRank(root string, symbols []*parser.Symbol, cg *callgraph.CallGraph) map[string]float64 {
	if len(cg.Edges) == 0 {
		return nil
	}

	nodes := make([]ranking.SymbolNode, 0, len(symbols))
	for _, sym := range symbols {
		if parser.IsModuleCallerSymbol(sym) {
			continue
		}
		nodes = append(nodes, ranking.SymbolNode{Name: sym.Name, File: relPath(sym.File, root)})
	}

	edges := make([]ranking.SymbolCallEdge, 0, len(cg.Edges))
	for _, edge := range cg.Edges {
		if edge.Caller == nil || edge.Callee == nil || parser.IsModuleCallerSymbol(edge.Caller) || parser.IsModuleCallerSymbol(edge.Callee) {
			continue
		}
		edges = append(edges, ranking.SymbolCallEdge{
			CallerName: edge.Caller.Name,
			CallerFile: relPath(edge.Caller.File, root),
			CalleeName: edge.Callee.Name,
			CalleeFile: relPath(edge.Callee.File, root),
		})
	}

	weighted := ranking.BuildWeightedSymbolGraph(nodes, edges, nil)
	return ranking.WeightedPersonalizedPageRank(weighted, nil, pagerankIterations, pagerankDamping)
}
