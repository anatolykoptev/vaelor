package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// UnderstandInput is the input schema for the understand tool.
type UnderstandInput struct {
	Repo           string `json:"repo" jsonschema:"Use owner/repo, GitHub URL, registered checkout name or absolute path visible to Vaelor. Client-only paths require local Vaelor"`
	Symbol         string `json:"symbol" jsonschema:"Function or method name, optionally Receiver.Method. For types and variables use symbol_search"`
	Focus          string `json:"focus,omitempty" jsonschema:"File or subdirectory to disambiguate the target. Callers outside it stay visible"`
	Language       string `json:"language,omitempty" jsonschema:"Limit to files of this language"`
	IncludeCallers bool   `json:"include_callers,omitempty" jsonschema:"Include who calls this symbol (default: false)"`
	FieldAccess    bool   `json:"field_access,omitempty" jsonschema:"When true, include heuristic argument-reference call sites (struct field accesses, identifier args) as callees even when they don't resolve to a known function — legacy permissive behaviour. Default false: only true call expressions and resolved function references are reported."`
	Compact        bool   `json:"compact,omitempty" jsonschema:"Opt-in token-saving rendering for context-limited clients (default: false). In-repo paths are relative to the repository root. Callees/callers are grouped by file as name:line strings, and body_analysis, prior_learnings, graph_signals and per-symbol detail (signature, complexity) are omitted. Tier, counts, warnings and the symbol's name/file/line stay. Uses the same max_bytes ladder and spill file."`
	MaxBytes       int    `json:"max_bytes,omitempty" jsonschema:"Response budget in bytes (default 8192). When the response exceeds this, a progressively condensed rendering is returned with a note saying how it was shortened."`
}

// understandBuildFromRepo is the production seam for callgraph.BuildFromRepo;
// handler-level tests can override it to avoid heavy parsing.
var understandBuildFromRepo = callgraph.BuildFromRepo

// understandCompound is the production seam for compound.Understand; tests
// can override it to inject a pre-built UnderstandResult (e.g. one with
// prior_learnings/graph_signals/tested_by populated) without wiring a live
// learnings store or AGE graph. The seam is on the result-assembly step, not
// on the ladder — the ladder still runs through renderLadder/formatUnderstand*.
var understandCompound = compound.Understand

func registerUnderstand(server *mcp.Server, cfg Config, deps analyze.Deps, sem *SemanticDeps, graphStore *codegraph.Store) {
	outputDir := cfg.OutputDir
	addTool(server, &mcp.Tool{
		Name: "understand",
		Description: "Deep-dive into a single symbol. Aggregates: symbol info + callees + callers + complexity. " +
			"Returns type-aware results for Go repos (interface dispatch resolution). " +
			"Use instead of separate call_trace + symbol_search + code_graph calls. " +
			"Suggests similar symbols when the target is not found. " +
			"When a code_graph snapshot exists: shows tested_by (test functions covering this symbol) " +
			"and dead_code_score (CE reranker confidence that this function is unused, if applicable). " +
			"compact=true keeps locations and counts while omitting detailed analysis.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input UnderstandInput) (*mcp.CallToolResult, error) {
		return handleUnderstand(ctx, input, deps, sem, graphStore, outputDir)
	})
}

