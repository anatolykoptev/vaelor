package review

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// DeltaInput configures a delta review.
type DeltaInput struct {
	Root            string // repo root (absolute path)
	Base            string // base ref (default "HEAD~1")
	Head            string // head ref (default "HEAD"; PR reviews pass "FETCH_HEAD")
	Depth           int    // impact traversal depth (default 2)
	Language        string // optional language filter
	IncludeSnippets bool   // include source code snippets around changed symbols
	OxCodes         *oxcodes.Client

	// AnalysisRoot, when non-empty, is the tree-walking root used by the
	// call-graph / impact / snippet stages. When empty, it defaults to Root.
	// Set this to a worktree checked out at Head so impacted symbols reflect
	// head's tree while the base..head DIFF still resolves git refs against
	// Root (the diff operates on refs, not files). Mirrors review_pr's
	// CreatePRWorktree flow.
	AnalysisRoot string

	// TempAnalysisRoot marks AnalysisRoot as a per-call worktree that is removed
	// when the handler returns. The warm graph is never kept for it, so a
	// warming note would promise a retry that cannot reach this tree.
	TempAnalysisRoot bool

	// PathRewrite, when non-nil, is applied to gitdir paths extracted from
	// worktree .git pointer files. Use this when git commands run inside a
	// container where filesystem paths differ from host paths embedded in
	// .git files (e.g. PATH_MAPPINGS=/home/user:/host remaps /home/user→/host).
	PathRewrite func(string) string

	// BuildCallGraph is an optional seam for the repo call-graph builder.
	// nil uses callgraph.BuildFromRepo. Tool handlers inject their own seam so
	// tests can drive the real handler without a cold go/types load.
	BuildCallGraph func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error)
}

// DeltaResult is the output of a delta review.
type DeltaResult struct {
	ChangedFiles    []FileDiff       `json:"changed_files"`
	ChangedSymbols  []ChangedSymbol  `json:"changed_symbols"`
	ImpactedSymbols []ImpactedSymbol `json:"impacted_symbols"`
	UntestedSymbols []string         `json:"untested_symbols,omitempty"`
	Snippets        []Snippet        `json:"snippets,omitempty"`
	Risk            RiskGuidance     `json:"risk"`
	Tier            string           `json:"tier"`
	Warnings        []string         `json:"warnings,omitempty"`
}

// ImpactedSymbol is a downstream symbol affected by a change.
type ImpactedSymbol struct {
	Name       string  `json:"name"`
	File       string  `json:"file"`
	Distance   int     `json:"distance"`
	Confidence float64 `json:"confidence"`
	ChangedBy  string  `json:"changed_by"`
}

const defaultDeltaDepth = 2

