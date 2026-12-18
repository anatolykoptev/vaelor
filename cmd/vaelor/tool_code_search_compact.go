package main

import (
	"context"
	"fmt"
	"sort"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codesearch"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// code_search compact=true: ONE JSON document with the matches grouped by
// file, so a path is spelled once per file instead of once per match and each
// hit is a "line: text" string. Context lines are left out — the default XML
// is the format for them. Paths are repo-relative. The document runs through
// renderLadderJSON, so it condenses under the same budget with the same
// spill file, and every rung is a complete JSON object:
//
//	full   — results[{file, hits:["12: text"]}]
//	lines  — results[{file, lines:[12, 15]}]: every file:line, no match text
//	counts — results[{file, count}] for the first compactCountsMaxFiles files
//	         (files_omitted says how many were cut)
//	minimal — pattern, matches and files only; fits mcpmeta.MinBudget

const (
	// compactCountsMaxFiles caps the file list of the counts rung.
	compactCountsMaxFiles = 20
	// compactPatternBytes bounds the pattern echoed by the minimal rung.
	compactPatternBytes = 64
)

type compactSearchGroup struct {
	File  string   `json:"file"`
	Hits  []string `json:"hits,omitempty"`
	Lines []int    `json:"lines,omitempty"`
	Count int      `json:"count,omitempty"`
}

type compactSearchResult struct {
	Compact      bool                 `json:"compact"`
	Pattern      string               `json:"pattern"`
	IsRegex      bool                 `json:"is_regex,omitempty"`
	Matches      int                  `json:"matches"`
	Files        int                  `json:"files"`
	Results      []compactSearchGroup `json:"results,omitempty"`
	FilesOmitted int                  `json:"files_omitted,omitempty"`
	Suggestions  string               `json:"suggestions,omitempty"`
}

// compactSearchGroups groups matches by repo-relative file in first-seen
// order, keeping the match order inside each file.
func compactSearchGroups(matches []codesearch.SearchMatch, root string, mappings []analyze.PathMapping) []compactSearchGroup {
	var groups []compactSearchGroup
	index := make(map[string]int, len(matches))
	for _, m := range matches {
		file := compactPath(root, m.File, mappings)
		i, ok := index[file]
		if !ok {
			i = len(groups)
			index[file] = i
			groups = append(groups, compactSearchGroup{File: file})
		}
		groups[i].Hits = append(groups[i].Hits, fmt.Sprintf("%d: %s", m.Line, m.Text))
		groups[i].Lines = append(groups[i].Lines, m.Line)
	}
	return groups
}

// renderCodeSearchCompact runs the compact ladder for matches and returns the
// final JSON body plus the _meta condensation/spill pointers.
func renderCodeSearchCompact(input CodeSearchInput, matches []codesearch.SearchMatch, root string, mappings []analyze.PathMapping, outputDir string, budget int) (string, mcp.Meta) {
	groups := compactSearchGroups(matches, root, mappings)
	head := func() compactSearchResult {
		return compactSearchResult{Compact: true, Pattern: input.Pattern, IsRegex: input.IsRegex, Matches: len(matches), Files: len(groups)}
	}
	ladder := mcpmeta.Ladder{
		{Name: rungFull, Render: func() string {
			doc := head()
			doc.Results = make([]compactSearchGroup, len(groups))
			for i, g := range groups {
				doc.Results[i] = compactSearchGroup{File: g.File, Hits: g.Hits}
			}
			return marshalCompact(&doc)
		}},
		{Name: "lines", Render: func() string {
			doc := head()
			doc.Results = make([]compactSearchGroup, len(groups))
			for i, g := range groups {
				doc.Results[i] = compactSearchGroup{File: g.File, Lines: g.Lines}
			}
			return marshalCompact(&doc)
		}},
		{Name: rungCounts, Render: func() string {
			doc := head()
			ordered := append([]compactSearchGroup(nil), groups...)
			// Densest files first, first-seen order for ties — the same
			// ranking the default summary rung uses.
			sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i].Hits) > len(ordered[j].Hits) })
			if len(ordered) > compactCountsMaxFiles {
				doc.FilesOmitted = len(ordered) - compactCountsMaxFiles
				ordered = ordered[:compactCountsMaxFiles]
			}
			for _, g := range ordered {
				doc.Results = append(doc.Results, compactSearchGroup{File: g.File, Count: len(g.Hits)})
			}
			return marshalCompact(&doc)
		}},
		{Name: rungMinimal, Render: func() string {
			doc := head()
			doc.Pattern = clipJSONString(input.Pattern, compactPatternBytes)
			doc.IsRegex = false
			return marshalCompact(&doc)
		}},
	}
	return renderLadderJSON(ladder, "code_search", outputDir, budget, true)
}

// codeSearchCompactResult renders matches as the compact document and wraps it
// as the tool result, declaring the body a JSON document so the wrapper
// delivers provenance in _meta instead of an XML comment.
func codeSearchCompactResult(ctx context.Context, input CodeSearchInput, matches []codesearch.SearchMatch, root string, mappings []analyze.PathMapping, outputDir string) *mcp.CallToolResult {
	declareJSONDocument(ctx)
	body, meta := renderCodeSearchCompact(input, matches, root, mappings, outputDir, mcpmeta.DefaultBudget)
	res := textResult(body)
	res.Meta = meta
	return res
}

// codeSearchCompactNoMatch is the zero-match compact document, carrying the
// semantic suggestions when there are any.
func codeSearchCompactNoMatch(ctx context.Context, pattern, suggestions string) *mcp.CallToolResult {
	declareJSONDocument(ctx)
	return textResult(marshalCompact(&compactSearchResult{Compact: true, Pattern: pattern, Suggestions: suggestions}))
}
