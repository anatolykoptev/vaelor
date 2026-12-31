package main

import (
	"context"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/embeddings"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type semanticHit struct {
	Name     string  `json:"name"`
	Kind     string  `json:"kind"`
	File     int     `json:"file"`
	Line     int     `json:"line"`
	Distance float32 `json:"distance"`
}

type semanticHead struct {
	Compact bool          `json:"compact"`
	Total   int           `json:"total"`
	Omitted int           `json:"omitted,omitempty"`
	Files   []string      `json:"files,omitempty"`
	Hits    []semanticHit `json:"hits,omitempty"`
}

// Preserve reranker order even when consecutive hits are in different files.
// Intern only the files visible at the chosen budget.
func compactSemanticResult(ctx context.Context, input SemanticSearchInput, results []embeddings.SearchResult, root string, mappings []analyze.PathMapping, outputDir string) *mcp.CallToolResult {
	declareJSONDocument(ctx)
	render := func(n int) string {
		files := compactFileTable{root: root, mappings: mappings}
		doc := semanticHead{Compact: true, Total: len(results), Omitted: len(results) - n}
		for _, r := range results[:n] {
			doc.Hits = append(doc.Hits, semanticHit{Name: r.SymbolName, Kind: r.SymbolKind, File: files.fileIndex(r.FilePath), Line: r.StartLine, Distance: r.Distance})
		}
		doc.Files = files.files
		return marshalCompact(doc)
	}
	ladder := mcpmeta.Ladder{{Name: rungFull, Render: func() string { return render(len(results)) }}}
	for n := len(results) / 2; n > 0; n /= 2 {
		size := n
		ladder = append(ladder, mcpmeta.Rung{Name: "head", Render: func() string { return render(size) }})
	}
	ladder = append(ladder, mcpmeta.Rung{Name: rungCounts, Render: func() string { return render(0) }})
	budget := mcpmeta.ResolveBudget(input.MaxBytes, mcpmeta.DefaultBudget)
	body, meta := renderLadderJSON(ladder, "semantic_search", outputDir, budget, true)
	if len(body) > mcpmeta.DefaultBudget {
		body = mcpmeta.MarkBudgetApplied(body)
	}
	res := textResult(body)
	res.Meta = meta
	return res
}

func semanticStatusResult(ctx context.Context, input SemanticSearchInput, status, message string) *mcp.CallToolResult {
	if !input.Compact {
		return textResult(buildStatusResponse(input, status, message))
	}
	declareJSONDocument(ctx)
	budget := mcpmeta.ResolveBudget(input.MaxBytes, mcpmeta.DefaultBudget)
	const statusEnvelopeBytes = 96 // JSON keys, status, delimiters and quotes
	return textResult(marshalCompact(struct {
		Compact bool   `json:"compact"`
		Status  string `json:"status"`
		Message string `json:"message"`
	}{true, status, clipJSONString(message, budget-statusEnvelopeBytes)}))
}
