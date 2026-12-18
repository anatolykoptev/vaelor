package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/go-kit/llm"
	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// --- call_trace ladder tests (#685 part 2) ---
//
// Each test drives the REAL handleCallTrace path via the callTraceTraceFromAGE
// test seam (returns a large fake TraceResult without a live AGE graph). The
// freshness gate (ensureAgeGraphOrStatus) is bypassed because the AGE fast path
// succeeds (result != nil, Root != nil) — the gate only runs when the fast path
// misses. The ladder is placed after the gate, so it never runs on the
// building-status short-circuit path.

// buildLargeTraceResult builds a TraceResult with a tree large enough to
// overflow DefaultBudget (8192) at full depth but fit at depth-1.
//
// Structure: 1 root → 50 children (depth 1) → 5 grandchildren each (depth 2).
// Total: 1 + 50 + 250 = 301 nodes. Full rendering ~24K (overflows), depth-1
// rendering ~4K (fits), counts rendering tiny (fits).
func buildLargeTraceResult() *callgraph.TraceResult {
	root := &parser.Symbol{
		Name:      "HandleRequest",
		Kind:      "function",
		File:      "internal/handler/handler.go",
		StartLine: 1,
		EndLine:   100,
	}

	children := make([]callgraph.CallChainNode, 50)
	for i := 0; i < 50; i++ {
		child := callgraph.CallChainNode{
			Symbol: &parser.Symbol{
				Name:      fmt.Sprintf("helper_%d", i),
				Kind:      "function",
				File:      fmt.Sprintf("internal/pkg/worker_%d.go", i),
				StartLine: uint32(i*10 + 1),
				EndLine:   uint32(i*10 + 5),
			},
		}
		// Each child has 5 grandchildren (depth 2) — elided by the depth-1 rung.
		grandchildren := make([]callgraph.CallChainNode, 5)
		for j := 0; j < 5; j++ {
			grandchildren[j] = callgraph.CallChainNode{
				Symbol: &parser.Symbol{
					Name:      fmt.Sprintf("deep_%d_%d", i, j),
					Kind:      "function",
					File:      fmt.Sprintf("internal/pkg/sub_%d_%d.go", i, j),
					StartLine: uint32(j*10 + 1),
					EndLine:   uint32(j*10 + 3),
				},
			}
		}
		child.Children = grandchildren
		children[i] = child
	}

	return &callgraph.TraceResult{
		Root:       root,
		Tree:       []callgraph.CallChainNode{{Symbol: root, Children: children}},
		MaxDepth:   2,
		TotalNodes: 301,
		Resolved:   301,
		Unresolved: 0,
	}
}

// callTraceLadderDeps builds analyze.Deps with NoOp LLM (no narrative).
func callTraceLadderDeps() analyze.Deps {
	return analyze.Deps{
		LLM:       llm.NoOp{},
		LLMHasKey: false,
	}
}

// setupCallTraceAgeSeam overrides the AGE fast-path seam to return the given
// TraceResult, so handleCallTrace skips the freshness gate and the tree-sitter
// fallback. Returns a cleanup func.
func setupCallTraceAgeSeam(t *testing.T, result *callgraph.TraceResult) func() {
	t.Helper()
	orig := callTraceTraceFromAGE
	callTraceTraceFromAGE = func(context.Context, *codegraph.Store, string, string, string, int) (*callgraph.TraceResult, error) {
		return result, nil
	}
	return func() { callTraceTraceFromAGE = orig }
}

