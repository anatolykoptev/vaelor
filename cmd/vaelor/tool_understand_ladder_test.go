package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/graphx"
	"github.com/anatolykoptev/vaelor/internal/learnings"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- understand ladder tests (#685 part 3) ---
//
// Each test drives the REAL handleUnderstand path via the
// understandBuildFromRepo test seam (returns a large fake CallGraph without
// a live repo parse). The assertions are falsifiable: remove the ladder
// wiring from handleUnderstand and the parse test goes RED (json.Unmarshal
// errors on the hard-truncated fragment).

// longPath builds a long file path string of the form
// "src/pkg/very/deeply/nested/path/.../file_N.go" that inflates the JSON
// rendering past DefaultBudget when many callees/callers carry it.
func longPath(prefix string, i int) string {
	return fmt.Sprintf("src/pkg/very/deeply/nested/%s/path/that/is/long/enough/to/overflow/the/budget/when/many/refs/carry/it/file_%d.go", prefix, i)
}

// buildLargeUnderstandCallGraph builds a CallGraph with 1 target symbol
// "Foo" that has 20 callees and 20 callers (IncludeCallers=true), each with
// a long file path. The full UnderstandResult JSON overflows DefaultBudget
// (~12K); the counts rendering is tiny (~200 bytes).
func buildLargeUnderstandCallGraph(root string) *callgraph.CallGraph {
	target := &parser.Symbol{
		Name:      "Foo",
		Kind:      parser.KindFunction,
		File:      root + "/src/pkg/handler.go",
		StartLine: 1,
		EndLine:   100,
	}

	symbols := []*parser.Symbol{target}
	var edges []callgraph.CallEdge

	// 20 callees: Foo calls 20 different functions with long file paths.
	for i := 0; i < 20; i++ {
		callee := &parser.Symbol{
			Name:      fmt.Sprintf("helper_%02d_with_a_long_name_to_inflate_json", i),
			Kind:      parser.KindFunction,
			File:      longPath("callees", i),
			StartLine: uint32(i*10 + 1),
		}
		symbols = append(symbols, callee)
		edges = append(edges, callgraph.CallEdge{
			Caller:     target,
			Callee:     callee,
			CalleeName: callee.Name,
			Line:       uint32(i + 10),
		})
	}

	// 20 callers: 20 different functions call Foo, with long file paths.
	for i := 0; i < 20; i++ {
		caller := &parser.Symbol{
			Name:      fmt.Sprintf("caller_%02d_with_a_long_name_to_inflate_json", i),
			Kind:      parser.KindFunction,
			File:      longPath("callers", i),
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

// setupUnderstandBuildSeam overrides the understandBuildFromRepo seam to
// return the given CallGraph, so handleUnderstand skips the real repo parse.
// Returns a cleanup func.
func setupUnderstandBuildSeam(t *testing.T, cg *callgraph.CallGraph) func() {
	t.Helper()
	orig := understandBuildFromRepo
	understandBuildFromRepo = func(_ context.Context, _ callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return cg, nil
	}
	return func() { understandBuildFromRepo = orig }
}

// understandResultText extracts the first TextContent block.
func understandResultText(t *testing.T, res *mcp.CallToolResult) string {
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

// parseUnderstandJSON tries to parse text as any of the understand ladder
// rung shapes. Returns an error if none parse — the envelope must be valid
// JSON regardless of which rung was chosen. The condensation note and
// file-save pointer are XML-style comments appended AFTER the JSON body
// (matching the XML tools' pattern and appendMetaFooter's precedent); they
// are not part of the JSON structure, so we extract the JSON part before
// the first "<!--" marker before parsing.
func parseUnderstandJSON(text string) error {
	jsonPart := text
	if idx := strings.Index(text, "<!--"); idx >= 0 {
		jsonPart = text[:idx]
	}
	// Rung 1 / 2: UnderstandResult (has "callees" or "callers" array).
	type fullResp struct {
		Symbol  json.RawMessage `json:"symbol"`
		Callees json.RawMessage `json:"callees,omitempty"`
		Callers json.RawMessage `json:"callers,omitempty"`
		Tier    string          `json:"tier"`
	}
	if err := json.Unmarshal([]byte(jsonPart), &fullResp{}); err == nil {
		return nil
	}
	// Rung 3: understandCountsResult (has "callees_count").
	type countsResp struct {
		Symbol       json.RawMessage `json:"symbol"`
		CalleesCount int             `json:"callees_count"`
		CallersCount int             `json:"callers_count"`
		Tier         string          `json:"tier"`
	}
	if err := json.Unmarshal([]byte(jsonPart), &countsResp{}); err == nil {
		return nil
	}
	// Last resort: check it's at least a valid JSON object.
	var raw map[string]json.RawMessage
	return json.Unmarshal([]byte(jsonPart), &raw)
}

// TestUnderstand_LargeResultUnderBudget_IsParseableJSON is THE bug test for
// understand #685: when the result is too large for the byte budget, the
// agent must still receive a VALID, parseable JSON envelope — not a
// hard-truncated mid-document fragment.
//
// 20 callees + 20 callers with long paths → full rendering ~12K (overflows
// DefaultBudget), counts rendering ~200 bytes (fits). The ladder chooses
// rung 3 (counts) — a complete, parseable document.
//
// RED-on-revert: remove the ladder wiring from handleUnderstand and this
// test goes RED (json.Unmarshal errors on the truncated fragment).
func TestUnderstand_LargeResultUnderBudget_IsParseableJSON(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeUnderstandCallGraph(root)
	cleanup := setupUnderstandBuildSeam(t, cg)
	defer cleanup()

	input := UnderstandInput{
		Repo:           root,
		Symbol:         "Foo",
		IncludeCallers: true,
	}
	deps := analyze.Deps{}

	res, err := handleUnderstand(context.Background(), input, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("handleUnderstand: %v", err)
	}

	// Simulate the addTool wrapper.
	applyBudgetAndTook(res, 5*time.Millisecond, mcpmeta.Envelope{})

	text := understandResultText(t, res)

	if err := parseUnderstandJSON(text); err != nil {
		t.Fatalf("result must be parseable JSON under budget, got err=%v\ntext (first 400 chars):\n%s",
			err, truncForLog(text, 400))
	}
}

// TestUnderstand_CeilingHolds verifies the ceiling invariant: the returned
// body fits within the budget and Shape is a no-op.
func TestUnderstand_CeilingHolds(t *testing.T) {
	deps := analyze.Deps{}

	// Small result: fits rung 1 (no condensation). Ceiling must hold.
	smallRoot := t.TempDir()
	smallTarget := &parser.Symbol{
		Name: "Bar", Kind: parser.KindFunction, File: smallRoot + "/main.go", StartLine: 1, EndLine: 10,
	}
	smallCG := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{smallTarget},
		Tier:    "basic",
	}
	smallCleanup := setupUnderstandBuildSeam(t, smallCG)
	smallInput := UnderstandInput{
		Repo:           smallRoot,
		Symbol:         "Bar",
		IncludeCallers: true,
		MaxBytes:       4096,
	}
	smallRes, err := handleUnderstand(context.Background(), smallInput, deps, nil, nil, "")
	smallCleanup()
	if err != nil {
		t.Fatalf("handleUnderstand small: %v", err)
	}
	smallText := understandResultText(t, smallRes)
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
	largeCG := buildLargeUnderstandCallGraph(largeRoot)
	largeCleanup := setupUnderstandBuildSeam(t, largeCG)
	defer largeCleanup()
	largeInput := UnderstandInput{
		Repo:           largeRoot,
		Symbol:         "Foo",
		IncludeCallers: true,
		MaxBytes:       4096,
	}
	largeRes, err := handleUnderstand(context.Background(), largeInput, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("handleUnderstand large: %v", err)
	}
	largeText := understandResultText(t, largeRes)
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

// TestUnderstand_CondensationNote_PresentBelowRung1_AbsentOnRung1 verifies
// that the condensation note is present when the ladder condenses (rung > 1)
// and absent when the full rendering fits (rung 1). The note is a JSON field
// plus _meta.condensed — never an XML comment after the document (#975).
func TestUnderstand_CondensationNote_PresentBelowRung1_AbsentOnRung1(t *testing.T) {
	deps := analyze.Deps{}

	// Small result: fits rung 1 → no condensation note.
	smallRoot := t.TempDir()
	smallTarget := &parser.Symbol{
		Name: "Bar", Kind: parser.KindFunction, File: smallRoot + "/main.go", StartLine: 1, EndLine: 10,
	}
	smallCG := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{smallTarget},
		Tier:    "basic",
	}
	smallCleanup := setupUnderstandBuildSeam(t, smallCG)
	defer smallCleanup()

	smallRes, err := handleUnderstand(context.Background(),
		UnderstandInput{Repo: smallRoot, Symbol: "Bar"}, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("handleUnderstand small: %v", err)
	}
	smallText := understandResultText(t, smallRes)
	if strings.Contains(smallText, `"condensed"`) || smallRes.Meta["condensed"] != nil {
		t.Fatalf("rung 1 must NOT carry a condensation note, got (first 200):\n%s", truncForLog(smallText, 200))
	}

	// Large result: condenses → condensation note present.
	largeRoot := t.TempDir()
	largeCG := buildLargeUnderstandCallGraph(largeRoot)
	largeCleanup := setupUnderstandBuildSeam(t, largeCG)
	defer largeCleanup()

	largeRes, err := handleUnderstand(context.Background(),
		UnderstandInput{Repo: largeRoot, Symbol: "Foo", IncludeCallers: true}, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("handleUnderstand large: %v", err)
	}
	largeText := understandResultText(t, largeRes)
	var doc struct {
		Condensed string `json:"condensed"`
	}
	if err := json.Unmarshal([]byte(largeText), &doc); err != nil || doc.Condensed == "" {
		t.Fatalf("condensed rung must carry a condensed field inside the JSON (err=%v), got (first 200):\n%s", err, truncForLog(largeText, 200))
	}
	if largeRes.Meta["condensed"] == nil {
		t.Fatalf("condensed rung must carry _meta.condensed, got %v", largeRes.Meta)
	}
}

// TestUnderstand_MaxBytesSmallerThanDefaultHonoured verifies that an
// explicit max_bytes smaller than DefaultBudget is honoured — the ladder
// fits that budget, not 8192.
func TestUnderstand_MaxBytesSmallerThanDefaultHonoured(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeUnderstandCallGraph(root)
	cleanup := setupUnderstandBuildSeam(t, cg)
	defer cleanup()

	input := UnderstandInput{
		Repo:           root,
		Symbol:         "Foo",
		IncludeCallers: true,
		MaxBytes:       2048,
	}
	deps := analyze.Deps{}
	res, err := handleUnderstand(context.Background(), input, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("handleUnderstand: %v", err)
	}
	text := understandResultText(t, res)
	body := mcpmeta.StripBudgetMarker(text)

	// The body must fit within the resolved budget (2048), NOT DefaultBudget.
	budget := mcpmeta.ResolveBudget(2048, mcpmeta.DefaultBudget)
	if len(body) > budget {
		t.Fatalf("max_bytes=2048 must be honoured: len(body)=%d > budget=%d\n(first 200):\n%s",
			len(body), budget, truncForLog(body, 200))
	}
	// And it must still parse as valid JSON.
	if err := parseUnderstandJSON(body); err != nil {
		t.Fatalf("result must be parseable JSON under max_bytes, got err=%v\ntext (first 400):\n%s",
			err, truncForLog(body, 400))
	}
}

// TestUnderstand_LargeResultWithOutputDir_FileSaved verifies the file-save
// escape hatch via the HANDLER path (handleUnderstand with outputDir
// threaded through): when outputDir is set and the ladder condenses, the
// full rendering is persisted to a file and the returned text references it.
//
// RED-on-revert: revert handleUnderstand's renderLadder call to pass "" for
// outputDir and this test goes RED (no "saved to:" pointer in the body).
func TestUnderstand_LargeResultWithOutputDir_FileSaved(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeUnderstandCallGraph(root)
	cleanup := setupUnderstandBuildSeam(t, cg)
	defer cleanup()

	outputDir := t.TempDir()
	input := UnderstandInput{
		Repo:           root,
		Symbol:         "Foo",
		IncludeCallers: true,
	}
	deps := analyze.Deps{}

	res, err := handleUnderstand(context.Background(), input, deps, nil, nil, outputDir)
	if err != nil {
		t.Fatalf("handleUnderstand: %v", err)
	}
	text := understandResultText(t, res)

	// 1. The returned JSON must reference the saved file in a field, and the
	// same location must travel in _meta (spill access without the text).
	var inline struct {
		FullResult string `json:"full_result"`
	}
	if err := json.Unmarshal([]byte(text), &inline); err != nil {
		t.Fatalf("returned text must be one JSON document, got err=%v (first 400 chars):\n%s", err, truncForLog(text, 400))
	}
	if !strings.Contains(inline.FullResult, "saved to:") || !strings.Contains(inline.FullResult, "read_output(") {
		t.Fatalf("full_result must name the file and read_output, got %q", inline.FullResult)
	}
	spill, _ := res.Meta["full_result"].(map[string]any)
	metaPath, _ := spill["path"].(string)
	if metaPath == "" {
		t.Fatalf("_meta.full_result.path missing, got %v", res.Meta)
	}

	// 2. Extract the file path from the inline pointer and agree with _meta.
	pathStart := strings.Index(inline.FullResult, "saved to: ")
	if pathStart < 0 {
		t.Fatal("cannot find 'saved to:' in pointer")
	}
	pathStart += len("saved to: ")
	pathEnd := strings.Index(inline.FullResult[pathStart:], " —")
	if pathEnd < 0 {
		t.Fatal("cannot find end of path in pointer")
	}
	savedPath := inline.FullResult[pathStart : pathStart+pathEnd]
	if savedPath != metaPath {
		t.Fatalf("inline path %q and _meta path %q must agree", savedPath, metaPath)
	}

	// 3. The file MUST exist with the full rendering.
	fileContent, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("saved file must exist and be readable: %s", err)
	}
	// The saved file is the full UnderstandResult JSON. Parse it and verify
	// it has the callees array (the full rung, not a condensed rung).
	var fullResp struct {
		Callees []json.RawMessage `json:"callees"`
	}
	if err := json.Unmarshal(fileContent, &fullResp); err != nil {
		t.Fatalf("saved file must be parseable JSON: %v\n(first 400 chars):\n%s", err, truncForLog(string(fileContent), 400))
	}
	if len(fullResp.Callees) <= 0 {
		t.Fatalf("saved file must contain the full result with callees, got %d", len(fullResp.Callees))
	}

	// 4. The inline body must be valid, parseable JSON (the condensed rung).
	if err := parseUnderstandJSON(text); err != nil {
		t.Fatalf("inline body must be parseable JSON: %v\n(first 400 chars):\n%s", err, truncForLog(text, 400))
	}

	// 5. Ceiling must hold.
	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("ceiling violated: len(text)=%d > DefaultBudget=%d", len(text), mcpmeta.DefaultBudget)
	}
}

// TestUnderstand_Rung1Fits_RendersExactlyOne proves laziness at the adoption
// site: when the result fits rung 1 (the common case), EXACTLY ONE rung
// rendering is computed — not all three. The spy (understandFormatCount)
// is incremented inside each formatUnderstand* function; if the eager-render
// form comes back (pre-computing all three renderings before the ladder
// runs), the count is 3 and this test goes RED.
//
// RED-on-revert: move the formatUnderstand* calls back out of the closures
// (eager pre-rendering) and the count jumps to 3 → RED.
func TestUnderstand_Rung1Fits_RendersExactlyOne(t *testing.T) {
	root := t.TempDir()
	target := &parser.Symbol{
		Name: "Bar", Kind: parser.KindFunction, File: root + "/main.go", StartLine: 1, EndLine: 10,
	}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target},
		Tier:    "basic",
	}
	cleanup := setupUnderstandBuildSeam(t, cg)
	defer cleanup()

	input := UnderstandInput{
		Repo:   root,
		Symbol: "Bar",
	}
	deps := analyze.Deps{}

	var count int64
	understandFormatCount = &count
	defer func() { understandFormatCount = nil }()

	_, err := handleUnderstand(context.Background(), input, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("handleUnderstand: %v", err)
	}

	// Spy-wiring check: count == 0 means the spy was never incremented,
	// proving nothing (a broken spy passes the laziness check vacuously).
	if count == 0 {
		t.Fatal("spy never incremented — understandFormatCount not wired to formatUnderstand* functions")
	}
	// Laziness check: exactly one render for a rung-1-fits result.
	if count != 1 {
		t.Fatalf("rung-1-fits case must render EXACTLY ONE rung, got %d (eager-render regression)", count)
	}
}

