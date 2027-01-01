package callgraph

import (
	"context"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/graphx"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	defaultMaxDepth = 5
	maxAllowedDepth = 10

	// CrossLanguageFetchKind is the node Kind set on synthetic nodes injected
	// by the cross-language enrichment pass (HANDLES → FETCHES traversal).
	CrossLanguageFetchKind = "cross_language_fetch"
)

// TraceOpts controls the call chain traversal.
type TraceOpts struct {
	Direction string // "callees" (default) or "callers"
	MaxDepth  int    // default 5, max 10

	// CrossRefs, when non-nil, extends the trace through HANDLES/FETCHES
	// edges at +1 depth beyond the existing call graph. Noop when nil.
	CrossRefs graphx.CrossRefs
	// Repo is the repo key used for CrossRefs lookups. Required when CrossRefs is set.
	Repo string
}

// SpeculativeCall represents a candidate callee found via text search.
type SpeculativeCall struct {
	Name       string  `json:"name"`
	File       string  `json:"file"`
	Line       int     `json:"line"`
	Confidence float64 `json:"confidence"` // 0.0-1.0
}

// CallChainNode is a single node in the call chain tree.
type CallChainNode struct {
	Symbol      *parser.Symbol    `json:"symbol"`
	Children    []CallChainNode   `json:"children,omitempty"`
	CallLine    uint32            `json:"callLine,omitempty"`
	Cycle       bool              `json:"cycle,omitempty"`
	Speculative []SpeculativeCall `json:"speculative,omitempty"` // candidates for unresolved calls
	Kind        string            `json:"kind,omitempty"`        // internal: empty = normal; CrossLanguageFetchKind for synthetic nodes
	Depth       int               `json:"depth,omitempty"`       // only set on synthetic cross-language nodes
	CallerKind  string            `json:"caller_kind,omitempty"` // production | test | example | benchmark | unresolved
}

// TraceResult holds the complete call chain traversal output.
type TraceResult struct {
	Root       *parser.Symbol  `json:"root,omitempty"`
	Tree       []CallChainNode `json:"tree"`
	MaxDepth   int             `json:"maxDepth"`
	TotalNodes int             `json:"totalNodes"`
	Resolved   int             `json:"resolved"`  // exact resolutions only
	Heuristic  int             `json:"heuristic"` // heuristic resolutions, additive with Resolved
	Unresolved int             `json:"unresolved"`
	Tier       string          `json:"tier,omitempty"`
	// Warm carries the repo's go/types warm state: "warming" means a retry
	// will return the enhanced tier, "failed" means it durably cannot
	// (issue #746). Empty when no warm state applies.
	Warm WarmState `json:"warming,omitempty"`
	// WarmCause carries which wait degraded the graph when Warm is
	// "warming" (issue #894) so the rendered note can name the phase.
	WarmCause WarmCause `json:"warming_cause,omitempty"`
	// Ambiguous lists every Function/Method symbol matching the query's
	// bare name when there is more than one (issue #867): the trace is NOT
	// built — silently picking the first match merged the call trees of N
	// same-named functions (every `main` in the repo, every `Close`). The
	// caller should narrow via focus= or a "Receiver.Name" qualified
	// symbol instead of acting on the merged answer.
	Ambiguous []*parser.Symbol `json:"ambiguous,omitempty"`
}

// Trace walks the call graph from the named symbol, building a tree of call chains.
// Direction "callees" follows outgoing calls; "callers" follows incoming calls.
//
// When opts.CrossRefs is non-nil and opts.Repo is non-empty, a single extra pass
// runs after the main BFS/DFS: for each discovered node at depth <= MaxDepth-1
// it checks whether the symbol HANDLES an HTTP route, then queries FetchedBy for
// upstream callers. Results are appended as synthetic CallChainNode values with
// Kind == CrossLanguageFetchKind. The pass never recurses. CrossRefs errors are
// swallowed (slog.Debug) — the feature is purely opportunistic.
func Trace(ctx context.Context, g *CallGraph, symbolName string, opts TraceOpts) TraceResult {
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = defaultMaxDepth
	}
	if opts.MaxDepth > maxAllowedDepth {
		opts.MaxDepth = maxAllowedDepth
	}
	if opts.Direction == "" {
		opts.Direction = "callees"
	}

	matches := FindSymbols(g.Symbols, symbolName)
	if len(matches) == 0 {
		return TraceResult{}
	}
	if len(matches) > 1 {
		// Ambiguous bare name — do NOT pick one. Tracing the first match
		// would merge the call trees of every same-named function into an
		// answer that is wrong for all of them (issue #867).
		return TraceResult{Ambiguous: matches}
	}
	root := matches[0]

	var adjacency map[*parser.Symbol][]CallEdge
	if opts.Direction == "callers" {
		adjacency = buildCallerIndex(g.Edges)
	} else {
		adjacency = buildCalleeIndex(g.Edges)
	}

	visited := make(map[*parser.Symbol]bool)
	result := TraceResult{Root: root}

	node := traceNode(root, adjacency, visited, 0, opts.MaxDepth, &result)
	result.Tree = []CallChainNode{node}

	// Cross-language enrichment pass — noop when CrossRefs is nil or Repo empty.
	if opts.CrossRefs != nil && opts.Repo != "" {
		injectCrossLangNodes(ctx, &result, opts)
	}

	return result
}

