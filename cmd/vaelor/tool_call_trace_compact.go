package main

import (
	"context"
	"fmt"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// call_trace compact_json=true: ONE JSON document with the call tree, and no
// LLM call (so no narrative). The existing compact=true keeps its XML tree.
//
//   - every file path is spelled once, repo-relative, in a "files" table; a
//     node's "file" is an index into it;
//   - a node is {name (Receiver.name), file, line, call_line, caller_kind
//     (only when not production), cycle, children}; signature, end line and
//     symbol kind — all re-derivable from the file — are dropped;
//   - hierarchy is the nesting of "children".
//
// It runs through renderLadderJSON with the default ladder's rung names:
//
//	full    — the whole tree
//	depth-1 — root plus immediate children; "elided" counts the dropped nodes
//	counts  — total nodes, files and the immediate callers/callees by file
//	minimal — symbol, direction, total, files; fits mcpmeta.MinBudget

const (
	// compactTraceMaxImmediate caps the immediate list of the counts rung.
	compactTraceMaxImmediate = 40
	compactTraceMinimalName  = 48
	compactTraceMinimalWarn  = 80
)

type compactTraceNode struct {
	Name       string             `json:"name"`
	File       int                `json:"file"`
	Line       uint32             `json:"line"`
	CallLine   uint32             `json:"call_line,omitempty"`
	CallerKind string             `json:"caller_kind,omitempty"`
	Cycle      bool               `json:"cycle,omitempty"`
	Children   []compactTraceNode `json:"children,omitempty"`
}

type compactTraceDoc struct {
	Compact       bool               `json:"compact"`
	Symbol        string             `json:"symbol"`
	Direction     string             `json:"direction"`
	Tier          string             `json:"tier,omitempty"`
	TotalNodes    int                `json:"total_nodes"`
	MaxDepth      int                `json:"max_depth,omitempty"`
	Resolved      int                `json:"resolved,omitempty"`
	Unresolved    int                `json:"unresolved,omitempty"`
	ResolvedRatio float64            `json:"resolved_ratio,omitempty"`
	Production    int                `json:"production_caller_count,omitempty"`
	Warming       string             `json:"warming,omitempty"`
	Elided        int                `json:"elided,omitempty"`
	Files         []string           `json:"files,omitempty"`
	Tree          []compactTraceNode `json:"call_tree,omitempty"`
}

// compactTraceCounts is the counts rung: totals below the root plus the
// immediate callers/callees grouped by file.
type compactTraceCounts struct {
	Compact       bool              `json:"compact"`
	Symbol        string            `json:"symbol"`
	Direction     string            `json:"direction"`
	Tier          string            `json:"tier,omitempty"`
	Total         int               `json:"total"`
	FileCount     int               `json:"file_count"`
	Production    int               `json:"production_caller_count,omitempty"`
	Warming       string            `json:"warming,omitempty"`
	Immediate     []compactRefGroup `json:"immediate,omitempty"`
	ImmediateMore int               `json:"immediate_omitted,omitempty"`
}

// compactTraceBuilder converts a call tree, interning file paths.
type compactTraceBuilder struct {
	root     string
	mappings []analyze.PathMapping
	files    []string
	index    map[string]int
}

func (b *compactTraceBuilder) fileIndex(file string) int {
	if file == "" {
		return -1
	}
	file = compactPath(b.root, file, b.mappings)
	i, ok := b.index[file]
	if !ok {
		if b.index == nil {
			b.index = map[string]int{}
		}
		i = len(b.files)
		b.index[file] = i
		b.files = append(b.files, file)
	}
	return i
}

func (b *compactTraceBuilder) nodes(in []callgraph.CallChainNode) []compactTraceNode {
	out := make([]compactTraceNode, len(in))
	for i, n := range in {
		cn := compactTraceNode{File: -1, CallLine: n.CallLine, Cycle: n.Cycle}
		if n.CallerKind != "" && n.CallerKind != "production" {
			cn.CallerKind = n.CallerKind
		}
		if n.Symbol != nil {
			cn.Name = compactTraceName(n.Symbol.Receiver, n.Symbol.Name)
			cn.File = b.fileIndex(n.Symbol.File)
			cn.Line = n.Symbol.StartLine
		}
		if len(n.Children) > 0 {
			cn.Children = b.nodes(n.Children)
		}
		out[i] = cn
	}
	return out
}

func compactTraceName(receiver, name string) string {
	if receiver != "" {
		return receiver + "." + name
	}
	return name
}

// traceCountsBelowRoot counts the nodes below the roots, the distinct files
// among them, and lists the immediate children by file.
func traceCountsBelowRoot(tree []callgraph.CallChainNode, root string, mappings []analyze.PathMapping) (total, files int, immediate []compactRefGroup) {
	seen := map[string]struct{}{}
	var refs []traceRef
	for _, r := range tree {
		for _, c := range r.Children {
			total += countTraceNodes([]callgraph.CallChainNode{c})
			if c.Symbol != nil {
				refs = append(refs, traceRef{file: compactPath(root, c.Symbol.File, mappings), ref: fmt.Sprintf("%s:%d", compactTraceName(c.Symbol.Receiver, c.Symbol.Name), c.Symbol.StartLine)})
			}
		}
		countTraceFiles(r.Children, seen)
	}
	index := map[string]int{}
	for _, r := range refs {
		i, ok := index[r.file]
		if !ok {
			i = len(immediate)
			index[r.file] = i
			immediate = append(immediate, compactRefGroup{File: r.file})
		}
		immediate[i].Refs = append(immediate[i].Refs, r.ref)
	}
	return total, len(seen), immediate
}

type traceRef struct{ file, ref string }

// renderCallTraceCompact runs the compact ladder for output and returns the
// final JSON body plus the _meta condensation/spill pointers.
func renderCallTraceCompact(output callTraceOutput, root string, mappings []analyze.PathMapping, outputDir string, budget int) (string, mcp.Meta) {
	warming := warmingAttr(output.Warm, output.WarmCause)
	tree := func(src []callgraph.CallChainNode, elided int) string {
		b := compactTraceBuilder{root: root, mappings: mappings}
		doc := compactTraceDoc{
			Compact: true, Symbol: output.Symbol, Direction: output.Direction, Tier: output.Tier,
			TotalNodes: output.Stats.TotalNodes, MaxDepth: output.Stats.MaxDepth,
			Resolved: output.Stats.Resolved, Unresolved: output.Stats.Unresolved, ResolvedRatio: output.Stats.ResolvedRatio,
			Production: output.ProductionCallerCount, Warming: warming, Elided: elided,
		}
		doc.Tree = b.nodes(src)
		doc.Files = b.files
		return marshalCompact(&doc)
	}
	ladder := mcpmeta.Ladder{
		{Name: rungFull, Render: func() string { return tree(output.CallTree, 0) }},
		{Name: rungDepthOne, Render: func() string {
			pruned, elided := pruneTraceToDepth1(output.CallTree)
			return tree(pruned, elided)
		}},
		{Name: rungCounts, Render: func() string {
			total, files, immediate := traceCountsBelowRoot(output.CallTree, root, mappings)
			doc := compactTraceCounts{
				Compact: true, Symbol: output.Symbol, Direction: output.Direction, Tier: output.Tier,
				Total: total, FileCount: files, Production: output.ProductionCallerCount,
				Warming: shortWarmNote(output.Warm),
			}
			doc.Immediate, doc.ImmediateMore = capImmediate(immediate, compactTraceMaxImmediate)
			return marshalCompact(&doc)
		}},
		{Name: rungMinimal, Render: func() string {
			total, files, _ := traceCountsBelowRoot(output.CallTree, root, mappings)
			return marshalCompact(&compactTraceCounts{
				Compact: true, Symbol: clipJSONString(output.Symbol, compactTraceMinimalName), Direction: output.Direction,
				Total: total, FileCount: files, Production: output.ProductionCallerCount,
				Warming: clipJSONString(shortWarmNote(output.Warm), compactTraceMinimalWarn),
			})
		}},
	}
	return renderLadderJSON(ladder, "call_trace", outputDir, budget, true)
}

// capImmediate keeps refs until n references are listed, never splitting a
// reference, and counts the rest.
func capImmediate(groups []compactRefGroup, n int) (kept []compactRefGroup, omitted int) {
	left := n
	for _, g := range groups {
		if left <= 0 {
			omitted += len(g.Refs)
			continue
		}
		if len(g.Refs) > left {
			omitted += len(g.Refs) - left
			g.Refs = g.Refs[:left]
		}
		left -= len(g.Refs)
		kept = append(kept, g)
	}
	return kept, omitted
}

// callTraceCompactResult renders output as the compact document and wraps it
// as the tool result, declaring the body a JSON document so the wrapper
// delivers provenance in _meta instead of an XML comment.
func callTraceCompactResult(ctx context.Context, output callTraceOutput, root string, mappings []analyze.PathMapping, outputDir string) *mcp.CallToolResult {
	declareJSONDocument(ctx)
	body, meta := renderCallTraceCompact(output, root, mappings, outputDir, mcpmeta.DefaultBudget)
	res := textResult(body)
	res.Meta = meta
	return res
}

// callTraceStatusResult is the building-status short-circuit: XML by default,
// a JSON document for a compact_json client.
func callTraceStatusResult(ctx context.Context, input CallTraceInput, status, message string) *mcp.CallToolResult {
	if !input.CompactJSON {
		return buildCallTraceStatusResponse(input, status, message)
	}
	declareJSONDocument(ctx)
	return textResult(marshalCompact(struct {
		Compact bool   `json:"compact"`
		Symbol  string `json:"symbol"`
		Status  string `json:"status"`
		Message string `json:"message"`
	}{true, input.Symbol, status, message}))
}