// jsonBodyOf returns the JSON portion of a ladder rendering — everything
// before the first "<!--" marker (condensation note or meta footer). The
// ladder appends XML-comment trailers after the JSON body, so the JSON part
// is what must be valid/parseable on its own.
func jsonBodyOf(text string) string {
	if idx := strings.Index(text, "<!--"); idx >= 0 {
		return text[:idx]
	}
	return text
}

// buildSmallUnderstandCallGraph builds a CallGraph with 1 target "Foo" and a
// FEW callees/callers with SHORT paths — small enough that rung 2 (no
// enrichment) fits DefaultBudget. The enrichment (prior_learnings /
// graph_signals / tested_by), injected via the understandCompound seam, is
// what overflows rung 1 — so rung 2 is the rung that fits, not rung 3.
func buildSmallUnderstandCallGraph(root string) *callgraph.CallGraph {
	target := &parser.Symbol{
		Name:      "Foo",
		Kind:      parser.KindFunction,
		File:      root + "/src/handler.go",
		StartLine: 1,
		EndLine:   40,
	}
	symbols := []*parser.Symbol{target}
	var edges []callgraph.CallEdge
	for i := 0; i < 3; i++ {
		callee := &parser.Symbol{
			Name:      fmt.Sprintf("helper_%d", i),
			Kind:      parser.KindFunction,
			File:      fmt.Sprintf("%s/src/callee_%d.go", root, i),
			StartLine: uint32(i*10 + 1),
		}
		symbols = append(symbols, callee)
		edges = append(edges, callgraph.CallEdge{
			Caller: target, Callee: callee, CalleeName: callee.Name, Line: uint32(i + 10),
		})
	}
	for i := 0; i < 3; i++ {
		caller := &parser.Symbol{
			Name:      fmt.Sprintf("caller_%d", i),
			Kind:      parser.KindFunction,
			File:      fmt.Sprintf("%s/src/caller_%d.go", root, i),
			StartLine: uint32(i*10 + 1),
		}
		symbols = append(symbols, caller)
		edges = append(edges, callgraph.CallEdge{
			Caller: caller, Callee: target, CalleeName: target.Name, Line: uint32(i + 5),
		})
	}
	return &callgraph.CallGraph{Edges: edges, Symbols: symbols, Tier: "basic"}
}

