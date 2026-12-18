package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/llm"
	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- impact_analysis ladder tests (#685 part 3) ---
//
// Each test drives the REAL handleImpact path via the impactBuildFromRepo
// test seam (returns a large fake CallGraph without a live repo parse). The
// assertions are falsifiable: remove the ladder wiring from handleImpact
// and the parse test goes RED (json.Unmarshal errors on the hard-truncated
// fragment).

// longImpactPath builds a long file path string that inflates the JSON
// rendering past DefaultBudget when many callers carry it.
func longImpactPath(prefix string, i int) string {
	return fmt.Sprintf("src/pkg/very/deeply/nested/%s/path/that/is/long/enough/to/overflow/the/budget/when/many/callers/carry/it/file_%d.go", prefix, i)
}

// buildLargeImpactCallGraph builds a CallGraph with 1 target symbol "Foo"
// that has 30 direct callers, each with a long file path. The full
// impactOutput JSON overflows DefaultBudget (~12K); the counts rendering is
// tiny (~200 bytes).
func buildLargeImpactCallGraph(root string) *callgraph.CallGraph {
	target := &parser.Symbol{
		Name:      "Foo",
		Kind:      parser.KindFunction,
		File:      root + "/src/pkg/handler.go",
		StartLine: 1,
		EndLine:   100,
	}

	symbols := []*parser.Symbol{target}
	var edges []callgraph.CallEdge

	// 30 direct callers: each calls Foo directly.
	for i := 0; i < 30; i++ {
		caller := &parser.Symbol{
			Name:      fmt.Sprintf("caller_%02d_with_a_long_name_to_inflate_json_output", i),
			Kind:      parser.KindFunction,
			File:      longImpactPath("callers", i),
			StartLine: uint32(i*10 + 1),
		}
		symbols = append(symbols, caller)
		edges = append(edges, callgraph.CallEdge{
			Caller:     caller,
			Callee:     target,
			CalleeName: target.Name,
			Line:       uint32(i + 5),
		})
	}

	return &callgraph.CallGraph{
		Edges:   edges,
		Symbols: symbols,
		Tier:    "basic",
	}
}

// setupImpactBuildSeam overrides the impactBuildFromRepo seam to return the
// given CallGraph, so handleImpact skips the real repo parse.
// Returns a cleanup func.
func setupImpactBuildSeam(t *testing.T, cg *callgraph.CallGraph) func() {
	t.Helper()
	orig := impactBuildFromRepo
	impactBuildFromRepo = func(_ context.Context, _ callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return cg, nil
	}
	return func() { impactBuildFromRepo = orig }
}

// impactResultText extracts the first TextContent block.
func impactResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil {
		t.Fatal("nil result")
	}
	if res.IsError {
		if len(res.Content) > 0 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				t.Fatalf("unexpected error result: %s", tc.Text)
			}
		}
		t.Fatalf("unexpected error result: %+v", res)
	}
	if len(res.Content) == 0 {
		t.Fatal("result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content is not TextContent: %T", res.Content[0])
	}
	return tc.Text
}

// parseImpactJSON tries to parse text as any of the impact_analysis ladder
// rung shapes. Returns an error if none parse — the envelope must be valid
// JSON regardless of which rung was chosen. The condensation note and
// file-save pointer are XML-style comments appended AFTER the JSON body
// (matching the XML tools' pattern and appendMetaFooter's precedent); they
// are not part of the JSON structure, so we extract the JSON part before
// the first "<!--" marker before parsing.
func parseImpactJSON(text string) error {
	jsonPart := text
	if idx := strings.Index(text, "<!--"); idx >= 0 {
		jsonPart = text[:idx]
	}
	// Rung 1 / 2: impactOutput (has "direct_callers" array).
	type fullResp struct {
		Symbol        string          `json:"symbol"`
		Found         bool            `json:"found"`
		TotalAffected int             `json:"total_affected"`
		DirectCallers json.RawMessage `json:"direct_callers"`
		BlastRadius   string          `json:"blast_radius"`
	}
	if err := json.Unmarshal([]byte(jsonPart), &fullResp{}); err == nil {
		return nil
	}
	// Rung 3: impactCountsOutput (has "direct_callers_count").
	type countsResp struct {
		Symbol             string `json:"symbol"`
		TotalAffected      int    `json:"total_affected"`
		DirectCallersCount int    `json:"direct_callers_count"`
		BlastRadius        string `json:"blast_radius"`
	}
	if err := json.Unmarshal([]byte(jsonPart), &countsResp{}); err == nil {
		return nil
	}
	// Last resort: check it's at least a valid JSON object.
	var raw map[string]json.RawMessage
	return json.Unmarshal([]byte(jsonPart), &raw)
}

// impactLadderDeps builds analyze.Deps with NoOp LLM (no narrative, no panic).
func impactLadderDeps() analyze.Deps {
	return analyze.Deps{
		LLM:       llm.NoOp{},
		LLMHasKey: false,
	}
}

