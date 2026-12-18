package main

import (
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// tookMS reads _meta.took_ms as the int64 the wrapper stored.
func tookMS(t *testing.T, res *mcp.CallToolResult) int64 {
	t.Helper()
	v, ok := res.Meta["took_ms"].(int64)
	if !ok {
		t.Fatalf("_meta.took_ms must be an int64, got %#v (meta %v)", res.Meta["took_ms"], res.Meta)
	}
	return v
}

// TestAddTookMeta_OnEveryResponse verifies that the addTool wrapper reports
// the duration in _meta.took_ms of every non-error tool response and leaves
// the text exactly as the handler produced it (#1143, on top of the
// observability contract from #572).
//
// RED-on-revert: put the text footer back (or drop setResultMeta) and the
// byte-for-byte or the _meta assertion fails.
func TestAddTookMeta_OnEveryResponse(t *testing.T) {
	// Simulate what the addTool wrapper does after a handler returns.
	res := textResult("hello world")
	applyBudgetAndTook(res, 42*time.Millisecond, mcpmeta.Envelope{})

	if got := textContentOf(t, res); got != "hello world" {
		t.Fatalf("text must equal the handler output byte for byte, got %q", got)
	}
	if ms := tookMS(t, res); ms != 42 {
		t.Fatalf("_meta.took_ms = %d, want 42", ms)
	}

	fast := textResult("quick")
	applyBudgetAndTook(fast, 0, mcpmeta.Envelope{})
	if ms := tookMS(t, fast); ms != 1 {
		t.Fatalf("a sub-millisecond call must report took_ms=1, got %d", ms)
	}
}

// TestAddTookMeta_KeepsHandlerMeta verifies the wrapper adds to a handler's
// own _meta instead of replacing it (understand reports condensed/full_result
// there).
func TestAddTookMeta_KeepsHandlerMeta(t *testing.T) {
	res := textResult("{}")
	res.Meta = mcp.Meta{"condensed": "x"}
	applyBudgetAndTook(res, 3*time.Millisecond, mcpmeta.Envelope{})
	if res.Meta["condensed"] != "x" || tookMS(t, res) != 3 {
		t.Fatalf("handler meta must survive alongside took_ms, got %v", res.Meta)
	}
}

// TestAddTookMeta_NotOnErrors verifies that error results are returned
// unchanged (no budget shaping, no took_ms).
func TestAddTookMeta_NotOnErrors(t *testing.T) {
	res := errResult("something went wrong")
	applyBudgetAndTook(res, 10*time.Millisecond, mcpmeta.Envelope{})

	if got := textContentOf(t, res); got != "something went wrong" {
		t.Fatalf("error text must be unchanged, got:\n%s", got)
	}
	if res.Meta != nil {
		t.Fatalf("error result must not get _meta, got %v", res.Meta)
	}
}

// TestAddBudgetShaping_OverBudget verifies that the wrapper applies the
// default budget shaping to over-budget responses.
func TestAddBudgetShaping_OverBudget(t *testing.T) {
	long := strings.Repeat("line of content\n", 1000)
	res := textResult(long)
	applyBudgetAndTook(res, 5*time.Millisecond, mcpmeta.Envelope{})

	got := textContentOf(t, res)
	if len(got) >= len(long) {
		t.Fatalf("over-budget response must be shaped: got %d, orig %d", len(got), len(long))
	}
	if !strings.Contains(got, "[truncated:") {
		t.Fatalf("shaped response must have truncation footer")
	}
	if strings.Contains(got, "took_ms") {
		t.Fatalf("took_ms must not enter the text, got tail:\n%s", got[len(got)-100:])
	}
	if ms := tookMS(t, res); ms != 5 {
		t.Fatalf("shaped response must still report _meta.took_ms=5, got %d", ms)
	}
}

// TestAddBudgetShaping_SkipsAlreadyShaped verifies that a tool that already
// shaped its output (with a custom budget) is not double-shaped.
func TestAddBudgetShaping_SkipsAlreadyShaped(t *testing.T) {
	// Simulate a tool that shaped its own output.
	alreadyShaped := "head content\n[truncated: 500 more chars — pass offset=10]"
	res := textResult(alreadyShaped)
	applyBudgetAndTook(res, 1*time.Millisecond, mcpmeta.Envelope{})

	got := textContentOf(t, res)
	// Should not have a second truncation footer.
	count := strings.Count(got, "[truncated:")
	if count != 1 {
		t.Fatalf("already-shaped output must not be double-shaped: found %d truncation footers", count)
	}
}

// TestSoftDeadlineResult_Format verifies the partial-result helper produces
// the correct footer structure.
func TestSoftDeadlineResult_Format(t *testing.T) {
	res := softDeadlineResult("partial data here", "LLM analysis skipped", 30*time.Second)
	got := textContentOf(t, res)

	if !strings.Contains(got, "partial data here") {
		t.Fatalf("partial result must contain the body, got:\n%s", got)
	}
	if !strings.Contains(got, "partial: true") {
		t.Fatalf("partial result must contain 'partial: true' footer, got:\n%s", got)
	}
	if !strings.Contains(got, "retry_after_seconds:") {
		t.Fatalf("partial result must carry a retry hint (#688), got:\n%s", got)
	}
	if !strings.Contains(got, "LLM analysis skipped") {
		t.Fatalf("partial result must contain what was skipped, got:\n%s", got)
	}
	if strings.Contains(got, "took_ms") {
		t.Fatalf("took_ms must not enter the partial text, got:\n%s", got)
	}
	if ms := tookMS(t, res); ms != 30000 {
		t.Fatalf("partial result must carry _meta.took_ms=30000, got %d", ms)
	}
}

// TestBudgetOverride verifies the budget override resolution.
func TestBudgetOverride(t *testing.T) {
	if budgetOverride(0) != 8192 {
		t.Fatal("zero override must yield default")
	}
	if budgetOverride(4096) != 4096 {
		t.Fatal("valid override must be used")
	}
	if budgetOverride(100) < 512 {
		t.Fatal("tiny override must be clamped to MinBudget")
	}
}

// TestShapedPartialResult_LargeBody guards the #572 contract on the large-
// partial path: an over-budget partial body must be SHAPED FIRST so the
// `partial: true` and took_ms footers survive within budget — appending them
// to an un-shaped body would leave them beyond the boundary where the outer
// wrapper's re-shape (or the client's hard cut) silently destroys them.
func TestShapedPartialResult_LargeBody(t *testing.T) {
	body := strings.Repeat("<line>data</line>\n", 800) // ~14KB, over budget
	res := shapedPartialResult(body, mcpmeta.DefaultBudget,
		"narrow with focus=", "LLM stage skipped", 3*time.Second)
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatal("expected TextContent")
	}
	got := tc.Text
	if !strings.Contains(got, "partial: true") {
		t.Fatalf("partial footer must survive shaping, got tail:\n%s", got[len(got)-300:])
	}
	if strings.Contains(got, "took_ms") {
		t.Fatal("took_ms must not be in the text")
	}
	if ms := tookMS(t, res); ms != 3000 {
		t.Fatalf("partial path must carry _meta.took_ms=3000, got %d", ms)
	}
	if !strings.Contains(got, "[truncated:") {
		t.Fatal("over-budget body must carry the truncation footer")
	}
	if len(got) > mcpmeta.DefaultBudget+600 {
		t.Fatalf("shaped partial must stay near budget, got %d bytes", len(got))
	}
	if !mcpmeta.IsShaped(got) {
		t.Fatal("result must be marked shaped so the outer wrapper skips re-shaping")
	}
}

