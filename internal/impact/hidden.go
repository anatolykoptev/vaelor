package impact

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

const maxHiddenCallerSearch = 30

// dropConfirmedCalls removes the text matches that only repeat a call edge the
// graph already has. A match on such a line stays when the line also mentions
// name outside a call, as in register(name, name()).
func dropConfirmedCalls(hidden []HiddenCaller, calls []callgraph.CallEdge, name, root string) []HiddenCaller {
	if len(hidden) == 0 || len(calls) == 0 {
		return hidden
	}
	type site struct {
		file string
		line int
	}
	at := func(file string, line int) site {
		if !filepath.IsAbs(file) {
			file = filepath.Join(root, file)
		}
		return site{filepath.Clean(file), line}
	}
	confirmed := make(map[site]bool, len(calls))
	for _, e := range calls {
		// An edge without a caller is not listed anywhere else.
		if e.Caller != nil {
			confirmed[at(e.Caller.File, int(e.Line))] = true
		}
	}
	mention := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b(?:\s*\()?`)
	return slices.DeleteFunc(hidden, func(h HiddenCaller) bool {
		if !confirmed[at(h.File, h.Line)] {
			return false
		}
		// A lone mention is the edge itself, even without parentheses (Ruby).
		found := mention.FindAllString(h.Text, -1)
		return len(found) < 2 || !slices.ContainsFunc(found, func(m string) bool { return !strings.HasSuffix(m, "(") })
	})
}

// HiddenCaller is an unconfirmed reference found via text search. It is
// evidence to check, never part of the affected counts or the risk.
type HiddenCaller struct {
	File       string  `json:"file"`
	Line       int     `json:"line"`
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"` // 0.4-0.6
}

// FindHiddenCallers searches for string references to a symbol that
// the call graph might have missed (callbacks, config, reflection).
func FindHiddenCallers(ctx context.Context, client *oxcodes.Client, root, symbolName, language string) []HiddenCaller {
	if client == nil {
		return nil
	}

	// Search 1: symbol name in function bodies (catches callback registration).
	// Skip when language is empty: ox-codes /search/scoped requires a non-empty language
	// and returns 400 otherwise. The omitempty JSON tag on ScopedSearchInput.Language
	// prevents sending "language":"" over the wire, but we also guard here to avoid
	// a wasted round-trip and the resulting "scoped search failed" log noise.
	var scopedResult *oxcodes.SearchResponse
	if language != "" {
		var err error
		scopedResult, err = client.SearchScoped(ctx, oxcodes.ScopedSearchInput{
			Root:          root,
			Pattern:       symbolName,
			Scope:         "function_bodies",
			Language:      language,
			MaxResults:    maxHiddenCallerSearch,
			CaseSensitive: true,
		})
		if err != nil {
			slog.Warn("impact: ox-codes scoped search failed", "symbol", symbolName, "err", err)
			// Continue with string literal search below.
		}
	}

	// Search 2: symbol as string literal (catches reflection, config).
	stringResult, err := client.Search(ctx, oxcodes.SearchInput{
		Root:          root,
		Pattern:       `"` + symbolName + `"`,
		MaxResults:    maxHiddenCallerSearch,
		CaseSensitive: true,
	})
	if err != nil {
		slog.Warn("impact: ox-codes string search failed", "symbol", symbolName, "err", err)
		// Continue with scoped results only.
	}

	// Merge and deduplicate by file:line.
	seen := make(map[string]struct{})
	var hidden []HiddenCaller

	// Scoped results have higher confidence — pattern appears in function body.
	if scopedResult != nil {
		for _, m := range scopedResult.Matches {
			key := m.File + ":" + fmt.Sprint(m.Line)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			hidden = append(hidden, HiddenCaller{
				File:       m.File,
				Line:       m.Line,
				Text:       m.Text,
				Confidence: 0.6,
			})
		}
	}

	// String literal results have lower confidence — might be documentation.
	if stringResult != nil {
		for _, m := range stringResult.Matches {
			key := m.File + ":" + fmt.Sprint(m.Line)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			hidden = append(hidden, HiddenCaller{
				File:       m.File,
				Line:       m.Line,
				Text:       m.Text,
				Confidence: 0.4,
			})
		}
	}

	return hidden
}