// TestImpact_LargeResultUnderBudget_IsParseableJSON is THE bug test for
// impact_analysis #685: when the result is too large for the byte budget,
// the agent must still receive a VALID, parseable JSON envelope — not a
// hard-truncated mid-document fragment.
//
// 30 direct callers with long paths → full rendering ~12K (overflows
// DefaultBudget), counts rendering ~200 bytes (fits). The ladder chooses
// rung 3 (counts) — a complete, parseable document.
//
// RED-on-revert: remove the ladder wiring from handleImpact and this test
// goes RED (json.Unmarshal errors on the truncated fragment).
func TestImpact_LargeResultUnderBudget_IsParseableJSON(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeImpactCallGraph(root)
	cleanup := setupImpactBuildSeam(t, cg)
	defer cleanup()

	input := ImpactInput{Repo: root, Symbol: "Foo"}
	deps := impactLadderDeps()

	res, err := handleImpact(context.Background(), input, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact: %v", err)
	}

	// Simulate the addTool wrapper.
	applyBudgetAndTook(res, 5*time.Millisecond, mcpmeta.Envelope{})

	text := impactResultText(t, res)

	if err := parseImpactJSON(text); err != nil {
		t.Fatalf("result must be parseable JSON under budget, got err=%v\ntext (first 400 chars):\n%s",
			err, truncForLog(text, 400))
	}
}

// TestImpact_CeilingHolds verifies the ceiling invariant: the returned body
// fits within the budget and Shape is a no-op.
func TestImpact_CeilingHolds(t *testing.T) {
	deps := impactLadderDeps()

	// Small result: fits rung 1 (no condensation). Ceiling must hold.
	smallRoot := t.TempDir()
	smallTarget := &parser.Symbol{
		Name: "Bar", Kind: parser.KindFunction, File: smallRoot + "/main.go", StartLine: 1, EndLine: 10,
	}
	smallCG := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{smallTarget},
		Tier:    "basic",
	}
	smallCleanup := setupImpactBuildSeam(t, smallCG)
	smallInput := ImpactInput{
		Repo:     smallRoot,
		Symbol:   "Bar",
		MaxBytes: 4096,
	}
	smallRes, err := handleImpact(context.Background(), smallInput, deps, nil, "")
	smallCleanup()
	if err != nil {
		t.Fatalf("handleImpact small: %v", err)
	}
	smallText := impactResultText(t, smallRes)
	smallBudget := mcpmeta.ResolveBudget(4096, mcpmeta.DefaultBudget)
	smallBody := mcpmeta.StripBudgetMarker(smallText)
	if len(smallBody) > smallBudget {
		t.Fatalf("small case: ceiling violated len(body)=%d > budget=%d", len(smallBody), smallBudget)
	}
	if shaped := mcpmeta.Shape(smallBody, smallBudget, ""); shaped != smallBody {
		t.Fatalf("small case: Shape must be a no-op, len=%d shaped=%d", len(smallBody), len(shaped))
	}
	if !mcpmeta.IsShaped(smallText) {
		t.Fatal("small case: max_bytes>0 must produce IsShaped text (marker present)")
	}

	// Large result: condenses. Ceiling must hold against the per-call budget.
	largeRoot := t.TempDir()
	largeCG := buildLargeImpactCallGraph(largeRoot)
	largeCleanup := setupImpactBuildSeam(t, largeCG)
	defer largeCleanup()
	largeInput := ImpactInput{
		Repo:     largeRoot,
		Symbol:   "Foo",
		MaxBytes: 4096,
	}
	largeRes, err := handleImpact(context.Background(), largeInput, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact large: %v", err)
	}
	largeText := impactResultText(t, largeRes)
	largeBudget := mcpmeta.ResolveBudget(4096, mcpmeta.DefaultBudget)
	largeBody := mcpmeta.StripBudgetMarker(largeText)
	if len(largeBody) > largeBudget {
		t.Fatalf("large case: ceiling violated len(body)=%d > budget=%d", len(largeBody), largeBudget)
	}
	if shaped := mcpmeta.Shape(largeBody, largeBudget, ""); shaped != largeBody {
		t.Fatalf("large case: Shape must be a no-op, len=%d shaped=%d", len(largeBody), len(shaped))
	}
	if !mcpmeta.IsShaped(largeText) {
		t.Fatal("large case: max_bytes>0 must produce IsShaped text (marker present)")
	}
}

// TestImpact_CondensationNote_PresentBelowRung1_AbsentOnRung1 verifies that
// the condensation note is present when the ladder condenses (rung > 1) and
// absent when the full rendering fits (rung 1).
func TestImpact_CondensationNote_PresentBelowRung1_AbsentOnRung1(t *testing.T) {
	deps := impactLadderDeps()

	// Small result: fits rung 1 → no condensation note.
	smallRoot := t.TempDir()
	smallTarget := &parser.Symbol{
		Name: "Bar", Kind: parser.KindFunction, File: smallRoot + "/main.go", StartLine: 1, EndLine: 10,
	}
	smallCG := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{smallTarget},
		Tier:    "basic",
	}
	smallCleanup := setupImpactBuildSeam(t, smallCG)
	defer smallCleanup()

	smallRes, err := handleImpact(context.Background(),
		ImpactInput{Repo: smallRoot, Symbol: "Bar"}, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact small: %v", err)
	}
	smallText := impactResultText(t, smallRes)
	if strings.Contains(smallText, "<!-- condensed:") {
		t.Fatalf("rung 1 must NOT carry a condensation note, got (first 200):\n%s", truncForLog(smallText, 200))
	}

	// Large result: condenses → condensation note present.
	largeRoot := t.TempDir()
	largeCG := buildLargeImpactCallGraph(largeRoot)
	largeCleanup := setupImpactBuildSeam(t, largeCG)
	defer largeCleanup()

	largeRes, err := handleImpact(context.Background(),
		ImpactInput{Repo: largeRoot, Symbol: "Foo"}, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact large: %v", err)
	}
	largeText := impactResultText(t, largeRes)
	if !strings.Contains(largeText, "<!-- condensed:") {
		t.Fatalf("condensed rung must carry a condensation note, got (first 200):\n%s", truncForLog(largeText, 200))
	}
}

