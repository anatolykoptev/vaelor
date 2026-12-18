package main

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func makeTestSym(name, file string) *parser.Symbol {
	return &parser.Symbol{Name: name, Kind: parser.KindFunction, File: file, StartLine: 1}
}

func TestFilterByFocus_EmptyReturnsAll(t *testing.T) {
	syms := []*parser.Symbol{
		makeTestSym("a", "/repo/src/a.go"),
		makeTestSym("b", "/repo/src/b.go"),
	}
	got := filterByFocus(syms, "")
	if len(got) != 2 {
		t.Fatalf("empty focus: want 2, got %d", len(got))
	}
}

func TestFilterByFocus_SuffixMatch(t *testing.T) {
	// Regression: focus="ThemeToggle.svelte" must match a file in a deep subdirectory.
	// This test documents the critical bug: if focus were passed to ingest as a path
	// prefix, the file would be excluded before this filter runs, yielding 0 results.
	syms := []*parser.Symbol{
		makeTestSym("toggle", "/host/src/acme-guide/frontend/src/components/ThemeToggle.svelte"),
		makeTestSym("other", "/host/src/other/util.ts"),
	}
	got := filterByFocus(syms, "ThemeToggle.svelte")
	if len(got) != 1 {
		t.Fatalf("suffix focus: want 1, got %d", len(got))
	}
	if got[0].Name != "toggle" {
		t.Errorf("suffix focus: want toggle, got %s", got[0].Name)
	}
}

func TestFilterByFocus_SubstringMatch(t *testing.T) {
	syms := []*parser.Symbol{
		makeTestSym("filter", "/host/src/acme-guide/frontend/src/components/Filters.svelte"),
		makeTestSym("other", "/host/src/other/util.ts"),
	}
	got := filterByFocus(syms, "components/Filters")
	if len(got) != 1 {
		t.Fatalf("substring focus: want 1, got %d", len(got))
	}
	if got[0].Name != "filter" {
		t.Errorf("substring focus: want filter, got %s", got[0].Name)
	}
}

func TestFilterByFocus_ExactMatch(t *testing.T) {
	path := "/host/src/other/lib/util.ts"
	syms := []*parser.Symbol{
		makeTestSym("fn", path),
		makeTestSym("other", "/host/src/a.ts"),
	}
	got := filterByFocus(syms, path)
	if len(got) != 1 || got[0].File != path {
		t.Errorf("exact focus: want %s, got %v", path, got)
	}
}

func TestFilterByFocus_NoMatch(t *testing.T) {
	syms := []*parser.Symbol{
		makeTestSym("fn", "/repo/src/foo.go"),
	}
	got := filterByFocus(syms, "does_not_exist.go")
	if len(got) != 0 {
		t.Errorf("no-match focus: want 0, got %d", len(got))
	}
}

// TestFilterByFocus_IngestLayeringRegression is the critical regression test for Issue 1.
// It verifies that filterByFocus works correctly when symbols come from the FULL repo
// (i.e., focus is NOT passed to ingest). If focus were passed to ingest as a prefix
// filter, ingest would exclude "ThemeToggle.svelte" because it doesn't start with that
// string, and this list would be empty before filterByFocus ever runs.
// The fix: BuildFromRepo is called without Focus, so all files are ingested,
// and filterByFocus does the narrowing post-ingest.
func TestFilterByFocus_IngestLayeringRegression(t *testing.T) {
	// Simulate: full repo symbols (not filtered by ingest)
	allRepoSymbols := []*parser.Symbol{
		makeTestSym("toggle", "/host/src/app/components/ThemeToggle.svelte"),
		makeTestSym("submit", "/host/src/app/components/Form.svelte"),
		makeTestSym("fetch", "/host/src/app/lib/api.ts"),
	}

	// focus="ThemeToggle.svelte" — a bare filename, not a path prefix
	focus := "ThemeToggle.svelte"
	got := filterByFocus(allRepoSymbols, focus)

	if len(got) == 0 {
		t.Fatal("REGRESSION: filterByFocus returned 0 results for ThemeToggle.svelte — " +
			"check that BuildFromRepo is NOT called with Focus set (ingest prefix filtering would exclude this file)")
	}
	if len(got) != 1 || got[0].Name != "toggle" {
		t.Errorf("want [toggle], got %v", got)
	}
}