// callTraceResultText extracts the first TextContent block.
func callTraceResultText(t *testing.T, res *mcp.CallToolResult) string {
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

// parseTraceXML tries to parse text as any of the call_trace ladder rung
// shapes. Returns an error if none parse.
func parseTraceXML(text string) error {
	var resp xmlTraceResponse
	if err := xml.Unmarshal([]byte(text), &resp); err == nil {
		return nil
	}
	var counts xmlTraceCountsResponse
	if err := xml.Unmarshal([]byte(text), &counts); err == nil {
		return nil
	}
	type anyResp struct {
		XMLName xml.Name `xml:"response"`
	}
	var ar anyResp
	return xml.Unmarshal([]byte(text), &ar)
}

// TestCallTrace_LargeResultUnderBudget_IsParseableXML is THE bug test for
// call_trace #685: when the call tree is too large for the byte budget, the
// agent must still receive a VALID, parseable XML envelope — not a
// hard-truncated mid-document fragment.
//
// RED-on-revert: remove the ladder wiring from handleCallTrace and this test
// goes RED (xml.Unmarshal errors on the truncated fragment).
func TestCallTrace_LargeResultUnderBudget_IsParseableXML(t *testing.T) {
	cleanup := setupCallTraceAgeSeam(t, buildLargeTraceResult())
	defer cleanup()

	input := CallTraceInput{
		Repo:    t.TempDir(),
		Symbol:  "HandleRequest",
		Compact: true,
	}
	deps := callTraceLadderDeps()
	store := &codegraph.Store{}

	res, err := handleCallTrace(context.Background(), input, deps, nil, "", store)
	if err != nil {
		t.Fatalf("handleCallTrace: %v", err)
	}

	// Simulate the addTool wrapper.
	applyBudgetAndTook(res, 5*time.Millisecond, mcpmeta.Envelope{})

	text := callTraceResultText(t, res)

	if err := parseTraceXML(text); err != nil {
		t.Fatalf("result must be parseable XML under budget, got err=%v\ntext (first 400 chars):\n%s",
			err, truncForLog(text, 400))
	}
}

// TestCallTrace_CeilingHolds verifies the ceiling invariant: the returned body
// fits within DefaultBudget and Shape is a no-op.
func TestCallTrace_CeilingHolds(t *testing.T) {
	cleanup := setupCallTraceAgeSeam(t, buildLargeTraceResult())
	defer cleanup()

	input := CallTraceInput{
		Repo:    t.TempDir(),
		Symbol:  "HandleRequest",
		Compact: true,
	}
	deps := callTraceLadderDeps()
	store := &codegraph.Store{}

	res, err := handleCallTrace(context.Background(), input, deps, nil, "", store)
	if err != nil {
		t.Fatalf("handleCallTrace: %v", err)
	}
	text := callTraceResultText(t, res)

	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("ceiling violated: len(text)=%d > DefaultBudget=%d\n(first 200):\n%s",
			len(text), mcpmeta.DefaultBudget, truncForLog(text, 200))
	}
	if shaped := mcpmeta.Shape(text, mcpmeta.DefaultBudget, ""); shaped != text {
		t.Fatalf("Shape must be a no-op: len=%d shaped=%d", len(text), len(shaped))
	}
}

// TestCallTrace_CondensationNote_PresentBelowRung1_AbsentOnRung1 verifies that
// the condensation note is present when the ladder condenses (rung > 1) and
// absent when the full rendering fits (rung 1).
func TestCallTrace_CondensationNote_PresentBelowRung1_AbsentOnRung1(t *testing.T) {
	// Large tree: condenses → condensation note present.
	cleanup := setupCallTraceAgeSeam(t, buildLargeTraceResult())
	defer cleanup()

	input := CallTraceInput{
		Repo:    t.TempDir(),
		Symbol:  "HandleRequest",
		Compact: true,
	}
	deps := callTraceLadderDeps()
	store := &codegraph.Store{}

	largeRes, err := handleCallTrace(context.Background(), input, deps, nil, "", store)
	if err != nil {
		t.Fatalf("handleCallTrace large: %v", err)
	}
	largeText := callTraceResultText(t, largeRes)
	if !strings.Contains(largeText, "<!-- condensed:") {
		t.Fatalf("condensed rung must carry a condensation note, got (first 200):\n%s", truncForLog(largeText, 200))
	}

	// Small tree: fits rung 1 → no condensation note.
	smallRoot := &parser.Symbol{Name: "Foo", Kind: "function", File: "main.go", StartLine: 1, EndLine: 10}
	smallResult := &callgraph.TraceResult{
		Root:       smallRoot,
		Tree:       []callgraph.CallChainNode{{Symbol: smallRoot, Children: []callgraph.CallChainNode{{Symbol: &parser.Symbol{Name: "Bar", Kind: "function", File: "main.go", StartLine: 12, EndLine: 20}}}}},
		TotalNodes: 2,
		MaxDepth:   1,
		Resolved:   2,
	}
	cleanup2 := setupCallTraceAgeSeam(t, smallResult)
	defer cleanup2()

	smallRes, err := handleCallTrace(context.Background(), input, deps, nil, "", store)
	if err != nil {
		t.Fatalf("handleCallTrace small: %v", err)
	}
	smallText := callTraceResultText(t, smallRes)
	if strings.Contains(smallText, "<!-- condensed:") {
		t.Fatalf("rung 1 must NOT carry a condensation note, got (first 200):\n%s", truncForLog(smallText, 200))
	}
}