// TestImpact_MaxBytesSmallerThanDefaultHonoured verifies that an explicit
// max_bytes smaller than DefaultBudget is honoured — the ladder fits that
// budget, not 8192.
func TestImpact_MaxBytesSmallerThanDefaultHonoured(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeImpactCallGraph(root)
	cleanup := setupImpactBuildSeam(t, cg)
	defer cleanup()

	input := ImpactInput{
		Repo:     root,
		Symbol:   "Foo",
		MaxBytes: 2048,
	}
	deps := impactLadderDeps()
	res, err := handleImpact(context.Background(), input, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact: %v", err)
	}
	text := impactResultText(t, res)
	body := mcpmeta.StripBudgetMarker(text)

	// The body must fit within the resolved budget (2048), NOT DefaultBudget.
	budget := mcpmeta.ResolveBudget(2048, mcpmeta.DefaultBudget)
	if len(body) > budget {
		t.Fatalf("max_bytes=2048 must be honoured: len(body)=%d > budget=%d\n(first 200):\n%s",
			len(body), budget, truncForLog(body, 200))
	}
	// And it must still parse as valid JSON.
	if err := parseImpactJSON(body); err != nil {
		t.Fatalf("result must be parseable JSON under max_bytes, got err=%v\ntext (first 400):\n%s",
			err, truncForLog(body, 400))
	}
}

// TestImpact_LargeResultWithOutputDir_FileSaved verifies the file-save
// escape hatch via the HANDLER path (handleImpact with outputDir threaded
// through): when outputDir is set and the ladder condenses, the full
// rendering is persisted to a file and the returned text references it.
//
// RED-on-revert: revert handleImpact's renderLadder call to pass "" for
// outputDir and this test goes RED (no "saved to:" pointer in the body).
func TestImpact_LargeResultWithOutputDir_FileSaved(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeImpactCallGraph(root)
	cleanup := setupImpactBuildSeam(t, cg)
	defer cleanup()

	outputDir := t.TempDir()
	input := ImpactInput{Repo: root, Symbol: "Foo"}
	deps := impactLadderDeps()

	res, err := handleImpact(context.Background(), input, deps, nil, outputDir)
	if err != nil {
		t.Fatalf("handleImpact: %v", err)
	}
	text := impactResultText(t, res)

	// 1. The returned text must reference the saved file.
	if !strings.Contains(text, "full-result:") || !strings.Contains(text, "saved to:") {
		t.Fatalf("returned text must reference the saved file, got (first 400 chars):\n%s", truncForLog(text, 400))
	}

	// 2. Extract the file path.
	pathStart := strings.Index(text, "saved to: ")
	if pathStart < 0 {
		t.Fatal("cannot find 'saved to:' in pointer")
	}
	pathStart += len("saved to: ")
	pathEnd := strings.Index(text[pathStart:], " —")
	if pathEnd < 0 {
		t.Fatal("cannot find end of path in pointer")
	}
	savedPath := text[pathStart : pathStart+pathEnd]

	// 3. The file MUST exist with the full rendering.
	fileContent, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("saved file must exist and be readable: %s", err)
	}
	// The saved file is the full impactOutput JSON. Parse it and verify
	// it has the direct_callers array (the full rung, not a condensed rung).
	var fullResp struct {
		DirectCallers []json.RawMessage `json:"direct_callers"`
	}
	if err := json.Unmarshal(fileContent, &fullResp); err != nil {
		t.Fatalf("saved file must be parseable JSON: %v\n(first 400 chars):\n%s", err, truncForLog(string(fileContent), 400))
	}
	if len(fullResp.DirectCallers) <= 0 {
		t.Fatalf("saved file must contain the full result with direct_callers, got %d", len(fullResp.DirectCallers))
	}

	// 4. The inline body must be valid, parseable JSON (the condensed rung).
	if err := parseImpactJSON(text); err != nil {
		t.Fatalf("inline body must be parseable JSON: %v\n(first 400 chars):\n%s", err, truncForLog(text, 400))
	}

	// 5. Ceiling must hold.
	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("ceiling violated: len(text)=%d > DefaultBudget=%d", len(text), mcpmeta.DefaultBudget)
	}
}

// TestImpact_Rung1Fits_RendersExactlyOne proves laziness at the adoption
// site: when the result fits rung 1 (the common case), EXACTLY ONE rung
// rendering is computed — not every rung. The spy (impactFormatCount) is
// incremented inside each formatImpact* function; if the eager-render form
// comes back (pre-computing all three renderings before the ladder runs),
// the count is 3 and this test goes RED.
//
// RED-on-revert: move the formatImpact* calls back out of the closures
// (eager pre-rendering) and the count jumps to 3 → RED.
func TestImpact_Rung1Fits_RendersExactlyOne(t *testing.T) {
	root := t.TempDir()
	target := &parser.Symbol{
		Name: "Bar", Kind: parser.KindFunction, File: root + "/main.go", StartLine: 1, EndLine: 10,
	}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target},
		Tier:    "basic",
	}
	cleanup := setupImpactBuildSeam(t, cg)
	defer cleanup()

	input := ImpactInput{Repo: root, Symbol: "Bar"}
	deps := impactLadderDeps()

	var count int64
	impactFormatCount = &count
	defer func() { impactFormatCount = nil }()

	_, err := handleImpact(context.Background(), input, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact: %v", err)
	}

	// Spy-wiring check: count == 0 means the spy was never incremented,
	// proving nothing (a broken spy passes the laziness check vacuously).
	if count == 0 {
		t.Fatal("spy never incremented — impactFormatCount not wired to formatImpact* functions")
	}
	// Laziness check: exactly one render for a rung-1-fits result.
	if count != 1 {
		t.Fatalf("rung-1-fits case must render EXACTLY ONE rung, got %d (eager-render regression)", count)
	}
}

