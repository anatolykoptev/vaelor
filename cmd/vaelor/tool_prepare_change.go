package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/compare"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/deadcode"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/anatolykoptev/vaelor/internal/workspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// PrepareChangeInput is the input schema for the prepare_change tool.
type PrepareChangeInput struct {
	Repo     string `json:"repo" jsonschema:"Repository: GitHub slug (owner/repo), full GitHub URL, or absolute local host path"`
	Symbol   string `json:"symbol" jsonschema:"Function or method name to assess change risk for, optionally Receiver.Method"`
	Focus    string `json:"focus,omitempty" jsonschema:"File or subdirectory to disambiguate the target. Callers outside it stay visible"`
	Language string `json:"language,omitempty" jsonschema:"Limit to files of this language (e.g. go, python)"`
	Depth    int    `json:"depth,omitempty" jsonschema:"Max impact traversal depth (default 5, max 10)"`

	TestCoverage []compound.TestCoverage `json:"test_coverage,omitempty" jsonschema:"Optional Go coverage profiles or Python function traces, one per test run. Ranks the tests seen executing the target first and marks those that never reach it"`
}

// prepareChangeBuildFromRepo is the production seam for callgraph.BuildFromRepo;
// handler-level tests can override it to avoid heavy parsing.
var prepareChangeBuildFromRepo = callgraph.BuildFromRepo

// couplingMinCoChanges is the minimum number of shared git commits required
// to consider two files "coupled" — matches compare.defaultMinCoChanges so
// the signal is comparable across tools.
const couplingMinCoChanges = 3

const prepareCallSearchTimeout = 8 * time.Second

func registerPrepareChange(server *mcp.Server, cfg Config, deps analyze.Deps, sem *SemanticDeps) {
	outputDir := cfg.OutputDir
	if ingest.LiveWorktree() {
		// read_output is unavailable there, so a spill would only leave private
		// results on disk.
		outputDir = ""
	}
	addTool(server, &mcp.Tool{
		Name: "prepare_change",
		Description: "Pre-change risk assessment for a function or method. Aggregates: impact_analysis (blast radius, affected callers) + dead_code (is it even used?). " +
			"Returns risk level, affected packages, and dead code status. " +
			"Use before refactoring to understand what might break. " +
			"For Go and Python targets, test_selection lists the tests to run, direct or indirect. " +
			"Lists the candidates when several declarations match: narrow with focus or Receiver.Method. " +
			"Suggests similar symbols when the target is not found.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input PrepareChangeInput) (*mcp.CallToolResult, error) {
		return handlePrepareChangeWithOutput(ctx, input, deps, sem, outputDir)
	})
}

// handlePrepareChange is handlePrepareChangeWithOutput without a spill directory.
func handlePrepareChange(ctx context.Context, input PrepareChangeInput, deps analyze.Deps, sem *SemanticDeps) (*mcp.CallToolResult, error) {
	return handlePrepareChangeWithOutput(ctx, input, deps, sem, "")
}

func handlePrepareChangeWithOutput(ctx context.Context, input PrepareChangeInput, deps analyze.Deps, sem *SemanticDeps, outputDir string) (*mcp.CallToolResult, error) {
	if input.Repo == "" {
		return errResult("repo is required"), nil
	}
	if input.Symbol == "" {
		return errResult("symbol is required"), nil
	}

	depth := impactDepth(input.Depth)

	root, cleanup, err := resolveRoot(ctx, input.Repo, "", deps)
	if err != nil {
		return errResult(fmt.Sprintf("resolve repo: %s", err)), nil
	}
	defer cleanup()

	// Focus selects the target below. Passing it to the build would drop every
	// caller outside it and report a live symbol as unaffected.
	cg, err := prepareChangeBuildFromRepo(ctx, callgraph.TraceRepoInput{
		Root:     root,
		Language: input.Language,
	})
	if err != nil {
		return errResult(fmt.Sprintf("build call graph: %s", err)), nil
	}

	all := compound.FindSymbol(cg.Symbols, input.Symbol)
	matches := focusTargets(all, root, input.Focus, deps.PathMappings)
	if len(matches) > 1 {
		declareJSONDocument(ctx)
		return ambiguousResult(input.Symbol, matches, deps.PathMappings, 0), nil
	}
	if len(all) > 0 && len(matches) == 0 {
		return errResult(lookupHint(UnderstandInput{Symbol: input.Symbol}, all, nil, root, deps.PathMappings)), nil
	}

	opts := compound.PrepareChangeOpts{
		MaxDepth: depth,
		Repo:     input.Repo,
		Root:     root,
		OxCodes:  deps.OxCodes,
		Language: input.Language,

		TestCoverage: input.TestCoverage,
	}
	if deps.Graph != nil {
		opts.Graph = deps.Graph
	}
	// No match leaves Target nil: the name may still be a file in the USES index.
	if len(matches) == 1 {
		opts.Target = matches[0]
	}
	result := compound.PrepareChange(ctx, cg, input.Symbol, opts)

	// Surface the warm-state note (issue #746): pending → "retry will
	// return the enhanced tier", failed → "retry cannot help". WarmNote
	// returns "" when no warm state applies.
	if n := callgraph.WarmNote(cg.Warm, cg.WarmCause); n != "" {
		result.Warnings = append(result.Warnings, n)
	}

	if !result.Found {
		msg := fmt.Sprintf("symbol %q not found in repository", input.Symbol)
		if suggestions := semanticSuggest(ctx, sem, root, input.Symbol, input.Language); suggestions != "" {
			return textResult(formatToolErrorWithSuggestions("prepare_change", msg, suggestions)), nil
		}
		return errResult(msg), nil
	}

	response := prepareChangeResponse{
		PrepareChangeResult: *result,
		RelatedFiles:        coupledFilesFor(ctx, root, result.Symbol.File),
		CallSiteCount:       countStructuralCalls(ctx, deps.OxCodes, root, result.Symbol),
	}
	// The body is one JSON document: provenance and condensation notes travel in
	// _meta, and renderLadderJSON keeps it within the wrapper's budget.
	declareJSONDocument(ctx)
	body, meta := renderLadderJSON(prepareChangeLadder(&response, root, deps.PathMappings),
		"prepare_change", outputDir, mcpmeta.DefaultBudget, true)
	res := textResult(body)
	res.Meta = meta
	return res, nil
}