// buildRung2UnderstandResult builds an UnderstandResult with a SMALL call
// topology (so rung 2 fits) but LARGE enrichment (prior_learnings /
// graph_signals / tested_by) — exactly the fields rung 2 drops. Sized so
// rung 1 (full) overflows DefaultBudget and rung 2 (no-learnings) fits.
//
// Fixture populates:
//   - Callees/Callers: 3 each, short paths (the primary payload, preserved
//     by rung 2).
//   - PriorLearnings: 25 records with ~300-char Note fields (~11K bytes) —
//     the bulk of the overflow.
//   - GraphSignals: Found=true with PageRank/Community/Surprise — the
//     persistent-graph enrichment.
//   - TestedBy: 30 SymbolRefs with ~100-char File paths (~4K bytes).
func buildRung2UnderstandResult(root string) *compound.UnderstandResult {
	result := &compound.UnderstandResult{
		Symbol: compound.SymbolInfo{
			Name: "Foo", Kind: "function", File: root + "/src/handler.go",
			StartLine: 1, EndLine: 40,
		},
		Tier: "basic",
	}
	for i := 0; i < 3; i++ {
		result.Callees = append(result.Callees, compound.CallRef{
			Name: fmt.Sprintf("helper_%d", i), File: fmt.Sprintf("%s/src/callee_%d.go", root, i), Line: uint32(i + 10),
		})
		result.Callers = append(result.Callers, compound.CallRef{
			Name: fmt.Sprintf("caller_%d", i), File: fmt.Sprintf("%s/src/caller_%d.go", root, i), Line: uint32(i + 5),
		})
	}
	// Large prior_learnings — the fields rung 2 drops, sized to overflow rung 1.
	longNote := strings.Repeat("prior-learning-note-content-that-is-long-enough-to-inflate-rung1-", 5)
	for i := 0; i < 25; i++ {
		result.PriorLearnings = append(result.PriorLearnings, learnings.Record{
			Repo:          "owner/repo",
			Symbol:        "Foo",
			RiskLevel:     "high",
			ReviewOutcome: "bad",
			Flag:          "critical",
			Note:          fmt.Sprintf("%s#%d", longNote, i),
			PRURL:         fmt.Sprintf("https://github.com/owner/repo/pull/%d", i+1),
		})
	}
	// Real graph_signals (Found=true so it is NOT omitted by omitempty).
	result.GraphSignals = &graphx.Signals{
		PageRank:  0.42,
		Community: "core",
		Surprise:  0.7,
		Found:     true,
	}
	// Large tested_by — more rung-2-dropped content.
	for i := 0; i < 30; i++ {
		result.TestedBy = append(result.TestedBy, graphx.SymbolRef{
			Name: fmt.Sprintf("TestFoo_case_%d", i),
			File: fmt.Sprintf("src/pkg/very/deeply/nested/test/path/that/is/long/enough/to/inflate/file_%d_test.go", i),
		})
	}
	return result
}

