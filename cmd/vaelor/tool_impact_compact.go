package main

import (
	"context"
	"fmt"
	"slices"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/graphx"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// impact_analysis compact=true: ONE JSON document that states the same
// blast-radius facts in fewer tokens, with no LLM call (the narrative is
// never generated):
//
//   - callers are grouped by repo-relative file, so a path is spelled once per
//     file; each caller is "name:call_line" (the call site of the target, or of
//     the intermediate callee for a transitive caller). Transitive groups also
//     carry their distance, which keeps the hierarchy;
//   - per-caller package, confidence and community are dropped (affected
//     packages stay as a list);
//   - the direct-caller window is structured: paging{offset,size,total,
//     next_offset}, instead of a prose note.
//
// It runs through renderLadderJSON with rungs named like the default ladder:
// full → no-snippets (only with include_snippets) → direct-page (drops the
// transitive and hidden lists, only when there are some) → counts → minimal.
// The minimal rung fits mcpmeta.MinBudget.

const (
	compactCountsMaxPackages = 12
	compactCountsMaxNotes    = 3
	compactCountsNoteRunes   = 160
	compactHiddenTextRunes   = 120
	compactMinimalSymbol     = 40
	compactMinimalNote       = 48
)

// impactPaging is the direct-caller window of one response.
type impactPaging struct {
	Offset     int  `json:"offset"`
	Size       int  `json:"size"`
	Total      int  `json:"total"`
	NextOffset *int `json:"next_offset,omitempty"`
}

// newImpactPaging describes the window pageDirectCallers cut, or nil when the
// page is the whole list. shown is the number of callers on the page.
func newImpactPaging(total, shown int, input ImpactInput) *impactPaging {
	offset, size, windowed := pageWindow(total, input)
	if !windowed {
		return nil
	}
	p := &impactPaging{Offset: offset, Size: size, Total: total}
	if next := offset + shown; next < total {
		p.NextOffset = &next
	}
	return p
}

type impactCompactGroup struct {
	File     string   `json:"file"`
	Distance int      `json:"distance,omitempty"`
	Refs     []string `json:"refs"`
	Snippets []string `json:"snippets,omitempty"`
}

type impactCompactDoc struct {
	Compact            bool                 `json:"compact"`
	Tier               string               `json:"tier,omitempty"`
	Symbol             string               `json:"symbol"`
	Found              bool                 `json:"found"`
	BlastRadius        string               `json:"blast_radius"`
	RiskScore          float64              `json:"risk_score"`
	TotalAffected      int                  `json:"total_affected"`
	DirectCount        int                  `json:"direct_callers_count"`
	TransitiveCount    int                  `json:"transitive_callers_count"`
	ReferenceCount     int                  `json:"reference_callers_count,omitempty"`
	HiddenCount        int                  `json:"hidden_callers_count,omitempty"`
	CommunitiesCrossed int                  `json:"communities_crossed,omitempty"`
	HotspotCount       int                  `json:"hotspot_callers_count,omitempty"`
	TestsCount         int                  `json:"tests_covering_count,omitempty"`
	Paging             *impactPaging        `json:"paging,omitempty"`
	AffectedPackages   []string             `json:"affected_packages,omitempty"`
	PackagesOmitted    int                  `json:"packages_omitted,omitempty"`
	HotspotCallers     []string             `json:"hotspot_callers,omitempty"`
	TestsCovering      []compactRefGroup    `json:"tests_covering,omitempty"`
	Direct             []impactCompactGroup `json:"direct_callers,omitempty"`
	Transitive         []impactCompactGroup `json:"transitive_callers,omitempty"`
	References         []impactCompactGroup `json:"reference_callers,omitempty"`
	Hidden             []compactRefGroup    `json:"hidden_callers,omitempty"`
	Notes              []string             `json:"notes,omitempty"`
	NotesOmitted       int                  `json:"notes_omitted,omitempty"`
}

// compactCallerRef is "name:call_line", or the bare name without a call line.
func compactCallerRef(c impact.AffectedSymbol) string {
	if c.CallLine == 0 {
		return c.Name
	}
	return fmt.Sprintf("%s:%d", c.Name, c.CallLine)
}

// compactCallerGroups groups callers by file (and by distance when byDistance),
// keeping first-seen group order and the caller order inside a group.
func compactCallerGroups(callers []impact.AffectedSymbol, root string, mappings []analyze.PathMapping, byDistance, snippets bool) []impactCompactGroup {
	type key struct {
		file string
		dist int
	}
	var groups []impactCompactGroup
	index := make(map[key]int, len(callers))
	for _, c := range callers {
		k := key{file: compactPath(root, c.File, mappings)}
		if byDistance {
			k.dist = c.Distance
		}
		i, ok := index[k]
		if !ok {
			i = len(groups)
			index[k] = i
			groups = append(groups, impactCompactGroup{File: k.file, Distance: k.dist})
		}
		g := &groups[i]
		g.Refs = append(g.Refs, compactCallerRef(c))
		if snippets {
			g.Snippets = append(g.Snippets, c.Snippet)
		}
	}
	// A snippets array is only worth carrying when some caller has one.
	for i := range groups {
		if !slices.ContainsFunc(groups[i].Snippets, func(s string) bool { return s != "" }) {
			groups[i].Snippets = nil
		}
	}
	return groups
}

func compactHiddenGroups(hidden []impact.HiddenCaller, root string, mappings []analyze.PathMapping) []compactRefGroup {
	var groups []compactRefGroup
	index := make(map[string]int, len(hidden))
	for _, h := range hidden {
		file := compactPath(root, h.File, mappings)
		i, ok := index[file]
		if !ok {
			i = len(groups)
			index[file] = i
			groups = append(groups, compactRefGroup{File: file})
		}
		groups[i].Refs = append(groups[i].Refs, fmt.Sprintf("%d: %s", h.Line, clipRunes(h.Text, compactHiddenTextRunes)))
	}
	return groups
}

func compactTestsCovering(refs []graphx.SymbolRef, root string, mappings []analyze.PathMapping) []compactRefGroup {
	var groups []compactRefGroup
	index := make(map[string]int, len(refs))
	for _, r := range refs {
		file := compactPath(root, r.File, mappings)
		i, ok := index[file]
		if !ok {
			i = len(groups)
			index[file] = i
			groups = append(groups, compactRefGroup{File: file})
		}
		groups[i].Refs = append(groups[i].Refs, r.Name)
	}
	return groups
}

// compactOmittedListsNote is the compact twin of omittedCallerListsNote: the
// full result lives in the spill file named by full_result / _meta.
func compactOmittedListsNote(transitive, hidden int) string {
	var lists string
	switch {
	case transitive > 0 && hidden > 0:
		lists = fmt.Sprintf("transitive_callers (%d) and hidden_callers (%d)", transitive, hidden)
	case transitive > 0:
		lists = fmt.Sprintf("transitive_callers (%d)", transitive)
	case hidden > 0:
		lists = fmt.Sprintf("hidden_callers (%d)", hidden)
	default:
		return ""
	}
	return lists + " left out to fit the size budget; still counted in the *_count fields"
}

// renderImpactCompact runs the compact ladder for output and returns the
// final JSON body plus the _meta condensation/spill pointers. root and
// mappings turn caller files into repo-relative paths.
func renderImpactCompact(output impactOutput, includeSnippets bool, root string, mappings []analyze.PathMapping, outputDir string, budget int) (string, mcp.Meta) {
	res := output.Result
	// affected_packages are directories; the same relative-path rule applies.
	packages := make([]string, len(res.AffectedPackages))
	for i, p := range res.AffectedPackages {
		packages[i] = compactPath(root, p, mappings)
	}
	head := func() impactCompactDoc {
		return impactCompactDoc{
			Compact: true, Tier: output.Tier, Symbol: res.Symbol, Found: res.Found,
			BlastRadius: res.BlastRadius, RiskScore: res.RiskScore, TotalAffected: res.TotalAffected,
			DirectCount: len(res.DirectCallers), TransitiveCount: len(res.TransitiveCallers), ReferenceCount: len(res.ReferenceCallers),
			HiddenCount: max(res.HiddenFound, len(res.HiddenCallers)), CommunitiesCrossed: res.CommunitiesCrossed,
			Paging: output.Paging,
		}
	}
	lists := func(snippets bool) impactCompactDoc {
		doc := head()
		doc.AffectedPackages = packages
		doc.HotspotCallers = output.HotspotCallers
		doc.TestsCovering = compactTestsCovering(res.TestsCovering, root, mappings)
		doc.Direct = compactCallerGroups(res.DirectCallers, root, mappings, false, snippets)
		doc.References = compactCallerGroups(res.ReferenceCallers, root, mappings, true, false)
		doc.Transitive = compactCallerGroups(res.TransitiveCallers, root, mappings, true, false)
		doc.Hidden = compactHiddenGroups(res.HiddenCallers, root, mappings)
		doc.Notes = output.Notes
		return doc
	}
	ladder := mcpmeta.Ladder{
		{Name: rungFull, Render: func() string { d := lists(includeSnippets); return marshalCompact(&d) }},
	}
	if includeSnippets {
		ladder = append(ladder, mcpmeta.Rung{Name: "no-snippets", Render: func() string { d := lists(false); return marshalCompact(&d) }})
	}
	if len(res.TransitiveCallers)+len(res.HiddenCallers) > 0 {
		ladder = append(ladder, mcpmeta.Rung{Name: "direct-page", Render: func() string {
			doc := head()
			doc.AffectedPackages = packages
			doc.HotspotCount = len(output.HotspotCallers)
			doc.HotspotCallers = output.DirectHotspotCallers
			doc.TestsCount = len(res.TestsCovering)
			doc.Direct = compactCallerGroups(res.DirectCallers, root, mappings, false, false)
			doc.References = compactCallerGroups(res.ReferenceCallers, root, mappings, true, false)
			doc.Notes = slices.Clone(output.Notes)
			if n := compactOmittedListsNote(len(res.TransitiveCallers), len(res.HiddenCallers)); n != "" {
				doc.Notes = append(doc.Notes, n)
			}
			if n := hotspotScopeNote(doc.HotspotCount, len(doc.HotspotCallers)); n != "" {
				doc.Notes = append(doc.Notes, n)
			}
			return marshalCompact(&doc)
		}})
	}
	ladder = append(ladder,
		mcpmeta.Rung{Name: rungCounts, Render: func() string {
			doc := head()
			doc.HotspotCount = len(output.HotspotCallers)
			doc.TestsCount = len(res.TestsCovering)
			doc.AffectedPackages = packages
			if len(doc.AffectedPackages) > compactCountsMaxPackages {
				doc.PackagesOmitted = len(doc.AffectedPackages) - compactCountsMaxPackages
				doc.AffectedPackages = doc.AffectedPackages[:compactCountsMaxPackages]
			}
			doc.Notes, doc.NotesOmitted = clipNotes(output.Notes, compactCountsMaxNotes, compactCountsNoteRunes)
			return marshalCompact(&doc)
		}},
		mcpmeta.Rung{Name: rungMinimal, Render: func() string {
			doc := head()
			doc.Symbol = clipJSONString(res.Symbol, compactMinimalSymbol)
			doc.CommunitiesCrossed, doc.HiddenCount = 0, 0
			doc.Notes, doc.NotesOmitted = clipNotes(output.Notes, 1, compactMinimalNote)
			return marshalCompact(&doc)
		}},
	)
	return renderLadderJSON(ladder, "impact_analysis", outputDir, budget, true)
}

// clipNotes keeps the first n notes, each clipped to runes (by encoded bytes
// for the minimal rung's small limit), and counts the rest.
func clipNotes(notes []string, n, limit int) (kept []string, omitted int) {
	kept, omitted = capWarnings(notes, n)
	for i := range kept {
		kept[i] = clipJSONString(kept[i], limit)
	}
	return kept, omitted
}

// impactCompactResult renders output as the compact document and wraps it as
// the tool result, declaring the body a JSON document so the wrapper delivers
// provenance in _meta instead of an XML comment.
func impactCompactResult(ctx context.Context, input ImpactInput, output impactOutput, root string, mappings []analyze.PathMapping, outputDir string) *mcp.CallToolResult {
	declareJSONDocument(ctx)
	budget := mcpmeta.ResolveBudget(input.MaxBytes, mcpmeta.DefaultBudget)
	body, meta := renderImpactCompact(output, input.IncludeSnippets, root, mappings, outputDir, budget)
	if input.MaxBytes > 0 {
		body = mcpmeta.MarkBudgetApplied(body)
	}
	res := textResult(body)
	res.Meta = meta
	return res
}