// DeltaReview runs the full delta review pipeline.
func DeltaReview(ctx context.Context, input DeltaInput) (*DeltaResult, error) {
	if input.Base == "" {
		input.Base = "HEAD~1"
	}
	if input.Depth <= 0 {
		input.Depth = defaultDeltaDepth
	}

	// The base..head DIFF resolves git refs against Root. The tree-walking
	// stages (call graph, impact, snippets) parse the working tree on disk,
	// so they run against analysisRoot — which callers may set to a worktree
	// checked out at Head (#583). When empty, analysisRoot defaults to Root
	// (the pre-#583 fast path, unchanged).
	analysisRoot := input.AnalysisRoot
	if analysisRoot == "" {
		analysisRoot = input.Root
	}

	// Step 1: Git diff — always against Root (refs, not files).
	diffs, err := ChangedFilesRewrite(ctx, input.Root, input.PathRewrite, input.Base, input.Head)
	if err != nil {
		return nil, fmt.Errorf("changed files: %w", err)
	}
	if len(diffs) == 0 {
		return &DeltaResult{Risk: RiskGuidance{RiskLevel: "low"}}, nil
	}

	// Step 2: Build call graph for the analysis tree (Head's tree when a
	// worktree was supplied, else the live checkout).
	buildFromRepo := input.BuildCallGraph
	if buildFromRepo == nil {
		buildFromRepo = callgraph.BuildFromRepo
	}
	cg, err := buildFromRepo(ctx, callgraph.TraceRepoInput{
		Root:     analysisRoot,
		Language: input.Language,
	})
	if err != nil {
		return nil, fmt.Errorf("build call graph: %w", err)
	}

	// Step 3: Intersect diffs with symbols. Symbols carry absolute File paths
	// rooted at analysisRoot, so relPath must strip analysisRoot (not Root) to
	// match the diff's repo-relative paths.
	changed := ChangedSymbols(cg.Symbols, diffs, analysisRoot)

	// Step 4: Impact analysis per changed symbol.
	impactResults := make(map[string]*impact.Result)
	var allImpacted []ImpactedSymbol
	for _, cs := range changed {
		ir := impact.Analyze(ctx, cg, cs.Symbol.Name, impact.Options{
			MaxDepth: input.Depth,
			OxCodes:  input.OxCodes,
			Root:     analysisRoot,
			Language: input.Language,
		})
		if ir.Found {
			impactResults[cs.Symbol.Name] = ir
			for _, a := range ir.DirectCallers {
				allImpacted = append(allImpacted, ImpactedSymbol{
					Name: a.Name, File: a.File, Distance: a.Distance,
					Confidence: a.Confidence, ChangedBy: cs.Symbol.Name,
				})
			}
			for _, a := range ir.TransitiveCallers {
				allImpacted = append(allImpacted, ImpactedSymbol{
					Name: a.Name, File: a.File, Distance: a.Distance,
					Confidence: a.Confidence, ChangedBy: cs.Symbol.Name,
				})
			}
		}
	}

	// Step 5: Deduplicate impacted symbols.
	allImpacted = dedup(allImpacted)

	// Step 6: TESTED_BY detection — find changed symbols lacking tests.
	// First pass: naming convention (TestXxx → Xxx).
	testedSet := buildTestedSet(cg.Symbols)
	// Second pass: ox-codes scoped search — find test files that reference
	// changed symbols inside function bodies (catches table-driven tests, etc.).
	if input.OxCodes != nil {
		enrichTestedSetViaOxCodes(ctx, input.OxCodes, analysisRoot, changed, testedSet)
	}
	untestedSymbols := computeUntestedSymbols(changed, testedSet)

	// Step 7: Source snippets (optional). Symbols' File paths are rooted at
	// analysisRoot, so snippets must read from there too.
	var snippets []Snippet
	if input.IncludeSnippets && len(changed) > 0 {
		snippets = ExtractSnippets(changed, analysisRoot)
	}

	// Step 8: Risk guidance.
	risk := GenerateRiskGuidance(RiskInput{
		ChangedSymbols:  changed,
		ImpactResults:   impactResults,
		UntestedSymbols: untestedSymbols,
	})

	var warnings []string
	if input.TempAnalysisRoot && cg.Warm != callgraph.WarmNone {
		warnings = []string{"type-aware enrichment is unavailable for this head's temporary worktree (the warm graph is not kept for it), so the type-aware tier is not available for this call"}
	} else if note := callgraph.WarmNote(cg.Warm, cg.WarmCause); note != "" {
		warnings = []string{note}
	}

	return &DeltaResult{
		ChangedFiles:    diffs,
		ChangedSymbols:  changed,
		ImpactedSymbols: allImpacted,
		UntestedSymbols: untestedSymbols,
		Snippets:        snippets,
		Risk:            risk,
		Tier:            cg.Tier,
		Warnings:        warnings,
	}, nil
}

// computeUntestedSymbols returns the names of changed PRODUCTION symbols that
// have no detected test. Symbols defined in test files are excluded: a test
// function or a test-only helper is not "untested production code", and
// flagging it as such is noise that erodes trust in the review output.
func computeUntestedSymbols(changed []ChangedSymbol, testedSet map[string]bool) []string {
	var out []string
	for _, cs := range changed {
		if langutil.IsTestFile(cs.Symbol.File) {
			continue
		}
		if !testedSet[cs.Symbol.Name] {
			out = append(out, cs.Symbol.Name)
		}
	}
	return out
}

