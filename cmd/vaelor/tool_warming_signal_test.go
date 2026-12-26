package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/llm"
	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/investigate"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// warmingSignalPRRepo builds a local clone whose origin carries main plus a
// refs/pull/1/head ref, so handleReviewPR can exercise its real fetch +
// worktree path without network access. The returned checkout sits on main.
func warmingSignalPRRepo(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	remote := filepath.Join(base, "remote.git")
	work := filepath.Join(base, "work")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	run := func(dir string, args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %s", args, err, out)
		}
	}
	run(base, "init", "--bare", remote)
	run(work, "init", "-b", "main")
	run(work, "config", "user.email", "test@test.com")
	run(work, "config", "user.name", "test")
	writeFile(t, filepath.Join(work, "main.go"), "package main\n\nfunc main() {}\n")
	run(work, "add", ".")
	run(work, "commit", "-m", "initial")
	run(work, "remote", "add", "origin", remote)
	run(work, "push", "-u", "origin", "main")
	run(work, "checkout", "-b", "pr-feature")
	writeFile(t, filepath.Join(work, "pr_only.go"), "package main\n\nfunc PROnly() {}\n")
	run(work, "add", ".")
	run(work, "commit", "-m", "pr change")
	run(work, "push", "origin", "pr-feature:refs/pull/1/head")
	run(work, "checkout", "main")
	return work
}

