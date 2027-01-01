package main

import (
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
)

// Compact is the opt-in token-saving rendering of understand for
// context-limited clients. It states the same facts as the default document
// in fewer tokens:
//
//   - callees/callers are grouped by file, so a path is spelled once per file
//     instead of once per reference, and each reference is one
//     "Receiver.name:line" string (suffix "#test", "#example", ... only for a
//     non-production caller_kind);
//   - tested_by is a list of names;
//   - symbol detail a caller can re-derive from the file (end_line,
//     signature, complexity), body_analysis, prior_learnings and graph_signals
//     are omitted.
//
// Tier, the callee/caller/production counts, warnings, dead_code_score,
// structural_rank and the symbol's name/kind/file/line stay. The document is
// marked "compact":true so a client can tell the shape apart. It runs through
// the same ladder as the default rendering (same rung names, same budget and
// spill handling), so the 512/600-byte guarantees carry over.

// compactSymbol is the symbol identity: where to find it, nothing more.
type compactSymbol struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	File string `json:"file"`
	Line uint32 `json:"line"`
}

// compactRefGroup is every reference that lives in one file.
type compactRefGroup struct {
	File string   `json:"file"`
	Refs []string `json:"refs"`
}

// understandCompactResult is rung 1 (and, minus tested_by, rung 2) of the
// compact ladder. Tier and counts lead the document (#975).
type understandCompactResult struct {
	Compact               bool              `json:"compact"`
	Tier                  string            `json:"tier"`
	CalleesCount          int               `json:"callees_count"`
	CallersCount          int               `json:"callers_count"`
	ReferenceCalleesCount int               `json:"reference_callees_count,omitempty"`
	ReferenceCallersCount int               `json:"reference_callers_count,omitempty"`
	ProductionCallerCount int               `json:"production_caller_count,omitempty"`
	Symbol                compactSymbol     `json:"symbol"`
	Callees               []compactRefGroup `json:"callees,omitempty"`
	Callers               []compactRefGroup `json:"callers,omitempty"`
	ReferenceCallees      []compactRefGroup `json:"reference_callees,omitempty"`
	ReferenceCallers      []compactRefGroup `json:"reference_callers,omitempty"`
	TestedBy              []string          `json:"tested_by,omitempty"`
	DeadCodeScore         *float32          `json:"dead_code_score,omitempty"`
	DeadCodeNote          string            `json:"dead_code_note,omitempty"`
	StructuralRank        string            `json:"structural_rank,omitempty"`
	Warnings              []string          `json:"warnings,omitempty"`
}

// understandCompactCounts is the compact counts rung: counts and the symbol
// location, no per-reference lists.
type understandCompactCounts struct {
	Compact               bool          `json:"compact"`
	Tier                  string        `json:"tier"`
	CalleesCount          int           `json:"callees_count"`
	CallersCount          int           `json:"callers_count"`
	ReferenceCalleesCount int           `json:"reference_callees_count,omitempty"`
	ReferenceCallersCount int           `json:"reference_callers_count,omitempty"`
	ProductionCallerCount int           `json:"production_caller_count,omitempty"`
	Symbol                compactSymbol `json:"symbol"`
	DeadCodeScore         *float32      `json:"dead_code_score,omitempty"`
	StructuralRank        string        `json:"structural_rank,omitempty"`
	Warnings              []string      `json:"warnings,omitempty"`
	WarningsOmitted       int           `json:"warnings_omitted,omitempty"`
}

func newCompactSymbol(s compound.SymbolInfo) compactSymbol {
	return compactSymbol{Name: s.Name, Kind: s.Kind, File: s.File, Line: s.StartLine}
}

// compactRef renders one reference as "Receiver.name:line", adding "#kind"
// for anything but a production (or unspecified) caller_kind.
func compactRef(r compound.CallRef) string {
	name := r.Name
	if r.Receiver != "" {
		name = r.Receiver + "." + name
	}
	ref := fmt.Sprintf("%s:%d", name, r.Line)
	if r.CallerKind != "" && r.CallerKind != "production" {
		ref += "#" + r.CallerKind
	}
	return ref
}