// coupledFilesFor lists the files that frequently change in the same commits as
// targetFile, in the order compare.CollectCoupling ranks them.
func coupledFilesFor(ctx context.Context, root, targetFile string) []string {
	if rel, err := filepath.Rel(root, targetFile); err == nil {
		targetFile = rel
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	var related []string
	seen := make(map[string]bool)
	for _, p := range compare.CollectCoupling(ctx, root, couplingMinCoChanges) {
		var other string
		switch targetFile {
		case p.FileA:
			other = p.FileB
		case p.FileB:
			other = p.FileA
		}
		if other == "" || seen[other] {
			continue
		}
		seen[other] = true
		related = append(related, other)
	}
	return related
}

// countStructuralCalls counts call sites of sym via ox-codes structural search,
// which matches the AST rather than text. It returns 0 when the client is not
// configured, the language is unknown or the search fails.
func countStructuralCalls(ctx context.Context, client *oxcodes.Client, root string, sym compound.SymbolInfo) int {
	if client == nil || sym.Name == "" {
		return 0
	}
	lang := detectLangFromFile(sym.File)
	if lang == "" {
		return 0
	}
	// Method: $RECV.Name($$$) matches any receiver; Function: Name($$$).
	// ox-codes v0.2.2 fixes Go method call parsing.
	pattern := sym.Name + "($$$)"
	if sym.Kind == "method" {
		pattern = "$RECV." + pattern
	}
	ctx, cancel := context.WithTimeout(ctx, prepareCallSearchTimeout)
	defer cancel()
	resp, err := client.SearchStructural(ctx, oxcodes.StructuralSearchInput{
		Root:        root,
		Pattern:     pattern,
		Language:    lang,
		MaxResults:  200,
		ExcludeGlob: "vendor/**,*_test.*",
	})
	if err != nil || resp == nil {
		return 0
	}
	return resp.TotalMatches
}

// focusTargets keeps the symbols in the file or directory focus names: a
// repo-relative path, or an absolute one inside the checkout. Only whole path
// components below root count, so "core" matches neither core_old/ nor a parent
// of the checkout. A relative focus that names nothing in the checkout may still
// be the tail of a nested file path, such as a bare file name.
func focusTargets(symbols []*parser.Symbol, root, focus string, mappings []analyze.PathMapping) []*parser.Symbol {
	if focus == "" {
		return symbols
	}
	want := compactPath(root, filepath.Clean(focus), nil)
	if filepath.IsAbs(want) {
		want = compactPath(root, workspace.RewritePath(want, mappings), nil)
	}
	if want == "." {
		return symbols
	}
	if !filepath.IsLocal(want) {
		return nil
	}
	var inside, nested []*parser.Symbol
	for _, sym := range symbols {
		rel := compactPath(root, sym.File, nil)
		switch {
		case rel == want || strings.HasPrefix(rel, want+"/"):
			inside = append(inside, sym)
		case strings.HasSuffix(rel, "/"+want):
			nested = append(nested, sym)
		}
	}
	if len(inside) > 0 || filepath.IsAbs(focus) {
		return inside
	}
	if _, err := os.Stat(filepath.Join(root, want)); err == nil {
		return nil
	}
	return nested
}

// prepareChangeResponse wraps PrepareChangeResult with additional git coupling data.
type prepareChangeResponse struct {
	compound.PrepareChangeResult
	RelatedFiles  []string `json:"related_files,omitempty"`
	CallSiteCount int      `json:"call_site_count,omitempty"` // structural call sites via ox-codes

	// Totals and Omitted appear only in condensed responses. Totals holds the
	// full size of each field the document may shorten; Omitted holds how much
	// was left out, keyed the same way.
	Totals  map[string]int `json:"totals,omitempty"`
	Omitted map[string]int `json:"omitted,omitempty"`
}

const (
	// prepareChangeWideList and prepareChangeNarrowList cap every list in the
	// two preview rungs.
	prepareChangeWideList   = 20
	prepareChangeNarrowList = 5

	// Encoded-byte limits for free text in the capped rungs. They keep the
	// counts rung well under mcpmeta.DefaultBudget.
	prepareChangeMaxWarnings    = 5
	prepareChangeWarningBytes   = 400
	prepareChangeNameBytes      = 256
	prepareChangePathBytes      = 512
	prepareChangeSignatureBytes = 1024

	// prepareChangeAllTests keeps every selected test (the selection is already
	// bounded); prepareChangeFewTests is the last rung that still names any.
	prepareChangeAllTests = -1
	prepareChangeFewTests = 3
)

// prepareChangeLadder shortens a prepare_change response that exceeds the
// budget. Every rung keeps the field names of the full document, the target,
// the verdict, the warnings and the impact totals. The repository-wide dead
// list goes first because it says nothing about the target. The selected tests
// go last because they are what the caller runs next.
func prepareChangeLadder(r *prepareChangeResponse, root string, mappings []analyze.PathMapping) mcpmeta.Ladder {
	condensed := func(limit, tests int) func() string {
		return func() string {
			out := condensePrepareChange(r, root, mappings, limit)
			out.condenseTests(tests, limit >= 0)
			return marshalCompact(out)
		}
	}
	ladder := mcpmeta.Ladder{
		{Name: rungFull, Render: func() string { return marshalCompact(r) }},
		{Name: "target-only", Render: condensed(-1, prepareChangeAllTests)},
		{Name: "preview", Render: condensed(prepareChangeWideList, prepareChangeAllTests)},
		{Name: "short-preview", Render: condensed(prepareChangeNarrowList, prepareChangeAllTests)},
	}
	if r.TestSelection != nil {
		ladder = append(ladder,
			mcpmeta.Rung{Name: "tests", Render: condensed(0, prepareChangeAllTests)},
			mcpmeta.Rung{Name: "few-tests", Render: condensed(0, prepareChangeFewTests)})
	}
	return append(ladder, mcpmeta.Rung{Name: rungCounts, Render: condensed(0, 0)})
}

// condenseTests keeps the first limit selected tests (all when limit < 0) and at
// most prepareChangeFewTests evidence issues, and clips their text on request.
// The selection's own counts always survive.
func (r *prepareChangeResponse) condenseTests(limit int, clip bool) {
	if r.TestSelection == nil {
		return
	}
	sel := *r.TestSelection
	tests, issues := len(sel.Tests)+sel.OmittedTests, len(sel.EvidenceIssues)+sel.OmittedEvidenceIssues
	keptTests, keptIssues := len(sel.Tests), min(len(sel.EvidenceIssues), prepareChangeFewTests)
	if limit >= 0 {
		keptTests, keptIssues = min(keptTests, limit), min(keptIssues, limit)
	}
	sel.Tests = append([]compound.SelectedTest{}, sel.Tests[:keptTests]...)
	sel.EvidenceIssues = slices.Clone(sel.EvidenceIssues[:keptIssues])
	sel.OmittedTests, sel.OmittedEvidenceIssues = tests-keptTests, issues-keptIssues
	r.noteOmitted("tests", tests, keptTests)
	r.noteOmitted("evidence_issues", issues, keptIssues)
	if clip {
		for i := range sel.Tests {
			sel.Tests[i].Test = clipJSONString(sel.Tests[i].Test, prepareChangeNameBytes)
			sel.Tests[i].File = clipJSONString(sel.Tests[i].File, prepareChangePathBytes)
		}
		for i := range sel.EvidenceIssues {
			sel.EvidenceIssues[i].Test = clipJSONString(sel.EvidenceIssues[i].Test, prepareChangeNameBytes)
			sel.EvidenceIssues[i].File = clipJSONString(sel.EvidenceIssues[i].File, prepareChangeNameBytes)
		}
	}
	r.TestSelection = &sel
}

// condensePrepareChange returns a copy of r with repo-relative paths and only
// the target's own dead_symbols entry. A limit >= 0 also caps every other list
// at limit entries and clips long text. r itself is never modified.
func condensePrepareChange(r *prepareChangeResponse, root string, mappings []analyze.PathMapping, limit int) *prepareChangeResponse {
	out := *r
	out.Totals = map[string]int{}
	out.Omitted = map[string]int{}

	if r.DeadCode != nil {
		dead := *r.DeadCode
		dead.DeadSymbols = []deadcode.DeadSymbol{}
		for _, d := range r.DeadCode.DeadSymbols {
			if r.IsDead && d.Name == r.Symbol.Name && d.File == r.Symbol.File && d.StartLine == int(r.Symbol.StartLine) {
				d.File = compactPath(root, d.File, mappings)
				d.Package = compactPath(root, d.Package, mappings)
				if limit >= 0 {
					d.Name = clipJSONString(d.Name, prepareChangeNameBytes)
					d.File = clipJSONString(d.File, prepareChangePathBytes)
					d.Package = clipJSONString(d.Package, prepareChangePathBytes)
				}
				dead.DeadSymbols = append(dead.DeadSymbols, d)
				break
			}
		}
		out.DeadCode = &dead
		out.noteOmitted("dead_symbols", len(r.DeadCode.DeadSymbols), len(dead.DeadSymbols))
	}

	if r.Impact != nil {
		imp := *r.Impact
		callers := func(key string, all []impact.AffectedSymbol) []impact.AffectedSymbol {
			kept := slices.Clone(capList(&out, key, all, limit))
			for i := range kept {
				kept[i].File = compactPath(root, kept[i].File, mappings)
				kept[i].Package = compactPath(root, kept[i].Package, mappings)
			}
			return kept
		}
		imp.DirectCallers = callers("direct_callers", imp.DirectCallers)
		imp.TransitiveCallers = callers("transitive_callers", imp.TransitiveCallers)
		imp.AffectedPackages = slices.Clone(capList(&out, "affected_packages", imp.AffectedPackages, limit))
		for i, p := range imp.AffectedPackages {
			imp.AffectedPackages[i] = compactPath(root, p, mappings)
		}
		out.Impact = &imp
	}
	out.HighPRCallers = capList(&out, "high_pagerank_callers", r.HighPRCallers, limit)
	out.RelatedFiles = capList(&out, "related_files", r.RelatedFiles, limit)
	out.Symbol.File = compactPath(root, r.Symbol.File, mappings)

	if limit >= 0 {
		out.clipText()
	}
	return &out
}

// clipText bounds the free text that no list cap reaches.
func (r *prepareChangeResponse) clipText() {
	r.Symbol.Name = clipJSONString(r.Symbol.Name, prepareChangeNameBytes)
	r.Symbol.Receiver = clipJSONString(r.Symbol.Receiver, prepareChangeNameBytes)
	r.Symbol.File = clipJSONString(r.Symbol.File, prepareChangePathBytes)
	if sig := clipJSONString(r.Symbol.Signature, prepareChangeSignatureBytes); sig != r.Symbol.Signature {
		r.noteOmitted("signature_bytes", len(r.Symbol.Signature), len(strings.TrimSuffix(sig, "…")))
		r.Symbol.Signature = sig
	}
	if r.Impact != nil {
		r.Impact.Symbol = clipJSONString(r.Impact.Symbol, prepareChangeNameBytes)
	}
	total := len(r.Warnings)
	r.Warnings, _ = clipNotes(r.Warnings, prepareChangeMaxWarnings, prepareChangeWarningBytes)
	r.noteOmitted("warnings", total, len(r.Warnings))
}

// noteOmitted records the full size of a field and how much of it was left out.
func (r *prepareChangeResponse) noteOmitted(key string, total, kept int) {
	if total > 0 {
		r.Totals[key] = total
	}
	if total > kept {
		r.Omitted[key] = total - kept
	}
}

// capList keeps the first limit entries (all when limit < 0) and records the
// counts under key.
func capList[T any](r *prepareChangeResponse, key string, all []T, limit int) []T {
	kept := all
	if limit >= 0 && len(kept) > limit {
		kept = kept[:limit]
	}
	r.noteOmitted(key, len(all), len(kept))
	return kept
}

// detectLangFromFile maps a file extension to the ox-codes language identifier.
func detectLangFromFile(filePath string) string {
	switch strings.ToLower(filepath.Ext(filePath)) {
	case ".go":
		return "go"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx":
		return "javascript"
	case ".rs":
		return "rust"
	case ".py":
		return "python"
	default:
		return ""
	}
}