// TestWarmingSignal_AllTools_SurfaceInOutput is the red-on-revert gate for the
// go/types warming note across every tool that reaches callgraph.BuildFromRepo.
// Each row drives the REAL handler (or handler sub-function for
// debug_investigate / dataflow) with a seam-injected CallGraph carrying
// Warming=true, then asserts the response carries the warming+retry note.
//
// Falsification: remove any single tool's surfacing → exactly that tool's
// subtest goes RED; the others stay GREEN. A row whose assertion still passes
// after its surfacing is removed is a non-test and must be rewritten.
func TestWarmingSignal_AllTools_SurfaceInOutput(t *testing.T) {
	const target = "Foo"

	// makeWarmingCG builds a minimal CallGraph with Warm=WarmPending and a
	// single target symbol so impact/understand/prepare_change can find it.
	makeWarmingCG := func(root string) *callgraph.CallGraph {
		return &callgraph.CallGraph{
			Symbols: []*parser.Symbol{
				{Name: target, Kind: parser.KindFunction, File: filepath.Join(root, "foo.go"), StartLine: 1},
			},
			Tier: "basic",
			Warm: callgraph.WarmPending,
		}
	}

	// makeWarmingTraceResult builds a minimal TraceResult with Warm=WarmPending
	// for call_trace's AGE seam.
	makeWarmingTraceResult := func() *callgraph.TraceResult {
		root := &parser.Symbol{Name: target, Kind: parser.KindFunction, File: "foo.go", StartLine: 1}
		return &callgraph.TraceResult{
			Root:       root,
			Tree:       []callgraph.CallChainNode{{Symbol: root}},
			TotalNodes: 1,
			MaxDepth:   0,
			Resolved:   1,
			Warm:       callgraph.WarmPending,
		}
	}

	cases := []struct {
		name         string
		tempWorktree bool
		run          func(t *testing.T) string
	}{
		{
			name: "understand",
			run: func(t *testing.T) string {
				orig := understandBuildFromRepo
				defer func() { understandBuildFromRepo = orig }()
				understandBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				deps := analyze.Deps{}
				res, err := handleUnderstand(context.Background(), UnderstandInput{Repo: root, Symbol: target}, deps, nil, nil, "")
				if err != nil {
					t.Fatalf("handleUnderstand: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "impact_analysis",
			run: func(t *testing.T) string {
				orig := impactBuildFromRepo
				defer func() { impactBuildFromRepo = orig }()
				impactBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				deps := analyze.Deps{LLM: llm.NoOp{}, LLMHasKey: false}
				res, err := handleImpact(context.Background(), ImpactInput{Repo: root, Symbol: target}, deps, nil, "")
				if err != nil {
					t.Fatalf("handleImpact: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "call_trace",
			run: func(t *testing.T) string {
				orig := callTraceTraceFromAGE
				defer func() { callTraceTraceFromAGE = orig }()
				callTraceTraceFromAGE = func(context.Context, *codegraph.Store, string, string, string, int) (*callgraph.TraceResult, error) {
					return makeWarmingTraceResult(), nil
				}
				root := t.TempDir()
				deps := analyze.Deps{LLM: llm.NoOp{}, LLMHasKey: false}
				store := &codegraph.Store{}
				res, err := handleCallTrace(context.Background(), CallTraceInput{Repo: root, Symbol: target, Compact: true}, deps, nil, "", store)
				if err != nil {
					t.Fatalf("handleCallTrace: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "prepare_change",
			run: func(t *testing.T) string {
				orig := prepareChangeBuildFromRepo
				defer func() { prepareChangeBuildFromRepo = orig }()
				prepareChangeBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				deps := analyze.Deps{}
				res, err := handlePrepareChange(context.Background(), PrepareChangeInput{Repo: root, Symbol: target}, deps, nil)
				if err != nil {
					t.Fatalf("handlePrepareChange: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "dead_code",
			run: func(t *testing.T) string {
				orig := deadCodeBuildFromRepo
				defer func() { deadCodeBuildFromRepo = orig }()
				deadCodeBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				deps := analyze.Deps{}
				res, err := handleDeadCode(context.Background(), DeadCodeInput{Repo: root}, deps, "", nil)
				if err != nil {
					t.Fatalf("handleDeadCode: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "dataflow_analyze",
			run: func(t *testing.T) string {
				orig := dataflowDeadBuildFromRepo
				defer func() { dataflowDeadBuildFromRepo = orig }()
				dataflowDeadBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				// runDeadFunctionAnalysis is the handler sub-function that
				// builds the callgraph and renders xmlDfDeadFuncs. OxCodes is
				// optional (nil → second-pass string scan skipped, non-fatal).
				df := runDeadFunctionAnalysis(context.Background(), root, "go", analyze.Deps{})
				if df == nil {
					t.Fatal("runDeadFunctionAnalysis returned nil")
				}
				data, err := xml.Marshal(df.xmlDfDeadFuncs)
				if err != nil {
					t.Fatalf("marshal xmlDfDeadFuncs: %v", err)
				}
				return string(data)
			},
		},
		{
			name: "debug_investigate_symbols",
			run: func(t *testing.T) string {
				orig := debugInvestigateBuildFromRepo
				defer func() { debugInvestigateBuildFromRepo = orig }()
				debugInvestigateBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				deps := analyze.Deps{}
				res := &investigate.InvestigationResult{}
				// runSymbolsPhase is the handler sub-function that builds the
				// callgraph and appends the warming note to Diagnostics.Warnings.
				// Empty traces → no ops → no hypotheses, but the callgraph build
				// and warming check still run (gated on input.Repo != "").
				runSymbolsPhase(context.Background(), deps, DebugInvestigateInput{Repo: root}, nil, 0, res)
				if len(res.Diagnostics.Warnings) == 0 {
					t.Fatal("expected at least one diagnostic warning")
				}
				return strings.Join(res.Diagnostics.Warnings, "\n")
			},
		},
		{
			name: "code_research",
			run: func(t *testing.T) string {
				orig := codeResearchBuildFromRepo
				defer func() { codeResearchBuildFromRepo = orig }()
				codeResearchBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				// Create a minimal .go file so research.Run has something to
				// parse and produce a non-empty result.
				writeFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc Foo() {}\n")
				deps := analyze.Deps{}
				res, err := handleCodeResearch(context.Background(), CodeResearchInput{
					Repo:             root,
					Query:            "Foo",
					Language:         "go",
					IncludeCallGraph: true,
				}, deps, nil)
				if err != nil {
					t.Fatalf("handleCodeResearch: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "explore",
			run: func(t *testing.T) string {
				orig := exploreBuildFromRepo
				defer func() { exploreBuildFromRepo = orig }()
				exploreBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := t.TempDir()
				writeFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc Foo() {}\n")
				res, err := handleExplore(context.Background(), ExploreInput{Repo: root}, analyze.Deps{})
				if err != nil {
					t.Fatalf("handleExplore: %v", err)
				}
				out := textContentOf(t, res)
				if strings.Contains(out, "retry_after_seconds") {
					t.Fatalf("warming partial must not carry the deadline footer retry hint: %s", truncForLog(out, 400))
				}
				return out
			},
		},
		{
			// Head differs from the checkout, so the handler analyses a
			// temporary worktree: the warm graph is not kept for it and the
			// note must say so instead of promising a retry.
			name:         "review_delta",
			tempWorktree: true,
			run: func(t *testing.T) string {
				orig := reviewDeltaBuildFromRepo
				defer func() { reviewDeltaBuildFromRepo = orig }()
				reviewDeltaBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := deltaTestGitRepo(t)
				res, err := handleReviewDelta(context.Background(), ReviewDeltaInput{
					Repo:            root,
					Base:            "main",
					Head:            "feature",
					ExcludeSnippets: true,
				}, analyze.Deps{}, nil, "")
				if err != nil {
					t.Fatalf("handleReviewDelta: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name:         "review_pr",
			tempWorktree: true,
			run: func(t *testing.T) string {
				orig := reviewPRBuildFromRepo
				defer func() { reviewPRBuildFromRepo = orig }()
				reviewPRBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmingCG(in.Root), nil
				}
				root := warmingSignalPRRepo(t)
				res, err := handleReviewPR(context.Background(), ReviewPRInput{Repo: root, PR: 1}, analyze.Deps{}, nil)
				if err != nil {
					t.Fatalf("handleReviewPR: %v", err)
				}
				return textContentOf(t, res)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.run(t)
			if tc.tempWorktree {
				if !strings.Contains(got, "temporary worktree") || strings.Contains(got, "retry for the enhanced tier") {
					t.Errorf("%s: expected temporary-worktree note without a retry promise, got (first 400):\n%s", tc.name, truncForLog(got, 400))
				}
				return
			}
			if !strings.Contains(got, "type-aware enrichment is warming") {
				t.Errorf("%s: expected warming note in output, got (first 400):\n%s", tc.name, truncForLog(got, 400))
			}
			if !strings.Contains(got, "retry") {
				t.Errorf("%s: expected retry hint in output, got (first 400):\n%s", tc.name, truncForLog(got, 400))
			}
		})
	}
}

// TestWarmingSignal_WarmPath_NoNote verifies that when Warming=false, none of
// the tools emit the warming note. This catches a stuck-on bug where the note
// is always emitted regardless of the Warming flag.
func TestWarmingSignal_WarmPath_NoNote(t *testing.T) {
	const target = "Foo"

	makeWarmCG := func(root string) *callgraph.CallGraph {
		return &callgraph.CallGraph{
			Symbols: []*parser.Symbol{
				{Name: target, Kind: parser.KindFunction, File: filepath.Join(root, "foo.go"), StartLine: 1},
			},
			Tier: "enhanced",
		}
	}

	cases := []struct {
		name string
		run  func(t *testing.T) string
	}{
		{
			name: "understand",
			run: func(t *testing.T) string {
				orig := understandBuildFromRepo
				defer func() { understandBuildFromRepo = orig }()
				understandBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmCG(in.Root), nil
				}
				root := t.TempDir()
				res, err := handleUnderstand(context.Background(), UnderstandInput{Repo: root, Symbol: target}, analyze.Deps{}, nil, nil, "")
				if err != nil {
					t.Fatalf("handleUnderstand: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "dead_code",
			run: func(t *testing.T) string {
				orig := deadCodeBuildFromRepo
				defer func() { deadCodeBuildFromRepo = orig }()
				deadCodeBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmCG(in.Root), nil
				}
				root := t.TempDir()
				res, err := handleDeadCode(context.Background(), DeadCodeInput{Repo: root}, analyze.Deps{}, "", nil)
				if err != nil {
					t.Fatalf("handleDeadCode: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "prepare_change",
			run: func(t *testing.T) string {
				orig := prepareChangeBuildFromRepo
				defer func() { prepareChangeBuildFromRepo = orig }()
				prepareChangeBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmCG(in.Root), nil
				}
				root := t.TempDir()
				res, err := handlePrepareChange(context.Background(), PrepareChangeInput{Repo: root, Symbol: target}, analyze.Deps{}, nil)
				if err != nil {
					t.Fatalf("handlePrepareChange: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "explore",
			run: func(t *testing.T) string {
				orig := exploreBuildFromRepo
				defer func() { exploreBuildFromRepo = orig }()
				exploreBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmCG(in.Root), nil
				}
				root := t.TempDir()
				writeFile(t, filepath.Join(root, "main.go"), "package main\n\nfunc Foo() {}\n")
				res, err := handleExplore(context.Background(), ExploreInput{Repo: root}, analyze.Deps{})
				if err != nil {
					t.Fatalf("handleExplore: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "review_delta",
			run: func(t *testing.T) string {
				orig := reviewDeltaBuildFromRepo
				defer func() { reviewDeltaBuildFromRepo = orig }()
				reviewDeltaBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmCG(in.Root), nil
				}
				root := deltaTestGitRepo(t)
				res, err := handleReviewDelta(context.Background(), ReviewDeltaInput{
					Repo:            root,
					Base:            "main",
					Head:            "feature",
					ExcludeSnippets: true,
				}, analyze.Deps{}, nil, "")
				if err != nil {
					t.Fatalf("handleReviewDelta: %v", err)
				}
				return textContentOf(t, res)
			},
		},
		{
			name: "review_pr",
			run: func(t *testing.T) string {
				orig := reviewPRBuildFromRepo
				defer func() { reviewPRBuildFromRepo = orig }()
				reviewPRBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
					return makeWarmCG(in.Root), nil
				}
				root := warmingSignalPRRepo(t)
				res, err := handleReviewPR(context.Background(), ReviewPRInput{Repo: root, PR: 1}, analyze.Deps{}, nil)
				if err != nil {
					t.Fatalf("handleReviewPR: %v", err)
				}
				return textContentOf(t, res)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.run(t)
			if strings.Contains(got, "type-aware enrichment is warming") {
				t.Errorf("%s: warm path must NOT carry warming note, got (first 400):\n%s", tc.name, truncForLog(got, 400))
			}
		})
	}
}

// TestCallTrace_Rung3Counts_CarriesWarmingNote verifies Finding 2: the
// warming note survives into the counts rung (rung 3) of call_trace's
// result-shortening ladder. Rungs 1 and 2 already carry it; rung 3 must
// match.
//
// RED-on-revert: remove the Warming field from xmlTraceCounts (or the
// warmingAttr call in the counts rung closure) → this test goes RED.
func TestCallTrace_Rung3Counts_CarriesWarmingNote(t *testing.T) {
	orig := callTraceTraceFromAGE
	defer func() { callTraceTraceFromAGE = orig }()

	// Build a tree large enough that BOTH the full rendering (rung 1) and the
	// depth-1 rendering (rung 2) overflow DefaultBudget. The counts rung
	// (rung 3) is the last rung — PickFitting returns it (possibly truncated,
	// but the opening <trace> tag with the warming attr is at the start and
	// survives truncation).
	root := &parser.Symbol{Name: "HandleRequest", Kind: parser.KindFunction, File: "main.go", StartLine: 1, EndLine: 10}
	children := make([]callgraph.CallChainNode, 200)
	for i := 0; i < 200; i++ {
		children[i] = callgraph.CallChainNode{
			Symbol: &parser.Symbol{
				Name:      fmt.Sprintf("caller_%03d_with_a_long_name_to_inflate_json_output_beyond_budget", i),
				Kind:      parser.KindFunction,
				File:      fmt.Sprintf("src/pkg/very/deeply/nested/path/that/is/long/enough/to/overflow/the/budget/when/many/callers/carry/it/file_%03d.go", i),
				StartLine: uint32(i*10 + 1),
				EndLine:   uint32(i*10 + 5),
			},
		}
	}

	callTraceTraceFromAGE = func(context.Context, *codegraph.Store, string, string, string, int) (*callgraph.TraceResult, error) {
		return &callgraph.TraceResult{
			Root:       root,
			Tree:       []callgraph.CallChainNode{{Symbol: root, Children: children}},
			TotalNodes: 201,
			MaxDepth:   1,
			Resolved:   201,
			Warm:       callgraph.WarmPending,
		}, nil
	}

	rootDir := t.TempDir()
	deps := analyze.Deps{LLM: llm.NoOp{}, LLMHasKey: false}
	store := &codegraph.Store{}
	res, err := handleCallTrace(context.Background(), CallTraceInput{Repo: rootDir, Symbol: "HandleRequest", Compact: true}, deps, nil, "", store)
	if err != nil {
		t.Fatalf("handleCallTrace: %v", err)
	}
	text := textContentOf(t, res)

	// The counts rung uses total=" and files=" (not totalNodes=" which is
	// rung 1/2). Their presence proves rung 3 was chosen.
	if !strings.Contains(text, `total="`) {
		t.Fatalf("expected counts rung (total= attr), got (first 400):\n%s", truncForLog(text, 400))
	}
	if !strings.Contains(text, `files="`) {
		t.Fatalf("expected counts rung (files= attr), got (first 400):\n%s", truncForLog(text, 400))
	}
	if strings.Contains(text, `totalNodes="`) {
		t.Fatalf("expected counts rung, but got rung 1/2 (totalNodes= attr present), got (first 400):\n%s", truncForLog(text, 400))
	}
	// The warming attr must be present in the counts rung opening tag.
	if !strings.Contains(text, `warming="type-aware`) {
		t.Fatalf("counts rung must carry the warming attr, got (first 400):\n%s", truncForLog(text, 400))
	}
}

// TestHandlePrepareChange_WiresOxCodesStringReferenceCheck drives the real
// handler with deps.OxCodes pointed at a fake /search/scoped endpoint. The
// Python target registered_task (called only via globals()["registered_task"]())
// sits past the 50-name dead_code cap and must come back is_dead=false after
// exactly one scoped lookup carrying the handler's root and language. With the
// endpoint failing, the answer must not advise deletion.
func TestHandlePrepareChange_WiresOxCodesStringReferenceCheck(t *testing.T) {
	build := func(string) *callgraph.CallGraph {
		var syms []*parser.Symbol
		for i := 0; i < 60; i++ {
			syms = append(syms, &parser.Symbol{
				Name: fmt.Sprintf("unused_helper_%03d", i), Kind: parser.KindFunction, Language: "python",
				File: "helpers.py", StartLine: uint32(i*10 + 1), EndLine: uint32(i*10 + 5),
			})
		}
		syms = append(syms,
			&parser.Symbol{Name: "registered_task", Kind: parser.KindFunction, Language: "python", File: "tasks.py", StartLine: 3, EndLine: 8},
			&parser.Symbol{Name: "dispatch", Kind: parser.KindFunction, Language: "python", File: "tasks.py", StartLine: 10, EndLine: 14})
		return &callgraph.CallGraph{Symbols: syms, Tier: "basic"}
	}
	orig := prepareChangeBuildFromRepo
	defer func() { prepareChangeBuildFromRepo = orig }()
	prepareChangeBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return build(in.Root), nil
	}

	run := func(t *testing.T, fail bool) (map[string]any, []oxcodes.ScopedSearchInput) {
		t.Helper()
		var mu sync.Mutex
		var scoped []oxcodes.ScopedSearchInput
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/search/scoped" {
				_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{})
				return
			}
			var in oxcodes.ScopedSearchInput
			_ = json.NewDecoder(r.Body).Decode(&in)
			mu.Lock()
			scoped = append(scoped, in)
			mu.Unlock()
			if fail {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{TotalMatches: 1})
		}))
		defer srv.Close()

		deps := analyze.Deps{OxCodes: oxcodes.NewClient(srv.URL)}
		res, err := handlePrepareChange(context.Background(),
			PrepareChangeInput{Repo: t.TempDir(), Symbol: "registered_task", Language: "python"}, deps, nil)
		if err != nil {
			t.Fatalf("handlePrepareChange: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(textContentOf(t, res)), &out); err != nil {
			t.Fatalf("response is not JSON: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		return out, append([]oxcodes.ScopedSearchInput(nil), scoped...)
	}

	t.Run("referenced", func(t *testing.T) {
		out, reqs := run(t, false)
		if out["is_dead"] != false {
			t.Errorf("is_dead = %v, want false", out["is_dead"])
		}
		if _, ok := out["warnings"]; ok {
			t.Errorf("unexpected warnings: %v", out["warnings"])
		}
		if len(reqs) != 1 {
			t.Fatalf("want exactly 1 scoped lookup, got %d", len(reqs))
		}
		if reqs[0].Pattern != `\bregistered_task\b` || reqs[0].Language != "python" || reqs[0].Root == "" {
			t.Errorf("handler did not wire pattern/root/language: %+v", reqs[0])
		}
	})
	t.Run("lookup_failure", func(t *testing.T) {
		out, _ := run(t, true)
		if out["is_dead"] != false {
			t.Errorf("is_dead = %v, want false when unverified", out["is_dead"])
		}
		warnings, _ := out["warnings"].([]any)
		if len(warnings) != 1 || strings.Contains(fmt.Sprint(warnings[0]), "consider removing") {
			t.Errorf("want one non-deletion warning, got %v", warnings)
		}
	})
}

// prepareChangeWireDoc is the part of a prepare_change response, full or
// condensed, that the wire tests read.
type prepareChangeWireDoc struct {
	Found  bool  `json:"found"`
	IsDead *bool `json:"is_dead"`
	Symbol struct {
		Name, Kind, File, Signature, Receiver string
	} `json:"symbol"`
	Impact struct {
		TotalAffected     int              `json:"total_affected"`
		BlastRadius       string           `json:"blast_radius"`
		RiskScore         float64          `json:"risk_score"`
		DirectCallers     []map[string]any `json:"direct_callers"`
		TransitiveCallers []map[string]any `json:"transitive_callers"`
		AffectedPackages  []string         `json:"affected_packages"`
	} `json:"impact"`
	DeadCode struct {
		TotalFunctions int              `json:"total_functions"`
		DeadCount      int              `json:"dead_count"`
		DeadSymbols    []map[string]any `json:"dead_symbols"`
	} `json:"dead_code_summary"`
	Tier         string         `json:"tier"`
	Warnings     []string       `json:"warnings"`
	RelatedFiles []string       `json:"related_files"`
	Totals       map[string]int `json:"totals"`
	Omitted      map[string]int `json:"omitted"`
	Condensed    string         `json:"condensed"`

	TestSelection *compound.TestSelection `json:"test_selection"`
}

// TestPrepareChange_OverWire_GoTestSelection parses a real Go module where
// contractGraph is reached only through LouvainWithResolution and Louvain, and
// one test returns before it.
func TestPrepareChange_OverWire_GoTestSelection(t *testing.T) {
	const tests = "internal/ranking/louvain_test.go"
	root := writePythonRepo(t, map[string]string{
		"go.mod": "module example.com/repo\n\ngo 1.22\n",
		"internal/ranking/louvain.go": `package ranking

func Louvain(edges []int) int {
	return LouvainWithResolution(edges, 1)
}

func LouvainWithResolution(edges []int, resolution float64) int {
	if len(edges) == 0 {
		return 0
	}
	return contractGraph(edges)
}

func contractGraph(edges []int) int {
	return len(edges)
}
`,
		tests: `package ranking

import "testing"

type suite struct{}

func TestLouvainEmpty(t *testing.T) { Louvain(nil) }

func TestLouvainFull(t *testing.T) { Louvain([]int{1}) }

func TestResolution(t *testing.T) { LouvainWithResolution([]int{1}, 2) }

func TestViaHelper(t *testing.T) { checkContract(t) }

func checkContract(t *testing.T) { contractGraph([]int{1}) }

func Testimony(t *testing.T) { contractGraph(nil) }

func TestValue() int { return contractGraph(nil) }

func (suite) TestMethod(t *testing.T) { contractGraph(nil) }

func BenchmarkContract(b *testing.B) { contractGraph(nil) }

func Test_contractGraph(t *testing.T) {}
`,
		"internal/other/louvain_test.go": "package other\n\nimport \"testing\"\n\nfunc TestLouvainFull(t *testing.T) {}\n",
	})
	run := func(args map[string]any) *compound.TestSelection {
		t.Helper()
		args["repo"], args["symbol"] = root, "contractGraph"
		_, text, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{}, args)
		if doc.TestSelection == nil {
			t.Fatalf("no test_selection:\n%s", truncForLog(text, 600))
		}
		return doc.TestSelection
	}
	requireTests := func(sel *compound.TestSelection, want ...compound.SelectedTest) {
		t.Helper()
		if fmt.Sprint(sel.Tests) != fmt.Sprint(want) {
			t.Errorf("tests:\n got %+v\nwant %+v", sel.Tests, want)
		}
	}
	candidate := func(name string, distance int) compound.SelectedTest {
		return compound.SelectedTest{Test: name, File: tests, Distance: distance, Execution: compound.ExecutionUnknown}
	}

	requireTests(run(map[string]any{}),
		candidate("TestResolution", 2), candidate("TestViaHelper", 2),
		candidate("TestLouvainEmpty", 3), candidate("TestLouvainFull", 3))
	requireTests(run(map[string]any{"depth": 2}), candidate("TestResolution", 2), candidate("TestViaHelper", 2))
	requireTests(run(map[string]any{"depth": 1}))

	profile := func(file string, count int) string {
		return fmt.Sprintf("mode: set\n%s:14.37,16.2 1 %d\n", file, count)
	}
	const module = "example.com/repo/internal/ranking/louvain.go"
	sel := run(map[string]any{"test_coverage": []map[string]any{
		{"test": "TestLouvainEmpty", "file": tests, "profile": profile(module, 0)},
		{"test": "TestLouvainFull", "file": tests, "profile": profile(module, 1)},
		{"test": "TestResolution", "file": tests, "profile": "PASS"},
		{"test": "TestViaHelper", "file": tests, "profile": profile("louvain.go", 1)},
		{"test": "TestLouvainFull", "file": "louvain_test.go", "profile": profile(module, 1)},
		{"test": "TestMethod", "file": tests, "profile": profile(module, 1)},
	}})
	full, empty := candidate("TestLouvainFull", 3), candidate("TestLouvainEmpty", 3)
	full.Execution, full.Evidence = compound.ExecutionReached, "supplied_profile"
	empty.Execution, empty.Evidence = compound.ExecutionNotReached, "supplied_profile"
	requireTests(sel, full, candidate("TestResolution", 2), candidate("TestViaHelper", 2), empty)
	if sel.GraphCandidates != 4 || sel.Reached != 1 || sel.NotReached != 1 || sel.Unknown != 2 || len(sel.EvidenceIssues) != 4 {
		t.Errorf("want 4 candidates, 1 reached, 1 not reached, 2 unknown and 4 issues, got %+v", sel)
	}
}

// TestPrepareChange_OverWire_TestSelectionSurvivesCondensing has 40 candidate
// tests among 200 callers. The one observed test sorts last by name.
func TestPrepareChange_OverWire_TestSelectionSurvivesCondensing(t *testing.T) {
	root := t.TempDir()
	target := &parser.Symbol{Name: "Run", Kind: parser.KindFunction, Language: "go", File: filepath.Join(root, "engine.go"), StartLine: 5, EndLine: 9}
	cg := &callgraph.CallGraph{Symbols: []*parser.Symbol{target}, Tier: "basic"}
	for i := range 200 {
		caller := &parser.Symbol{
			Name: fmt.Sprintf("Caller%03d", i), Kind: parser.KindFunction, Language: "go", StartLine: 3, EndLine: 7,
			File: filepath.Join(root, fmt.Sprintf("internal/some/deeply/nested/package_%03d/caller.go", i)),
		}
		if i < 40 {
			caller.Name = fmt.Sprintf("TestRun%03d", i)
			caller.File = strings.TrimSuffix(caller.File, ".go") + "_test.go"
			caller.Signature = "func " + caller.Name + "(t *testing.T)"
		}
		cg.Symbols = append(cg.Symbols, caller)
		cg.Edges = append(cg.Edges, callgraph.CallEdge{Caller: caller, Callee: target, CalleeName: "Run", Line: 4})
	}
	stubPrepareChangeGraph(t, cg)

	_, _, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{}, map[string]any{
		"repo": root, "symbol": "Run",
		"test_coverage": []map[string]any{{
			"test": "TestRun039", "file": "internal/some/deeply/nested/package_039/caller_test.go",
			"profile": "mode: set\nengine.go:5.12,9.2 1 1\n",
		}},
	})
	sel := doc.TestSelection
	if doc.Condensed == "" || sel == nil {
		t.Fatalf("want a condensed response with test_selection, got condensed=%q %+v", doc.Condensed, sel)
	}
	if len(sel.Tests) != 12 || sel.OmittedTests != 28 || doc.Totals["tests"] != 40 || doc.Omitted["tests"] != 28 {
		t.Fatalf("want 12 of 40 tests, got %d omitted %d totals %v", len(sel.Tests), sel.OmittedTests, doc.Totals)
	}
	if sel.Tests[0].Test != "TestRun039" || sel.Tests[0].Execution != compound.ExecutionReached || sel.Tests[1].Test != "TestRun000" {
		t.Errorf("observed test must come first, then candidates in order: %+v", sel.Tests[:2])
	}
	if sel.Reached != 1 || sel.Unknown != 39 {
		t.Errorf("counts must cover omitted tests: %+v", sel)
	}
}

// callPrepareChangeOverWire calls the tool as registered in production, through
// the addTool wrapper and an MCP client, and requires the received text to be
// one JSON document within the default budget that still carries the verdict.
func callPrepareChangeOverWire(t *testing.T, cfg Config, deps analyze.Deps, args map[string]any) (*mcp.CallToolResult, string, prepareChangeWireDoc) {
	t.Helper()
	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })
	server := newTestServer(t)
	registerPrepareChange(server, cfg, deps, nil)

	ctx := t.Context()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() { _, _ = server.Connect(ctx, serverTransport, nil) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "prepare_change", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	text := textContentOf(t, res)
	var doc prepareChangeWireDoc
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("response is not one JSON document (%d bytes): %v\ntail: %s", len(text), err, text[max(0, len(text)-300):])
	}
	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("response is %d bytes, budget %d", len(text), mcpmeta.DefaultBudget)
	}
	if !doc.Found || doc.IsDead == nil || doc.Tier == "" {
		t.Fatalf("found, is_dead and tier must survive:\n%s", truncForLog(text, 600))
	}
	return res, text, doc
}

// stubPrepareChangeGraph makes the tool analyse cg instead of parsing a repo.
func stubPrepareChangeGraph(t *testing.T, cg *callgraph.CallGraph) {
	t.Helper()
	orig := prepareChangeBuildFromRepo
	t.Cleanup(func() { prepareChangeBuildFromRepo = orig })
	prepareChangeBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return cg, nil
	}
}

// TestPrepareChange_OverWire_IndirectPythonTarget parses a real Python project:
// 55 unused helpers and registered_task, called only through globals(). The
// dead list alone exceeds the transport budget.
func TestPrepareChange_OverWire_IndirectPythonTarget(t *testing.T) {
	for _, lookupFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("lookup_fails=%v", lookupFails), func(t *testing.T) {
			root := t.TempDir()
			var helpers strings.Builder
			for i := range 55 {
				fmt.Fprintf(&helpers, "def unused_helper_%03d(value):\n    return value + %d\n\n\n", i, i)
			}
			writeFile(t, filepath.Join(root, "helpers.py"), helpers.String())
			writeFile(t, filepath.Join(root, "tasks.py"),
				"def registered_task():\n    return 1\n\n\ndef dispatch():\n    return globals()[\"registered_task\"]()\n")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/search/scoped" {
					_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{})
					return
				}
				if lookupFails {
					http.Error(w, "boom", http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{TotalMatches: 1})
			}))
			defer srv.Close()

			res, text, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{OxCodes: oxcodes.NewClient(srv.URL)},
				map[string]any{"repo": root, "symbol": "registered_task"})
			if *doc.IsDead || doc.Symbol.Name != "registered_task" || doc.Symbol.File != "tasks.py" {
				t.Errorf("is_dead=%v symbol=%+v, want live registered_task in tasks.py", *doc.IsDead, doc.Symbol)
			}
			if doc.DeadCode.DeadCount < 55 || doc.Omitted["dead_symbols"] != doc.DeadCode.DeadCount {
				t.Errorf("dead_count=%d omitted=%v, want every unrelated dead symbol counted and omitted", doc.DeadCode.DeadCount, doc.Omitted)
			}
			if strings.Contains(text, "unused_helper_") || strings.Contains(text, root) {
				t.Errorf("condensed response repeats unrelated names or the checkout path:\n%s", truncForLog(text, 600))
			}
			if doc.Condensed == "" || res.Meta["condensed"] == nil {
				t.Errorf("condensation must be reported, got %q and meta %v", doc.Condensed, res.Meta)
			}
			if lookupFails != strings.Contains(strings.Join(doc.Warnings, "\n"), "string-reference check failed") {
				t.Errorf("lookupFails=%v, warnings=%v", lookupFails, doc.Warnings)
			}
		})
	}
}

// TestPrepareChange_OverWire_LargeCallerSet has 200 direct callers in long
// paths, a second hop, and a signature that alone exceeds the budget.
func TestPrepareChange_OverWire_LargeCallerSet(t *testing.T) {
	root := t.TempDir()
	const direct = 200
	target := &parser.Symbol{
		Name: "Run", Receiver: "Engine", Kind: parser.KindMethod, Language: "go", File: filepath.Join(root, "engine.go"),
		StartLine: 5, EndLine: 9, Signature: "func (e *Engine) Run(" + strings.Repeat("option map[string]<-chan int, ", 400) + ")",
	}
	cg := &callgraph.CallGraph{Symbols: []*parser.Symbol{target}, Tier: "basic", Warm: callgraph.WarmPending}
	for i := range direct {
		file := filepath.Join(root, fmt.Sprintf("internal/some/deeply/nested/package_%03d/caller.go", i))
		caller := &parser.Symbol{Name: fmt.Sprintf("Caller%03d", i), Kind: parser.KindFunction, Language: "go", File: file, StartLine: 3, EndLine: 7}
		outer := &parser.Symbol{Name: fmt.Sprintf("Outer%03d", i), Kind: parser.KindFunction, Language: "go", File: file, StartLine: 10, EndLine: 14}
		cg.Symbols = append(cg.Symbols, caller, outer)
		cg.Edges = append(cg.Edges,
			callgraph.CallEdge{Caller: caller, Callee: target, CalleeName: "Run", Receiver: "e", Line: 4},
			callgraph.CallEdge{Caller: outer, Callee: caller, CalleeName: caller.Name, Line: 11})
	}
	stubPrepareChangeGraph(t, cg)

	t.Setenv("VAELOR_LIVE_WORKTREE", "0")
	outputDir := t.TempDir()
	res, text, doc := callPrepareChangeOverWire(t, Config{OutputDir: outputDir}, analyze.Deps{},
		map[string]any{"repo": root, "symbol": "Engine.Run"})
	if *doc.IsDead || doc.Symbol.Name != "Run" || doc.Symbol.Receiver != "Engine" || doc.Symbol.File != "engine.go" {
		t.Errorf("target identity or verdict lost: is_dead=%v %+v", *doc.IsDead, doc.Symbol)
	}
	if !strings.HasPrefix(doc.Symbol.Signature, "func (e *Engine) Run(") || doc.Omitted["signature_bytes"] == 0 {
		t.Errorf("want a clipped signature reported in omitted, got %q %v", doc.Symbol.Signature, doc.Omitted)
	}
	if doc.Impact.TotalAffected != 2*direct || doc.Impact.BlastRadius != "high" || doc.Impact.RiskScore == 0 {
		t.Errorf("impact totals lost: %+v", doc.Impact)
	}
	for key, shown := range map[string]int{
		"direct_callers":     len(doc.Impact.DirectCallers),
		"transitive_callers": len(doc.Impact.TransitiveCallers),
		"affected_packages":  len(doc.Impact.AffectedPackages),
	} {
		if shown == 0 || doc.Totals[key] != direct || shown+doc.Omitted[key] != direct {
			t.Errorf("%s: shown %d, total %d, omitted %d; want some shown out of %d", key, shown, doc.Totals[key], doc.Omitted[key], direct)
		}
	}
	if !strings.Contains(strings.Join(doc.Warnings, "\n"), "retry") {
		t.Errorf("warm-up warning lost: %v", doc.Warnings)
	}
	if strings.Contains(text, root) {
		t.Error("condensed response repeats the checkout path")
	}

	// The full result stays reachable through read_output.
	spill, _ := res.Meta["full_result"].(map[string]any)
	name, _ := spill["name"].(string)
	saved, err := os.ReadFile(filepath.Join(outputDir, filepath.Base(name)))
	if err != nil {
		t.Fatalf("read spill %q: %v", name, err)
	}
	var full prepareChangeWireDoc
	if err := json.Unmarshal(saved, &full); err != nil {
		t.Fatalf("spill is not JSON: %v", err)
	}
	if len(full.Impact.DirectCallers) != direct || full.Symbol.Signature != target.Signature {
		t.Errorf("spill lost data: %d callers, %d signature bytes", len(full.Impact.DirectCallers), len(full.Symbol.Signature))
	}

	// A live worktree has no read_output: still condensed, nothing saved.
	t.Setenv("VAELOR_LIVE_WORKTREE", "1")
	liveDir := t.TempDir()
	res, text, doc = callPrepareChangeOverWire(t, Config{OutputDir: liveDir}, analyze.Deps{},
		map[string]any{"repo": root, "symbol": "Engine.Run"})
	if doc.Condensed == "" || doc.Impact.TotalAffected != 2*direct {
		t.Errorf("live worktree: condensed=%q total=%d", doc.Condensed, doc.Impact.TotalAffected)
	}
	if res.Meta["full_result"] != nil || strings.Contains(text, "full_result") || strings.Contains(text, "read_output") {
		t.Errorf("live worktree: response points to a saved result, meta %v", res.Meta)
	}
	if entries, err := os.ReadDir(liveDir); err != nil || len(entries) != 0 {
		t.Errorf("live worktree: output directory has %v (err %v), want nothing saved", entries, err)
	}
}

// TestPrepareChange_OverWire_ManyRelatedFiles overflows on git-coupled files
// alone. The target is unused, so its own dead entry and the warning must stay.
func TestPrepareChange_OverWire_ManyRelatedFiles(t *testing.T) {
	root := t.TempDir()
	const related = 15
	var stream strings.Builder
	now := time.Now().Unix()
	for i := range related * couplingMinCoChanges {
		body := fmt.Sprintf("v%d\n", i)
		fmt.Fprintf(&stream, "commit refs/heads/main\ncommitter t <t@example.com> %d +0000\ndata 1\nx\n", now)
		for _, file := range []string{"core.go", strings.Repeat("long_directory/", 45) + fmt.Sprintf("f%02d.go", i%related)} {
			fmt.Fprintf(&stream, "M 100644 inline %s\ndata %d\n%s\n", file, len(body), body)
		}
	}
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"fast-import", "--quiet"}} {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...)
		cmd.Stdin = strings.NewReader(stream.String())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	stubPrepareChangeGraph(t, &callgraph.CallGraph{Tier: "basic", Symbols: []*parser.Symbol{
		{Name: "Lonely", Kind: parser.KindFunction, Language: "go", File: filepath.Join(root, "core.go"), StartLine: 2, EndLine: 4},
	}})

	_, _, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{}, map[string]any{"repo": root, "symbol": "Lonely"})
	if !*doc.IsDead || len(doc.Warnings) == 0 {
		t.Errorf("dead verdict or its warning lost: is_dead=%v warnings=%v", *doc.IsDead, doc.Warnings)
	}
	if len(doc.DeadCode.DeadSymbols) != 1 || doc.DeadCode.DeadSymbols[0]["file"] != "core.go" {
		t.Errorf("the target's own dead entry must stay, got %v", doc.DeadCode.DeadSymbols)
	}
	if n := len(doc.RelatedFiles); n == 0 || doc.Totals["related_files"] != related || n+doc.Omitted["related_files"] != related {
		t.Errorf("related files: shown %d totals %v omitted %v, want %d in all", n, doc.Totals, doc.Omitted, related)
	}
}

// TestPrepareChange_OverWire_SmallResponseUnchanged pins the compatible shape:
// an answer that fits carries every list and none of the condensation fields.
// The path mapping gives it a provenance note, which must not follow the JSON.
func TestPrepareChange_OverWire_SmallResponseUnchanged(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "small.go")
	stubPrepareChangeGraph(t, &callgraph.CallGraph{Tier: "basic", Symbols: []*parser.Symbol{
		{Name: "Target", Kind: parser.KindFunction, Language: "go", File: file, StartLine: 2, EndLine: 4},
		{Name: "Other", Kind: parser.KindFunction, Language: "go", File: file, StartLine: 6, EndLine: 8},
	}})
	deps := analyze.Deps{PathMappings: []analyze.PathMapping{{External: "/host-checkout", Internal: root}}}
	res, _, doc := callPrepareChangeOverWire(t, Config{OutputDir: t.TempDir()}, deps,
		map[string]any{"repo": "/host-checkout", "symbol": "Target"})
	if len(doc.DeadCode.DeadSymbols) != 2 || doc.Symbol.File != file {
		t.Errorf("small response changed: dead=%v file=%s", doc.DeadCode.DeadSymbols, doc.Symbol.File)
	}
	if doc.Condensed != "" || doc.Totals != nil || doc.Omitted != nil || res.Meta["full_result"] != nil {
		t.Errorf("small response must not be condensed: %+v meta %v", doc, res.Meta)
	}
	if res.Meta["provenance"] == nil {
		t.Errorf("provenance must travel in _meta, got %v", res.Meta)
	}
}

// writePythonRepo writes files (repo-relative path → content) into a new
// checkout whose own path contains a "core" directory.
func writePythonRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "core", "checkout")
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, path, content)
	}
	return root
}

// TestPrepareChange_AmbiguousMethod: a bare name shared by two classes returns
// the candidates instead of analysing the first one.
func TestPrepareChange_AmbiguousMethod(t *testing.T) {
	root := writePythonRepo(t, map[string]string{
		"handlers.py": "class Front:\n    def handle(self):\n        return 1\n\n\nclass Back:\n    def handle(self):\n        return 2\n",
	})
	res, err := handlePrepareChange(t.Context(), PrepareChangeInput{Repo: root, Symbol: "handle"}, analyze.Deps{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Error   string `json:"error"`
		Total   int    `json:"total"`
		Matches []struct {
			Receiver string `json:"receiver"`
		} `json:"matches"`
	}
	text := textContentOf(t, res)
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, truncForLog(text, 600))
	}
	if !strings.Contains(doc.Error, "ambiguous") || doc.Total != 2 || len(doc.Matches) != 2 ||
		doc.Matches[0].Receiver == doc.Matches[1].Receiver {
		t.Errorf("want both candidates, got %s", truncForLog(text, 600))
	}

	for _, receiver := range []string{"Front", "Back"} {
		_, _, got := callPrepareChangeOverWire(t, Config{}, analyze.Deps{},
			map[string]any{"repo": root, "symbol": receiver + ".handle"})
		if got.Symbol.Receiver != receiver || got.Symbol.Name != "handle" {
			t.Errorf("%s.handle resolved to %+v", receiver, got.Symbol)
		}
	}
}

// TestPrepareChange_FocusKeepsOutsideCallers: focus picks the declaration and
// must not hide a caller in another directory.
func TestPrepareChange_FocusKeepsOutsideCallers(t *testing.T) {
	root := writePythonRepo(t, map[string]string{
		"core/catalog.py": "def load_catalog():\n    return []\n",
		"ui/page.py":      "from core.catalog import load_catalog\n\n\ndef render():\n    return load_catalog()\n",
	})
	for _, focus := range []string{"", "core", "core/", "core/catalog.py", "catalog.py"} {
		_, _, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{},
			map[string]any{"repo": root, "symbol": "load_catalog", "focus": focus})
		if doc.Impact.TotalAffected != 1 || doc.Impact.BlastRadius != "low" || *doc.IsDead ||
			len(doc.Impact.DirectCallers) != 1 || doc.Impact.DirectCallers[0]["name"] != "render" {
			t.Errorf("focus %q: is_dead=%v impact=%+v, want render as the one caller", focus, *doc.IsDead, doc.Impact)
		}
	}

	res, err := handlePrepareChange(t.Context(), PrepareChangeInput{Repo: root, Symbol: "load_catalog", Focus: "missing"}, analyze.Deps{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if text := textContentOf(t, res); !strings.Contains(text, "exists outside focus") {
		t.Errorf("focus without a match: got %s", truncForLog(text, 600))
	}
}

// TestPrepareChange_FocusSelectsNamesake: with the same function name in two
// files, focus picks one, keeps its own caller, and reports a call the graph
// could not bind instead of calling the target dead.
func TestPrepareChange_FocusSelectsNamesake(t *testing.T) {
	const def = "def load_catalog():\n    return []\n"
	root := writePythonRepo(t, map[string]string{
		"core/catalog.py":   def,
		"legacy/catalog.py": def + "\n\ndef legacy_page():\n    return load_catalog()\n",
		"ui/page.py":        "from core.catalog import load_catalog\n\n\ndef render():\n    return load_catalog()\n",

		"core_old/catalog.py": def,
		"core_old/only.py":    "def only_old():\n    return 1\n",
		"only.py":             "def unrelated():\n    return 1\n",
	})
	deps := analyze.Deps{PathMappings: []analyze.PathMapping{{External: "/host-checkout", Internal: root}}}
	for _, focus := range []string{"./core", "core/", "core/catalog.py", filepath.Join(root, "core") + "/", "/host-checkout/core"} {
		_, _, doc := callPrepareChangeOverWire(t, Config{}, deps,
			map[string]any{"repo": root, "symbol": "load_catalog", "focus": focus})
		if !strings.HasSuffix(doc.Symbol.File, "/core/catalog.py") {
			t.Errorf("focus %q selected %s", focus, doc.Symbol.File)
		}
	}
	// only_old is in core_old/only.py alone. "core" is also a parent of the
	// checkout, "checkout" its own directory, and only.py another file.
	for _, focus := range []string{"core", "checkout", "only.py", filepath.Join(root, "core")} {
		res, err := handlePrepareChange(t.Context(), PrepareChangeInput{Repo: root, Symbol: "only_old", Focus: focus}, analyze.Deps{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if text := textContentOf(t, res); !strings.Contains(text, "exists outside focus") {
			t.Errorf("focus %q must not select core_old/only.py: got %s", focus, truncForLog(text, 600))
		}
	}
	for focus, callers := range map[string][]string{"core": nil, "legacy": {"legacy_page"}} {
		_, _, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{},
			map[string]any{"repo": root, "symbol": "load_catalog", "focus": focus})
		if !strings.HasSuffix(doc.Symbol.File, focus+"/catalog.py") {
			t.Errorf("focus %q selected %s", focus, doc.Symbol.File)
		}
		var got []string
		for _, c := range doc.Impact.DirectCallers {
			got = append(got, fmt.Sprint(c["name"]))
		}
		if fmt.Sprint(got) != fmt.Sprint(callers) {
			t.Errorf("focus %q: callers %v, want %v", focus, got, callers)
		}
		if *doc.IsDead || !strings.Contains(strings.Join(doc.Warnings, "\n"), "callers may be incomplete") {
			t.Errorf("focus %q: is_dead=%v warnings=%v, want the unbound call reported", focus, *doc.IsDead, doc.Warnings)
		}
	}
}

// TestPrepareChange_FocusKeepsUsesFallback: a component path has no function
// symbol and still resolves through the file-level USES index.
func TestPrepareChange_FocusKeepsUsesFallback(t *testing.T) {
	stubPrepareChangeGraph(t, &callgraph.CallGraph{Tier: "basic", UsesIndex: map[string][]string{
		"src/components/Card.astro": {"src/pages/index.astro"},
	}})
	_, _, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{},
		map[string]any{"repo": t.TempDir(), "symbol": "src/components/Card.astro", "focus": "src/components"})
	if doc.Impact.TotalAffected != 1 || len(doc.Impact.DirectCallers) != 1 {
		t.Errorf("USES caller lost: %+v", doc.Impact)
	}
}

// writeFile is a test helper that writes content to path, failing the test on
// error.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestPrepareChange_OverWire_PythonTestSelection(t *testing.T) {
	root := writePythonRepo(t, map[string]string{
		"logic.py":            "def match(value):\n    return value + 1\n",
		"tests/test_logic.py": "from logic import match\n\ndef helper(x):\n    return match(x)\n\ndef test_full():\n    assert helper(1) == 2\n\ndef test_empty():\n    pass\n",
	})
	args := map[string]any{"repo": root, "language": "python", "symbol": "match"}
	_, text, doc := callPrepareChangeOverWire(t, Config{}, analyze.Deps{}, args)
	if sel := doc.TestSelection; sel == nil || sel.GraphCandidates != 1 || sel.Unknown != 1 || sel.Tests[0].Distance != 2 {
		t.Fatal(text)
	}
	trace := func(name, file string, lines []int) map[string]any {
		return map[string]any{"test": name, "file": "tests/test_logic.py", "target_file": file, "target_start": 1, "executed_lines": lines}
	}
	args["test_coverage"] = []any{trace("test_full", "logic.py", []int{2}), trace("test_empty", "logic.py", []int{}), trace("test_empty", "other/logic.py", []int{2}), trace("test_empty", "logic.py", []int{99}), trace("helper", "logic.py", []int{2})}
	_, text, doc = callPrepareChangeOverWire(t, Config{}, analyze.Deps{}, args)
	if sel := doc.TestSelection; sel == nil || sel.Reached != 1 || sel.NotReached != 1 || len(sel.EvidenceIssues) != 3 || sel.Tests[0].Test != "test_full" {
		t.Fatal(text)
	}
}