// TestCallTrace_LargeResultWithOutputDir_FileSaved verifies the file-save
// escape hatch: when outputDir is set and the ladder condenses, the full
// rendering is persisted to a file and the returned text references it.
func TestCallTrace_LargeResultWithOutputDir_FileSaved(t *testing.T) {
	cleanup := setupCallTraceAgeSeam(t, buildLargeTraceResult())
	defer cleanup()

	outputDir := t.TempDir()
	input := CallTraceInput{
		Repo:    t.TempDir(),
		Symbol:  "HandleRequest",
		Compact: true,
	}
	deps := callTraceLadderDeps()
	store := &codegraph.Store{}

	res, err := handleCallTrace(context.Background(), input, deps, nil, outputDir, store)
	if err != nil {
		t.Fatalf("handleCallTrace: %v", err)
	}
	text := callTraceResultText(t, res)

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
	var fullResp xmlTraceResponse
	if err := xml.Unmarshal(fileContent, &fullResp); err != nil {
		t.Fatalf("saved file must be parseable XML: %v\n(first 400 chars):\n%s", err, truncForLog(string(fileContent), 400))
	}
	if fullResp.Trace.TotalNodes <= 0 {
		t.Fatalf("saved file must contain the full result, got totalNodes=%d", fullResp.Trace.TotalNodes)
	}

	// 4. The inline body must be valid, parseable XML (the condensed rung).
	if err := parseTraceXML(text); err != nil {
		t.Fatalf("inline body must be parseable XML: %v\n(first 400 chars):\n%s", err, truncForLog(text, 400))
	}

	// 5. Ceiling must hold.
	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("ceiling violated: len(text)=%d > DefaultBudget=%d", len(text), mcpmeta.DefaultBudget)
	}
}

// TestCallTrace_Depth1Rung_StatesDeeperLevelsDropped verifies that the depth-1
// rung explicitly states that deeper levels were dropped and how many were
// elided. A silently shallow tree is a wrong answer, not a condensed one.
func TestCallTrace_Depth1Rung_StatesDeeperLevelsDropped(t *testing.T) {
	cleanup := setupCallTraceAgeSeam(t, buildLargeTraceResult())
	defer cleanup()

	input := CallTraceInput{
		Repo:    t.TempDir(),
		Symbol:  "HandleRequest",
		Compact: true,
	}
	deps := callTraceLadderDeps()
	store := &codegraph.Store{}

	res, err := handleCallTrace(context.Background(), input, deps, nil, "", store)
	if err != nil {
		t.Fatalf("handleCallTrace: %v", err)
	}
	text := callTraceResultText(t, res)

	// Parse as the trace response (the depth-1 rung uses xmlTraceResponse with
	// Condensed/Elided attrs).
	var resp xmlTraceResponse
	if err := xml.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatalf("result must be parseable as xmlTraceResponse: %v\ntext (first 400):\n%s",
			err, truncForLog(text, 400))
	}

	// The depth-1 rung MUST state that deeper levels were dropped.
	if resp.Trace.Condensed != "depth-1" {
		t.Fatalf("depth-1 rung must state condensed=\"depth-1\", got %q", resp.Trace.Condensed)
	}
	// The elided count MUST be > 0 (the tree has 250 grandchildren at depth 2).
	if resp.Trace.Elided <= 0 {
		t.Fatalf("depth-1 rung must state how many nodes were elided, got %d", resp.Trace.Elided)
	}
}

