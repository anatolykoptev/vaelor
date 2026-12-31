package main

import (
	"context"
	"log/slog"
	"reflect"
	"time"

	"github.com/anatolykoptev/vaelor/internal/argnorm"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// registeredToolInput records one tool's name and the reflect.Type of its MCP
// input struct. It is populated as a side effect of addTool — the single
// registration seam every tool MUST go through (guarded by
// TestNoDirectMCPServerAddTool). TestAllRegisteredToolsHaveParamDescriptions
// iterates this slice instead of a hardcoded tool list, so the description
// guard cannot rot the moment someone adds a tool: a new registerXxx → addTool
// call appends here automatically.
var registeredToolInputs []registeredToolInput

type registeredToolInput struct {
	Name string
	In   reflect.Type
}

// addTool is the budget-aware wrapper around argnorm.AddTool (which itself
// registers through mcpserver.AddTool and records the tool's accepted
// property set in the argnorm registry — see internal/argnorm/registry.go).
// Every tool registration in this package MUST go through addTool (guarded
// by TestNoDirectMCPServerAddTool in argnorm_registration_test.go): calling
// mcpserver.AddTool directly would bypass the argnorm registry, and the
// normalization middleware fail-closes on registry membership — the tool
// would be silently uncallable ("unknown tool"). addTool wraps the handler
// so every response also gets:
//
//  1. Response budget shaping (default 8 KB) — when the response text
//     exceeds the budget, the RANKED HEAD is kept and a continuation footer
//     is appended so the agent knows the tail was truncated and how to
//     narrow/paginate.
//  2. The duration in the result's _meta (took_ms, integer >= 1). It never
//     enters the text: a tool whose text is JSON must stay parseable.
//  3. A provenance envelope footer — rendered ONCE, after shaping, from the
//     merged envelope recorded by resolveRoot (path signals) and the tool
//     (freshness/hint). The code knows whether a response carries provenance;
//     it does not sniff rendered text to infer it. A handler that declared its
//     text a JSON document (declareJSONDocument) gets the envelope in
//     _meta.provenance instead of a comment after the document.
//
// Tools that accept a max_bytes / max_tokens override should call
// mcpmeta.Shape on their output text themselves before returning; the
// wrapper detects already-shaped output (mcpmeta.IsShaped) and skips
// double-shaping. _meta.took_ms is always set.
//
// Error results (IsError=true) are returned unchanged — they are already
// short and budget-shaping an error message would bury the diagnostic.
func addTool[In any](
	s *mcp.Server,
	t *mcp.Tool,
	h func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, error),
) {
	registeredToolInputs = append(registeredToolInputs, registeredToolInput{Name: t.Name, In: reflect.TypeFor[In]()})
	// Annotations come only from toolEffects (tool_annotations.go), so no
	// registerXxx carries its own copy. A tool missing from the table is left
	// unannotated and fails TestToolAnnotationsMatchTable.
	if a, ok := annotationsFor(t.Name); ok {
		t.Annotations = a
	}
	argnorm.AddTool(s, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, error) {
		// Seed the provenance slot so resolveRoot can record the (requested,
		// resolved) root pair AND the path signals into the envelope, and the
		// tool can record freshness/hint. After the handler returns, the
		// wrapper reads the merged envelope snapshot and renders the
		// provenance footer centrally — after shaping, so it survives budget
		// truncation.
		ctx = seedProvenanceSlot(ctx)
		t0 := time.Now()
		res, err := h(ctx, req, in)
		if err != nil {
			// mcpserver.AddTool (via argnorm.AddTool) converts errors to
			// toolError results; we let that happen by returning the error
			// as-is. No footer on errors.
			return res, err
		}
		if res == nil {
			return res, nil
		}
		// Skip shaping/footer for error results — they are short by construction.
		if res.IsError {
			return res, nil
		}
		elapsed := time.Since(t0)
		env := envelopeSnapshot(ctx)
		finishResult(res, elapsed, env, jsonDocumentDeclared(ctx))
		return res, nil
	})
}

// applyBudgetAndTook mutates res in place: applies the default response
// budget shaping to the first text content block, renders the provenance
// envelope footer (once, after shaping), and records the duration in
// _meta.took_ms. Already-shaped output (from a tool that applied a custom
// budget) is not re-shaped.
//
// The provenance footer is rendered AFTER shaping (not before) so it sits
// outside the truncated tail. env is the merged envelope from the
// provenance slot — resolveRoot contributed path signals (SourcePath,
// CheckoutLag), the tool contributed freshness (StaleWarning) and Hint.
// DurationMS is set here from the wrapper's own measurement; a recorded
// envelope's DurationMS is never used (the merge drops it). A zero-signal
// envelope (HasSignal == false) produces no footer at all — silence is
// load-bearing, a footer on every response trains the agent to ignore the
// field.
func applyBudgetAndTook(res *mcp.CallToolResult, elapsed time.Duration, env mcpmeta.Envelope) {
	finishResult(res, elapsed, env, false)
}