// TestDataflowFetchWindow verifies pagination pages beyond the default fetch
// are actually fetchable (review finding: fixed 50-fetch made offset>50 an
// always-empty page while the count attribute advertised more).
func TestDataflowFetchWindow(t *testing.T) {
	if got := dataflowFetchWindow(0, 0); got != dataflowMaxResults {
		t.Fatalf("default window = %d, want %d", got, dataflowMaxResults)
	}
	if got := dataflowFetchWindow(100, 50); got != 150 {
		t.Fatalf("offset page window = %d, want 150", got)
	}
	if got := dataflowFetchWindow(490, 50); got != dataflowFetchCap {
		t.Fatalf("capped window = %d, want %d", got, dataflowFetchCap)
	}
	if got := dataflowFetchWindow(-5, -5); got != dataflowMaxResults {
		t.Fatalf("negative inputs window = %d, want %d", got, dataflowMaxResults)
	}
}

// TestShapedPartialResult_FooterSurvivesWrapperReshape verifies #827: a partial
// result whose body is within ~reserve bytes of the budget must keep its
// partial footer intact after the addTool wrapper runs — the wrapper must not
// re-shape the combined text and cut the partial footer with a generic
// [truncated:] footer.
//
// Mutation: addtool.go shapedPartialResult, use mcpmeta.Shape and drop
// MarkBudgetApplied again -> the budget-50 and budget rows lose the partial footer.
func TestShapedPartialResult_FooterSurvivesWrapperReshape(t *testing.T) {
	const budget = mcpmeta.DefaultBudget
	// Reserve: the partial footer (~110 bytes). Computed the same way the
	// implementation does.
	elapsed := 3 * time.Second
	partialFooter := mcpmeta.PartialFooter("LLM stage skipped", mcpmeta.DefaultRetryAfterSeconds)
	reserve := len(partialFooter)

	makeBody := func(n int) string {
		// Line-structured so Shape's newline-aware cut keeps the head.
		var sb strings.Builder
		for sb.Len() < n {
			sb.WriteString("line of content\n")
		}
		return sb.String()[:n]
	}

	for _, row := range []struct {
		name    string
		bodyLen int
	}{
		{"budget-300", budget - 300},
		{"budget-120", budget - 120},
		{"budget-50", budget - 50},
		{"budget", budget},
		{"budget+500", budget + 500},
	} {
		t.Run(row.name, func(t *testing.T) {
			body := makeBody(row.bodyLen)
			res := shapedPartialResult(body, budget, "", "LLM stage skipped", elapsed)
			applyBudgetAndTook(res, elapsed, mcpmeta.Envelope{})
			got := textContentOf(t, res)

			if !strings.Contains(got, "partial: true") {
				t.Fatalf("partial footer must survive the wrapper, got tail:\n%s", got[len(got)-400:])
			}
			if !strings.Contains(got, "retry_after_seconds:") {
				t.Fatalf("retry hint must survive the wrapper, got tail:\n%s", got[len(got)-400:])
			}
			if !strings.HasSuffix(got, partialFooter) {
				t.Fatalf("final text must end with the partial footer, got tail:\n%s", got[len(got)-200:])
			}
			if ms := tookMS(t, res); ms != 3000 {
				t.Fatalf("_meta.took_ms = %d, want 3000", ms)
			}
			// The generic wrapper [truncated: footer is only acceptable when
			// the reserve step itself cut the body (bodyLen+reserve > budget).
			bodyWasCut := row.bodyLen+reserve > budget
			if !bodyWasCut && strings.Contains(got, "[truncated:") {
				t.Fatalf("budget-300 row must not gain a truncation footer, got:\n%s", got)
			}
			// And when the reserve does not fit, the body itself must be cut
			// (with its notice): plain Shape would leave it whole here.
			if bodyWasCut && !strings.Contains(got, "[truncated:") {
				t.Fatalf("body+reserve over budget: the body must be cut with a truncation notice, got tail:\n%s", got[len(got)-400:])
			}
			if len(got) > budget+400 {
				t.Fatalf("final text must stay within budget+400, got %d bytes", len(got))
			}
		})
	}
}

// TestShapedPartialResult_SmallBody_NotMarked verifies the no-op contract: a
// body far under budget comes out as body + partial footer and nothing else (the budget-applied marker is stripped by the wrapper).
func TestShapedPartialResult_SmallBody_NotMarked(t *testing.T) {
	body := strings.Repeat("x", 200)
	elapsed := 5 * time.Millisecond
	res := shapedPartialResult(body, mcpmeta.DefaultBudget, "", "LLM stage skipped", elapsed)
	applyBudgetAndTook(res, elapsed, mcpmeta.Envelope{})
	got := textContentOf(t, res)
	want := body + mcpmeta.PartialFooter("LLM stage skipped", mcpmeta.DefaultRetryAfterSeconds)
	if got != want {
		t.Fatalf("small body must come out as body + partial footer, nothing else:\n got %q\nwant %q", got, want)
	}
}