// TestCallTrace_Rung1Fits_RendersExactlyOne proves laziness at the adoption
// site: when the call tree fits rung 1 (the common case), EXACTLY ONE rung's
// worth of convertTraceNodes calls is made — not all three. The spy
// (callTraceConvertCount) is incremented inside convertTraceNodes on every
// (recursive) call. The test uses a root-only tree (no children) so
// convertTraceNodes is called exactly once per rung. If the eager-render form
// comes back (building all three response structs before the ladder runs),
// convertTraceNodes is called 3 times → count 3 → RED.
//
// RED-on-revert: move the struct construction back out of the closures
// (eager pre-rendering) and the count jumps to 3 → RED.
func TestCallTrace_Rung1Fits_RendersExactlyOne(t *testing.T) {
	// Root-only tree: no children → convertTraceNodes is called exactly
	// once per top-level invocation (no recursive calls).
	rootOnly := &parser.Symbol{Name: "Foo", Kind: "function", File: "main.go", StartLine: 1, EndLine: 10}
	rootResult := &callgraph.TraceResult{
		Root:       rootOnly,
		Tree:       []callgraph.CallChainNode{{Symbol: rootOnly}},
		TotalNodes: 1,
		MaxDepth:   0,
		Resolved:   1,
	}
	cleanup := setupCallTraceAgeSeam(t, rootResult)
	defer cleanup()

	input := CallTraceInput{
		Repo:    t.TempDir(),
		Symbol:  "Foo",
		Compact: true,
	}
	deps := callTraceLadderDeps()
	store := &codegraph.Store{}

	var count int64
	callTraceConvertCount = &count
	defer func() { callTraceConvertCount = nil }()

	_, err := handleCallTrace(context.Background(), input, deps, nil, "", store)
	if err != nil {
		t.Fatalf("handleCallTrace: %v", err)
	}

	if count != 1 {
		t.Fatalf("rung-1-fits case must render EXACTLY ONE rung (1 convertTraceNodes call for root-only tree), got %d (eager-render regression)", count)
	}
}

// --- compact_json opt-in (wave 3) ---

// buildClusteredTraceResult is root → 6 children → 3 grandchildren each (25
// nodes), with absolute file paths under root, as the tree-sitter path
// produces. Small enough that the default XML fits the budget whole.
func buildClusteredTraceResult(root string) *callgraph.TraceResult {
	rootSym := &parser.Symbol{Name: "Serve", Receiver: "Server", Kind: "method", File: root + "/internal/server/server.go", StartLine: 20, EndLine: 90}
	children := make([]callgraph.CallChainNode, 6)
	for i := range children {
		child := callgraph.CallChainNode{
			CallLine: uint32(30 + i),
			Symbol: &parser.Symbol{Name: fmt.Sprintf("handle%d", i), Kind: "function", Signature: "func handle(ctx context.Context) error",
				File: fmt.Sprintf("%s/internal/server/handlers/handler_%d.go", root, i%3), StartLine: uint32(i*10 + 1), EndLine: uint32(i*10 + 8)},
		}
		for j := 0; j < 3; j++ {
			gc := callgraph.CallChainNode{
				CallLine: uint32(j + 3), CallerKind: "test",
				Symbol: &parser.Symbol{Name: fmt.Sprintf("step%d_%d", i, j), Receiver: "Worker", Kind: "method",
					File: fmt.Sprintf("%s/internal/server/steps/step_%d.go", root, j), StartLine: uint32(j*5 + 1), EndLine: uint32(j*5 + 4)},
			}
			if i == 5 && j == 2 {
				gc.Cycle = true
			}
			child.Children = append(child.Children, gc)
		}
		children[i] = child
	}
	return &callgraph.TraceResult{
		Root: rootSym, Tree: []callgraph.CallChainNode{{Symbol: rootSym, Children: children}},
		MaxDepth: 2, TotalNodes: 25, Resolved: 22, Unresolved: 3, Tier: "enhanced",
	}
}

func callTraceOverWire(t *testing.T, args map[string]any, deps analyze.Deps, outputDir string) *mcp.CallToolResult {
	t.Helper()
	return callToolOverWire(t, "call_trace", func(ctx context.Context, in CallTraceInput) (*mcp.CallToolResult, error) {
		return handleCallTrace(ctx, in, deps, nil, outputDir, &codegraph.Store{})
	}, args)
}

type traceWireNode struct {
	Name       string          `json:"name"`
	File       int             `json:"file"`
	Line       uint32          `json:"line"`
	CallLine   uint32          `json:"call_line"`
	CallerKind string          `json:"caller_kind"`
	Cycle      bool            `json:"cycle"`
	Children   []traceWireNode `json:"children"`
}

