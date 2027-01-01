package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/compare"
	"github.com/anatolykoptev/vaelor/internal/graphx"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/anatolykoptev/vaelor/internal/prompts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ImpactInput is the input schema for the impact_analysis tool.
type ImpactInput struct {
	Repo     string `json:"repo" jsonschema:"Repository: GitHub slug (owner/repo), full GitHub URL, or absolute local host path"`
	Symbol   string `json:"symbol" jsonschema:"Function or method name to analyze impact for, optionally Receiver.Method"`
	Depth    int    `json:"depth,omitempty" jsonschema:"Max traversal depth for transitive callers (default 5, max 10)"`
	Focus    string `json:"focus,omitempty" jsonschema:"File, subdirectory (e.g. internal/auth) or space-separated path keywords (e.g. 'auth handler') to disambiguate the target. Callers outside it stay visible"`
	Language string `json:"language,omitempty" jsonschema:"Limit to files of this language (e.g. go, python)"`
	MaxBytes int    `json:"max_bytes,omitempty" jsonschema:"Response budget in bytes (default 8192). When the response exceeds this, a progressively condensed rendering is returned with a note saying how it was shortened."`
	// MaxCallers caps how many direct callers are listed per page (default
	// 100). The omitted tail is named in a note; raise it or page with offset.
	MaxCallers int `json:"max_callers,omitempty" jsonschema:"Max direct callers listed per page (default 100). Page the remainder with offset."`
	// Offset skips the first N direct callers — pagination, same idiom as
	// dataflow_analyze / find_duplicates / read_output.
	Offset int `json:"offset,omitempty" jsonschema:"Skip the first N direct callers (for pagination). Use with max_callers to page through large caller sets."`
	// IncludeSnippets opts in to a few numbered source lines around each
	// listed direct caller's call site (snippet field). Off by default to
	// keep the answer small; bounded by max_callers and max_bytes.
	IncludeSnippets bool `json:"include_snippets,omitempty" jsonschema:"When true, attach a few source lines around each listed direct caller's call site as a snippet field. Default false."`
	// Compact opts in to the token-saving JSON rendering (tool_impact_compact.go).
	Compact bool `json:"compact,omitempty" jsonschema:"Opt-in token-saving rendering (default: false): callers grouped by file as name:call_line strings (repo-relative paths; transitive callers grouped by distance), structured paging, no LLM narrative and no per-caller package/confidence/community. Totals, blast_radius, risk_score, affected_packages, hotspot callers and notes stay. Same max_bytes ladder and spill file."`
}

const (
	defaultImpactDepth = 5
	maxImpactDepth     = 10
	// defaultImpactMaxCallers is the default page size for direct callers —
	// the pre-#892 hard cap, kept as the default so an unpaginated call is
	// byte-identical.
	defaultImpactMaxCallers = 100
	// maxImpactMaxCallers bounds max_callers: the old 100 was a performance
	// cap on per-caller post-processing, so an unbounded page would drop it,
	// and offset+max_callers must never overflow.
	maxImpactMaxCallers = 1000
	// maxHotspotFiles caps how many top churn-weighted files are treated as
	// hotspots when reordering impact callers. Ten is the rule-of-thumb top-N.
	maxHotspotFiles = 10
)

// impactBuildFromRepo is the production seam for callgraph.BuildFromRepo;
// handler-level tests can override it to avoid heavy parsing.
var impactBuildFromRepo = callgraph.BuildFromRepo

func registerImpact(server *mcp.Server, cfg Config, deps analyze.Deps, sem *SemanticDeps) {
	outputDir := cfg.OutputDir
	addTool(server, &mcp.Tool{
		Name: "impact_analysis",
		Description: "Analyze the blast radius of changing a function or method. " +
			"Shows direct callers, transitive callers, affected packages, " +
			"and risk classification (low/medium/high). " +
			"Useful before refactoring to understand what might break. " +
			"hidden_callers are unconfirmed text candidates, not confirmed callers. " +
			"Lists the candidates when several declarations match: narrow with focus or Receiver.Method. " +
			"Suggests semantically similar symbols when the target is not found. " +
			"Lists up to max_callers (default 100) direct callers per page; page on with offset. " +
			"include_snippets adds the source lines around each listed call site.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input ImpactInput) (*mcp.CallToolResult, error) {
		return handleImpact(ctx, input, deps, sem, outputDir)
	})
}

func impactDepth(depth int) int {
	if depth <= 0 {
		return defaultImpactDepth
	}
	return min(depth, maxImpactDepth)
}