// stubNarrativeLLM is a stub llm.Completer that returns a fixed narrative
// string. It lets the impact rung-2 test populate the Narrative field (which
// NoOp leaves empty) without a live LLM, driving the real generateNarrative
// → handleImpact path.
type stubNarrativeLLM struct{ narrative string }

func (s stubNarrativeLLM) Complete(_ context.Context, _, _ string, _ ...llm.ChatOption) (string, error) {
	return s.narrative, nil
}

// buildSmallImpactCallGraph builds a CallGraph with 1 target "Foo" and a FEW
// direct callers with SHORT paths — small enough that rung 2 (no narrative)
// fits DefaultBudget. The narrative (injected via the stub LLM) is what
// overflows rung 1 — so rung 2 is the rung that fits, not rung 3.
func buildSmallImpactCallGraph(root string) *callgraph.CallGraph {
	target := &parser.Symbol{
		Name: "Foo", Kind: parser.KindFunction, File: root + "/src/handler.go",
		StartLine: 1, EndLine: 40,
	}
	symbols := []*parser.Symbol{target}
	var edges []callgraph.CallEdge
	for i := 0; i < 3; i++ {
		caller := &parser.Symbol{
			Name: fmt.Sprintf("caller_%d", i), Kind: parser.KindFunction,
			File: fmt.Sprintf("%s/src/caller_%d.go", root, i), StartLine: uint32(i*10 + 1),
		}
		symbols = append(symbols, caller)
		edges = append(edges, callgraph.CallEdge{
			Caller: caller, Callee: target, CalleeName: target.Name, Line: uint32(i + 5),
		})
	}
	return &callgraph.CallGraph{Edges: edges, Symbols: symbols, Tier: "basic"}
}

// TestImpact_Rung2DropsNarrative_IsRung2ValidSmaller pins the MIDDLE rung of
// the impact_analysis ladder (#685 part 3, round 2). The pre-existing
// fixture (impactLadderDeps) wires a NoOp LLM, so generateNarrative returns
// "" and rung 2 (no-narrative) renders byte-for-byte identical to rung 1,
// overflowed again, and the ladder fell through to rung 3 — nothing asserted
// rung 2 was ever reached, valid in isolation, or saved any bytes.
//
// This test wires a stub LLM that returns a ~10K-char narrative, sized so
// rung 1 (topology + narrative) overflows DefaultBudget (8192) and rung 2
// (topology only) fits. Then asserts:
//  1. the rendering is rung 2 (direct_callers present, narrative absent,
//     direct_callers_count absent) — NOT rung 1 and NOT rung 3;
//  2. it is valid, parseable JSON on its own;
//  3. it carries the condensation note and the note names the rung (HOW);
//  4. it is strictly smaller than rung 1's rendering for the same input.
//
// RED-on-revert: make rung 2 stop dropping the narrative (render
// byte-identical to rung 1) and assertion 4 goes RED — a rung that saves
// nothing is not a rung. Force the ladder to a different rung and assertion
// 1 goes RED.
func TestImpact_Rung2DropsNarrative_IsRung2ValidSmaller(t *testing.T) {
	root := t.TempDir()
	cg := buildSmallImpactCallGraph(root)
	cleanup := setupImpactBuildSeam(t, cg)
	defer cleanup()

	// ~10K-char narrative: rung 1 (topology ~1K + narrative ~10K) ≈ 11K,
	// well over DefaultBudget (8192); rung 2 (topology ~1K) fits easily.
	// The narrative is large (not tuned to fit MaxBudget=9000) because rung 1
	// is rendered directly via formatImpactFull for the size comparison —
	// MaxBudget caps the per-call budget above DefaultBudget, so no MaxBytes
	// override can make the ladder return rung 1 for a result this large.
	narrative := strings.Repeat("impact-narrative-prose-", 435)
	stubLLM := stubNarrativeLLM{narrative: narrative}
	deps := analyze.Deps{LLM: stubLLM, LLMHasKey: true}

	// Rung 2: default budget → rung 1 (with narrative) overflows, rung 2 fits.
	rung2Res, err := handleImpact(context.Background(),
		ImpactInput{Repo: root, Symbol: "Foo"}, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact rung2: %v", err)
	}
	rung2Text := impactResultText(t, rung2Res)
	rung2JSON := strings.TrimSpace(jsonBodyOf(rung2Text))

	// 1. Rung 2 reached: has "direct_callers" (rung 1 or 2), no "narrative"
	//    (not rung 1), no "direct_callers_count" (not rung 3).
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rung2JSON), &keys); err != nil {
		t.Fatalf("rung 2 must be valid JSON: %v\n(first 400):\n%s", err, truncForLog(rung2JSON, 400))
	}
	if _, ok := keys["direct_callers"]; !ok {
		t.Fatalf("rung 2 must carry the direct_callers array (rung 1 or 2 shape), got keys present: %v", mapKeys(keys))
	}
	if _, ok := keys["narrative"]; ok {
		t.Fatal("rung 2 must NOT carry narrative — that is rung 1's LLM prose, dropped at rung 2")
	}
	if _, ok := keys["direct_callers_count"]; ok {
		t.Fatal("rung 2 must NOT carry direct_callers_count — that is the rung 3 shape")
	}

	// 2. Valid, parseable JSON on its own (ladder-shape agnostic).
	if err := parseImpactJSON(rung2Text); err != nil {
		t.Fatalf("rung 2 must be parseable JSON: %v\n(first 400):\n%s", err, truncForLog(rung2Text, 400))
	}

	// 3. Condensation note present and names the rung (HOW it was shortened).
	if !strings.Contains(rung2Text, "<!-- condensed:") {
		t.Fatalf("rung 2 must carry a condensation note, got (first 200):\n%s", truncForLog(rung2Text, 200))
	}
	if !strings.Contains(rung2Text, "no-narrative") {
		t.Fatalf("condensation note must name the rung (no-narrative = HOW), got (first 300):\n%s", truncForLog(rung2Text, 300))
	}

	// 4. Strictly smaller than rung 1's rendering for the same input. Rung 1
	//    is the exact function the ladder calls (formatImpactFull); we
	//    reconstruct the output handleImpact would build (impact.Analyze +
	//    the stub narrative) and invoke it directly, because MaxBudget (9000)
	//    caps the per-call budget above DefaultBudget — no MaxBytes override
	//    can make the ladder return rung 1 for an 11K result. The comparison
	//    is about the byte savings of rung 2 vs rung 1, a property of the
	//    rung design.
	impactResult := impact.Analyze(context.Background(), cg, "Foo", impact.Options{
		MaxDepth: defaultImpactDepth, Root: root, Repo: root,
	})
	rung1Output := impactOutput{Result: impactResult, Tier: cg.Tier, Narrative: narrative}
	rung1Text := formatImpactFull(rung1Output)
	rung1JSON := jsonBodyOf(rung1Text)
	if len(rung2JSON) >= len(rung1JSON) {
		t.Fatalf("rung 2 must be STRICTLY smaller than rung 1: len(rung2)=%d >= len(rung1)=%d\nrung2 (first 200): %s\nrung1 (first 200): %s",
			len(rung2JSON), len(rung1JSON), truncForLog(rung2JSON, 200), truncForLog(rung1JSON, 200))
	}
}