type traceWireDoc struct {
	Compact       bool              `json:"compact"`
	Symbol        string            `json:"symbol"`
	Direction     string            `json:"direction"`
	Tier          string            `json:"tier"`
	TotalNodes    int               `json:"total_nodes"`
	MaxDepth      int               `json:"max_depth"`
	Resolved      int               `json:"resolved"`
	Unresolved    int               `json:"unresolved"`
	Elided        int               `json:"elided"`
	Condensed     string            `json:"condensed"`
	Narrative     string            `json:"narrative"`
	Files         []string          `json:"files"`
	Tree          []traceWireNode   `json:"call_tree"`
	Total         int               `json:"total"`
	FileCount     int               `json:"file_count"`
	Immediate     []compactRefGroup `json:"immediate"`
	ImmediateMore int               `json:"immediate_omitted"`
}

// walk visits every node with its depth, resolving the file index.
func (d traceWireDoc) walk(fn func(n traceWireNode, file string, depth int)) {
	var rec func(nodes []traceWireNode, depth int)
	rec = func(nodes []traceWireNode, depth int) {
		for _, n := range nodes {
			file := ""
			if n.File >= 0 && n.File < len(d.Files) {
				file = d.Files[n.File]
			}
			fn(n, file, depth)
			rec(n.Children, depth+1)
		}
	}
	rec(d.Tree, 0)
}

// TestCallTrace_CompactJSON_SmallerSameFacts runs the SAME trace with the
// default XML and with compact_json over the wire and pins that compact_json
// is one JSON document (provenance in _meta), far smaller, keeps every node's
// name, file, line and depth, the call lines, caller_kind, cycle flag and
// totals, uses repo-relative paths through a files table, and makes no LLM
// call. The existing compact=true stays the XML tree without narrative.
//
// RED-on-revert: drop the compact_json branch in handleCallTrace and the call
// returns the default XML.
func TestCallTrace_CompactJSON_SmallerSameFacts(t *testing.T) {
	root := t.TempDir()
	defer setupCallTraceAgeSeam(t, buildClusteredTraceResult(root))()
	spy := &countingNarrativeLLM{narrative: "the narrative"}
	deps := analyze.Deps{LLM: spy, LLMHasKey: true}
	base := map[string]any{"repo": root, "symbol": "Serve"}

	def := textContentOf(t, callTraceOverWire(t, base, deps, ""))
	if spy.calls != 1 || !strings.Contains(def, "<narrative>") {
		t.Fatalf("spy not wired: default made %d LLM calls, want 1 with a narrative", spy.calls)
	}
	xmlCompact := textContentOf(t, callTraceOverWire(t, map[string]any{"repo": root, "symbol": "Serve", "compact": true}, deps, ""))
	if !strings.Contains(xmlCompact, "<response>") || strings.Contains(xmlCompact, "<narrative>") || spy.calls != 1 {
		t.Fatalf("compact=true must stay the XML tree without narrative (calls=%d):\n%s", spy.calls, truncForLog(xmlCompact, 300))
	}

	res := callTraceOverWire(t, map[string]any{"repo": root, "symbol": "Serve", "compact_json": true}, deps, "")
	cmp := textContentOf(t, res)
	if spy.calls != 1 {
		t.Fatalf("compact_json must make no LLM call, total calls now %d", spy.calls)
	}
	if !json.Valid([]byte(cmp)) || strings.Contains(cmp, "<!--") {
		t.Fatalf("compact_json must be one JSON document:\n%s", truncForLog(cmp, 400))
	}
	if _, ok := res.Meta["provenance"]; !ok {
		t.Fatalf("compact_json must declare a JSON document so provenance travels in _meta, got %#v", res.Meta)
	}
	if 2*len(cmp) > len(def) {
		t.Fatalf("compact_json %d bytes must be <= 50%% of default %d bytes", len(cmp), len(def))
	}
	if strings.Contains(cmp, root) {
		t.Fatalf("compact_json must use repo-relative paths, found the checkout root in:\n%s", cmp)
	}

	var doc traceWireDoc
	if err := json.Unmarshal([]byte(cmp), &doc); err != nil {
		t.Fatal(err)
	}
	if !doc.Compact || doc.Symbol != "Serve" || doc.Direction != "callees" || doc.Tier != "enhanced" ||
		doc.TotalNodes != 25 || doc.MaxDepth != 2 || doc.Resolved != 22 || doc.Unresolved != 3 || doc.Condensed != "" || doc.Narrative != "" {
		t.Fatalf("marker/identity/stats wrong: %+v", doc)
	}
	// Same facts as the default XML tree: (name, file, line, depth) per node.
	type fact struct {
		name, file string
		line       uint32
		depth      int
	}
	want := map[fact]bool{}
	var walkXML func(nodes []xmlTraceNode, depth int)
	walkXML = func(nodes []xmlTraceNode, depth int) {
		for _, n := range nodes {
			want[fact{n.Name, strings.TrimPrefix(n.File, root+"/"), n.Line, depth}] = true
			walkXML(n.Children, depth+1)
		}
	}
	var defResp xmlTraceResponse
	xmlBody, _, _ := strings.Cut(def, "<!--")
	if err := xml.Unmarshal([]byte(xmlBody), &defResp); err != nil {
		t.Fatalf("parse default: %v", err)
	}
	walkXML(defResp.Trace.Nodes, 0)
	got := map[fact]bool{}
	var cycles, tests, callLines int
	doc.walk(func(n traceWireNode, file string, depth int) {
		name := n.Name
		if i := strings.LastIndex(name, "."); i >= 0 {
			name = name[i+1:]
		}
		got[fact{name, file, n.Line, depth}] = true
		if n.Cycle {
			cycles++
		}
		if n.CallerKind == "test" {
			tests++
		}
		if n.CallLine > 0 {
			callLines++
		}
	})
	if len(want) != 25 || len(got) != 25 {
		t.Fatalf("default has %d nodes, compact %d, want 25/25", len(want), len(got))
	}
	for f := range want {
		if !got[f] {
			t.Errorf("compact lost node %+v", f)
		}
	}
	if cycles != 1 || tests != 18 || callLines != 24 {
		t.Errorf("cycle/caller_kind/call_line lost: cycles=%d tests=%d callLines=%d, want 1/18/24", cycles, tests, callLines)
	}
	if doc.Tree[0].Name != "Server.Serve" {
		t.Errorf("root must carry its receiver, got %q", doc.Tree[0].Name)
	}
	if strings.Contains(cmp, "signature") || strings.Contains(cmp, "end") {
		t.Errorf("compact_json must drop signature/end line:\n%s", truncForLog(cmp, 300))
	}
}