func handleUnderstand(ctx context.Context, input UnderstandInput, deps analyze.Deps, sem *SemanticDeps, graphStore *codegraph.Store, outputDir string) (*mcp.CallToolResult, error) {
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

	// Remote repos only: avoid a synchronous full repo parse when the AGE call
	// graph is not yet built. Start a background build and return a building
	// status; the caller can retry once the graph is fresh. Local repos keep
	// their pre-#490 inline BuildFromRepo behavior (no gate).
	isRemote := ingest.IsRemote(input.Repo)
	if graphStore != nil && isRemote {
		if fresh, status := ensureAgeGraphOrStatus(ctx, "understand", graphStore, root, codegraph.GraphNameFor(root), isRemote, codegraph.IndexConfig{}, func(status, message string) *mcp.CallToolResult {
			return buildUnderstandStatusResponse(input, status, message)
		}); !fresh {
			// The status short-circuit is a JSON document (see
			// buildUnderstandStatusResponse); a not-fresh gate may also return
			// an error result, which the wrapper never shapes.
			declareJSONDocument(ctx)
			return status, nil
		}
	}

	cg, err := understandBuildFromRepo(ctx, callgraph.TraceRepoInput{
		Root:               root,
		Language:           input.Language,
		IncludeFieldAccess: input.FieldAccess,
	})
	if err != nil {
		return errResult(fmt.Sprintf("build call graph: %s", err)), nil
	}

	all := compound.FindSymbol(cg.Symbols, input.Symbol)
	matches := filterByFocus(all, input.Focus)
	if len(matches) == 0 {
		msg := lookupHint(input, all, cg.Symbols, root, deps.PathMappings)
		var suggestions string
		if msg == "" {
			msg = fmt.Sprintf("symbol %q not found in repository", input.Symbol)
			suggestions = semanticSuggest(ctx, sem, root, input.Symbol, input.Language)
		}
		if input.Compact {
			return compactMissingSymbol(ctx, input.Symbol, msg, suggestions), nil
		}
		if suggestions != "" {
			return textResult(formatToolErrorWithSuggestions("understand", msg, suggestions)), nil
		}
		return errResult(msg), nil
	}

	if len(matches) > 1 {
		declareJSONDocument(ctx)
		return understandAmbiguousResult(input.Symbol, matches, deps.PathMappings)
	}

	opts := compound.UnderstandOpts{
		IncludeCallers: input.IncludeCallers,
		OxCodes:        deps.OxCodes,
		Root:           root,
		Repo:           input.Repo,
	}
	// Avoid the typed-nil-interface trap: only assign Learnings when the
	// store is actually configured, so opts.Learnings == nil behaves correctly.
	if deps.Learnings != nil {
		opts.Learnings = deps.Learnings
	}
	if deps.Graph != nil {
		opts.Graph = deps.Graph
	}
	if deps.Refs != nil {
		opts.Refs = deps.Refs
	}
	if graphStore != nil {
		opts.DeadCodeScores = graphStore
		opts.SymbolRanker = graphStore
	}
	result := understandCompound(ctx, matches[0], cg, opts)

	// Surface the warm-state note (issue #746): pending → "retry will
	// return the enhanced tier", failed → "retry cannot help". WarmNote
	// returns "" when no warm state applies.
	warmNote := callgraph.WarmNote(cg.Warm, cg.WarmCause)
	const pythonLanguage = "python"
	if matches[0].Language == pythonLanguage {
		// The go/types warm-up concerns Go modules only: it is irrelevant to a
		// Python answer even in a mixed repo. Say instead that Python calls are
		// matched by name (#968). Leading, so every condensed rung keeps it.
		warmNote = ""
		if note := callgraph.PythonTierNote(cg); note != "" {
			result.Warnings = append([]string{note}, result.Warnings...)
		}
	}
	if warmNote != "" {
		result.Warnings = append(result.Warnings, warmNote)
	}

	mapUnderstandPaths(result, root, input.Compact, deps.PathMappings)

	// understand is a terminal call — no chaining hint.
	env := mcpmeta.Envelope{}
	env = mcpmeta.WithFreshness(env, root, deps.IndexedSHA(ctx, codegraph.GraphNameFor(root)))
	recordEnvelope(ctx, env)
	// Progressive result-shortening ladder (#685 part 3): full →
	// no-learnings (drop prior_learnings/graph_signals/tested_by — the
	// enrichment from external stores, the "surrounding context" around the
	// core call topology) → counts (drop per-ref callee/caller lists, keep
	// counts + symbol identity + tier + dead_code_score + structural_rank,
	// tier and counts first, warnings shortened) → minimal (tier, counts, name,
	// one clipped warning — sized to fit the smallest budget).
	// renderLadderJSON owns the ladder invariants so this tool cannot forget one.
	//
	// Rung choice reasoning: understand's primary value is the call topology
	// (callees/callers). The enrichment (prior_learnings, graph_signals,
	// tested_by) is auxiliary context — dropped first. The per-ref lists are
	// the core payload — dropped last, leaving counts so the agent still
	// knows "this symbol has N callees, M callers, dead_code_score X".
	//
	// Laziness: each rung's rendering work (struct construction +
	// json.Marshal + appendMetaFooter) is INSIDE the closure, so an
	// unreached rung is never rendered. The common case (full result fits
	// rung 1) does exactly one render, not three.
	//
	// Budget ownership: the LADDER owns the budget, not the addTool wrapper.
	// When max_bytes > 0, MarkBudgetApplied appends the budget-applied
	// sentinel so the wrapper skips re-shaping at DefaultBudget (matches
	// semantic_search's behaviour). The last rung ("minimal") is sized to fit
	// any budget >= mcpmeta.MinBudget, so the cut path never runs.
	ladder := pickUnderstandLadder(input.Compact, result, warmNote, cg.Warm)
	budget := mcpmeta.ResolveBudget(input.MaxBytes, mcpmeta.DefaultBudget)
	// The body is ONE JSON document, so the condensation note and spill
	// pointer travel in _meta (and as JSON fields), and the wrapper delivers
	// the provenance envelope in _meta too (renderLadderJSON, issue #975).
	declareJSONDocument(ctx)
	body, meta := renderLadderJSON(ladder, "understand", outputDir, budget, input.Compact)
	if input.MaxBytes > 0 {
		body = mcpmeta.MarkBudgetApplied(body)
	}
	res := textResult(body)
	res.Meta = meta
	return res, nil
}