// TestUnderstand_Rung2DropsEnrichment_IsRung2ValidSmaller pins the MIDDLE
// rung of the understand ladder (#685 part 3, round 2). The pre-existing
// fixtures leave prior_learnings/graph_signals/tested_by nil (all omitempty),
// so rung 2 rendered byte-for-byte identical to rung 1, overflowed again,
// and the ladder fell through to rung 3 — nothing asserted rung 2 was ever
// reached, valid in isolation, or saved any bytes.
//
// This test populates exactly the fields rung 2 drops, sized so rung 1
// overflows DefaultBudget and rung 2 fits, then asserts:
//  1. the rendering is rung 2 (callees present, prior_learnings/graph_signals/
//     tested_by absent, callees_count absent) — NOT rung 1 and NOT rung 3;
//  2. it is valid, parseable JSON on its own;
//  3. it carries the condensation note and the note names the rung (HOW);
//  4. it is strictly smaller than rung 1's rendering for the same input.
//
// RED-on-revert: make rung 2 stop dropping its fields (render byte-identical
// to rung 1) and assertion 4 goes RED — a rung that saves nothing is not a
// rung. Force the ladder to a different rung and assertion 1 goes RED.
func TestUnderstand_Rung2DropsEnrichment_IsRung2ValidSmaller(t *testing.T) {
	root := t.TempDir()
	cg := buildSmallUnderstandCallGraph(root)
	cgCleanup := setupUnderstandBuildSeam(t, cg)
	defer cgCleanup()

	richResult := buildRung2UnderstandResult(root)
	origCompound := understandCompound
	understandCompound = func(_ context.Context, _ *parser.Symbol, _ *callgraph.CallGraph, _ compound.UnderstandOpts) *compound.UnderstandResult {
		return richResult
	}
	defer func() { understandCompound = origCompound }()

	deps := analyze.Deps{}

	// Rung 2: default budget. Rung 1 (with enrichment) overflows; rung 2 fits.
	rung2Res, err := handleUnderstand(context.Background(),
		UnderstandInput{Repo: root, Symbol: "Foo", IncludeCallers: true}, deps, nil, nil, "")
	if err != nil {
		t.Fatalf("handleUnderstand rung2: %v", err)
	}
	rung2Text := understandResultText(t, rung2Res)
	rung2JSON := strings.TrimSpace(jsonBodyOf(rung2Text))

	// 1. Rung 2 reached: has "callees" (rung 1 or 2), no enrichment keys
	//    (not rung 1), no "callees_count" (not rung 3).
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rung2JSON), &keys); err != nil {
		t.Fatalf("rung 2 must be valid JSON: %v\n(first 400):\n%s", err, truncForLog(rung2JSON, 400))
	}
	if _, ok := keys["callees"]; !ok {
		t.Fatalf("rung 2 must carry the callees array (rung 1 or 2 shape), got keys present: %v", mapKeys(keys))
	}
	if _, ok := keys["prior_learnings"]; ok {
		t.Fatal("rung 2 must NOT carry prior_learnings — that is rung 1's enrichment, dropped at rung 2")
	}
	if _, ok := keys["graph_signals"]; ok {
		t.Fatal("rung 2 must NOT carry graph_signals — that is rung 1's enrichment, dropped at rung 2")
	}
	if _, ok := keys["tested_by"]; ok {
		t.Fatal("rung 2 must NOT carry tested_by — that is rung 1's enrichment, dropped at rung 2")
	}
	if _, ok := keys["callees_count"]; ok {
		t.Fatal("rung 2 must NOT carry callees_count — that is the rung 3 shape")
	}

	// 2. Valid, parseable JSON on its own (ladder-shape agnostic).
	if err := parseUnderstandJSON(rung2Text); err != nil {
		t.Fatalf("rung 2 must be parseable JSON: %v\n(first 400):\n%s", err, truncForLog(rung2Text, 400))
	}

	// 3. Condensation note present and names the rung (HOW it was shortened).
	if _, ok := keys["condensed"]; !ok {
		t.Fatalf("rung 2 must carry a condensed field, got (first 200):\n%s", truncForLog(rung2Text, 200))
	}
	if !strings.Contains(rung2Text, "no-learnings") {
		t.Fatalf("condensation note must name the rung (no-learnings = HOW), got (first 300):\n%s", truncForLog(rung2Text, 300))
	}

	// 4. Strictly smaller than rung 1's rendering for the same input. Rung 1
	//    is the exact function the ladder calls (formatUnderstandFull); we
	//    invoke it directly because MaxBudget (9000) caps the per-call budget
	//    above DefaultBudget, so no MaxBytes override can make the ladder
	//    return rung 1 for a result this large — the comparison is about the
	//    byte savings of rung 2 vs rung 1, a property of the rung design.
	rung1Text := formatUnderstandFull(richResult)
	rung1JSON := jsonBodyOf(rung1Text)
	if len(rung2JSON) >= len(rung1JSON) {
		t.Fatalf("rung 2 must be STRICTLY smaller than rung 1: len(rung2)=%d >= len(rung1)=%d\nrung2 (first 200): %s\nrung1 (first 200): %s",
			len(rung2JSON), len(rung1JSON), truncForLog(rung2JSON, 200), truncForLog(rung1JSON, 200))
	}
}