// countingNarrativeLLM is a spy llm.Completer that counts Complete calls and
// returns a fixed narrative. It proves whether the LLM narrative was
// generated at all — the #731 laziness property — which a fixed stub cannot
// see (it returns the narrative whether or not the call was wasted).
type countingNarrativeLLM struct {
	calls     int64
	narrative string
}

func (c *countingNarrativeLLM) Complete(_ context.Context, _, _ string, _ ...llm.ChatOption) (string, error) {
	atomic.AddInt64(&c.calls, 1)
	return c.narrative, nil
}

// TestImpact_NarrativeLazy_NotGeneratedWhenProbeOverflows is THE bug test
// for #731: when even the no-narrative rendering overflows the budget, the
// ladder can never choose rung 1 — the narrative would be dropped by rung 2
// no matter what — so the LLM must never be called. Before the fix the
// narrative was generated eagerly before the ladder ran, so a condensed
// answer cost a ~15 s LLM call whose product was thrown away.
//
// RED-on-revert: restore the eager generateNarrative call in handleImpact
// and the spy counts exactly 1 call → RED.
func TestImpact_NarrativeLazy_NotGeneratedWhenProbeOverflows(t *testing.T) {
	root := t.TempDir()
	// 30 direct callers with long paths: the topology ALONE overflows
	// DefaultBudget — no narrative of any size could make rung 1 fit.
	cg := buildLargeImpactCallGraph(root)
	cleanup := setupImpactBuildSeam(t, cg)
	defer cleanup()

	spy := &countingNarrativeLLM{narrative: "probe-wasted-narrative"}
	deps := analyze.Deps{LLM: spy, LLMHasKey: true}

	res, err := handleImpact(context.Background(),
		ImpactInput{Repo: root, Symbol: "Foo"}, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact: %v", err)
	}
	text := impactResultText(t, res)

	// Scenario pin: the test is meaningless unless the ladder actually
	// condensed — that is the case the issue is about.
	if !strings.Contains(text, "<!-- condensed:") {
		t.Fatalf("test requires the condensed path (topology overflows the budget), got (first 200):\n%s",
			truncForLog(text, 200))
	}
	if got := atomic.LoadInt64(&spy.calls); got != 0 {
		t.Fatalf("narrative must NOT be generated when even the no-narrative probe overflows the budget: "+
			"LLM calls=%d — the generated narrative is dropped by rung 2 unread (eager-generation regression, #731)", got)
	}
}