// TestCallTrace_CompactJSON_Condensed_CompleteJSONWithSpill pins the compact
// ladder at the wire: a tree too big for DefaultBudget condenses to a
// complete JSON depth-1 document that states how many nodes were elided,
// names the condensation in the body and in _meta, and points at the spill.
func TestCallTrace_CompactJSON_Condensed_CompleteJSONWithSpill(t *testing.T) {
	root := t.TempDir()
	defer setupCallTraceAgeSeam(t, buildLargeTraceResult())()
	outDir := t.TempDir()
	res := callTraceOverWire(t, map[string]any{"repo": root, "symbol": "HandleRequest", "compact_json": true}, callTraceLadderDeps(), outDir)
	text := textContentOf(t, res)
	if !json.Valid([]byte(text)) || len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("condensed compact_json must be valid JSON within %d bytes, got %d:\n%s", mcpmeta.DefaultBudget, len(text), truncForLog(text, 400))
	}
	var doc traceWireDoc
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(doc.Condensed, "depth-1") || doc.Elided != 250 || doc.TotalNodes != 301 || len(doc.Tree) != 1 || len(doc.Tree[0].Children) != 50 {
		t.Fatalf("want depth-1 with 250 elided of 301 and 50 children, got condensed=%q elided=%d total=%d tree=%+v", doc.Condensed, doc.Elided, doc.TotalNodes, doc.Tree)
	}
	for _, c := range doc.Tree[0].Children {
		if len(c.Children) != 0 {
			t.Fatalf("depth-1 must drop grandchildren: %+v", c)
		}
	}
	if metaMap(t, res, "condensed")["name"] != "depth-1" {
		t.Fatalf("_meta.condensed.name wrong: %#v", res.Meta)
	}
	if path, _ := metaMap(t, res, "full_result")["path"].(string); path == "" {
		t.Fatalf("_meta.full_result.path missing: %#v", res.Meta)
	} else if _, err := os.Stat(path); err != nil {
		t.Fatalf("spill file: %v", err)
	}
}