func handleImpact(ctx context.Context, input ImpactInput, deps analyze.Deps, sem *SemanticDeps, outputDir string) (*mcp.CallToolResult, error) {
	if input.Repo == "" {
		return errResult("repo is required"), nil
	}
	if input.Symbol == "" {
		return errResult("symbol is required"), nil
	}

	root, cleanup, err := resolveRoot(ctx, input.Repo, "", deps)
	if err != nil {
		return errResult(fmt.Sprintf("resolve repo: %s", err)), nil
	}
	defer cleanup()

	depth := impactDepth(input.Depth)

	// Focus selects the target below. Passing it to the build would drop every
	// caller outside it and report a live symbol as unaffected.
	cg, err := impactBuildFromRepo(ctx, callgraph.TraceRepoInput{
		Root:     root,
		Language: input.Language,
	})
	if err != nil {
		return errResult(fmt.Sprintf("build call graph: %s", err)), nil
	}

	result, early := analyzeImpactTarget(ctx, cg, input, depth, root, deps, sem)
	if early != nil {
		return early, nil
	}

	// Compute git-churn hotspots and annotate callers whose files are among the
	// top-10 hotspots. Non-fatal: if churn data or snapshot is unavailable we
	// skip annotation entirely.
	var hotspotSet map[string]bool
	hctx, hcancel := context.WithTimeout(ctx, 15*time.Second)
	defer hcancel()
	churn, _ := compare.CollectChurn(hctx, root, 0)
	if len(churn) > 0 {
		snap, snapErr := compare.BuildSnapshot(hctx, root, compare.SnapshotOpts{Language: input.Language})
		var fc map[string]float64
		if snapErr == nil && snap != nil {
			fc = compare.FileComplexityFromSnapshot(snap)
		}
		hotspots := compare.ComputeHotspots(churn, fc)
		hotspotSet = topHotspotSet(hotspots, maxHotspotFiles)
	}

	// Window the direct callers (#892) from a deterministic order, then put
	// hotspot-file callers first WITHIN the page. The hotspot set can differ
	// between calls (churn/snapshot share a 15 s deadline), so it must never
	// decide where a page starts.
	directTotal := len(result.DirectCallers)
	page, directCallersTruncNote := windowDirectCallers(result.DirectCallers, input, root, hotspotSet, cg.Tier)
	result.DirectCallers = page

	// Reorder transitive callers so hotspot-file callers come first,
	// preserving relative order within each group (stable partition).
	if hotspotSet != nil {
		result.TransitiveCallers = partitionByHotspot(result.TransitiveCallers, root, hotspotSet)
		result.ReferenceCallers = partitionByHotspot(result.ReferenceCallers, root, hotspotSet)
	}

	// Sort callers within each tier by PageRank (most architecturally important first).
	// Applied after hotspot partition so hotspot/non-hotspot tiers are preserved.
	repoKey := root // pass root path — graph.Symbol() calls GraphNameFor internally
	result.DirectCallers = sortCallersByPageRank(ctx, result.DirectCallers, deps.Graph, repoKey)
	if len(result.TransitiveCallers) > 0 {
		result.TransitiveCallers = sortCallersByPageRank(ctx, result.TransitiveCallers, deps.Graph, repoKey)
	}
	if len(result.ReferenceCallers) > 0 {
		result.ReferenceCallers = sortCallersByPageRank(ctx, result.ReferenceCallers, deps.Graph, repoKey)
	}

	// #896: opt-in call-site snippets on the LISTED direct callers only —
	// bounded by max_callers (the page) and, downstream, max_bytes.
	var snippetNote string
	if input.IncludeSnippets {
		if missed := impact.AttachCallSnippets(result.DirectCallers, root); missed > 0 {
			snippetNote = fmt.Sprintf("%d of %d listed direct callers have no snippet (no recorded call line, or the file is unreadable, binary or over 1 MiB)",
				missed, len(result.DirectCallers))
		}
	}

	// Hotspot caller names, deduplicated by Name, in reordered order. The list
	// spans both tiers; DirectHotspotCallers is the page-only subset the
	// direct-page rung shows. Both come from hotspotCallerNames so one rule
	// (file in the hotspot set, then name) decides each.
	var hotspotCallers, directHotspotCallers []string
	if hotspotSet != nil {
		hotspotCallers = hotspotCallerNames(append(append(slices.Clone(result.DirectCallers), result.TransitiveCallers...), result.ReferenceCallers...), root, hotspotSet)
		directHotspotCallers = hotspotCallerNames(result.DirectCallers, root, hotspotSet)
	}

	// Build output with optional narrative.
	var notes []string
	// The compact rendering states the window as paging fields, so it leaves
	// the prose note out.
	if directCallersTruncNote != "" && !input.Compact {
		notes = append(notes, directCallersTruncNote)
	}
	if snippetNote != "" {
		notes = append(notes, snippetNote)
	}
	if note := valueReferenceNote(result); note != "" {
		notes = append(notes, note)
	}
	notes = append(notes, hiddenNotes(result)...)
	if n := callgraph.WarmNote(cg.Warm, cg.WarmCause); n != "" {
		notes = append(notes, n)
	}
	output := impactOutput{Result: result, Tier: cg.Tier, HotspotCallers: hotspotCallers, DirectHotspotCallers: directHotspotCallers, Notes: notes}
	if directCallersTruncNote != "" {
		output.Paging = newImpactPaging(directTotal, len(page), input)
	}

	// compact=true: one JSON document (tool_impact_compact.go) with its own
	// JSON ladder and no LLM call; the ladder below serves the default format.
	if input.Compact {
		return impactCompactResult(ctx, input, output, root, deps.PathMappings, outputDir), nil
	}

	// #731: the narrative is NOT generated here. Rung 2 of the ladder below
	// drops exactly this field, so generating it eagerly wastes a ~15 s LLM
	// call on every condensation — the common case for a widely used symbol.
	// The closure is invoked lazily inside rung 1's rendering, and only when
	// the no-narrative probe fits the budget (see formatImpactFullLazy).
	genNarrative := func() string {
		if result.TotalAffected == 0 && len(result.HiddenCallers) == 0 {
			return ""
		}
		prefix := fmt.Sprintf("Changed symbol: %s\n\nImpact analysis:\n", input.Symbol)
		return generateNarrative(ctx, deps.LLM, prompts.SystemPromptImpact, result, prefix)
	}

	// Progressive result-shortening ladder (#685 part 3): full →
	// no-narrative (drop the LLM prose — the "surrounding context" around
	// the structured caller data) → [no-snippets: both caller lists, no
	// snippets] → direct-page (drop the transitive and hidden caller lists,
	// keep the direct-caller page) → [direct-page-no-snippets] → counts
	// (drop every per-caller list, keep counts + blast_radius + risk_score +
	// affected_packages). The bracketed rungs exist only when snippets were
	// requested. renderLadder owns the five invariants so this tool cannot
	// forget one.
	//
	// Rung choice reasoning: impact's primary value is the caller lists
	// (the actionable blast-radius data). The narrative is LLM prose
	// "surrounding context" — dropped first. The transitive and hidden lists
	// are not paged, so on a widely used symbol they alone overflow the
	// budget (ParseFile: 151 transitive callers, ~35 KB); dropping them
	// keeps the direct-caller page the agent sized with max_callers/offset
	// (#892) inline instead of collapsing to counts. Snippets go before the
	// transitive list, so a small transitive set still arrives whole; when
	// the lists overflow even without snippets, direct-page brings the
	// snippets back for the page alone, since they were asked for it.
	// The direct-caller page is the core payload — dropped last, leaving
	// counts so the agent still knows "changing X affects N callers across
	// M packages, blast_radius=high".
	//
	// Laziness: each rung's rendering work (json.Marshal + appendMetaFooter)
	// is INSIDE the closure, so an unreached rung is never rendered. The
	// common case (full result fits rung 1) does exactly one render, not
	// three. The narrative is generated lazily inside rung 1's rendering
	// (#731), after the no-narrative probe proves the rung can fit —
	// unlike call_trace, whose rung 2 keeps the narrative.
	//
	// Budget ownership: the LADDER owns the budget. When max_bytes > 0,
	// MarkBudgetApplied appends the sentinel so the wrapper skips
	// re-shaping at DefaultBudget (matches semantic_search's behaviour).
	budget := mcpmeta.ResolveBudget(input.MaxBytes, mcpmeta.DefaultBudget)
	// The probe must be measured against the SAME budget PickFitting will
	// enforce — including the file-pointer reserve — or the laziness gate
	// mispredicts in the reserve-wide band.
	probeBudget := ladderEffectiveBudget("impact_analysis", outputDir, budget)
	ladder := mcpmeta.Ladder{
		{Name: rungFull, Render: func() string { return formatImpactFullLazy(output, probeBudget, genNarrative) }},
		{Name: "no-narrative", Render: func() string { return formatImpactNoNarrative(output) }},
	}
	if input.IncludeSnippets {
		// Snippets are the bulkiest per-caller field: shed them before
		// either caller list.
		ladder = append(ladder, mcpmeta.Rung{Name: "no-snippets", Render: func() string {
			return formatImpactNoNarrative(withoutSnippets(output))
		}})
	}
	// The direct-page rungs exist only when there is a list for them to drop:
	// without one they are no-narrative minus tests_covering, a rung that
	// could win by a few bytes while dropping nothing worth its note.
	if len(output.TransitiveCallers)+len(output.HiddenCallers) > 0 {
		ladder = append(ladder, mcpmeta.Rung{Name: "direct-page", Render: func() string { return formatImpactDirectPage(output) }})
		if input.IncludeSnippets {
			ladder = append(ladder, mcpmeta.Rung{Name: "direct-page-no-snippets", Render: func() string {
				return formatImpactDirectPage(withoutSnippets(output))
			}})
		}
	}
	ladder = append(ladder, mcpmeta.Rung{Name: rungCounts, Render: func() string { return formatImpactCounts(output) }})
	body := renderLadder(ladder, "impact_analysis", outputDir, budget)
	if input.MaxBytes > 0 {
		body = mcpmeta.MarkBudgetApplied(body)
	}
	return textResult(body), nil
}