// TestImpact_NarrativeLazy_GeneratedWhenRung1Fits pins the positive half of
// #731: laziness must not starve the common case. When the full rendering
// (topology + narrative) fits the budget, the narrative IS generated,
// exactly once, and lands in the rung-1 response.
func TestImpact_NarrativeLazy_GeneratedWhenRung1Fits(t *testing.T) {
	root := t.TempDir()
	cg := buildSmallImpactCallGraph(root)
	cleanup := setupImpactBuildSeam(t, cg)
	defer cleanup()

	spy := &countingNarrativeLLM{narrative: "a short narrative that fits the budget"}
	deps := analyze.Deps{LLM: spy, LLMHasKey: true}

	res, err := handleImpact(context.Background(),
		ImpactInput{Repo: root, Symbol: "Foo"}, deps, nil, "")
	if err != nil {
		t.Fatalf("handleImpact: %v", err)
	}
	text := impactResultText(t, res)

	if strings.Contains(text, "<!-- condensed:") {
		t.Fatalf("small result must fit rung 1 (no condensation note), got (first 200):\n%s", truncForLog(text, 200))
	}
	var body struct {
		Narrative string `json:"narrative"`
	}
	if err := json.Unmarshal([]byte(jsonBodyOf(text)), &body); err != nil {
		t.Fatalf("rung 1 must be parseable JSON: %v", err)
	}
	if body.Narrative != spy.narrative {
		t.Fatalf("rung-1-fits case must carry the generated narrative, got %q", truncForLog(body.Narrative, 80))
	}
	if got := atomic.LoadInt64(&spy.calls); got != 1 {
		t.Fatalf("narrative must be generated EXACTLY ONCE when rung 1 fits, got %d calls", got)
	}
}

// --- compact opt-in (wave 3) ---

// buildClusteredImpactCallGraph is a realistic graph for "Foo": 12 direct
// callers in 3 files and 6 transitive callers (calling direct callers) in 2
// files, as real code clusters callers by file. The default rendering repeats
// the absolute path, package, confidence and community on every caller;
// compact states each file once.
func buildClusteredImpactCallGraph(root string) *callgraph.CallGraph {
	target := &parser.Symbol{Name: "Foo", Kind: parser.KindFunction, File: root + "/internal/service/core/foo.go", StartLine: 12, EndLine: 80}
	symbols := []*parser.Symbol{target}
	var edges []callgraph.CallEdge
	direct := make([]*parser.Symbol, 12)
	for i := range direct {
		direct[i] = &parser.Symbol{
			Name: fmt.Sprintf("direct%02d", i), Kind: parser.KindFunction,
			File:      fmt.Sprintf("%s/internal/service/handlers/handler_%d.go", root, i%3),
			StartLine: uint32(i*9 + 1),
		}
		symbols = append(symbols, direct[i])
		edges = append(edges, callgraph.CallEdge{Caller: direct[i], Callee: target, CalleeName: target.Name, Line: uint32(i + 3)})
	}
	for i := 0; i < 6; i++ {
		up := &parser.Symbol{
			Name: fmt.Sprintf("route%02d", i), Kind: parser.KindFunction,
			File:      fmt.Sprintf("%s/internal/service/routes/route_%d.go", root, i%2),
			StartLine: uint32(i*7 + 1),
		}
		symbols = append(symbols, up)
		edges = append(edges, callgraph.CallEdge{Caller: up, Callee: direct[i], CalleeName: direct[i].Name, Line: uint32(i + 40)})
	}
	return &callgraph.CallGraph{Edges: edges, Symbols: symbols, Tier: "basic"}
}

func impactOverWire(t *testing.T, args map[string]any, deps analyze.Deps, outputDir string) *mcp.CallToolResult {
	t.Helper()
	return callToolOverWire(t, "impact_analysis", func(ctx context.Context, in ImpactInput) (*mcp.CallToolResult, error) {
		return handleImpact(ctx, in, deps, nil, outputDir)
	}, args)
}

type compactImpactDoc struct {
	Compact          bool     `json:"compact"`
	Tier             string   `json:"tier"`
	Symbol           string   `json:"symbol"`
	Found            bool     `json:"found"`
	BlastRadius      string   `json:"blast_radius"`
	TotalAffected    int      `json:"total_affected"`
	DirectCount      int      `json:"direct_callers_count"`
	TransitiveCount  int      `json:"transitive_callers_count"`
	AffectedPackages []string `json:"affected_packages"`
	Notes            []string `json:"notes"`
	Condensed        string   `json:"condensed"`
	Narrative        string   `json:"narrative"`
	Paging           *struct {
		Offset     int  `json:"offset"`
		Size       int  `json:"size"`
		Total      int  `json:"total"`
		NextOffset *int `json:"next_offset"`
	} `json:"paging"`
	Direct []struct {
		File     string   `json:"file"`
		Refs     []string `json:"refs"`
		Snippets []string `json:"snippets"`
	} `json:"direct_callers"`
	Transitive []struct {
		File     string   `json:"file"`
		Distance int      `json:"distance"`
		Refs     []string `json:"refs"`
	} `json:"transitive_callers"`
}