// mapKeys returns the sorted keys of m for deterministic fatal messages.
func mapKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// callUnderstandOverWire drives handleUnderstand through the REAL addTool
// wrapper and an in-memory MCP client, so the text and _meta asserted on are
// exactly what a client receives (argnorm, SDK result rebuild and every
// wrapper footer included). A recorded StaleWarning gives the response a
// provenance signal, the footer the wrapper used to append after the JSON.
func callUnderstandOverWire(t *testing.T, input UnderstandInput, outputDir string) *mcp.CallToolResult {
	t.Helper()
	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })

	server := newTestServer(t)
	addTool(server, &mcp.Tool{Name: "understand", Description: "understand wire probe"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in UnderstandInput) (*mcp.CallToolResult, error) {
			recordEnvelope(ctx, mcpmeta.Envelope{StaleWarning: "index is behind the checkout"})
			return handleUnderstand(ctx, in, analyze.Deps{}, nil, nil, outputDir)
		})

	ctx := t.Context()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() { _, _ = server.Connect(ctx, serverTransport, nil) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	args := map[string]any{"repo": input.Repo, "symbol": input.Symbol}
	if input.IncludeCallers {
		args["include_callers"] = true
	}
	if input.Compact {
		args["compact"] = true
	}
	if input.MaxBytes > 0 {
		args["max_bytes"] = input.MaxBytes
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "understand", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	return res
}

// assertCompleteJSONOverWire checks the shape every condensed understand
// response must have at the client: one JSON document, within budget, no
// trailing comment / footer text, tier and counts leading, condensation named
// inside the JSON and in _meta, a took_ms number and the provenance signal in
// _meta. Returns the decoded document for further assertions.
func assertCompleteJSONOverWire(t *testing.T, res *mcp.CallToolResult, budget int) (doc struct {
	Tier         string   `json:"tier"`
	CalleesCount *int     `json:"callees_count"`
	CallersCount *int     `json:"callers_count"`
	Warnings     []string `json:"warnings"`
	Condensed    string   `json:"condensed"`
}) {
	t.Helper()
	text := textContentOf(t, res)
	if !json.Valid([]byte(text)) {
		t.Fatalf("final MCP text must be valid JSON as received, got:\n%s", text)
	}
	if len(text) > budget {
		t.Fatalf("final text must honour the %d-byte budget, got %d bytes:\n%s", budget, len(text), text)
	}
	for _, banned := range []string{"<!--", "took_ms", "[truncated:", "[budget-applied]"} {
		if strings.Contains(text, banned) {
			t.Fatalf("final text must not carry %q:\n%s", banned, text)
		}
	}
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.Tier == "" || doc.CalleesCount == nil || doc.CallersCount == nil {
		t.Fatalf("tier and both counts must survive, got %+v\n%s", doc, text)
	}
	if *doc.CalleesCount != 20 || *doc.CallersCount != 20 {
		t.Fatalf("counts = %d/%d, want 20/20", *doc.CalleesCount, *doc.CallersCount)
	}
	// Tier and counts lead the document, ahead of every free-text field.
	for _, key := range []string{`"symbol"`, `"name"`, `"warnings"`} {
		if i := strings.Index(text, key); i >= 0 && strings.Index(text, `"callers_count"`) > i {
			t.Fatalf("tier/counts must precede %s in the document:\n%s", key, text)
		}
	}
	if doc.Condensed == "" || res.Meta["condensed"] == nil {
		t.Fatalf("a condensed result must say so in the JSON and in _meta, got meta %v:\n%s", res.Meta, text)
	}
	if took, ok := res.Meta["took_ms"].(float64); !ok || took < 1 {
		t.Fatalf("_meta.took_ms must be a number >= 1, got %#v", res.Meta["took_ms"])
	}
	if res.Meta["provenance"] == nil {
		t.Fatalf("_meta.provenance missing (the stale_warning signal): %#v", res.Meta)
	}
	return doc
}

// TestUnderstand_TinyBudget_FinalTextIsCompleteJSON is the #975 item 3 /
// #1143 regression: with include_callers=true and a small max_bytes the text a
// client receives must be ONE complete JSON document that leads with the tier
// and counts and keeps the actionable part of the warm-up warning. Timing,
// the condensation note, the spill pointer and the provenance footer travel
// out of band (_meta, or a JSON field), never as text after the document.
//
// RED-on-revert: before the fix the counts rung carried the full ~250-byte
// WarmNote, the effective budget floored at 512, PickFitting took the cut
// path and sliced the JSON mid-warning, and the wrapper appended
// "<!-- meta -->" and "took_ms=N" after it.
func TestUnderstand_TinyBudget_FinalTextIsCompleteJSON(t *testing.T) {
	for _, withSpill := range []bool{true, false} {
		for _, maxBytes := range []int{512, 600, 1024, 0} {
			t.Run(fmt.Sprintf("spill=%v/max_bytes=%d", withSpill, maxBytes), func(t *testing.T) {
				root := t.TempDir()
				cg := buildLargeUnderstandCallGraph(root)
				cg.Warm = callgraph.WarmPending
				cg.WarmCause = callgraph.WarmCausePriming
				defer setupUnderstandBuildSeam(t, cg)()
				outputDir := ""
				if withSpill {
					outputDir = t.TempDir()
				}

				res := callUnderstandOverWire(t, UnderstandInput{
					Repo: root, Symbol: "Foo", IncludeCallers: true, MaxBytes: maxBytes,
				}, outputDir)
				budget := mcpmeta.ResolveBudget(maxBytes, mcpmeta.DefaultBudget)
				doc := assertCompleteJSONOverWire(t, res, budget)
				if len(doc.Warnings) == 0 || !strings.Contains(doc.Warnings[0], "retry") {
					t.Fatalf("a short warning that still says what to do (retry) must survive, got %q", doc.Warnings)
				}

				if !withSpill {
					if res.Meta["full_result"] != nil {
						t.Fatalf("no outputDir: nothing was spilled, got %v", res.Meta)
					}
					return
				}
				// Spill access survives at every budget through _meta.
				spill, _ := res.Meta["full_result"].(map[string]any)
				name, _ := spill["name"].(string)
				if name == "" {
					t.Fatalf("_meta.full_result.name missing, spill access lost: %#v", res.Meta)
				}
				if _, err := os.Stat(outputDir + "/" + name); err != nil {
					t.Fatalf("spill file named in _meta must exist: %v", err)
				}
			})
		}
	}
}

// TestUnderstand_ManyLongWarnings_MinimalRungStaysValid pushes past the
// counts rung: several long warnings and a long symbol path at the smallest
// budget. The last rung must still be a complete, in-budget JSON document
// with tier, counts and the symbol name — the cut path must be unreachable.
func TestUnderstand_ManyLongWarnings_MinimalRungStaysValid(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeUnderstandCallGraph(root)
	defer setupUnderstandBuildSeam(t, cg)()
	origCompound := understandCompound
	understandCompound = func(ctx context.Context, sym *parser.Symbol, g *callgraph.CallGraph, opts compound.UnderstandOpts) *compound.UnderstandResult {
		r := origCompound(ctx, sym, g, opts)
		for i := 0; i < 6; i++ {
			r.Warnings = append(r.Warnings, fmt.Sprintf("warning %d: %s", i, strings.Repeat("界<&", 60)))
		}
		return r
	}
	defer func() { understandCompound = origCompound }()

	res := callUnderstandOverWire(t, UnderstandInput{
		Repo: root, Symbol: "Foo", IncludeCallers: true, MaxBytes: 512,
	}, t.TempDir())
	doc := assertCompleteJSONOverWire(t, res, 512)
	if !strings.Contains(doc.Condensed, "minimal") {
		t.Fatalf("this fixture must fall through to the minimal rung, got condensed=%q", doc.Condensed)
	}
	if text := textContentOf(t, res); !strings.Contains(text, `"name":"Foo"`) {
		t.Fatalf("the minimal rung must keep the symbol name:\n%s", text)
	}
}

func TestUnderstand_TotalsBeyondPreview(t *testing.T) {
	root := t.TempDir()
	cg := buildLargeUnderstandCallGraph(root)
	target := cg.Symbols[0]
	extra := &parser.Symbol{Name: "Extra", File: "more.go", Kind: parser.KindFunction}
	cg.Symbols = append(cg.Symbols, extra)
	for range 2 {
		cg.Edges = append(cg.Edges, callgraph.CallEdge{Caller: extra, Callee: target, CalleeName: target.Name}, callgraph.CallEdge{Caller: target, Callee: extra, CalleeName: extra.Name})
	}
	defer setupUnderstandBuildSeam(t, cg)()
	for _, budget := range []int{512, 32000} {
		res := callUnderstandOverWire(t, UnderstandInput{Repo: root, Symbol: "Foo", IncludeCallers: true, MaxBytes: budget}, t.TempDir())
		var doc struct {
			CallersCount int                `json:"callers_count"`
			CalleesCount int                `json:"callees_count"`
			Production   int                `json:"production_caller_count"`
			Callers      []compound.CallRef `json:"callers"`
		}
		if err := json.Unmarshal([]byte(textContentOf(t, res)), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.CallersCount != 21 || doc.CalleesCount != 21 || doc.Production != 21 {
			t.Errorf("budget %d: got callers=%d callees=%d production=%d, want 21 each", budget, doc.CallersCount, doc.CalleesCount, doc.Production)
		}
		if budget == 32000 && len(doc.Callers) != 20 {
			t.Errorf("preview has %d entries, want 20", len(doc.Callers))
		}
	}
}

// --- compact opt-in (wave 2) ---

// buildClusteredUnderstandCallGraph is a realistic call graph for "Foo": 20
// callees spread over 4 files and 20 callers spread over 5 files, as real
// code clusters references by file. The default rendering repeats the file
// path on every reference; compact states it once per file.
// Use repository-relative fixture paths so a long temporary directory cannot
// force the default 9000-byte response down to a counts-only rung.
func buildClusteredUnderstandCallGraph() *callgraph.CallGraph {
	target := &parser.Symbol{Name: "Foo", Kind: parser.KindFunction, File: "internal/service/handlers/foo.go", StartLine: 12, EndLine: 80}
	symbols := []*parser.Symbol{target}
	var edges []callgraph.CallEdge
	for i := 0; i < 20; i++ {
		callee := &parser.Symbol{
			Name: fmt.Sprintf("helper%02d", i), Kind: parser.KindFunction,
			File:      fmt.Sprintf("internal/service/helpers/util_%d.go", i%4),
			StartLine: uint32(i*7 + 1),
		}
		symbols = append(symbols, callee)
		edges = append(edges, callgraph.CallEdge{Caller: target, Callee: callee, CalleeName: callee.Name, Line: uint32(i + 20)})
	}
	for i := 0; i < 20; i++ {
		caller := &parser.Symbol{
			Name: fmt.Sprintf("caller%02d", i), Kind: parser.KindFunction,
			File:      fmt.Sprintf("internal/service/routes/route_%d.go", i%5),
			StartLine: uint32(i*9 + 1),
		}
		symbols = append(symbols, caller)
		edges = append(edges, callgraph.CallEdge{Caller: caller, Callee: target, CalleeName: target.Name, Line: uint32(i + 3)})
	}
	return &callgraph.CallGraph{Edges: edges, Symbols: symbols, Tier: "basic"}
}

// compactDoc is the compact understand document as a client reads it.
type compactDoc struct {
	Compact bool   `json:"compact"`
	Tier    string `json:"tier"`
	Callees int    `json:"callees_count"`
	Callers int    `json:"callers_count"`
	Symbol  struct {
		Name string `json:"name"`
		File string `json:"file"`
		Line uint32 `json:"line"`
	} `json:"symbol"`
	CalleeGroups []struct {
		File string   `json:"file"`
		Refs []string `json:"refs"`
	} `json:"callees"`
	CallerGroups []struct {
		File string   `json:"file"`
		Refs []string `json:"refs"`
	} `json:"callers"`
	Warnings []string `json:"warnings"`
}

// TestUnderstand_Compact_SmallerSameFacts runs the SAME query with and
// without compact over the wire and pins that compact (1) is a complete JSON
// document, (2) keeps tier, counts, symbol name/file/line and every caller and
// callee identity (name and line, under its file), (3) is at most 60% of the
// default size, and (4) is opt-in: the default document carries no compact
// marker and keeps its per-reference objects.
//
// RED-on-revert: drop the compact branch in handleUnderstand and the compact
// call returns the default document (no "compact" key, no size saving).
func TestUnderstand_Compact_SmallerSameFacts(t *testing.T) {
	root := t.TempDir()
	cg := buildClusteredUnderstandCallGraph()
	// Keep one absolute path to exercise compact path mapping without
	// multiplying the temporary root across the forty references.
	cg.Symbols[0].File = root + "/" + cg.Symbols[0].File
	defer setupUnderstandBuildSeam(t, cg)()

	in := UnderstandInput{Repo: root, Symbol: "Foo", IncludeCallers: true, MaxBytes: 9000}
	def := textContentOf(t, callUnderstandOverWire(t, in, ""))
	in.Compact = true
	cmp := textContentOf(t, callUnderstandOverWire(t, in, ""))
	t.Logf("same query, no server calls: default=%d bytes compact=%d bytes (%.0f%%)",
		len(def), len(cmp), 100*float64(len(cmp))/float64(len(def)))

	if strings.Contains(def, `"compact"`) {
		t.Fatalf("default output must not change shape:\n%s", def)
	}
	if !json.Valid([]byte(cmp)) {
		t.Fatalf("compact must be one JSON document:\n%s", cmp)
	}
	var doc compactDoc
	if err := json.Unmarshal([]byte(cmp), &doc); err != nil {
		t.Fatalf("unmarshal compact: %v", err)
	}
	if !doc.Compact || doc.Tier != "basic" || doc.Callees != 20 || doc.Callers != 20 {
		t.Fatalf("compact marker/tier/counts wrong: %+v", doc)
	}
	if doc.Symbol.Name != "Foo" || doc.Symbol.Line != 12 || doc.Symbol.File != "internal/service/handlers/foo.go" {
		t.Fatalf("symbol identity lost: %+v", doc.Symbol)
	}

	var defDoc compound.UnderstandResult
	if err := json.Unmarshal([]byte(def), &defDoc); err != nil {
		t.Fatalf("unmarshal default: %v", err)
	}
	have := func(groups []struct {
		File string   `json:"file"`
		Refs []string `json:"refs"`
	}) map[string]bool {
		m := map[string]bool{}
		for _, g := range groups {
			for _, r := range g.Refs {
				m[g.File+"|"+r] = true
			}
		}
		return m
	}
	for _, c := range []struct {
		kind string
		want []compound.CallRef
		got  map[string]bool
	}{{"callees", defDoc.Callees, have(doc.CalleeGroups)}, {"callers", defDoc.Callers, have(doc.CallerGroups)}} {
		if len(c.want) != 20 || len(c.got) != 20 {
			t.Fatalf("%s: default has %d, compact has %d, want 20/20", c.kind, len(c.want), len(c.got))
		}
		for _, r := range c.want {
			if key := fmt.Sprintf("%s|%s:%d", r.File, r.Name, r.Line); !c.got[key] {
				t.Errorf("%s: compact lost %s", c.kind, key)
			}
		}
	}
	if len(cmp)*10 > len(def)*6 {
		t.Fatalf("compact %d bytes must be <= 60%% of default %d bytes", len(cmp), len(def))
	}

	// A path appears once per file, not once per reference.
	if n := strings.Count(cmp, "util_0.go"); n != 1 {
		t.Errorf("util_0.go appears %d times in compact, want 1", n)
	}
}

// TestUnderstand_Compact_TinyBudget_CompleteJSON is the compact twin of the
// #975 tiny-budget regression: at 512 and 600 bytes, with and without a spill
// directory, the compact response is one complete in-budget JSON document that
// leads with tier and counts, keeps the actionable warning, names its rung in
// the JSON and in _meta, and keeps the spill reachable through _meta.
func TestUnderstand_Compact_TinyBudget_CompleteJSON(t *testing.T) {
	t.Run("ambiguous", func(t *testing.T) {
		root := t.TempDir()
		cg := buildClusteredUnderstandCallGraph()
		for _, sym := range cg.Symbols {
			sym.Name = "Foo"
			sym.Receiver = fmt.Sprintf("Receiver%d", sym.StartLine)
		}
		defer setupUnderstandBuildSeam(t, cg)()
		res := callUnderstandOverWire(t, UnderstandInput{Repo: root, Symbol: "Foo", MaxBytes: 512, Compact: true}, "")
		body := textContentOf(t, res)
		var doc struct {
			Total, Omitted int
			Matches        []json.RawMessage
		}
		if len(body) > 512 || json.Unmarshal([]byte(body), &doc) != nil || doc.Total != len(cg.Symbols) || doc.Omitted+len(doc.Matches) != doc.Total || len(doc.Matches) == 0 {
			t.Fatalf("invalid ambiguity page (%d bytes): %.220s", len(body), body)
		}
	})

	for _, withSpill := range []bool{true, false} {
		for _, maxBytes := range []int{512, 600} {
			t.Run(fmt.Sprintf("spill=%v/max_bytes=%d", withSpill, maxBytes), func(t *testing.T) {
				root := t.TempDir()
				cg := buildLargeUnderstandCallGraph(root)
				cg.Warm = callgraph.WarmPending
				cg.WarmCause = callgraph.WarmCausePriming
				defer setupUnderstandBuildSeam(t, cg)()
				outputDir := ""
				if withSpill {
					outputDir = t.TempDir()
				}
				res := callUnderstandOverWire(t, UnderstandInput{
					Repo: root, Symbol: "Foo", IncludeCallers: true, MaxBytes: maxBytes, Compact: true,
				}, outputDir)
				doc := assertCompleteJSONOverWire(t, res, maxBytes)
				if len(doc.Warnings) == 0 || !strings.Contains(doc.Warnings[0], "retry") {
					t.Fatalf("the retry warning must survive, got %q", doc.Warnings)
				}
				if text := textContentOf(t, res); !strings.Contains(text, `"name":"Foo"`) || !strings.Contains(text, `"compact":true`) {
					t.Fatalf("symbol name and the compact marker must survive:\n%s", text)
				}
				if !withSpill {
					return
				}
				spill, _ := res.Meta["full_result"].(map[string]any)
				name, _ := spill["name"].(string)
				if name == "" {
					t.Fatalf("spill access lost: %#v", res.Meta)
				}
				if text := textContentOf(t, res); !strings.Contains(text, name) || !strings.Contains(text, "read_output(") || strings.Contains(text, outputDir) {
					t.Errorf("want only the short retrieval hint in compact text: %s", text)
				}
				if _, err := os.Stat(outputDir + "/" + name); err != nil {
					t.Fatalf("spill file must exist: %v", err)
				}
			})
		}
	}
}

// TestUnderstand_Compact_DropsEnrichmentKeepsKinds feeds a result carrying
// every enrichment (prior_learnings, graph_signals, tested_by, body_analysis)
// and a test caller through the real handler with compact=true. Compact must
// drop the heavy enrichment, keep tested_by as names, mark a non-production
// caller with #kind, and still reach rung 1 where the default overflows.
func TestUnderstand_Compact_DropsEnrichmentKeepsKinds(t *testing.T) {
	root := t.TempDir()
	defer setupUnderstandBuildSeam(t, buildSmallUnderstandCallGraph(root))()
	rich := buildRung2UnderstandResult(root)
	rich.Body = &compound.BodyAnalysis{ErrorExits: 2}
	rich.Callers[0].CallerKind = "test"
	rich.Callers[0].Receiver = "Svc"
	origCompound := understandCompound
	understandCompound = func(context.Context, *parser.Symbol, *callgraph.CallGraph, compound.UnderstandOpts) *compound.UnderstandResult {
		return rich
	}
	defer func() { understandCompound = origCompound }()

	res, err := handleUnderstand(context.Background(),
		UnderstandInput{Repo: root, Symbol: "Foo", IncludeCallers: true, Compact: true, MaxBytes: 9000}, analyze.Deps{}, nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	text, _, _ := strings.Cut(understandResultText(t, res), "\n[budget-applied]")
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &keys); err != nil {
		t.Fatalf("compact must be valid JSON: %v\n%s", err, text)
	}
	for _, dropped := range []string{"prior_learnings", "graph_signals", "body_analysis", "condensed"} {
		if _, ok := keys[dropped]; ok {
			t.Errorf("compact rung 1 must not carry %q", dropped)
		}
	}
	var doc compactDoc
	_ = json.Unmarshal([]byte(text), &doc)
	if !doc.Compact || len(doc.CallerGroups) == 0 || doc.CallerGroups[0].Refs[0] != "Svc.caller_0:5#test" {
		t.Errorf("a test caller must render as Receiver.name:line#kind, got %+v", doc.CallerGroups)
	}
	var tested []string
	_ = json.Unmarshal(keys["tested_by"], &tested)
	if len(tested) != 30 || tested[0] != "TestFoo_case_0" {
		t.Errorf("tested_by must be 30 names, got %v", tested)
	}
	t.Logf("enrichment-heavy result: default rung 1 would be %d bytes, compact is %d", len(formatUnderstandFull(rich)), len(text))
}