// analyzeImpactTarget picks the one declaration input names and analyzes it.
// A non-nil tool result ends the call: the name is ambiguous, lies outside
// focus, or was not found.
func analyzeImpactTarget(ctx context.Context, cg *callgraph.CallGraph, input ImpactInput, depth int, root string, deps analyze.Deps, sem *SemanticDeps) (*impact.Result, *mcp.CallToolResult) {
	all := callgraph.FindSymbols(cg.Symbols, input.Symbol)
	matches := impactTargets(all, root, input.Focus, deps.PathMappings)
	if len(matches) > 1 {
		declareJSONDocument(ctx)
		return nil, ambiguousResult(input.Symbol, matches, deps.PathMappings, input.MaxBytes)
	}
	if len(all) > 0 && len(matches) == 0 {
		hint := lookupHint(UnderstandInput{Symbol: input.Symbol}, all, nil, root, deps.PathMappings)
		return nil, impactMissing(ctx, input, hint, "")
	}

	opts := impact.Options{
		MaxDepth: depth,
		OxCodes:  deps.OxCodes,
		Root:     root,
		Language: input.Language,
		Refs:     deps.Refs,
		Repo:     input.Repo,
	}
	// No match leaves Target nil: the name may still be a file in the USES index.
	if len(matches) == 1 {
		opts.Target = matches[0]
	}
	result := impact.Analyze(ctx, cg, input.Symbol, opts)
	if !result.Found {
		return nil, impactMissing(ctx, input, fmt.Sprintf("symbol %q not found in repository", input.Symbol),
			semanticSuggest(ctx, sem, root, input.Symbol, input.Language))
	}
	return result, nil
}

