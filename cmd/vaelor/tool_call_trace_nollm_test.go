package main

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/anatolykoptev/go-kit/llm"
	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// TestCallTrace_NoLLM_NarrativeEmpty verifies that buildCallTraceOutput returns
// core call-tree output with an empty Narrative when LLM is NoOp.
// augment-only category: PR2 of LLM-optional refactor.
//
// Tests generateNarrative's error-swallow path (returns "" on error) so that
// the augment tool's core output is not gated behind LLM availability.
func TestCallTrace_NoLLM_NarrativeEmpty(t *testing.T) {
	deps := analyze.Deps{
		LLM:       llm.NoOp{},
		LLMHasKey: false,
	}

	sym := &parser.Symbol{Name: "main", Kind: "function", File: "main.go", StartLine: 1, EndLine: 10}
	child := &parser.Symbol{Name: "helper", Kind: "function", File: "main.go", StartLine: 12, EndLine: 20}

	// Build a fake TraceResult with TotalNodes > 1 to trigger the Narrative branch.
	result := &callgraph.TraceResult{
		Root:       sym,
		Tree:       []callgraph.CallChainNode{{Symbol: sym, Children: []callgraph.CallChainNode{{Symbol: child}}}},
		TotalNodes: 2,
		MaxDepth:   1,
		Resolved:   2,
		Unresolved: 0,
	}

	output := buildCallTraceOutput(context.Background(), "main", "callees", result, deps, false)

	if len(output.CallTree) == 0 {
		t.Error("expected non-empty CallTree (core output must be present)")
	}
	if output.Narrative != "" {
		t.Errorf("expected empty Narrative with NoOp LLM, got: %q", output.Narrative)
	}
	if output.Symbol != "main" {
		t.Errorf("expected Symbol=main, got: %q", output.Symbol)
	}
}

func TestCallTraceHeuristicRatioSeparatesExact(t *testing.T) {
	result := &callgraph.TraceResult{
		TotalNodes: 4,
		MaxDepth:   1,
		Resolved:   1,
		Unresolved: 2,
	}
	heuristicField := reflect.ValueOf(result).Elem().FieldByName("Heuristic")
	if !heuristicField.IsValid() {
		t.Fatal("TraceResult.Heuristic missing")
	}
	heuristicField.SetInt(1)

	output := buildCallTraceOutput(context.Background(), "main", "callees", result, analyze.Deps{}, true)
	raw, err := json.Marshal(output.Stats)
	if err != nil {
		t.Fatalf("marshal stats: %v", err)
	}
	var stats map[string]any
	if err := json.Unmarshal(raw, &stats); err != nil {
		t.Fatalf("unmarshal stats: %v", err)
	}
	if stats["heuristic"] != float64(1) {
		t.Errorf("heuristic = %v, want 1", stats["heuristic"])
	}
	if stats["resolved_meaning"] != "exact edges only" {
		t.Errorf("resolved_meaning = %v, want exact edges only", stats["resolved_meaning"])
	}
	if stats["resolved_ratio"] != float64(0.25) {
		t.Errorf("resolved_ratio = %v, want 0.25 (exact/(exact+heuristic+unresolved))", stats["resolved_ratio"])
	}
}