// TestImpact_Compact_SmallerSameFacts runs the SAME query with and without
// compact over the wire and pins that compact is one JSON document
// (provenance in _meta), is far smaller, names every direct and transitive
// caller (name, file, distance) the default result lists, keeps the totals
// and uses repo-relative paths. Compact makes no LLM call; the default does.
//
// RED-on-revert: drop the compact branch in handleImpact and the compact call
// returns the default document (no "compact" key, no size saving).
func TestImpact_Compact_SmallerSameFacts(t *testing.T) {
	root := t.TempDir()
	defer setupImpactBuildSeam(t, buildClusteredImpactCallGraph(root))()
	llmSpy := &countingNarrativeLLM{narrative: "the narrative"}
	deps := analyze.Deps{LLM: llmSpy, LLMHasKey: true}

	def := textContentOf(t, impactOverWire(t, map[string]any{"repo": root, "symbol": "Foo"}, deps, ""))
	if llmSpy.calls != 1 {
		t.Fatalf("spy not wired: default call made %d LLM calls, want 1", llmSpy.calls)
	}
	res := impactOverWire(t, map[string]any{"repo": root, "symbol": "Foo", "compact": true}, deps, "")
	cmp := textContentOf(t, res)

	if llmSpy.calls != 1 {
		t.Fatalf("compact must make no LLM call, total calls now %d", llmSpy.calls)
	}
	if strings.Contains(def, `"compact"`) {
		t.Fatalf("default must carry no compact marker:\n%s", truncForLog(def, 300))
	}
	if !json.Valid([]byte(cmp)) || strings.Contains(cmp, "<!--") {
		t.Fatalf("compact must be one JSON document:\n%s", truncForLog(cmp, 400))
	}
	if _, ok := res.Meta["provenance"]; !ok {
		t.Fatalf("compact must declare a JSON document so provenance travels in _meta, got %#v", res.Meta)
	}
	if 2*len(cmp) > len(def) {
		t.Fatalf("compact %d bytes must be <= 50%% of default %d bytes", len(cmp), len(def))
	}
	if strings.Contains(cmp, root) {
		t.Fatalf("compact must use repo-relative paths, found the checkout root in:\n%s", cmp)
	}

	var doc compactImpactDoc
	if err := json.Unmarshal([]byte(cmp), &doc); err != nil {
		t.Fatal(err)
	}
	var want compactImpactDoc
	if err := json.Unmarshal([]byte(jsonBodyOf(def)), &want); err != nil {
		t.Fatalf("parse default: %v", err)
	}
	if !doc.Compact || doc.Symbol != "Foo" || !doc.Found || doc.Condensed != "" || doc.Narrative != "" {
		t.Fatalf("compact marker/identity wrong: %+v", doc)
	}
	if doc.Tier != "basic" || doc.BlastRadius == "" || doc.BlastRadius != want.BlastRadius {
		t.Fatalf("tier/blast radius lost: got %q/%q want basic/%q", doc.Tier, doc.BlastRadius, want.BlastRadius)
	}
	if doc.TotalAffected != 18 || doc.DirectCount != 12 || doc.TransitiveCount != 6 || doc.Paging != nil {
		t.Fatalf("totals wrong (want 18 affected, 12 direct, 6 transitive, no paging): %+v", doc)
	}
	// Every default caller (name, file) is in compact, with its distance.
	type key struct {
		name, file string
		dist       int
	}
	wantSet := map[key]bool{}
	var defDoc struct {
		Direct []struct {
			Name, File string
			Distance   int
		} `json:"direct_callers"`
		Transitive []struct {
			Name, File string
			Distance   int
		} `json:"transitive_callers"`
	}
	if err := json.Unmarshal([]byte(jsonBodyOf(def)), &defDoc); err != nil {
		t.Fatal(err)
	}
	for _, c := range append(defDoc.Direct, defDoc.Transitive...) {
		wantSet[key{c.Name, strings.TrimPrefix(c.File, root+"/"), c.Distance}] = true
	}
	gotSet := map[key]bool{}
	name := func(ref string) string { n, _, _ := strings.Cut(ref, ":"); return n }
	for _, g := range doc.Direct {
		for _, r := range g.Refs {
			gotSet[key{name(r), g.File, 1}] = true
		}
	}
	for _, g := range doc.Transitive {
		if g.Distance < 2 {
			t.Fatalf("transitive group %q must carry its distance (>= 2): %+v", g.File, g)
		}
		for _, r := range g.Refs {
			gotSet[key{name(r), g.File, g.Distance}] = true
		}
	}
	if len(wantSet) != 18 || len(gotSet) != 18 {
		t.Fatalf("default lists %d callers, compact %d, want 18/18", len(wantSet), len(gotSet))
	}
	for k := range wantSet {
		if !gotSet[k] {
			t.Errorf("compact lost caller %+v", k)
		}
	}
	// A direct ref carries the call-site line: direct00 calls Foo at line 3.
	found := false
	for _, g := range doc.Direct {
		for _, r := range g.Refs {
			found = found || r == "direct00:3"
		}
	}
	if !found {
		t.Errorf("direct callers must carry name:call_line (direct00:3): %+v", doc.Direct)
	}
}