// Compact output uses repo-relative paths. Files outside the checkout
// keep their host mapping, just as in the default rendering.
func mapUnderstandPaths(result *compound.UnderstandResult, root string, compact bool, mappings []analyze.PathMapping) {
	if !compact && len(mappings) == 0 {
		return
	}
	render := func(file string) string {
		if compact {
			return compactPath(root, file, mappings)
		}
		return reverseToHost(file, mappings)
	}
	result.Symbol.File = render(result.Symbol.File)
	for _, refs := range [][]compound.CallRef{result.Callees, result.Callers} {
		for i := range refs {
			refs[i].File = render(refs[i].File)
		}
	}
}

// understandLadder builds the four-rung ladder for result. Each rung's
// rendering is inside its closure, so an unreached rung is never rendered.
func understandLadder(result *compound.UnderstandResult, warmNote string, warm callgraph.WarmState) mcpmeta.Ladder {
	return mcpmeta.Ladder{
		{Name: rungFull, Render: func() string { return formatUnderstandFull(result) }},
		{Name: "no-learnings", Render: func() string { return formatUnderstandNoLearnings(result) }},
		{Name: rungCounts, Render: func() string {
			return formatUnderstandCounts(result, shortenWarnings(result.Warnings, warmNote, warm))
		}},
		{Name: rungMinimal, Render: func() string {
			return formatUnderstandMinimal(result, shortenWarnings(result.Warnings, warmNote, warm), false)
		}},
	}
}

// lookupHint uses declarations already in the graph before asking the
// embedding store. A candidate never replaces a requested target.
func lookupHint(input UnderstandInput, all, symbols []*parser.Symbol, root string, mappings []analyze.PathMapping) string {
	location := func(sym *parser.Symbol) string {
		return fmt.Sprintf("%s:%d", compactPath(root, sym.File, mappings), sym.StartLine)
	}
	if len(all) > 0 {
		return fmt.Sprintf("%q exists outside focus, e.g. %s. Change or omit focus.", input.Symbol, location(all[0]))
	}
	if dot := strings.LastIndexByte(input.Symbol, '.'); dot >= 0 {
		bare := input.Symbol[dot+1:]
		candidates := filterByFocus(compound.FindSymbol(symbols, bare), input.Focus)
		if len(candidates) > 0 {
			sym := candidates[0]
			name := compactTraceName(sym.Receiver, sym.Name)
			return fmt.Sprintf("%q not found. Found %d declaration(s) named %q, e.g. %s at %s.", input.Symbol, len(candidates), bare, name, location(sym))
		}
	}
	for _, sym := range symbols {
		if sym.Name == input.Symbol {
			return fmt.Sprintf("%q is a %s at %s. Use symbol_search for declarations. understand accepts functions and methods.", input.Symbol, sym.Kind, location(sym))
		}
	}
	return ""
}

