package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codesearch"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestCodeSearch_LargeResultUnderBudget_IsParseableXML is THE bug test for
// vaelor#685: when code_search returns a result too large for the byte
// budget, the agent must still receive a VALID, parseable XML envelope —
// not a hard-truncated mid-document fragment.
//
// It drives the REAL code_search result path (handleCodeSearchInner →
// grepSearch → codesearch.Search → formatCodeSearchXML → metaXMLMarshalResult)
// and then simulates the addTool wrapper (applyBudgetAndTook), which applies
// mcpmeta.Shape at DefaultBudget. On main, Shape hard-truncates the XML
// mid-document and xml.Unmarshal FAILS. With the progressive-shortening
// ladder, code_search renders a cheaper (but complete, parseable) rung that
// fits the budget, so xml.Unmarshal SUCCEEDS.
//
// RED-on-revert: remove the ladder wiring from handleCodeSearchInner and this
// test goes RED (xml.Unmarshal errors on the truncated fragment).
func TestCodeSearch_LargeResultUnderBudget_IsParseableXML(t *testing.T) {
	// Build a local repo whose code_search XML exceeds DefaultBudget (8192).
	// 60 matches across 6 files, each with 2 context lines → ~15 KB of XML.
	repoDir := t.TempDir()
	for f := 0; f < 6; f++ {
		name := string(rune('a'+f)) + ".go"
		var sb strings.Builder
		sb.WriteString("package main\n")
		for i := 0; i < 10; i++ {
			// surrounding lines become context for each match
			sb.WriteString("// padding line number ")
			sb.WriteString(string(rune('A' + (i % 26))))
			sb.WriteString("\n// MARKER hit here\n// more padding\n")
		}
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	deps := analyze.Deps{}
	sem := &SemanticDeps{}

	input := CodeSearchInput{
		Repo:         repoDir,
		Pattern:      "MARKER",
		ContextLines: 2,
		MaxResults:   200,
	}

	res, err := handleCodeSearchInner(context.Background(), input, deps, sem, "")
	if err != nil {
		t.Fatalf("handleCodeSearchInner: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}

	// Simulate the addTool wrapper — this is where DefaultBudget shaping is
	// applied to the first TextContent block.
	applyBudgetAndTook(res, 5*time.Millisecond, mcpmeta.Envelope{})

	if len(res.Content) == 0 {
		t.Fatal("result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content is not TextContent: %T", res.Content[0])
	}
	text := tc.Text

	// The result must parse as a valid XML envelope. This is the assertion
	// that fails on main (hard-truncated XML) and passes with the ladder.
	var resp xmlSearchResponse
	if err := xml.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("result must be parseable XML under budget, got err=%v\ntext (first 400 chars):\n%s", err, truncForLog(text, 400))
	}
	// The envelope must report the matches (condensed rung still carries the
	// total count — that is the whole point of a valid summary).
	if resp.Search.Matches <= 0 {
		t.Fatalf("parsed envelope reports %d matches — condensation must preserve the count", resp.Search.Matches)
	}
}

func truncForLog(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// TestCodeSearch_LargeResult_FileSaveEscapeHatch is THE regression test for
// the file-save escape hatch (finding 1): when code_search returns a result
// whose FULL rendering exceeds maxInlineCharsDefault AND outputDir is set,
// the full rendering MUST be persisted to a file and the returned text MUST
// reference it. The agent receives a budget-fitting condensed rung inline
// AND can read the complete result via the Read tool.
//
// RED-on-revert: if the file-save wiring is dropped from
// handleCodeSearchInner, no file is created and the pointer assertion fails.
func TestCodeSearch_LargeResult_FileSaveEscapeHatch(t *testing.T) {
	// Build a local repo whose code_search XML exceeds maxInlineCharsDefault
	// (50000). 200 matches across 10 files, each with 2 context lines and
	// long text → ~60 KB of XML.
	repoDir := t.TempDir()
	for f := 0; f < 10; f++ {
		name := string(rune('a'+f)) + ".go"
		var sb strings.Builder
		sb.WriteString("package main\n")
		for i := 0; i < 20; i++ {
			// Long padding lines inflate the full rendering past 50K.
			sb.WriteString("// padding-padding-padding-padding-padding-padding-padding ")
			sb.WriteString(fmt.Sprintf("%d", i))
			sb.WriteString("\n// MARKER hit here with long text padding padding padding\n")
			sb.WriteString("// more-padding-padding-padding-padding-padding-padding-padding\n")
		}
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	outputDir := t.TempDir()
	deps := analyze.Deps{}
	sem := &SemanticDeps{}

	input := CodeSearchInput{
		Repo:         repoDir,
		Pattern:      "MARKER",
		ContextLines: 2,
		MaxResults:   200,
	}

	res, err := handleCodeSearchInner(context.Background(), input, deps, sem, outputDir)
	if err != nil {
		t.Fatalf("handleCodeSearchInner: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	if len(res.Content) == 0 {
		t.Fatal("result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content is not TextContent: %T", res.Content[0])
	}
	text := tc.Text

	// 1. The returned text must reference the saved file.
	if !strings.Contains(text, "full-result:") || !strings.Contains(text, "saved to:") {
		t.Fatalf("returned text must reference the saved file, got (first 400 chars):\n%s", truncForLog(text, 400))
	}

	// 2. Extract the file path from the pointer comment.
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

	// 3. The file MUST exist on disk.
	fileContent, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("saved file must exist and be readable: %s", err)
	}

	// 4. The file's content must be the COMPLETE full rendering — parse it
	//    as XML and verify it has all the matches. This is the anti-vacuity
	//    core: not merely "some file was created" but "the full result is
	//    in the file".
	var fullResp xmlSearchResponse
	if err := xml.Unmarshal(fileContent, &fullResp); err != nil {
		t.Fatalf("saved file must be parseable XML: %v\n(first 400 chars):\n%s", err, truncForLog(string(fileContent), 400))
	}
	if fullResp.Search.Matches <= 0 {
		t.Fatalf("saved file must contain the full result with matches, got %d", fullResp.Search.Matches)
	}
	// The full rendering must have context lines (the condensed inline body
	// may not — but the file is the FULL rung with context).
	if len(fullResp.Search.Items) == 0 {
		t.Fatal("saved file must contain match items")
	}
	hasContext := false
	for _, item := range fullResp.Search.Items {
		if len(item.Context) > 0 {
			hasContext = true
			break
		}
	}
	if !hasContext {
		t.Fatal("saved file (full rung) must contain context lines — the file is the full rendering, not a condensed rung")
	}

	// 5. The inline body must be a valid, parseable XML envelope (the
	//    budget-fitting condensed rung), distinct from the file.
	var inlineResp xmlSearchResponse
	if err := xml.Unmarshal([]byte(text), &inlineResp); err != nil {
		t.Fatalf("inline body must be parseable XML: %v\n(first 400 chars):\n%s", err, truncForLog(text, 400))
	}
	if inlineResp.Search.Matches != fullResp.Search.Matches {
		t.Fatalf("inline body must report same match count as full file: inline=%d file=%d",
			inlineResp.Search.Matches, fullResp.Search.Matches)
	}
}

// TestCodeSearch_LargeResultWithOutputDir_CeilingHolds is THE handler-level
// ceiling test for finding 4: when code_search returns a large result AND
// outputDir is set (so the file-save pointer is appended to the inline body),
// the returned text MUST satisfy len(text) <= DefaultBudget so the addTool
// wrapper's Shape is a provable no-op. Without the reserve mechanism, the
// pointer pushes the body over budget and Shape hard-truncates the tail
// (pointer, condensation note, meta footer) — reintroducing the exact #685
// bug at the margin.
//
// The near-budget window (chosen rung lands within ~pointer-len of the
// ceiling) is data-dependent and not reliably reproducible at the handler
// level — it is tested directly at the PickFitting level in
// TestPickFitting_ReserveKeepsBodyPlusPointerUnderBudget. This test asserts
// the ceiling on a real large-result handler path: the body+pointer must
// stay <= DefaultBudget and Shape must be a no-op.
func TestCodeSearch_LargeResultWithOutputDir_CeilingHolds(t *testing.T) {
	// Reuse the large-result setup (200 matches, 10 files, long padding →
	// full rendering ~60K, well past the budget; the ladder condenses).
	repoDir := t.TempDir()
	for f := 0; f < 10; f++ {
		name := string(rune('a'+f)) + ".go"
		var sb strings.Builder
		sb.WriteString("package main\n")
		for i := 0; i < 20; i++ {
			sb.WriteString("// padding-padding-padding-padding-padding-padding-padding ")
			sb.WriteString(fmt.Sprintf("%d", i))
			sb.WriteString("\n// MARKER hit here with long text padding padding padding\n")
			sb.WriteString("// more-padding-padding-padding-padding-padding-padding-padding\n")
		}
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	outputDir := t.TempDir()
	deps := analyze.Deps{}
	sem := &SemanticDeps{}

	input := CodeSearchInput{
		Repo:         repoDir,
		Pattern:      "MARKER",
		ContextLines: 2,
		MaxResults:   200,
	}

	res, err := handleCodeSearchInner(context.Background(), input, deps, sem, outputDir)
	if err != nil {
		t.Fatalf("handleCodeSearchInner: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	if len(res.Content) == 0 {
		t.Fatal("result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content is not TextContent: %T", res.Content[0])
	}
	text := tc.Text

	// 1. The returned text MUST fit within DefaultBudget — the ceiling
	//    invariant. The wrapper's Shape is then a provable no-op.
	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("ceiling violated: len(text)=%d > DefaultBudget=%d\n(first 200 chars):\n%s",
			len(text), mcpmeta.DefaultBudget, truncForLog(text, 200))
	}

	// 2. Shape must be a no-op (the defining property of the ceiling).
	if shaped := mcpmeta.Shape(text, mcpmeta.DefaultBudget, ""); shaped != text {
		t.Fatalf("Shape must be a no-op on ceiling-conformant text: len=%d, shaped len=%d\noriginal tail (last 200):\n%s\nshaped tail (last 200):\n%s",
			len(text), len(shaped), truncForLog(text[len(text)-200:], 200), truncForLog(shaped[len(shaped)-200:], 200))
	}

	// 3. The file-save pointer MUST survive (the whole point — the pointer
	//    must not be what gets dropped).
	if !strings.Contains(text, "full-result:") || !strings.Contains(text, "saved to:") {
		t.Fatalf("file-save pointer must survive in the inline body, got (first 400 chars):\n%s", truncForLog(text, 400))
	}
}

// TestCodeSearch_MidSizeResult_BetweenBudgetAndInlineThreshold_FileSaved is
// THE regression test for finding 5: when the full rendering is between
// DefaultBudget (8192) and maxInlineCharsDefault (50000), the ladder
// condenses (rung > 1) but the OLD gate (len(full) > 50000) would NOT save
// the full result to a file — leaving the agent with a condensed inline body
// and the full result reachable NOWHERE. The new gate (rung > 1) saves the
// full rendering whenever the ladder actually condensed, so the agent can
// always reach the complete result via the Read tool.
func TestCodeSearch_MidSizeResult_BetweenBudgetAndInlineThreshold_FileSaved(t *testing.T) {
	// Build a repo whose full rendering lands between DefaultBudget (8192)
	// and maxInlineCharsDefault (50000): 60 matches across 6 files with 2
	// context lines → ~15K of XML.
	repoDir := t.TempDir()
	for f := 0; f < 6; f++ {
		name := string(rune('a'+f)) + ".go"
		var sb strings.Builder
		sb.WriteString("package main\n")
		for i := 0; i < 10; i++ {
			sb.WriteString("// padding line number ")
			sb.WriteString(string(rune('A' + (i % 26))))
			sb.WriteString("\n// MARKER hit here\n// more padding\n")
		}
		if err := os.WriteFile(filepath.Join(repoDir, name), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	outputDir := t.TempDir()
	deps := analyze.Deps{}
	sem := &SemanticDeps{}

	input := CodeSearchInput{
		Repo:         repoDir,
		Pattern:      "MARKER",
		ContextLines: 2,
		MaxResults:   200,
	}

	res, err := handleCodeSearchInner(context.Background(), input, deps, sem, outputDir)
	if err != nil {
		t.Fatalf("handleCodeSearchInner: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}
	if len(res.Content) == 0 {
		t.Fatal("result has no content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("first content is not TextContent: %T", res.Content[0])
	}
	text := tc.Text

	// 1. The returned text must reference the saved file — the full result
	//    is reachable on disk even though it's under the old 50000 threshold.
	if !strings.Contains(text, "full-result:") || !strings.Contains(text, "saved to:") {
		t.Fatalf("mid-size result (between budget and 50000) must save full rendering to file and reference it, got (first 400 chars):\n%s", truncForLog(text, 400))
	}

	// 2. Extract the file path and verify the file exists with the full result.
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

	fileContent, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatalf("saved file must exist and be readable: %s", err)
	}
	var fullResp xmlSearchResponse
	if err := xml.Unmarshal(fileContent, &fullResp); err != nil {
		t.Fatalf("saved file must be parseable XML: %v\n(first 400 chars):\n%s", err, truncForLog(string(fileContent), 400))
	}
	if fullResp.Search.Matches <= 0 {
		t.Fatalf("saved file must contain the full result with matches, got %d", fullResp.Search.Matches)
	}

	// 3. The inline body must still be a valid, parseable XML envelope
	//    (the budget-fitting condensed rung).
	var inlineResp xmlSearchResponse
	if err := xml.Unmarshal([]byte(text), &inlineResp); err != nil {
		t.Fatalf("inline body must be parseable XML: %v\n(first 400 chars):\n%s", err, truncForLog(text, 400))
	}
	if inlineResp.Search.Matches != fullResp.Search.Matches {
		t.Fatalf("inline body must report same match count as full file: inline=%d file=%d",
			inlineResp.Search.Matches, fullResp.Search.Matches)
	}

	// 4. The ceiling must still hold (finding 4 invariant).
	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("ceiling violated: len(text)=%d > DefaultBudget=%d", len(text), mcpmeta.DefaultBudget)
	}
}

// TestCodeSearch_NearBudgetCeiling_PointerSurvives is the handler-level
// near-budget ceiling test for finding 4. It dynamically finds the match
// count where the no-context rung (rung 2) lands within the pointer-reserve
// window — i.e. rung 2 fits the FULL budget but NOT the effective budget
// (budget - reserve). At that boundary:
//
//   - WITH the reserve: the ladder steps down to rung 3 (counts), the body
//     is tiny, body+pointer <= budget, the pointer survives, Shape is a
//     no-op.
//   - WITHOUT the reserve (anti-vacuity): rung 2 is chosen, body+pointer
//     overflows the budget, Shape hard-truncates the tail — the exact #685
//     bug reintroduced at the margin.
//
// The boundary N depends on the temp-dir path length (which affects both the
// rendering size and the pointer reserve), so the test scans a range of N
// to find it dynamically rather than hardcoding.
func TestCodeSearch_NearBudgetCeiling_PointerSurvives(t *testing.T) {
	outputDir := t.TempDir()

	// buildRepo writes a single file with nMarks MARKER hits, each with 2
	// context lines, into a fresh temp dir.
	buildRepo := func(nMarks int) string {
		repoDir := t.TempDir()
		var sb strings.Builder
		sb.WriteString("package main\n")
		for i := 0; i < nMarks; i++ {
			sb.WriteString("// ctx before line\n")
			sb.WriteString("MARKER hit here with some text\n")
			sb.WriteString("// ctx after line\n")
		}
		if err := os.WriteFile(filepath.Join(repoDir, "a.go"), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return repoDir
	}

	runHandler := func(nMarks int) string {
		input := CodeSearchInput{
			Repo:         buildRepo(nMarks),
			Pattern:      "MARKER",
			ContextLines: 2,
			MaxResults:   200,
		}
		deps := analyze.Deps{}
		sem := &SemanticDeps{}
		res, err := handleCodeSearchInner(context.Background(), input, deps, sem, outputDir)
		if err != nil || res == nil || res.IsError {
			t.Fatalf("handler failed at n=%d: err=%v res=%+v", nMarks, err, res)
		}
		tc, ok := res.Content[0].(*mcp.TextContent)
		if !ok {
			t.Fatalf("n=%d: content is not TextContent: %T", nMarks, res.Content[0])
		}
		return tc.Text
	}

	// Scan N to find the boundary: the first N where the body drops from
	// rung 2 (large, >2000 bytes) to rung 3 (small, <2000 bytes). Just
	// below the boundary, rung 2 is chosen and body+pointer is near the
	// budget — the near-budget case. At the boundary, rung 3 is chosen
	// because rung 2 no longer fits the effective budget.
	var nearBudgetText string // largest rung-2 result (closest to ceiling)
	var boundaryText string   // first rung-3 result (reserve forced step-down)
	for n := 78; n <= 95; n++ {
		text := runHandler(n)
		if len(text) > 2000 {
			// Rung 2 chosen — track the largest (closest to ceiling).
			nearBudgetText = text
		} else if boundaryText == "" {
			// First rung-3 result — the boundary.
			boundaryText = text
		}
	}

	if nearBudgetText == "" {
		t.Fatal("could not find a rung-2 (near-budget) result in the scan range")
	}
	if boundaryText == "" {
		t.Fatal("could not find the rung-2→rung-3 boundary in the scan range")
	}

	// Assert the ceiling on the near-budget rung-2 case: body+pointer must
	// stay <= DefaultBudget and Shape must be a no-op.
	if len(nearBudgetText) > mcpmeta.DefaultBudget {
		t.Fatalf("near-budget rung-2 case: ceiling violated len=%d > budget=%d",
			len(nearBudgetText), mcpmeta.DefaultBudget)
	}
	if shaped := mcpmeta.Shape(nearBudgetText, mcpmeta.DefaultBudget, ""); shaped != nearBudgetText {
		t.Fatalf("near-budget rung-2 case: Shape must be a no-op, len=%d shaped=%d",
			len(nearBudgetText), len(shaped))
	}
	if !strings.Contains(nearBudgetText, "full-result:") {
		t.Fatal("near-budget rung-2 case: file-save pointer must survive")
	}

	// Assert the ceiling on the boundary rung-3 case (reserve forced the
	// step-down). The pointer must survive here too.
	if len(boundaryText) > mcpmeta.DefaultBudget {
		t.Fatalf("boundary rung-3 case: ceiling violated len=%d > budget=%d",
			len(boundaryText), mcpmeta.DefaultBudget)
	}
	if shaped := mcpmeta.Shape(boundaryText, mcpmeta.DefaultBudget, ""); shaped != boundaryText {
		t.Fatalf("boundary rung-3 case: Shape must be a no-op, len=%d shaped=%d",
			len(boundaryText), len(shaped))
	}
	if !strings.Contains(boundaryText, "full-result:") {
		t.Fatal("boundary rung-3 case: file-save pointer must survive")
	}
}

// TestCodeSearch_Rung1Fits_RendersExactlyOne proves laziness at the
// code_search adoption site: when the result fits rung 1 (the common case),
// EXACTLY ONE rung rendering is computed — not all three. The spy
// (codeSearchRenderCount) is incremented at the start of each rung's formatter
// (formatCodeSearchXML*) — the expensive construction step the laziness
// invariant exists to skip; if the eager-render form comes back (pre-computing
// a rung before the ladder runs), the count grows and this test goes RED.
// A closure-level spy could not prove this: PickFitting only calls the closure
// it reaches, so the eager form would pass too. A marshal-level spy could not
// prove it either: hoisting only the format* call out of the closure (the
// mutation below) leaves the marshal call lazy and the count at 1.
//
// RED-on-revert: hoist any rung's marshalXMLDocument(format*(...)) call out of
// its closure (eager pre-rendering) and the count exceeds 1 → RED. Remove the
// seam increments from the formatters and the count stays 0 → RED.
//
// Mutation that must turn it RED (#1072): hoist the rung-3 formatter above the
// ladder while keeping marshalXMLDocument inside the closure —
//
//	summary := formatCodeSearchXMLSummary(input, matches, mappings)
//	ladder := mcpmeta.Ladder{
//		...
//		{Name: "counts", Render: func() string { return marshalXMLDocument(summary) }},
//	}
//
// — the eager formatting increments the spy even though rung 3 never renders,
// so the count reaches 2 and the test fails. (Verified: applied, count=2 RED,
// restored.)
//
// Not run in parallel: codeSearchRenderCount is a package-level variable.
func TestCodeSearch_Rung1Fits_RendersExactlyOne(t *testing.T) {
	// Small repo so the result is tiny and rung 1 (full) fits the budget.
	repoDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(repoDir, "a.go"),
		[]byte("package main\n\n// MARKER only match\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	deps := analyze.Deps{}
	sem := &SemanticDeps{}

	input := CodeSearchInput{
		Repo:    repoDir,
		Pattern: "MARKER",
	}

	var count int64
	codeSearchRenderCount = &count
	defer func() { codeSearchRenderCount = nil }()

	res, err := handleCodeSearchInner(context.Background(), input, deps, sem, "")
	if err != nil {
		t.Fatalf("handleCodeSearchInner: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}

	// Spy-wiring check: count == 0 means the spy was never incremented,
	// proving nothing (a broken spy passes the laziness check vacuously).
	if count == 0 {
		t.Fatal("spy never incremented — codeSearchRenderCount not wired into the rung formatters")
	}
	// Laziness check: exactly one render for a rung-1-fits result.
	if count != 1 {
		t.Fatalf("rung-1-fits case must render EXACTLY ONE rung, got %d (eager-render regression)", count)
	}
}

// --- compact opt-in (wave 3) ---

// callToolOverWire drives a handler through the REAL addTool wrapper and an
// in-memory MCP client, so the text and _meta asserted on are exactly what a
// client receives. A recorded StaleWarning gives the response a provenance
// signal — the footer the wrapper appends after a body that did not declare
// itself a JSON document.
func callToolOverWire[In any](t *testing.T, name string, h func(context.Context, In) (*mcp.CallToolResult, error), args map[string]any) *mcp.CallToolResult {
	t.Helper()
	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })

	server := newTestServer(t)
	addTool(server, &mcp.Tool{Name: name, Description: name + " wire probe"},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, error) {
			recordEnvelope(ctx, mcpmeta.Envelope{StaleWarning: "index is behind the checkout"})
			return h(ctx, in)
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
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("CallTool %s returned an error result: %s", name, textContentOf(t, res))
	}
	return res
}

// metaMap returns res._meta[key] as a JSON object, failing when absent.
func metaMap(t *testing.T, res *mcp.CallToolResult, key string) map[string]any {
	t.Helper()
	m, ok := res.Meta[key].(map[string]any)
	if !ok {
		t.Fatalf("_meta.%s missing or not an object: %#v", key, res.Meta)
	}
	return m
}

// writeCompactSearchRepo writes files x hitsPerFile MARKER lines under nested
// directories, so paths are long enough for compact grouping to matter.
func writeCompactSearchRepo(t *testing.T, files, hitsPerFile int) string {
	t.Helper()
	repoDir := t.TempDir()
	for f := 0; f < files; f++ {
		dir := filepath.Join(repoDir, "internal", "service", fmt.Sprintf("pkg_%02d", f))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		sb.WriteString("package pkg\n")
		for i := 0; i < hitsPerFile; i++ {
			fmt.Fprintf(&sb, "// padding before %d\n// MARKER hit %d with some padding text to give the line weight\n// padding after %d\n", i, i, i)
		}
		if err := os.WriteFile(filepath.Join(dir, "file.go"), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repoDir
}

type compactSearchDoc struct {
	Compact   bool   `json:"compact"`
	Pattern   string `json:"pattern"`
	Matches   int    `json:"matches"`
	Files     int    `json:"files"`
	Condensed string `json:"condensed"`
	Results   []struct {
		File  string   `json:"file"`
		Hits  []string `json:"hits"`
		Lines []int    `json:"lines"`
		Count int      `json:"count"`
	} `json:"results"`
	FilesOmitted int `json:"files_omitted"`
}

func codeSearchOverWire(t *testing.T, args map[string]any, outputDir string) *mcp.CallToolResult {
	t.Helper()
	return callToolOverWire(t, "code_search", func(ctx context.Context, in CodeSearchInput) (*mcp.CallToolResult, error) {
		return handleCodeSearchInner(ctx, in, analyze.Deps{}, &SemanticDeps{}, outputDir)
	}, args)
}

// TestCodeSearch_Compact_SmallerSameFacts runs the SAME query with and
// without compact over the wire and pins that compact is one JSON document
// (provenance in _meta, no XML comment), is far smaller, names every
// file:line the default result lists, carries the totals and uses
// repo-relative paths. The default stays XML and carries no compact marker.
//
// RED-on-revert: drop the compact branch in handleCodeSearchInner and the
// compact call returns the default XML.
func TestCodeSearch_Compact_SmallerSameFacts(t *testing.T) {
	repoDir := writeCompactSearchRepo(t, 4, 5)
	base := map[string]any{"repo": repoDir, "pattern": "MARKER"}
	def := textContentOf(t, codeSearchOverWire(t, base, ""))
	res := codeSearchOverWire(t, map[string]any{"repo": repoDir, "pattern": "MARKER", "compact": true}, "")
	cmp := textContentOf(t, res)

	if strings.Contains(def, `"compact"`) || !strings.Contains(def, "<search") {
		t.Fatalf("default must stay XML without a compact marker:\n%s", truncForLog(def, 300))
	}
	if !json.Valid([]byte(cmp)) || strings.Contains(cmp, "<!--") {
		t.Fatalf("compact must be one JSON document with no trailing comment:\n%s", truncForLog(cmp, 400))
	}
	if _, ok := res.Meta["provenance"]; !ok {
		t.Fatalf("compact must declare a JSON document so provenance travels in _meta, got %#v", res.Meta)
	}
	if 2*len(cmp) > len(def) {
		t.Fatalf("compact %d bytes must be <= 50%% of default %d bytes", len(cmp), len(def))
	}
	if strings.Contains(cmp, repoDir) {
		t.Fatalf("compact must use repo-relative paths, found the checkout root in:\n%s", cmp)
	}

	var doc compactSearchDoc
	if err := json.Unmarshal([]byte(cmp), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Compact || doc.Pattern != "MARKER" || doc.Matches != 20 || doc.Files != 4 || doc.Condensed != "" {
		t.Fatalf("compact marker/pattern/totals wrong: %+v", doc)
	}
	var want xmlSearchResponse
	xmlBody, _, _ := strings.Cut(def, "<!--")
	if err := xml.Unmarshal([]byte(xmlBody), &want); err != nil {
		t.Fatalf("parse default: %v", err)
	}
	wantRefs := map[string]bool{}
	for _, m := range want.Search.Items {
		wantRefs[fmt.Sprintf("%s:%d", m.File, m.Line)] = true
	}
	gotRefs := map[string]bool{}
	for _, g := range doc.Results {
		for _, h := range g.Hits {
			num, text, ok := strings.Cut(h, ": ")
			if !ok || !strings.Contains(text, "MARKER hit") {
				t.Fatalf("hit %q is not \"line: text\"", h)
			}
			gotRefs[g.File+":"+num] = true
		}
	}
	if len(wantRefs) != 20 || len(gotRefs) != len(wantRefs) {
		t.Fatalf("default lists %d refs, compact %d, want 20/20", len(wantRefs), len(gotRefs))
	}
	for ref := range wantRefs {
		if !gotRefs[ref] {
			t.Errorf("compact lost %s", ref)
		}
	}
}

// TestCodeSearch_Compact_Condensed_CompleteJSONWithSpill pins the ladder for
// compact: a result too big for DefaultBudget condenses to a complete JSON
// document that keeps every file:line (the "lines" rung), names the
// condensation inside the body and in _meta, honours the budget and points
// at the spill file.
func TestCodeSearch_Compact_Condensed_CompleteJSONWithSpill(t *testing.T) {
	repoDir := writeCompactSearchRepo(t, 20, 10)
	outDir := t.TempDir()
	res := codeSearchOverWire(t, map[string]any{"repo": repoDir, "pattern": "MARKER", "compact": true, "max_results": 200}, outDir)
	text := textContentOf(t, res)
	if !json.Valid([]byte(text)) || len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("condensed compact must be valid JSON within %d bytes, got %d:\n%s", mcpmeta.DefaultBudget, len(text), truncForLog(text, 400))
	}
	var doc compactSearchDoc
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(doc.Condensed, "rung 2/") || doc.Matches != 200 || doc.Files != 20 {
		t.Fatalf("want rung 2 (lines) with 200 matches over 20 files, got condensed=%q matches=%d files=%d", doc.Condensed, doc.Matches, doc.Files)
	}
	lines := 0
	for _, g := range doc.Results {
		lines += len(g.Lines)
		if len(g.Hits) != 0 || g.File == "" {
			t.Fatalf("lines rung must carry file + line numbers only: %+v", g)
		}
	}
	if lines != 200 {
		t.Fatalf("lines rung must keep every line number, got %d of 200", lines)
	}
	if got := metaMap(t, res, "condensed")["name"]; got != "lines" {
		t.Fatalf("_meta.condensed.name = %v, want lines", got)
	}
	full := metaMap(t, res, "full_result")
	if path, _ := full["path"].(string); path == "" {
		t.Fatalf("_meta.full_result has no path: %#v", full)
	} else if st, err := os.Stat(path); err != nil || st.Size() < 8192 {
		t.Fatalf("spill file %q missing or too small: %v", path, err)
	}
}

// TestCodeSearch_Compact_TinyBudget_CompleteJSON pins that the cheapest
// compact rungs stay complete JSON inside the budget however long the paths,
// the pattern and the spill directory are, and that the totals survive.
func TestCodeSearch_Compact_TinyBudget_CompleteJSON(t *testing.T) {
	var matches []codesearch.SearchMatch
	for i := 0; i < 200; i++ {
		matches = append(matches, codesearch.SearchMatch{
			File: fmt.Sprintf("internal/very/deeply/nested/package_%03d/with/a/long/path/file_%03d.go", i, i),
			Line: i + 1, Text: "x := MARKER()",
		})
	}
	input := CodeSearchInput{Pattern: strings.Repeat("MARKER|", 60), IsRegex: true}
	outDir := filepath.Join(t.TempDir(), strings.Repeat("spill-dir-", 8))
	for _, budget := range []int{512, 700, 1024, 2048} {
		for _, dir := range []string{"", outDir} {
			body, meta := renderCodeSearchCompact(input, matches, "", nil, dir, budget)
			if !json.Valid([]byte(body)) || len(body) > budget {
				t.Fatalf("budget=%d outputDir=%q: want complete JSON within budget, got %d bytes:\n%s", budget, dir, len(body), body)
			}
			var doc compactSearchDoc
			if err := json.Unmarshal([]byte(body), &doc); err != nil {
				t.Fatal(err)
			}
			if !doc.Compact || doc.Matches != 200 || doc.Files != 200 || meta["condensed"] == nil {
				t.Fatalf("budget=%d: marker/totals/condensation lost: %s", budget, body)
			}
		}
	}
}

// TestCodeSearch_Compact_NoMatches_JSON pins the zero-match response: still
// one JSON document, with the zero total, so a JSON client never gets XML.
func TestCodeSearch_Compact_NoMatches_JSON(t *testing.T) {
	repoDir := writeCompactSearchRepo(t, 1, 1)
	res := codeSearchOverWire(t, map[string]any{"repo": repoDir, "pattern": "NO_SUCH_TOKEN_ANYWHERE", "compact": true}, "")
	text := textContentOf(t, res)
	var doc compactSearchDoc
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("zero-match compact must be JSON: %v\n%s", err, text)
	}
	if !doc.Compact || doc.Matches != 0 || doc.Files != 0 {
		t.Fatalf("zero-match totals wrong: %+v", doc)
	}
}

func TestCompactGrepSkipsUnusedContext(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(root+"/sample.go", []byte("package sample\nfunc MatchMe() {}\n// after\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, compact := range []bool{true, false} {
		hits, err := grepSearch(t.Context(), CodeSearchInput{Pattern: "MatchMe", Compact: compact}, root, nil)
		if err != nil || len(hits) != 1 {
			t.Fatalf("grep: %v %+v", err, hits)
		}
		if (len(hits[0].Context) == 0) != compact {
			t.Errorf("compact=%t unexpected context: %+v", compact, hits[0])
		}
	}
}