// TestCallTrace_CompactJSON_EveryRungCompleteJSON walks the budget down from
// large to the 512-byte floor and pins that every compact rung — full,
// depth-1, counts, minimal — is reached, is complete JSON inside its budget
// (also with a long spill directory), and keeps the symbol and the totals.
func TestCallTrace_CompactJSON_EveryRungCompleteJSON(t *testing.T) {
	res := buildLargeTraceResult()
	out := callTraceOutput{
		Symbol: strings.Repeat("Receiver.", 12) + "HandleRequest", Direction: "callers", CallTree: res.Tree,
		Stats: traceStats{TotalNodes: 301, MaxDepth: 2, Resolved: 301}, Tier: "basic",
		Warm: callgraph.WarmPending, ProductionCallerCount: 50,
	}
	outDir := t.TempDir() + strings.Repeat("/spill-dir", 6)
	budgets := []int{mcpmeta.MinBudget}
	for b := 60000; b > mcpmeta.MinBudget; b = b*9/10 - 1 {
		budgets = append(budgets, b)
	}
	seen := map[string]bool{}
	for _, budget := range budgets {
		body, meta := renderCallTraceCompact(out, "", nil, outDir, budget)
		if !json.Valid([]byte(body)) || len(body) > budget {
			t.Fatalf("budget=%d: want complete JSON within budget, got %d bytes:\n%s", budget, len(body), body)
		}
		var doc traceWireDoc
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		if !doc.Compact || doc.Symbol == "" || doc.Direction != "callers" {
			t.Fatalf("budget=%d: identity lost: %s", budget, body)
		}
		name := "full"
		if c, ok := meta["condensed"].(map[string]any); ok {
			name, _ = c["name"].(string)
		}
		seen[name] = true
	}
	for _, name := range []string{"full", "depth-1", "counts", "minimal"} {
		if !seen[name] {
			t.Errorf("rung %q never reached across the budget sweep: %v", name, seen)
		}
	}
}

// TestCallTrace_CompactJSON_StatusAndAmbiguityAreJSON pins that the
// building-status short-circuit is JSON for a compact_json client and is
// declared a JSON document (so no XML footer follows it).
func TestCallTrace_CompactJSON_StatusAndAmbiguityAreJSON(t *testing.T) {
	ctx := seedProvenanceSlot(context.Background())
	res := callTraceStatusResult(ctx, CallTraceInput{Symbol: "Serve", CompactJSON: true}, "building", "graph is building; retry")
	var doc struct{ Symbol, Status, Message string }
	if err := json.Unmarshal([]byte(textContentOf(t, res)), &doc); err != nil || doc.Status != "building" || doc.Symbol != "Serve" || doc.Message == "" {
		t.Fatalf("status must be JSON for compact_json: %v %+v", err, doc)
	}
	if !jsonDocumentDeclared(ctx) {
		t.Fatal("status response must declare a JSON document")
	}
	plain := callTraceStatusResult(seedProvenanceSlot(context.Background()), CallTraceInput{Symbol: "Serve"}, "building", "x")
	if got := textContentOf(t, plain); !strings.Contains(got, "<response>") {
		t.Fatalf("default status must stay XML, got %s", got)
	}
}

func TestCompactMissingSymbol(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(root+"/test.py", []byte("def present(): pass\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := seedProvenanceSlot(context.Background())
	trace, err := handleCallTrace(ctx, CallTraceInput{Repo: root, Symbol: "absent", CompactJSON: true}, callTraceLadderDeps(), nil, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	imp, err := handleImpact(ctx, ImpactInput{Repo: root, Symbol: "absent", Compact: true}, impactLadderDeps(), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	for name, res := range map[string]*mcp.CallToolResult{"trace": trace, "impact": imp} {
		var doc struct{ Symbol, Error string }
		body := textContentOf(t, res)
		if !res.IsError || json.Unmarshal([]byte(body), &doc) != nil || doc.Symbol != "absent" || doc.Error == "" {
			t.Errorf("%s: want JSON error for missing symbol, got %s", name, body)
		}
	}
}