// finishResult is applyBudgetAndTook with the body kind made explicit:
// jsonDoc=true delivers the provenance envelope as _meta.provenance, leaving
// the text a single JSON document; false appends the XML-comment footer.
func finishResult(res *mcp.CallToolResult, elapsed time.Duration, env mcpmeta.Envelope, jsonDoc bool) {
	if res == nil || res.IsError {
		return
	}
	if len(res.Content) == 0 {
		return
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		return
	}
	text := tc.Text
	// Budget shaping — skip if the tool already shaped its output.
	if !mcpmeta.IsShaped(text) {
		text = mcpmeta.Shape(text, mcpmeta.DefaultBudget, "")
	}
	// Strip the budget-applied marker (if any) so it's not visible to the
	// agent — it was only there to prevent re-shaping (#582).
	text = mcpmeta.StripBudgetMarker(text)
	// Provenance — rendered ONCE, after shaping, from the merged envelope.
	// No sniffing: the code knows whether provenance was recorded; it does not
	// inspect the body for a sentinel. A body that QUOTES the sentinel (a
	// code_search over this repo's own source) or that APPENDS after its own
	// footer (a tool's condensation marker) still gets exactly one envelope —
	// the one recorded in the slot, rendered here.
	//
	// DurationMS is owned by the wrapper alone. The merge in recordEnvelope
	// never carries it from a recorded envelope; set it here from the
	// measured elapsed time so the envelope carries a real measurement, not a
	// measured-looking zero.
	env.DurationMS = elapsed.Milliseconds()
	if env.DurationMS < 1 {
		env.DurationMS = 1
	}
	if jsonDoc {
		if env.HasSignal() {
			setResultMeta(res, "provenance", env)
		}
	} else {
		text = appendMetaFooter(text, env)
	}
	setResultMeta(res, "took_ms", env.DurationMS)
	tc.Text = text
	res.Content[0] = tc
}

// setResultMeta sets one _meta key on res, creating the map when absent and
// leaving the handler's own keys intact.
func setResultMeta(res *mcp.CallToolResult, key string, value any) {
	if res.Meta == nil {
		res.Meta = mcp.Meta{}
	}
	res.Meta[key] = value
}

// softDeadlineResult wraps a partial result text with the partial footer
// and records the duration in _meta.took_ms. Used by tools that hit the soft deadline and need
// to return what they have so far.
func softDeadlineResult(text string, skipped string, elapsed time.Duration) *mcp.CallToolResult {
	return shapedPartialResult(text, mcpmeta.DefaultBudget, "", skipped, elapsed)
}

// shapedPartialResult shapes a partial result BODY first, then appends the
// partial footer. Shaping must precede the footer: appending it to an
// un-shaped over-budget body would leave it beyond the budget boundary, where
// the outer wrapper's re-shape (or the client's hard cut) silently destroys
// the `partial: true` signal — exactly the failure #572 exists to prevent.
//
// The body is shaped at budget-reserve, where reserve is the byte length of
// the footer appended below, so a body within ~reserve bytes of the budget
// keeps its partial footer instead of being cut by the wrapper's re-shape at
// DefaultBudget (#827). The duration goes to _meta.took_ms, not the text. When the body still fits after reserving, it is
// returned unchanged — the footer is appended below, and a budget-applied
// marker is appended as the LAST suffix so the wrapper skips re-shaping
// (StripBudgetMarker strips it before the agent sees the output).
func shapedPartialResult(text string, budget int, hint, skipped string, elapsed time.Duration) *mcp.CallToolResult {
	partialFooter := mcpmeta.PartialFooter(skipped, mcpmeta.DefaultRetryAfterSeconds)
	reserve := len(partialFooter)
	out := text
	if !mcpmeta.IsShaped(out) {
		out = mcpmeta.ShapeReserving(out, budget, reserve, hint)
	}
	out += partialFooter
	if !mcpmeta.IsShaped(out) {
		out = mcpmeta.MarkBudgetApplied(out)
	}
	res := textResult(out)
	setResultMeta(res, "took_ms", max(elapsed.Milliseconds(), 1))
	return res
}

// budgetOverride resolves a per-call max_bytes override against the default
// budget. Returns the effective budget in bytes. override <= 0 → default.
func budgetOverride(override int) int {
	return mcpmeta.ResolveBudget(override, mcpmeta.DefaultBudget)
}

// logSoftDeadlineHit records that a tool hit its soft deadline, for ops
// visibility. Non-fatal — just a structured log line.
func logSoftDeadlineHit(tool string, elapsed time.Duration) {
	slog.Warn("soft deadline hit — returning partial result",
		slog.String("tool", tool),
		slog.Duration("elapsed", elapsed),
	)
}