// impactMissing renders a failed lookup in the requested format.
func impactMissing(ctx context.Context, input ImpactInput, msg, suggestions string) *mcp.CallToolResult {
	if input.Compact {
		return compactMissingSymbol(ctx, input.Symbol, msg, suggestions)
	}
	if suggestions != "" {
		return textResult(formatToolErrorWithSuggestions("impact_analysis", msg, suggestions))
	}
	return errResult(msg)
}

// impactTargets is focusTargets plus the keyword and glob forms of focus that
// ingest accepts, matched against repo-relative paths.
func impactTargets(symbols []*parser.Symbol, root, focus string, mappings []analyze.PathMapping) []*parser.Symbol {
	matches := focusTargets(symbols, root, focus, mappings)
	if focus == "" || len(matches) > 0 {
		return matches
	}
	keywords := ingest.IsKeywordFocus(focus)
	for _, sym := range symbols {
		rel := filepath.ToSlash(gitRelPath(root, sym.File))
		ok := keywords && ingest.MatchKeywords(focus, rel)
		if !keywords {
			ok, _ = filepath.Match(focus, rel)
		}
		if ok {
			matches = append(matches, sym)
		}
	}
	return matches
}

// topHotspotSet returns a set of the top-N hotspot file paths.
func topHotspotSet(hotspots []compare.HotspotFile, n int) map[string]bool {
	if len(hotspots) == 0 {
		return nil
	}
	if n > len(hotspots) {
		n = len(hotspots)
	}
	set := make(map[string]bool, n)
	for i := 0; i < n; i++ {
		set[hotspots[i].File] = true
	}
	return set
}

// gitRelPath normalises an absolute file path to a git-relative path.
// If filepath.Rel fails or the path is already relative, the original is returned.
func gitRelPath(root, path string) string {
	if rel, err := filepath.Rel(root, path); err == nil {
		return rel
	}
	return path
}

// hotspotCallerNames returns the deduplicated caller names whose file is in
// hotspotSet. A caller counts by its file, never by its bare name: a caller
// named init or New outside the set is not a hotspot because another one inside
// it shares the name.
func hotspotCallerNames(callers []impact.AffectedSymbol, root string, hotspotSet map[string]bool) []string {
	var names []string
	seen := make(map[string]bool)
	for _, caller := range callers {
		if hotspotSet[gitRelPath(root, caller.File)] && !seen[caller.Name] {
			seen[caller.Name] = true
			names = append(names, caller.Name)
		}
	}
	return names
}

// partitionByHotspot performs a stable partition of callers, placing those
// whose file is in hotspotSet first while preserving relative order within
// each group.
func partitionByHotspot(callers []impact.AffectedSymbol, root string, hotspotSet map[string]bool) []impact.AffectedSymbol {
	if len(callers) == 0 {
		return callers
	}
	hot := callers[:0:0]
	cold := callers[:0:0]
	for _, c := range callers {
		rel := gitRelPath(root, c.File)
		if hotspotSet[rel] {
			hot = append(hot, c)
		} else {
			cold = append(cold, c)
		}
	}
	return append(hot, cold...)
}