// lowerFirstRune returns s with its first rune lower-cased. Used to match a
// Go test name (which capitalizes the target's first letter regardless of the
// target's own export status) back to an unexported target symbol.
func lowerFirstRune(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToLower(r[0])
	return string(r)
}

// buildTestedSet returns names of symbols that have at least one test.
func buildTestedSet(symbols []*parser.Symbol) map[string]bool {
	tested := make(map[string]bool)
	for _, s := range symbols {
		name := s.Name
		switch s.Language {
		case "go":
			// Only *_test.go symbols are test markers. A production symbol that
			// merely starts with "Test"/"Example" (e.g. an ExampleConfig type)
			// must not mark another symbol as tested.
			if !langutil.IsTestFile(s.File) {
				break
			}
			for _, prefix := range []string{"Test_", "Test", "Benchmark", "Fuzz", "Example"} {
				if strings.HasPrefix(name, prefix) {
					rest := strings.TrimPrefix(name, prefix)
					if parts := strings.SplitN(rest, "_", 2); len(parts) > 0 && parts[0] != "" {
						base := parts[0]
						tested[base] = true
						// Go capitalizes the first letter of the target in the test
						// name even when the target is unexported (TestResolveFoo
						// covers resolveFoo), so record the lower-first variant too.
						// Accepted trade-off: a package with BOTH an exported Foo and
						// an unexported foo would mark both tested from one test —
						// a rare naming smell, and far less common than the
						// case-mismatch false-positive this fixes.
						tested[lowerFirstRune(base)] = true
					}
				}
			}
		case "python":
			if strings.HasPrefix(name, "test_") {
				tested[strings.TrimPrefix(name, "test_")] = true
			} else if strings.HasPrefix(name, "Test") {
				tested[strings.TrimPrefix(name, "Test")] = true
			}
		case "kotlin":
			// Kotlin JUnit 4/5: a function is a test only when annotated with @Test.
			// Name-prefix conventions (e.g. "testFoo") are a Go/Python idiom, not Kotlin.
			for _, attr := range s.Attributes {
				if attr == "@Test" || attr == "Test" {
					tested[name] = true
					break
				}
			}
		case "swift":
			// XCTest: func testFoo() — name prefix "test" (no annotation required).
			// Note: this marks the test function name itself in the tested set.
			// A future wave can map testFoo → Foo SUT name via stem-stripping.
			if strings.HasPrefix(name, "test") {
				tested[name] = true
			}
		case "svelte", "astro", "typescript", "javascript":
			// File-based: Button.test.ts or Modal.spec.svelte → mark stem "Button"/"Modal".
			if stem, ok := langutil.TestStem(s.File); ok {
				tested[stem] = true
			}
		case "html":
			// no-op — markup files have no test convention.
		}
	}
	return tested
}

// enrichTestedSetViaOxCodes uses ox-codes scoped search to find test functions
// that reference changed symbols inside their bodies.
func enrichTestedSetViaOxCodes(ctx context.Context, oc *oxcodes.Client, root string, changed []ChangedSymbol, testedSet map[string]bool) {
	for _, cs := range changed {
		if testedSet[cs.Symbol.Name] {
			continue
		}
		resp, err := oc.SearchScoped(ctx, oxcodes.ScopedSearchInput{
			Root:       root,
			Pattern:    cs.Symbol.Name,
			Scope:      "function_bodies",
			Language:   cs.Symbol.Language,
			MaxResults: 5,
		})
		if err != nil || resp == nil {
			continue
		}
		for _, m := range resp.Matches {
			if langutil.IsTestFile(m.File) {
				testedSet[cs.Symbol.Name] = true
				break
			}
		}
	}
}

func dedup(items []ImpactedSymbol) []ImpactedSymbol {
	seen := make(map[string]bool)
	var out []ImpactedSymbol
	for _, item := range items {
		key := item.Name + ":" + item.File
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, item)
	}
	return out
}