// compactGroups groups refs by file, keeping first-seen file order and the
// original order inside each file.
func compactGroups(refs []compound.CallRef) []compactRefGroup {
	var groups []compactRefGroup
	index := make(map[string]int, len(refs))
	for _, r := range refs {
		i, ok := index[r.File]
		if !ok {
			i = len(groups)
			index[r.File] = i
			groups = append(groups, compactRefGroup{File: r.File})
		}
		groups[i].Refs = append(groups[i].Refs, compactRef(r))
	}
	return groups
}

func marshalCompact(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

func countUnderstandRender() {
	if understandFormatCount != nil {
		atomic.AddInt64(understandFormatCount, 1)
	}
}

// formatUnderstandCompact is compact rung 1 (withTests) or rung 2 (without
// the tested_by list, the only enrichment compact keeps).
func formatUnderstandCompact(result *compound.UnderstandResult, withTests bool) string {
	countUnderstandRender()
	doc := understandCompactResult{
		Compact:               true,
		Tier:                  result.Tier,
		CalleesCount:          result.CalleesCount,
		CallersCount:          result.CallersCount,
		ReferenceCalleesCount: result.ReferenceCalleesCount,
		ReferenceCallersCount: result.ReferenceCallersCount,
		ProductionCallerCount: result.ProductionCallerCount,
		Symbol:                newCompactSymbol(result.Symbol),
		Callees:               compactGroups(result.Callees),
		Callers:               compactGroups(result.Callers),
		ReferenceCallees:      compactGroups(result.ReferenceCallees),
		ReferenceCallers:      compactGroups(result.ReferenceCallers),
		DeadCodeScore:         result.DeadCodeScore,
		DeadCodeNote:          result.DeadCodeNote,
		StructuralRank:        result.StructuralRank,
		Warnings:              result.Warnings,
	}
	if withTests {
		for _, t := range result.TestedBy {
			doc.TestedBy = append(doc.TestedBy, t.Name)
		}
	}
	return marshalCompact(&doc)
}

// formatUnderstandCompactCounts is compact rung 3.
func formatUnderstandCompactCounts(result *compound.UnderstandResult, warnings []string) string {
	countUnderstandRender()
	kept, omitted := capWarnings(warnings, countsMaxWarnings)
	return marshalCompact(&understandCompactCounts{
		Compact:               true,
		Tier:                  result.Tier,
		CalleesCount:          result.CalleesCount,
		CallersCount:          result.CallersCount,
		ReferenceCalleesCount: result.ReferenceCalleesCount,
		ReferenceCallersCount: result.ReferenceCallersCount,
		ProductionCallerCount: result.ProductionCallerCount,
		Symbol:                newCompactSymbol(result.Symbol),
		DeadCodeScore:         result.DeadCodeScore,
		StructuralRank:        result.StructuralRank,
		Warnings:              kept,
		WarningsOmitted:       omitted,
	})
}

// understandCompactLadder is understandLadder for compact=true: the same four
// rungs under the same names, so the condensation note and the spill file
// behave exactly as in the default ladder. The last rung is the shared minimal
// document with the compact marker, still sized for mcpmeta.MinBudget.
func understandCompactLadder(result *compound.UnderstandResult, warmNote string, warm callgraph.WarmState) mcpmeta.Ladder {
	return mcpmeta.Ladder{
		{Name: rungFull, Render: func() string { return formatUnderstandCompact(result, true) }},
		{Name: "no-learnings", Render: func() string { return formatUnderstandCompact(result, false) }},
		{Name: rungCounts, Render: func() string {
			return formatUnderstandCompactCounts(result, shortenWarnings(result.Warnings, warmNote, warm))
		}},
		{Name: rungMinimal, Render: func() string {
			return formatUnderstandMinimal(result, shortenWarnings(result.Warnings, warmNote, warm), true)
		}},
	}
}

// pickUnderstandLadder returns the compact ladder for an explicit opt-in and
// the default ladder otherwise.
func pickUnderstandLadder(compact bool, result *compound.UnderstandResult, warmNote string, warm callgraph.WarmState) mcpmeta.Ladder {
	if compact {
		return understandCompactLadder(result, warmNote, warm)
	}
	return understandLadder(result, warmNote, warm)
}