// sortCallersByPageRank performs a stable sort of callers by their symbol PageRank
// descending. Uses graph.Symbol() for per-symbol lookup.
// Non-fatal: callers with lookup errors keep their original position (rank 0).
// sortCallersByPageRank sorts callers by structural importance (PageRank).
//
// Uses ONE batch TopPageRank query instead of N individual Symbol() lookups.
// This is critical for common symbols (e.g. "new") that can have 289+ callers —
// N individual queries × 5ms = 1.45s+ vs 1 batch query = ~30ms.
//
// Only the top-200 repo-wide symbols by PageRank are fetched; callers outside
// that set keep their relative position (their PageRank is architecturally
// negligible anyway).
func sortCallersByPageRank(ctx context.Context, callers []impact.AffectedSymbol, graph graphx.Analytics, repoKey string) []impact.AffectedSymbol {
	if graph == nil || len(callers) <= 1 {
		return callers
	}

	// Single batch query: fetch top-200 symbols by PageRank across the whole repo.
	const batchSize = 200
	signals, err := graph.TopPageRank(ctx, repoKey, batchSize)
	if err != nil || len(signals) == 0 {
		return callers // graph cold or unavailable — keep original order
	}

	// Build a local map: "file:name" → PageRank. O(batchSize).
	prMap := make(map[string]float64, len(signals))
	for _, sig := range signals {
		key := sig.Symbol.File + ":" + sig.Symbol.Name
		prMap[key] = sig.PageRank
	}

	// Look up each caller's PageRank from the map (O(N), no DB round-trips).
	ranks := make([]float64, len(callers))
	for i, c := range callers {
		ranks[i] = prMap[c.File+":"+c.Name]
	}

	// Stable sort descending by PageRank.
	idx := make([]int, len(callers))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		return ranks[idx[a]] > ranks[idx[b]]
	})

	sorted := make([]impact.AffectedSymbol, len(callers))
	for i, orig := range idx {
		sorted[i] = callers[orig]
	}
	return sorted
}

// impactOutput is the JSON response struct for impact_analysis. It embeds
// impact.Result and adds the tier, LLM narrative, hotspot caller names, and
// informational notes. It is package-level so the ladder rendering functions
// can accept it.
type impactOutput struct {
	*impact.Result
	Tier                 string   `json:"tier,omitempty"`
	Narrative            string   `json:"narrative,omitempty"`
	HotspotCallers       []string `json:"hotspot_callers,omitempty"` // caller symbol names whose file is a top hotspot, both tiers
	DirectHotspotCallers []string `json:"-"`                         // page-only subset of HotspotCallers, matched by file+name
	Notes                []string `json:"notes,omitempty"`           // informational messages about truncation etc.
	// Paging describes the direct-caller window when one applies. Only the
	// compact rendering reads it (the default one carries the same facts in a
	// note), so it never reaches the default JSON.
	Paging *impactPaging `json:"-"`
}

// impactFormatCount is a test-only seam for the render-count laziness
// assertion. Nil in production (zero overhead); tests set it to an int64
// counter that the three formatImpact* functions increment via
// atomic.AddInt64. The test then asserts EXACTLY ONE increment when rung 1
// fits — proving the unreached rungs were never rendered. The spy is on the
// RENDERING FUNCTION, not on the closure: PickFitting invokes only the
// closure it reaches, so a closure-level spy cannot distinguish lazy from
// eager and will pass either way.
var impactFormatCount *int64