// TestUnderstand_ColdGraph_ReturnsBuildingStatus verifies that understand returns
// a JSON building-status response (and does not synchronously parse the repo)
// when the AGE graph is not yet fresh and the source is remote.
func TestUnderstand_ColdGraph_ReturnsBuildingStatus(t *testing.T) {
	origCacheStatus := ageGraphCacheStatus
	origIndexRepo := ageGraphIndexRepo
	origMemGuard := ageGraphMemGuardWatchdog
	defer func() {
		ageGraphCacheStatus = origCacheStatus
		ageGraphIndexRepo = origIndexRepo
		ageGraphMemGuardWatchdog = origMemGuard
	}()

	ageGraphCacheStatus = func(context.Context, *codegraph.Store, string) (bool, error) { return false, nil }
	ageGraphIndexRepo = func(context.Context, *codegraph.Store, string, bool, codegraph.IndexConfig) (*codegraph.GraphMeta, error) {
		return nil, nil
	}
	ageGraphMemGuardWatchdog = func(context.Context, context.CancelFunc) {}

	// Create a local checkout that resolveRoot will match for a remote slug.
	checkouts := t.TempDir()
	repoName := "testrepo"
	repoDir := filepath.Join(checkouts, repoName)
	if err := exec.Command("git", "init", repoDir).Run(); err != nil {
		t.Fatalf("git init: %v", err)
	}
	if err := exec.Command("git", "-C", repoDir, "remote", "add", "origin", "https://github.com/acme/"+repoName+".git").Run(); err != nil {
		t.Fatalf("git remote add: %v", err)
	}

	input := UnderstandInput{Repo: "acme/testrepo", Symbol: "Foo"}
	deps := analyze.Deps{LocalRepoDirs: []string{checkouts}}
	graphStore := &codegraph.Store{}

	res, err := handleUnderstand(context.Background(), input, deps, nil, graphStore, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil {
		t.Fatal("expected non-nil result")
	}
	if res.IsError {
		t.Fatalf("expected non-error status response, got error: %s", textContentOf(t, res))
	}

	text := textContentOf(t, res)
	var status understandStatusResponse
	if err := json.Unmarshal([]byte(text), &status); err != nil {
		t.Fatalf("expected JSON status, got %q: %v", text, err)
	}
	if status.Status != "building" {
		t.Errorf("expected status 'building', got %q", status.Status)
	}
	if !strings.Contains(status.Message, "code_search") || !strings.Contains(status.Message, "Foo") {
		t.Errorf("missing immediate alternative: %s", status.Message)
	}
	if !strings.Contains(status.Message, "retry") {
		t.Errorf("expected retry hint in message, got %q", status.Message)
	}
	if status.Repo != input.Repo {
		t.Errorf("expected repo %q, got %q", input.Repo, status.Repo)
	}
	if status.Symbol != "Foo" {
		t.Errorf("expected symbol %q, got %q", "Foo", status.Symbol)
	}
}

// TestUnderstand_ColdLocalGraph_DoesNotGate verifies that a local cold source
// does NOT short-circuit to "building" — it proceeds to the real build path.
func TestUnderstand_ColdLocalGraph_DoesNotGate(t *testing.T) {
	origCacheStatus := ageGraphCacheStatus
	origBuildFromRepo := understandBuildFromRepo
	defer func() {
		ageGraphCacheStatus = origCacheStatus
		understandBuildFromRepo = origBuildFromRepo
	}()

	ageGraphCacheStatus = func(context.Context, *codegraph.Store, string) (bool, error) { return false, nil }
	understandBuildFromRepo = func(_ context.Context, input callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		cg := &callgraph.CallGraph{
			Symbols: []*parser.Symbol{makeTestSym("Foo", filepath.Join(input.Root, "foo.go"))},
			Tier:    "basic",
		}
		return cg, nil
	}

	root := t.TempDir()
	input := UnderstandInput{Repo: root, Symbol: "Foo"}
	deps := analyze.Deps{}
	// graphStore is nil for the local path: the AGE gate must be skipped entirely,
	// and a nil store must not be dereferenced on the BuildFromRepo path.
	var graphStore *codegraph.Store

	res, err := handleUnderstand(context.Background(), input, deps, nil, graphStore, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil {
		t.Fatal("expected non-nil result")
	}
	if res.IsError {
		t.Fatalf("expected success, got error: %s", textContentOf(t, res))
	}

	text := textContentOf(t, res)
	// The success response must NOT be the building-status short-circuit.
	if strings.Contains(text, `"status":"building"`) {
		t.Fatalf("local cold source was gated: got building status response: %s", text)
	}

	var status understandStatusResponse
	if err := json.Unmarshal([]byte(text), &status); err == nil && status.Status == "building" {
		t.Fatalf("local cold source was gated: status=%q", status.Status)
	}

	var result struct {
		Symbol struct {
			Name string `json:"name"`
		} `json:"symbol"`
	}
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		t.Fatalf("expected JSON result, got %q: %v", text, err)
	}
	if result.Symbol.Name != "Foo" {
		t.Errorf("expected symbol Foo, got %q", result.Symbol.Name)
	}
}

// TestUnderstand_ColdGoTypes_WarmingNoteInResponse verifies that when
// BuildFromRepo returns a CallGraph with Warm=WarmPending (go/types enrichment
// is warming in the background), the understand response carries a
// "type-aware enrichment is warming, retry" note so the agent knows to retry
// for the enhanced tier. On the warm path (Warm=WarmNone), the note must NOT
// appear — and on WarmFailed it must be the honest "unavailable" note,
// not "retry" (issue #738.1).
func TestUnderstand_WarmingNote_DegradedPathOnly(t *testing.T) {
	origBuildFromRepo := understandBuildFromRepo
	defer func() { understandBuildFromRepo = origBuildFromRepo }()

	// Degraded path: WarmPending — the retry note MUST appear.
	understandBuildFromRepo = func(_ context.Context, input callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{
			Symbols: []*parser.Symbol{makeTestSym("Foo", filepath.Join(input.Root, "foo.go"))},
			Tier:    "basic",
			Warm:    callgraph.WarmPending,
		}, nil
	}

	root := t.TempDir()
	input := UnderstandInput{Repo: root, Symbol: "Foo"}
	deps := analyze.Deps{}

	res, err := handleUnderstand(context.Background(), input, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("expected non-error result, got: %+v", res)
	}

	text := textContentOf(t, res)
	if !strings.Contains(text, "type-aware enrichment is warming") || !strings.Contains(text, "retry") {
		t.Errorf("degraded path: expected warming+retry note in response, got: %s", text)
	}

	// Warm path: WarmNone — the note must NOT appear.
	understandBuildFromRepo = func(_ context.Context, input callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{
			Symbols: []*parser.Symbol{makeTestSym("Foo", filepath.Join(input.Root, "foo.go"))},
			Tier:    "enhanced",
		}, nil
	}

	resWarm, err := handleUnderstand(context.Background(), input, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resWarm == nil || resWarm.IsError {
		t.Fatalf("expected non-error result, got: %+v", resWarm)
	}

	textWarm := textContentOf(t, resWarm)
	if strings.Contains(textWarm, "type-aware enrichment") {
		t.Errorf("warm path: expected NO warm note, got: %s", textWarm)
	}

	// Failed path: WarmFailed — honest "unavailable" note, NO retry hint.
	understandBuildFromRepo = func(_ context.Context, input callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{
			Symbols: []*parser.Symbol{makeTestSym("Foo", filepath.Join(input.Root, "foo.go"))},
			Tier:    "basic",
			Warm:    callgraph.WarmFailed,
		}, nil
	}

	resFailed, err := handleUnderstand(context.Background(), input, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resFailed == nil || resFailed.IsError {
		t.Fatalf("expected non-error result, got: %+v", resFailed)
	}

	textFailed := textContentOf(t, resFailed)
	if !strings.Contains(textFailed, "type-aware enrichment is unavailable") {
		t.Errorf("failed path: expected the unavailable note, got: %s", textFailed)
	}
	if strings.Contains(textFailed, "retry for the enhanced tier") {
		t.Errorf("failed path: retry hint must NOT appear — the warm failed durably, got: %s", textFailed)
	}
}

const pyTierNoteText = "python: no typed resolution"

// pyUnderstand runs handleUnderstand over a one-symbol Python graph built with
// the given tier/backend/warm state and returns the response text.
func pyUnderstand(t *testing.T, tier, backend string, warm callgraph.WarmState, compact bool) string {
	t.Helper()
	orig := understandBuildFromRepo
	defer func() { understandBuildFromRepo = orig }()
	understandBuildFromRepo = func(_ context.Context, input callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		sym := makeTestSym("dumps", filepath.Join(input.Root, "app.py"))
		sym.Language = "python"
		return &callgraph.CallGraph{Symbols: []*parser.Symbol{sym}, Tier: tier, Backend: backend, Warm: warm}, nil
	}
	res, err := handleUnderstand(context.Background(),
		UnderstandInput{Repo: t.TempDir(), Symbol: "dumps", Compact: compact}, analyze.Deps{}, nil, nil, "")
	if err != nil || res == nil || res.IsError {
		t.Fatalf("handleUnderstand: res=%+v err=%v", res, err)
	}
	return textContentOf(t, res)
}

// TestUnderstand_PythonTierNote pins #968: a Python symbol answered from the
// tree-sitter tier says so (default and compact), and never carries the Go-only
// go/types warm-up note even when a Go module in the same repo is warming.
func TestUnderstand_PythonTierNote(t *testing.T) {
	for _, compact := range []bool{false, true} {
		// basic tier, mixed repo whose Go module is still warming: Python note
		// only, no go/types text.
		text := pyUnderstand(t, "basic", callgraph.BackendTreeSitter, callgraph.WarmPending, compact)
		if !strings.Contains(text, pyTierNoteText) {
			t.Errorf("compact=%v basic: want python tier note, got: %s", compact, text)
		}
		if strings.Contains(text, "type-aware enrichment") || strings.Contains(text, "go/types") {
			t.Errorf("compact=%v basic: go/types note leaked into a Python answer: %s", compact, text)
		}
		// go/types-enhanced graph: Python calls are still untyped.
		if text := pyUnderstand(t, "enhanced", callgraph.BackendGoTypes, callgraph.WarmNone, compact); !strings.Contains(text, pyTierNoteText) {
			t.Errorf("compact=%v go/types tier: want python tier note, got: %s", compact, text)
		}
		// SCIP-enhanced graph: typed edges exist, no note.
		if text := pyUnderstand(t, "enhanced", callgraph.BackendSCIP, callgraph.WarmNone, compact); strings.Contains(text, pyTierNoteText) {
			t.Errorf("compact=%v scip tier: unexpected python tier note: %s", compact, text)
		}
	}
}

// TestUnderstand_PythonTierNoteSurvivesLadder pins that the note leads every
// rung of both ladders, including the 100-byte minimal rung.
func TestUnderstand_PythonTierNoteSurvivesLadder(t *testing.T) {
	long := strings.Repeat("an unrelated and rather long warning ", 6)
	for _, compact := range []bool{false, true} {
		result := &compound.UnderstandResult{
			Symbol:   compound.SymbolInfo{Name: "dumps", Kind: "function", File: "app.py", StartLine: 1},
			Tier:     "basic",
			Warnings: []string{callgraph.PythonTierNote(&callgraph.CallGraph{Tier: "basic"}), long, long},
		}
		for _, rung := range pickUnderstandLadder(compact, result, "", callgraph.WarmNone) {
			if body := rung.Render(); !strings.Contains(body, pyTierNoteText) {
				t.Errorf("compact=%v rung %s dropped the python note: %s", compact, rung.Name, body)
			}
		}
	}
}

func TestUnderstandLookupRecovery(t *testing.T) {
	root := t.TempDir()
	orig := understandBuildFromRepo
	defer func() { understandBuildFromRepo = orig }()
	understandBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		sym := makeTestSym("Save", filepath.Join(root, "pkg", "store.go"))
		sym.Kind, sym.Receiver = parser.KindMethod, "Store"
		typ := makeTestSym("Store", sym.File)
		typ.Kind = parser.KindClass
		return &callgraph.CallGraph{Symbols: []*parser.Symbol{sym, typ}}, nil
	}
	for _, tc := range []struct{ symbol, focus, hint string }{
		{"Other.Save", "", "Store.Save"},
		{"Store.Save", "wrong", "pkg/store.go"},
		{"Store", "", "symbol_search"},
		{"Missing", "", "not found"},
	} {
		ctx := seedProvenanceSlot(t.Context())
		res, err := handleUnderstand(ctx, UnderstandInput{Repo: root, Symbol: tc.symbol, Focus: tc.focus, Compact: true}, analyze.Deps{}, nil, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		var doc struct{ Error string }
		body := textContentOf(t, res)
		if json.Unmarshal([]byte(body), &doc) != nil || !strings.Contains(doc.Error, tc.hint) || strings.Contains(body, root) || !jsonDocumentDeclared(ctx) {
			t.Errorf("%s: expected JSON recovery hint %q, got %s", tc.symbol, tc.hint, body)
		}
	}
}

func TestFilterByFocusFileBoundary(t *testing.T) {
	syms := []*parser.Symbol{makeTestSym("Save", "/repo/backup_store.go"), makeTestSym("Save", "/repo/pkg/store.go")}
	got := filterByFocus(syms, "store.go")
	if len(got) != 1 || got[0] != syms[1] {
		t.Fatalf("file focus matched %d declarations", len(got))
	}
}