func traceNode(
	sym *parser.Symbol,
	adj map[*parser.Symbol][]CallEdge,
	visited map[*parser.Symbol]bool,
	depth, maxDepth int,
	result *TraceResult,
) CallChainNode {
	result.TotalNodes++
	if depth > result.MaxDepth {
		result.MaxDepth = depth
	}

	node := CallChainNode{Symbol: sym, CallerKind: nodeCallerKind(sym)}
	if depth >= maxDepth {
		return node
	}

	visited[sym] = true
	defer func() { visited[sym] = false }() // allow visiting from different paths

	// A reference to a target that is also called would expand the same
	// subtree twice; the call wins.
	called := make(map[*parser.Symbol]bool)
	for _, e := range adj[sym] {
		if !e.IsArgRef {
			called[traceTarget(sym, &e)] = true
		}
	}

	for i := range adj[sym] {
		e := &adj[sym][i]

		target := traceTarget(sym, e)
		if e.IsArgRef && target != nil && called[target] {
			continue
		}

		if target == nil {
			result.Unresolved++
			node.Children = append(node.Children, CallChainNode{
				Symbol:     &parser.Symbol{Name: e.CalleeName, Kind: "external"},
				CallLine:   e.Line,
				CallerKind: langutil.CallerKindUnresolved,
			})
			continue
		}

		if e.Heuristic {
			result.Heuristic++
		} else {
			result.Resolved++
		}

		if visited[target] {
			node.Children = append(node.Children, CallChainNode{
				Symbol:     target,
				CallLine:   e.Line,
				Cycle:      true,
				CallerKind: nodeCallerKind(target),
			})
			continue
		}

		child := traceNode(target, adj, visited, depth+1, maxDepth, result)
		child.CallLine = e.Line
		node.Children = append(node.Children, child)
	}

	return node
}

// traceTarget returns the other end of e as seen from sym.
func traceTarget(sym *parser.Symbol, e *CallEdge) *parser.Symbol {
	if e.Caller == sym {
		return e.Callee // forward: we are caller, target is callee
	}
	return e.Caller // reverse: we are callee, target is caller
}

// nodeCallerKind returns the caller kind for a resolved symbol, or
// "unresolved" when the symbol is nil, has no source file, or is explicitly
// marked as external.
func nodeCallerKind(sym *parser.Symbol) string {
	if sym == nil || sym.File == "" || sym.Kind == "external" {
		return langutil.CallerKindUnresolved
	}
	return langutil.CallerKind(sym.Name, sym.File)
}

// FindSymbols returns every Function/Method symbol matching name — a bare
// name matches sym.Name, a "Receiver.Name" qualified input matches
// sym.Receiver+"."+sym.Name exactly and nothing else (issue #867: a
// qualified query must not silently degrade to the bare-name merge).
// compound.FindSymbol delegates here so every symbol-lookup tool shares
// one matcher.
func FindSymbols(symbols []*parser.Symbol, name string) []*parser.Symbol {
	qualified := strings.Contains(name, ".")
	var matches []*parser.Symbol
	for _, sym := range symbols {
		if sym.Kind != parser.KindFunction && sym.Kind != parser.KindMethod {
			continue
		}
		if qualified {
			if sym.Receiver != "" && sym.Receiver+"."+sym.Name == name {
				matches = append(matches, sym)
			}
			continue
		}
		if sym.Name == name {
			matches = append(matches, sym)
		}
	}
	return matches
}

func buildCalleeIndex(edges []CallEdge) map[*parser.Symbol][]CallEdge {
	m := make(map[*parser.Symbol][]CallEdge)
	for _, e := range edges {
		if e.Caller != nil {
			m[e.Caller] = append(m[e.Caller], e)
		}
	}
	return m
}

func buildCallerIndex(edges []CallEdge) map[*parser.Symbol][]CallEdge {
	m := make(map[*parser.Symbol][]CallEdge)
	for _, e := range edges {
		if e.Callee != nil {
			m[e.Callee] = append(m[e.Callee], e)
		}
	}
	return m
}