// TestImpact_Compact_PagingStructured pins that a windowed direct-caller list
// states the window as fields (offset, size, total, next_offset) instead of
// prose, and that totals still count the callers outside the page.
func TestImpact_Compact_PagingStructured(t *testing.T) {
	root := t.TempDir()
	defer setupImpactBuildSeam(t, buildClusteredImpactCallGraph(root))()
	res := impactOverWire(t, map[string]any{"repo": root, "symbol": "Foo", "compact": true, "max_callers": 5, "offset": 2}, analyze.Deps{LLM: llm.NoOp{}}, "")
	var doc compactImpactDoc
	if err := json.Unmarshal([]byte(textContentOf(t, res)), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Paging == nil || doc.Paging.Offset != 2 || doc.Paging.Size != 5 || doc.Paging.Total != 12 ||
		doc.Paging.NextOffset == nil || *doc.Paging.NextOffset != 7 {
		t.Fatalf("paging must be {offset 2, size 5, total 12, next_offset 7}, got %+v", doc.Paging)
	}
	listed := 0
	for _, g := range doc.Direct {
		listed += len(g.Refs)
	}
	if listed != 5 || doc.DirectCount != 5 || doc.TotalAffected != 18 {
		t.Fatalf("page must list 5 callers and keep total_affected 18, got listed=%d direct=%d total=%d", listed, doc.DirectCount, doc.TotalAffected)
	}
}

// TestImpact_Compact_Condensed_CompleteJSONWithSpill pins the compact ladder
// at the wire: a result too big for max_bytes condenses to a complete JSON
// document inside the budget that names the condensation in the body and in
// _meta, keeps the totals and points at the spill file.
func TestImpact_Compact_Condensed_CompleteJSONWithSpill(t *testing.T) {
	root := t.TempDir()
	defer setupImpactBuildSeam(t, buildLargeImpactCallGraph(root))()
	outDir := t.TempDir()
	res := impactOverWire(t, map[string]any{"repo": root, "symbol": "Foo", "compact": true, "max_bytes": 1500}, analyze.Deps{LLM: llm.NoOp{}}, outDir)
	text := textContentOf(t, res)
	if !json.Valid([]byte(text)) || len(text) > 1500 {
		t.Fatalf("condensed compact must be valid JSON within 1500 bytes, got %d:\n%s", len(text), truncForLog(text, 400))
	}
	var doc compactImpactDoc
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.Condensed, "rung ") || doc.TotalAffected != 30 || doc.DirectCount != 30 || doc.Symbol != "Foo" {
		t.Fatalf("condensation/totals wrong: %+v", doc)
	}
	if metaMap(t, res, "condensed")["name"] == nil {
		t.Fatalf("_meta.condensed.name missing: %#v", res.Meta)
	}
	if path, _ := metaMap(t, res, "full_result")["path"].(string); path == "" {
		t.Fatalf("_meta.full_result.path missing: %#v", res.Meta)
	} else if _, err := os.Stat(path); err != nil {
		t.Fatalf("spill file: %v", err)
	}
}

// compactImpactFixture is an impactOutput big enough to need every rung:
// 100 listed direct callers with snippets, 150 transitive, 5 hidden, long
// package names and notes, windowed from a total of 250.
func compactImpactFixture() impactOutput {
	res := &impact.Result{Symbol: strings.Repeat("Receiver.", 20) + "Foo", Found: true,
		TotalAffected: 400, CommunitiesCrossed: 6, BlastRadius: "high", RiskScore: 0.7000000000000001}
	for i := 0; i < 100; i++ {
		res.DirectCallers = append(res.DirectCallers, impact.AffectedSymbol{
			Name: fmt.Sprintf("direct_%03d", i), File: fmt.Sprintf("/repo/internal/pkg_%02d/file_%d.go", i%12, i%5),
			Package: "p", Distance: 1, Confidence: 0.9, CallLine: uint32(i + 1), Snippet: strings.Repeat("snippet line ", 6),
		})
	}
	for i := 0; i < 150; i++ {
		res.TransitiveCallers = append(res.TransitiveCallers, impact.AffectedSymbol{
			Name: fmt.Sprintf("up_%03d", i), File: fmt.Sprintf("/repo/internal/up_%02d/file.go", i%15),
			Distance: 2 + i%3, CallLine: uint32(i + 1),
		})
	}
	for i := 0; i < 5; i++ {
		res.HiddenCallers = append(res.HiddenCallers, impact.HiddenCaller{File: fmt.Sprintf("/repo/cfg/h_%d.yaml", i), Line: i + 1, Text: "handler: Foo"})
	}
	for i := 0; i < 30; i++ {
		res.AffectedPackages = append(res.AffectedPackages, fmt.Sprintf("github.com/example/service/internal/very/long/package/name_%02d", i))
	}
	next := 100
	return impactOutput{Result: res, Tier: "enhanced",
		Notes:  []string{strings.Repeat("a long note about the warm-up state. ", 12), "second note", "third note", "fourth note", "fifth note"},
		Paging: &impactPaging{Offset: 0, Size: 100, Total: 250, NextOffset: &next}}
}

// TestImpact_Compact_EveryRungCompleteJSON walks the budget down from large
// to the 512-byte floor and pins that every compact rung — full, no-snippets,
// direct-page, counts, minimal — is reached, is complete JSON inside its
// budget (also with a long spill directory), and keeps the identity, totals
// and paging.
func TestImpact_Compact_EveryRungCompleteJSON(t *testing.T) {
	out := compactImpactFixture()
	outDir := t.TempDir() + strings.Repeat("/spill-dir", 6)
	seen := map[string]bool{}
	budgets := []int{mcpmeta.MinBudget}
	for b := 60000; b > mcpmeta.MinBudget; b = b*9/10 - 1 {
		budgets = append(budgets, b)
	}
	for _, budget := range budgets {
		body, meta := renderImpactCompact(out, true, "/repo", nil, outDir, budget)
		if !json.Valid([]byte(body)) || len(body) > budget {
			t.Fatalf("budget=%d: want complete JSON within budget, got %d bytes:\n%s", budget, len(body), body)
		}
		var doc compactImpactDoc
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		if !doc.Compact || doc.TotalAffected != 400 || doc.BlastRadius != "high" || doc.Symbol == "" {
			t.Fatalf("budget=%d: identity/totals lost: %s", budget, body)
		}
		if doc.Paging == nil || doc.Paging.Total != 250 || doc.Paging.NextOffset == nil || *doc.Paging.NextOffset != 100 {
			t.Fatalf("budget=%d: paging lost: %s", budget, body)
		}
		name := "full"
		if c, ok := meta["condensed"].(map[string]any); ok {
			name, _ = c["name"].(string)
		}
		seen[name] = true
	}
	for _, name := range []string{"full", "no-snippets", "direct-page", "counts", "minimal"} {
		if !seen[name] {
			t.Errorf("rung %q never reached across the budget sweep: %v", name, seen)
		}
	}
}
