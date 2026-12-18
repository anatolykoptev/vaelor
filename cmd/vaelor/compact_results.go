package main

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// compactPath is the path a compact rendering shows for file: repo-relative
// and slash-separated when file lies inside root, a relative path unchanged,
// and anything else (a file outside the checkout) mapped back to its host
// path exactly as the default renderings do. It is the one rule behind the
// compact modes of understand, code_search, impact_analysis and call_trace.
func compactPath(root, file string, mappings []analyze.PathMapping) string {
	if !filepath.IsAbs(file) {
		return filepath.ToSlash(file)
	}
	if root != "" {
		if rel, err := filepath.Rel(root, file); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return reverseToHost(file, mappings)
}

// compactMissingSymbol keeps the original tool error flag: a response with
// semantic suggestions is a usable result, an empty miss is an error.
func compactMissingSymbol(ctx context.Context, symbol, message, suggestions string) *mcp.CallToolResult {
	declareJSONDocument(ctx)
	res := textResult(marshalCompact(struct {
		Compact     bool   `json:"compact"`
		Symbol      string `json:"symbol"`
		Error       string `json:"error"`
		Suggestions string `json:"suggestions,omitempty"`
	}{true, symbol, message, suggestions}))
	res.IsError = suggestions == ""
	return res
}

// compactFileTable interns paths in first-seen order.
type compactFileTable struct {
	root     string
	mappings []analyze.PathMapping
	files    []string
	index    map[string]int
}

func (b *compactFileTable) fileIndex(file string) int {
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

// ambiguousResult shares one bounded candidate list between understand and call_trace.
// Count encoded bytes, including JSON escaping, before admitting a candidate.
func ambiguousResult(name string, symbols []*parser.Symbol, mappings []analyze.PathMapping, maxBytes int) *mcp.CallToolResult {
	budget := mcpmeta.ResolveBudget(maxBytes, mcpmeta.DefaultBudget)
	doc := struct {
		Error   string              `json:"error"`
		Total   int                 `json:"total"`
		Omitted int                 `json:"omitted"`
		Matches []compound.MatchRef `json:"matches"`
	}{fmt.Sprintf("symbol %q is ambiguous (%d matches) — narrow via focus= or a qualified Receiver.Name", name, len(symbols)), len(symbols), len(symbols), []compound.MatchRef{}}
	remaining := budget - len(marshalCompact(doc))
	if remaining < 0 {
		doc.Error = "ambiguous symbol — narrow via focus= or a qualified Receiver.Name"
		remaining = budget - len(marshalCompact(doc))
	}
	// The omitted count can only shrink, so the empty envelope is an upper bound.
	for _, sym := range symbols {
		ref := compound.MatchRef{Name: sym.Name, Kind: string(sym.Kind), File: reverseToHost(sym.File, mappings), Line: sym.StartLine, Receiver: sym.Receiver}
		size := len(marshalCompact(ref))
		if len(doc.Matches) > 0 {
			size++
		}
		if size > remaining {
			break
		}
		remaining -= size
		doc.Matches = append(doc.Matches, ref)
		doc.Omitted--
	}
	body := marshalCompact(doc)
	if len(body) > mcpmeta.DefaultBudget {
		body = mcpmeta.MarkBudgetApplied(body)
	}
	return textResult(body)
}