// formatImpactFull is ladder rung 1: the complete impactOutput JSON. This
// is the fullest rendering — every caller, the LLM narrative, hotspot
// callers, notes, etc.
func formatImpactFull(output impactOutput) string {
	if impactFormatCount != nil {
		atomic.AddInt64(impactFormatCount, 1)
	}
	data, err := json.Marshal(&output)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// formatImpactFullLazy is ladder rung 1's rendering with lazy narrative
// generation (#731). The narrative is the only rung-1 field rung 2 drops,
// so generating it before the ladder picks a rung wastes a ~15 s LLM call
// on every condensation. Instead the no-narrative probe is rendered first:
// if even that does not fit the budget, rung 1 can never be chosen — the
// probe IS the full rendering minus exactly the field rung 2 drops — so the
// LLM call is never made. When the probe fits, the narrative is generated
// and the true full rendering returned; whether it fits is then PickFitting's
// call. If it does not, rung 2 drops the narrative exactly as before — that
// band is irreducible, because the narrative's length is unknown before it
// exists. Cost: one extra marshal of an in-memory payload when a narrative
// is generated; saving: the LLM call whenever it would have been thrown away.
//
// output.Narrative must be empty on entry — the probe is the no-narrative
// form by construction, not by copying-and-clearing.
func formatImpactFullLazy(output impactOutput, budget int, genNarrative func() string) string {
	probe := formatImpactFull(output)
	if len(probe) > budget {
		return probe
	}
	narrative := genNarrative()
	if narrative == "" {
		return probe
	}
	full := output
	full.Narrative = narrative
	return formatImpactFull(full)
}

// formatImpactNoNarrative is ladder rung 2: the impactOutput JSON with the
// LLM narrative dropped — the "surrounding context" around the structured
// caller data. The caller lists (the primary payload) are preserved.
func formatImpactNoNarrative(output impactOutput) string {
	if impactFormatCount != nil {
		atomic.AddInt64(impactFormatCount, 1)
	}
	condensed := output
	condensed.Narrative = ""
	data, err := json.Marshal(&condensed)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// impactCountsOutput is ladder rung 3 for impact_analysis: the blast-radius
// verdict + per-tier counts with the per-caller lists and narrative dropped.
// The cheapest rendering — the agent gets "changing X affects N callers
// across M packages, blast_radius=high" instead of a hard-truncated JSON
// fragment when even the no-narrative rendering overflows the budget.
type impactCountsOutput struct {
	Symbol                 string   `json:"symbol"`
	Found                  bool     `json:"found"`
	TotalAffected          int      `json:"total_affected"`
	DirectCallersCount     int      `json:"direct_callers_count"`
	TransitiveCallersCount int      `json:"transitive_callers_count"`
	ReferenceCallersCount  int      `json:"reference_callers_count,omitempty"`
	HiddenCallersCount     int      `json:"hidden_callers_count,omitempty"`
	AffectedPackages       []string `json:"affected_packages"`
	CommunitiesCrossed     int      `json:"communities_crossed"`
	BlastRadius            string   `json:"blast_radius"`
	RiskScore              float64  `json:"risk_score"`
	Tier                   string   `json:"tier,omitempty"`
	HotspotCallersCount    int      `json:"hotspot_callers_count,omitempty"`
	TestsCoveringCount     int      `json:"tests_covering_count,omitempty"`
	Notes                  []string `json:"notes,omitempty"`
}

// formatImpactCounts is the last ladder rung: per-tier counts with the
// per-caller lists and narrative dropped.
func formatImpactCounts(output impactOutput) string {
	if impactFormatCount != nil {
		atomic.AddInt64(impactFormatCount, 1)
	}
	counts := impactCounts(output, output.HotspotCallers)
	data, err := json.Marshal(&counts)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// impactCounts builds the counts view of an impact result, shared by the
// counts and direct-page rungs. hotspotCallers is the both-tier hotspot list
// the count is defined over (#908 item 2): hotspot_callers_count always
// equals len(hotspotCallers) — one expression, no second len() copy to
// drift. Rungs that show a narrower list than the count's set (the
// direct-page rung shows only the page subset) say so in a note, so the
// response itself explains count > len(list).
func impactCounts(output impactOutput, hotspotCallers []string) impactCountsOutput {
	return impactCountsOutput{
		Symbol:                 output.Symbol,
		Found:                  output.Found,
		TotalAffected:          output.TotalAffected,
		DirectCallersCount:     len(output.DirectCallers),
		TransitiveCallersCount: len(output.TransitiveCallers),
		ReferenceCallersCount:  len(output.ReferenceCallers),
		HiddenCallersCount:     max(output.HiddenFound, len(output.HiddenCallers)),
		AffectedPackages:       output.AffectedPackages,
		CommunitiesCrossed:     output.CommunitiesCrossed,
		BlastRadius:            output.BlastRadius,
		RiskScore:              output.RiskScore,
		Tier:                   output.Tier,
		HotspotCallersCount:    len(hotspotCallers),
		TestsCoveringCount:     len(output.TestsCovering),
		Notes:                  output.Notes,
	}
}

// impactDirectPageOutput is the ladder rung between the full caller lists
// and counts: every count, plus the direct-caller page and the hotspot
// names on that page, with the transitive and hidden caller lists left out.
// hotspot_callers_count still counts hotspot callers across both tiers while
// hotspot_callers holds only the page subset, so count > len(list) is normal
// here — the response says so in a note (#908 item 2), not only a Go comment.
type impactDirectPageOutput struct {
	impactCountsOutput
	DirectCallers    []impact.AffectedSymbol `json:"direct_callers"`
	ReferenceCallers []impact.AffectedSymbol `json:"reference_callers,omitempty"`
	HotspotCallers   []string                `json:"hotspot_callers,omitempty"`
}

// formatImpactDirectPage renders the direct-page rung.
func formatImpactDirectPage(output impactOutput) string {
	if impactFormatCount != nil {
		atomic.AddInt64(impactFormatCount, 1)
	}
	page := impactDirectPageOutput{
		impactCountsOutput: impactCounts(output, output.HotspotCallers),
		DirectCallers:      output.DirectCallers,
		ReferenceCallers:   output.ReferenceCallers,
		HotspotCallers:     output.DirectHotspotCallers,
	}
	if note := omittedCallerListsNote(len(output.TransitiveCallers), len(output.HiddenCallers)); note != "" {
		page.Notes = append(slices.Clone(page.Notes), note)
	}
	if note := hotspotScopeNote(page.HotspotCallersCount, len(page.HotspotCallers)); note != "" {
		page.Notes = append(slices.Clone(page.Notes), note)
	}
	data, err := json.Marshal(&page)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// hotspotScopeNote explains the direct-page rung's hotspot scope (#908 item
// 2): hotspot_callers_count counts hotspot callers across both tiers while
// hotspot_callers holds only the names on the page, so count > len(list) is
// the scope difference, not missing callers. "" when the page carries every
// hotspot name and there is nothing to explain.
func hotspotScopeNote(bothTier, onPage int) string {
	if bothTier == onPage {
		return ""
	}
	return fmt.Sprintf("hotspot_callers_count (%d) counts hotspot callers across both tiers; "+
		"hotspot_callers (%d) lists only the hotspot callers on this page", bothTier, onPage)
}

// omittedCallerListsNote says which caller lists the direct-page rung left
// out and where they are, so an absent transitive_callers is never read as
// "no transitive callers". "" when nothing was left out. The rung renders
// before renderLadder tries the file save, so the note cannot know whether
// the save succeeded and points at the pointer only conditionally.
func omittedCallerListsNote(transitive, hidden int) string {
	var lists []string
	if transitive > 0 {
		lists = append(lists, fmt.Sprintf("transitive_callers (%d)", transitive))
	}
	if hidden > 0 {
		lists = append(lists, fmt.Sprintf("hidden_callers (%d)", hidden))
	}
	if len(lists) == 0 {
		return ""
	}
	note := fmt.Sprintf("%s left out of this response so the direct-caller page fits the size budget; "+
		"they are still counted in the *_count fields, and listed in the full result "+
		"when a full-result pointer ends this response", strings.Join(lists, " and "))
	if transitive > 0 {
		note += "; depth=1 drops the transitive walk"
	}
	return note
}

// maxOmittedNamesInNote bounds how many omitted caller names the truncation
// note spells out; the rest are summarised as a count.
const maxOmittedNamesInNote = 10

// pageWindow resolves the paging window against n direct callers: the page
// size (max_callers, default 100, clamped to maxImpactMaxCallers), the start
// (offset, clamped into [0, n]) and whether the list is actually windowed.
func pageWindow(n int, input ImpactInput) (offset, size int, windowed bool) {
	size = defaultImpactMaxCallers
	if input.MaxCallers > 0 {
		size = min(input.MaxCallers, maxImpactMaxCallers)
	}
	offset = min(max(input.Offset, 0), n)
	return offset, size, offset > 0 || n > size
}

// orderForWindow sorts the full direct-caller list by (file, name, call line)
// when it is windowed, so consecutive pages are cut from one stable order. A
// list that fits one page is left in graph order, as before.
func orderForWindow(callers []impact.AffectedSymbol, input ImpactInput) []impact.AffectedSymbol {
	if _, _, windowed := pageWindow(len(callers), input); !windowed {
		return callers
	}
	slices.SortStableFunc(callers, func(a, b impact.AffectedSymbol) int {
		return cmp.Or(strings.Compare(a.File, b.File), strings.Compare(a.Name, b.Name), cmp.Compare(a.CallLine, b.CallLine))
	})
	return callers
}

// windowDirectCallers cuts the max_callers+offset page (#892) out of the
// deterministic order, then partitions the page by hotspot file. Order →
// cut → partition, never partition → cut: the cut must not depend on the
// hotspot set, which is recomputed (and can time out) on every call.
func windowDirectCallers(callers []impact.AffectedSymbol, input ImpactInput, root string, hotspotSet map[string]bool, tier string) ([]impact.AffectedSymbol, string) {
	page, note := pageDirectCallers(orderForWindow(callers, input), input, tier)
	if hotspotSet != nil {
		page = partitionByHotspot(page, root, hotspotSet)
	}
	return page, note
}

// pageDirectCallers applies the max_callers+offset paging window (#892) to
// the direct-caller list, returning the page plus a note describing what the
// window left out ("" when the page is the whole list). It generalises the
// pre-#892 hard cap of 100: the default window (max_callers=100, offset=0)
// is the same cut, taken before the PageRank sort.
func pageDirectCallers(callers []impact.AffectedSymbol, input ImpactInput, tier string) ([]impact.AffectedSymbol, string) {
	offset, size, _ := pageWindow(len(callers), input)
	end := offset + min(size, len(callers)-offset)
	page := callers[offset:end]
	tail := callers[end:]
	if offset == 0 && len(tail) == 0 {
		return page, ""
	}
	note := directCallersTruncationNote(len(page), len(callers), offset, size, tail, input.Repo, input.Symbol, tier)
	if input.Focus != "" {
		// Without it the next page could resolve to several declarations.
		note += fmt.Sprintf(". Keep focus=%q on every page", input.Focus)
	}
	return page, note
}

// withoutSnippets returns a copy of the output whose direct callers carry no
// snippet; the original (and its backing slice) is left untouched.
func withoutSnippets(o impactOutput) impactOutput {
	callers := slices.Clone(o.Result.DirectCallers)
	for i := range callers {
		callers[i].Snippet = ""
	}
	r := *o.Result
	r.DirectCallers = callers
	o.Result = &r
	return o
}

// directCallersTruncationNote says exactly what the direct-caller page left
// out, so the listed callers are never mistaken for the full set: how many
// were left out before and after this page, which ones come next, that they
// ARE still reflected in total_affected, the transitive callers and
// blast_radius (the BFS ran before the window), and how to list them — the
// next page via offset, or a wider page via max_callers (#892).
func directCallersTruncationNote(shown, total, head, size int, tail []impact.AffectedSymbol, repo, symbol, tier string) string {
	if shown == 0 {
		return fmt.Sprintf("offset skips all %d direct callers: direct_callers is empty because of the offset, "+
			"not because the symbol has no callers. Page from offset=0 of impact_analysis repo=%q symbol=%q",
			total, repo, symbol)
	}
	names := make([]string, 0, maxOmittedNamesInNote+1)
	for i, c := range tail {
		if i == maxOmittedNamesInNote {
			names = append(names, fmt.Sprintf("... +%d more", len(tail)-maxOmittedNamesInNote))
			break
		}
		names = append(names, c.Name)
	}
	var omitted string
	switch {
	case head > 0 && len(tail) > 0:
		omitted = fmt.Sprintf("%d omitted (%d before this page, %d after: %s)", head+len(tail), head, len(tail), strings.Join(names, ", "))
	case head > 0:
		omitted = fmt.Sprintf("%d omitted before this page (skipped by offset)", head)
	default:
		omitted = fmt.Sprintf("%d omitted: %s", len(tail), strings.Join(names, ", "))
	}
	where := fmt.Sprintf("this is the last page; earlier callers: offset=0 (this page used max_callers=%d offset=%d)", size, head)
	if len(tail) > 0 {
		where = fmt.Sprintf("List them by paging impact_analysis repo=%q symbol=%q offset=%d (next page) or by raising max_callers (this page used max_callers=%d offset=%d)",
			repo, symbol, head+shown, size, head)
	}
	note := fmt.Sprintf(
		"direct_callers lists %d of %d (cap on per-caller post-processing); %s. "+
			"total_affected includes the omitted callers and their transitive callers, so it exceeds "+
			"direct_callers_count + transitive_callers_count by the omitted amount; affected_packages and "+
			"blast_radius include them too. %s",
		shown, total, omitted, where)
	if tier != "enhanced" {
		note += fmt.Sprintf(". Page order is stable within one tier only (this response: tier=%q); if the tier changes between pages, page again from offset=0", tier)
	}
	return note
}

// valueReferenceNote explains the otherwise surprising empty caller list when
// the target is only passed or stored as a function value.
func valueReferenceNote(r *impact.Result) string {
	if r.TotalAffected == 0 && len(r.ReferenceCallers) > 0 {
		return "function is used as a value and may be called through it"
	}
	return ""
}

// hiddenNotes repeats the hidden_* counts for the rungs that drop those fields.
// Counts come first: the compact counts rung clips each note.
func hiddenNotes(r *impact.Result) (notes []string) {
	counts := func(m map[string]int) string {
		var parts []string
		for _, k := range slices.Sorted(maps.Keys(m)) {
			parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
		}
		return strings.Join(parts, ", ")
	}
	cut := map[bool]string{true: "; search cut short"}[r.HiddenTruncated]
	if dropped := counts(r.HiddenDropped); dropped+cut != "" || r.HiddenFound > len(r.HiddenCallers) {
		notes = append(notes, fmt.Sprintf("hidden_callers: %d of %d listed; left out: %s%s", len(r.HiddenCallers), r.HiddenFound, cmp.Or(dropped, "none"), cut))
	}
	if kinds := counts(r.HiddenTotals); kinds != "" {
		notes = append(notes, "hidden_callers are unconfirmed candidates ("+kinds+"), not counted in total_affected, blast_radius or risk_score")
	}
	return notes
}