// filterByFocus narrows a symbol list to those whose file path matches focus.
// Strategy: exact → suffix → substring. Empty focus returns all symbols unchanged.
func filterByFocus(symbols []*parser.Symbol, focus string) []*parser.Symbol {
	if focus == "" {
		return symbols
	}
	var exact []*parser.Symbol
	for _, sym := range symbols {
		if sym.File == focus {
			exact = append(exact, sym)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	var suffix []*parser.Symbol
	for _, sym := range symbols {
		if strings.HasSuffix(sym.File, "/"+focus) {
			suffix = append(suffix, sym)
		}
	}
	if len(suffix) > 0 {
		return suffix
	}
	var sub []*parser.Symbol
	for _, sym := range symbols {
		if strings.Contains("/"+sym.File, "/"+focus) {
			sub = append(sub, sym)
		}
	}
	return sub
}

// understandStatusResponse is the JSON short-circuit envelope returned when the
// AGE graph is not yet fresh. It preserves the tool's JSON response format and
// carries a retry hint.
type understandStatusResponse struct {
	Status  string `json:"status"`
	Message string `json:"message"`
	Repo    string `json:"repo"`
	Symbol  string `json:"symbol"`
}

// buildUnderstandStatusResponse builds a JSON status response for understand.
func buildUnderstandStatusResponse(input UnderstandInput, status, message string) *mcp.CallToolResult {
	if status == ageGraphStatusBuilding {
		// Literal search is usable while the call graph is still being built.
		name := input.Symbol[strings.LastIndexByte(input.Symbol, '.')+1:]
		if name != "" {
			message += fmt.Sprintf(". For source locations now, use code_search with the same repo, pattern=%q and compact=true. Text matches do not establish caller relationships.", name)
		}
	}
	resp := understandStatusResponse{
		Status:  status,
		Message: message,
		Repo:    input.Repo,
		Symbol:  input.Symbol,
	}
	data, err := json.Marshal(resp)
	if err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return textResult(string(data))
}

// understandAmbiguousResult returns a JSON response listing ambiguous symbol matches.
// mappings is used to reverse-translate container-internal paths to host paths.
func understandAmbiguousResult(name string, symbols []*parser.Symbol, mappings []analyze.PathMapping) (*mcp.CallToolResult, error) {
	refs := make([]*compound.MatchRef, 0, len(symbols))
	for _, sym := range symbols {
		refs = append(refs, &compound.MatchRef{
			Name:     sym.Name,
			Kind:     string(sym.Kind),
			File:     reverseToHost(sym.File, mappings),
			Line:     sym.StartLine,
			Receiver: sym.Receiver,
		})
	}

	type ambiguousResponse struct {
		Error   string               `json:"error"`
		Matches []*compound.MatchRef `json:"matches"`
	}
	resp := ambiguousResponse{
		Error:   fmt.Sprintf("symbol %q is ambiguous (%d matches) — provide more context via focus= or use a qualified name", name, len(symbols)),
		Matches: refs,
	}
	return jsonMarshalResult(resp), nil
}

// understandFormatCount is a test-only seam for the render-count laziness
// assertion. Nil in production (zero overhead); tests set it to an int64
// counter that the three formatUnderstand* functions increment via
// atomic.AddInt64. The test then asserts EXACTLY ONE increment when rung 1
// fits — proving the unreached rungs were never rendered. The spy is on the
// RENDERING FUNCTION, not on the closure: PickFitting invokes only the
// closure it reaches, so a closure-level spy cannot distinguish lazy from
// eager and will pass either way.
var understandFormatCount *int64

// formatUnderstandFull is ladder rung 1: the complete UnderstandResult JSON
// with the meta envelope footer. This is the fullest rendering — every
// callee, caller, body analysis, prior learning, graph signal, etc.
func formatUnderstandFull(result *compound.UnderstandResult) string {
	if understandFormatCount != nil {
		atomic.AddInt64(understandFormatCount, 1)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// formatUnderstandNoLearnings is ladder rung 2: the UnderstandResult JSON
// with the enrichment fields dropped (prior_learnings, graph_signals,
// tested_by) — the "surrounding context" around the core call topology.
// The callees/callers lists (the primary payload) are preserved.
func formatUnderstandNoLearnings(result *compound.UnderstandResult) string {
	if understandFormatCount != nil {
		atomic.AddInt64(understandFormatCount, 1)
	}
	// Shallow-copy the result and nil out the enrichment fields. The slices
	// share backing arrays with the original, but we only read them for
	// JSON marshaling — no mutation.
	condensed := *result
	condensed.PriorLearnings = nil
	condensed.GraphSignals = nil
	condensed.TestedBy = nil
	data, err := json.Marshal(&condensed)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// understandCountsResult is ladder rung 3 for understand: tier and counts
// FIRST, then the symbol identity, dead_code_score and structural_rank, with
// the per-ref callee/caller lists, body_analysis, prior_learnings,
// graph_signals, and tested_by all dropped. The cheapest full-identity
// rendering — the agent gets "this symbol has N callees, M callers" instead
// of a hard-truncated JSON fragment when even the no-learnings rendering
// overflows the budget. Field order matters at tiny budgets (#975): whatever
// a client or a human reads first is the tier and the counts.
type understandCountsResult struct {
	Tier                  string              `json:"tier"`
	CalleesCount          int                 `json:"callees_count"`
	CallersCount          int                 `json:"callers_count"`
	ProductionCallerCount int                 `json:"production_caller_count,omitempty"`
	Symbol                compound.SymbolInfo `json:"symbol"`
	DeadCodeScore         *float32            `json:"dead_code_score,omitempty"`
	DeadCodeNote          string              `json:"dead_code_note,omitempty"`
	StructuralRank        string              `json:"structural_rank,omitempty"`
	Warnings              []string            `json:"warnings,omitempty"`
	WarningsOmitted       int                 `json:"warnings_omitted,omitempty"`
}

// formatUnderstandCounts is ladder rung 3: per-symbol counts with the
// per-ref lists dropped and the warnings shortened.
func formatUnderstandCounts(result *compound.UnderstandResult, warnings []string) string {
	if understandFormatCount != nil {
		atomic.AddInt64(understandFormatCount, 1)
	}
	kept, omitted := capWarnings(warnings, countsMaxWarnings)
	counts := understandCountsResult{
		Tier:                  result.Tier,
		CalleesCount:          result.CalleesCount,
		CallersCount:          result.CallersCount,
		ProductionCallerCount: result.ProductionCallerCount,
		Symbol:                result.Symbol,
		DeadCodeScore:         result.DeadCodeScore,
		DeadCodeNote:          result.DeadCodeNote,
		StructuralRank:        result.StructuralRank,
		Warnings:              kept,
		WarningsOmitted:       omitted,
	}
	data, err := json.Marshal(&counts)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// understandMinimalResult is the last ladder rung: tier, counts, the symbol's
// name/kind/line and at most one clipped warning. It carries no file path and
// no free-form text beyond two clipped strings, so it fits any budget the
// resolver allows (mcpmeta.MinBudget) — the guarantee that lets the ladder
// skip the mid-document cut path.
type understandMinimalResult struct {
	Compact               bool     `json:"compact,omitempty"`
	ProductionCallerCount int      `json:"production_caller_count,omitempty"`
	Tier                  string   `json:"tier"`
	CalleesCount          int      `json:"callees_count"`
	CallersCount          int      `json:"callers_count"`
	Name                  string   `json:"name"`
	Kind                  string   `json:"kind"`
	StartLine             uint32   `json:"start_line"`
	Warnings              []string `json:"warnings,omitempty"`
	WarningsOmitted       int      `json:"warnings_omitted,omitempty"`
}

const (
	// countsMaxWarnings caps the warnings kept by the counts rung.
	countsMaxWarnings = 3
	// countsWarningRunes clips each counts-rung warning that has no short form.
	countsWarningRunes = 120
	// These limits include JSON escaping and the surrounding quotes.
	minimalWarningBytes = 100
	minimalNameBytes    = 64
)

// formatUnderstandMinimal is the last ladder rung: tier and counts plus a
// clipped name and first warning.
func formatUnderstandMinimal(result *compound.UnderstandResult, warnings []string, compact bool) string {
	if understandFormatCount != nil {
		atomic.AddInt64(understandFormatCount, 1)
	}
	kept, omitted := capWarnings(warnings, 1)
	for i := range kept {
		kept[i] = clipJSONString(kept[i], minimalWarningBytes)
	}
	mini := understandMinimalResult{
		Compact:               compact,
		ProductionCallerCount: result.ProductionCallerCount,
		Tier:                  result.Tier,
		CalleesCount:          result.CalleesCount,
		CallersCount:          result.CallersCount,
		Name:                  clipJSONString(result.Symbol.Name, minimalNameBytes),
		Kind:                  result.Symbol.Kind,
		StartLine:             result.Symbol.StartLine,
		Warnings:              kept,
		WarningsOmitted:       omitted,
	}
	data, err := json.Marshal(&mini)
	if err != nil {
		return fmt.Sprintf(`{"error":"marshal: %s"}`, err.Error())
	}
	return string(data)
}

// shortWarmNote is the one-line form of callgraph.WarmNote for the condensed
// rungs: the state and the action (retry, or nothing to retry) in under 80
// bytes. Clipping the long note would cut its "retry" tail — the part the
// agent acts on — so the short form is written out, keyed on the same state.
func shortWarmNote(s callgraph.WarmState) string {
	switch s {
	case callgraph.WarmPending:
		return "type-aware tier is warming; retry for the enhanced tier"
	case callgraph.WarmFailed:
		return "type-aware tier unavailable; the tree-sitter tier is final"
	default:
		return ""
	}
}

// shortenWarnings returns the warnings for the condensed rungs: the warm-up
// note (warmNote, appended by the handler) replaced by its short form and
// every other warning clipped to countsWarningRunes. The warm-up note leads
// because it is the one the agent can act on.
func shortenWarnings(warnings []string, warmNote string, warm callgraph.WarmState) []string {
	out := make([]string, 0, len(warnings))
	var warmShort string
	for _, w := range warnings {
		if warmNote != "" && w == warmNote {
			warmShort = shortWarmNote(warm)
			continue
		}
		out = append(out, clipRunes(w, countsWarningRunes))
	}
	if warmShort != "" {
		out = append([]string{warmShort}, out...)
	}
	return out
}

// capWarnings keeps the first n warnings and reports how many were dropped.
func capWarnings(warnings []string, n int) (kept []string, omitted int) {
	if len(warnings) <= n {
		return append([]string(nil), warnings...), 0
	}
	return append([]string(nil), warnings[:n]...), len(warnings) - n
}

// clipJSONString bounds the encoded length, including escapes such as
// \u003c. Only the minimal rung needs this extra work.
func clipJSONString(s string, limit int) string {
	for n := limit; n > 0; n /= 2 {
		candidate := clipRunes(s, n)
		encoded, err := json.Marshal(candidate)
		if err == nil && len(encoded) <= limit {
			return candidate
		}
	}
	return ""
}

// clipRunes shortens s to at most n runes, ending in an ellipsis when cut,
// and never splits a multi-byte rune.
func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n-1]) + "…"
}
