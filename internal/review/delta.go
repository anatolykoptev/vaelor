package review

import (
	"context"
	"fmt"
	"slices"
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
	// Executions are keyed by the exact repository-relative head path.
	Executions      map[string][]TestExecution
	ExecutionGaps   map[string][]ExecutionGap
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
	ExecutionMatches []ExecutionMatch `json:"-"`
	ChangedFiles     []FileDiff       `json:"changed_files"`
	ChangedSymbols   []ChangedSymbol  `json:"changed_symbols"`
	ImpactedSymbols  []ImpactedSymbol `json:"impacted_symbols"`
	UntestedSymbols  []string         `json:"untested_symbols,omitempty"`
	Snippets         []Snippet        `json:"snippets,omitempty"`
	Risk             RiskGuidance     `json:"risk"`
	Tier             string           `json:"tier"`
	Warnings         []string         `json:"warnings,omitempty"`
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

// withDefaults fills unset options and pins both refs to object IDs.
func (input DeltaInput) withDefaults(ctx context.Context) (DeltaInput, error) {
	if input.Base == "" {
		input.Base = "HEAD~1"
	}
	if input.Head == "" {
		input.Head = "HEAD"
	}
	if input.Depth <= 0 {
		input.Depth = defaultDeltaDepth
	}
	for _, ref := range []*string{&input.Base, &input.Head} {
		sha, err := resolveRevision(ctx, input, *ref)
		if err != nil {
			return input, err
		}
		*ref = sha
	}
	if input.AnalysisRoot == "" {
		input.AnalysisRoot = input.Root
	}
	return input, nil
}

// graphWarnings adds the call graph's degradation note, if any, to warnings.
func graphWarnings(warnings []string, cg *callgraph.CallGraph, tempRoot bool) []string {
	if tempRoot && cg.Warm != callgraph.WarmNone {
		return append(warnings, "type-aware enrichment is unavailable for this head's temporary worktree (the warm graph is not kept for it), so the type-aware tier is not available for this call")
	}
	if note := callgraph.WarmNote(cg.Warm, cg.WarmCause); note != "" {
		return append(warnings, note)
	}
	return warnings
}

// DeltaReview runs the full delta review pipeline.
func DeltaReview(ctx context.Context, input DeltaInput) (*DeltaResult, error) {
	input, err := input.withDefaults(ctx)
	if err != nil {
		return nil, err
	}

	// The base..head comparison resolves git objects against Root. The
	// tree-walking stages (call graph, impact, snippets) parse the working tree
	// on disk, so they run against analysisRoot — which callers may set to a
	// worktree checked out at Head (#583). When empty, it defaults to Root.
	analysisRoot := input.AnalysisRoot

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

	// Step 3: Compare the declarations of the changed files at both revisions.
	// The call graph only knows one tree, so it cannot tell added from modified
	// and never sees what was removed.
	changed, warnings, err := compareRevisions(ctx, input, analysisRoot, diffs)
	if err != nil {
		return nil, fmt.Errorf("compare revisions: %w", err)
	}

	// Steps 4-5: Impact analysis per changed symbol, deduplicated.
	impactResults, allImpacted := changedImpact(ctx, cg, input, analysisRoot, changed)

	// Step 6: TESTED_BY detection — find changed symbols lacking tests.
	// First pass: naming convention (TestXxx → Xxx).
	testedSet := buildTestedSet(cg.Symbols)
	// Second pass: ox-codes scoped search — find test files that reference
	// changed symbols inside function bodies (catches table-driven tests, etc.).
	if input.OxCodes != nil {
		enrichTestedSetViaOxCodes(ctx, input.OxCodes, analysisRoot, changed, testedSet)
	}
	untestedSymbols, matches := computeUntestedSymbols(changed, testedSet, input.Executions)

	// Step 7: Source snippets (optional). Symbols' File paths are rooted at
	// analysisRoot, so snippets must read from there too.
	var snippets []Snippet
	if input.IncludeSnippets && len(changed) > 0 {
		snippets = ExtractSnippets(changed, analysisRoot)
	}

	// Step 8: Risk guidance.
	risk := GenerateRiskGuidance(RiskInput{
		ExecutionGaps:   matchedGaps(matches, input.ExecutionGaps),
		ChangedSymbols:  changed,
		ImpactResults:   impactResults,
		UntestedSymbols: untestedSymbols,
	})

	return &DeltaResult{
		ChangedFiles:     diffs,
		ExecutionMatches: matches,
		ChangedSymbols:   changed,
		ImpactedSymbols:  allImpacted,
		UntestedSymbols:  untestedSymbols,
		Snippets:         snippets,
		Risk:             risk,
		Tier:             cg.Tier,
		Warnings:         graphWarnings(warnings, cg, input.TempAnalysisRoot),
	}, nil
}

// changedImpact runs impact analysis for every changed declaration still present
// at head. Each one is matched to its own graph node, so same-named methods of
// other receivers do not lend it their callers. Removed declarations have no
// node: a lookup by name could only hit an unrelated symbol.
func changedImpact(ctx context.Context, cg *callgraph.CallGraph, input DeltaInput, analysisRoot string, changed []ChangedSymbol) (map[string]*impact.Result, []ImpactedSymbol) {
	byFile := make(map[string][]*parser.Symbol)
	for _, s := range cg.Symbols {
		rel := relPath(s.File, analysisRoot)
		byFile[rel] = append(byFile[rel], s)
	}
	results := make(map[string]*impact.Result)
	var impacted []ImpactedSymbol
	for _, cs := range changed {
		if cs.ChangeType == ChangeRemoved {
			continue
		}
		target := graphDeclaration(byFile[cs.FileDiff.Path], cs.Symbol)
		if target == nil {
			continue
		}
		// The review uses graph edges only. Skip text searches for each
		// declaration here. Test evidence is collected separately below.
		ir := impact.Analyze(ctx, cg, cs.Symbol.Name, impact.Options{
			MaxDepth: input.Depth,
			Target:   target,
		})
		results[cs.FileDiff.Path+":"+cs.Symbol.Receiver+"."+cs.Symbol.Name] = ir
		for _, a := range append(slices.Clone(ir.DirectCallers), ir.TransitiveCallers...) {
			impacted = append(impacted, ImpactedSymbol{
				Name: a.Name, File: a.File, Distance: a.Distance,
				Confidence: a.Confidence, ChangedBy: cs.Symbol.Name,
			})
		}
	}
	return results, dedup(impacted)
}

// Go selects test files by suffix. A test_ prefix or a tests directory
// does not exclude a declaration from the regular build.
func isReviewTestFile(file string) bool {
	if strings.HasSuffix(file, ".go") {
		return strings.HasSuffix(file, "_test.go")
	}
	return langutil.IsTestFile(file)
}

// computeUntestedSymbols returns the names of changed PRODUCTION symbols that
// have no detected test. Symbols defined in test files are excluded: a test
// function or a test-only helper is not "untested production code", and
// flagging it as such is noise that erodes trust in the review output. Removed
// symbols need no test.
func computeUntestedSymbols(changed []ChangedSymbol, testedSet map[string]bool, runs map[string][]TestExecution) ([]string, []ExecutionMatch) {
	var matches []ExecutionMatch
	var out []string
	for _, cs := range changed {
		if cs.ChangeType == ChangeRemoved || isReviewTestFile(cs.Symbol.File) {
			continue
		}
		// Evidence belongs to this declaration only. Never mutate the shared
		// name-based set, since receivers and packages can share a name.
		found := testedSet[cs.Symbol.Name]
		for _, m := range matchExecutions(cs, runs[cs.FileDiff.Path], found) {
			matches = append(matches, m)
			found = found || m.Applied
		}
		if !found {
			out = append(out, cs.Symbol.Name)
		}
	}
	return out, matches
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
			if !isReviewTestFile(s.File) {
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
		if cs.ChangeType == ChangeRemoved || testedSet[cs.Symbol.Name] {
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
			if isReviewTestFile(m.File) {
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
