package main

import (
	"context"
	"encoding/xml"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/anatolykoptev/vaelor/internal/research"
)

func TestFormatResearchResultCompact(t *testing.T) {
	in := CodeResearchInput{Repo: "x", Query: "Foo", Compact: true}
	r := &research.Result{
		Seeds: []research.SeedSymbol{{File: "a.go", Name: "Foo", Kind: "function"}},
		Graph: []research.LinkedFile{{RelPath: "b.go", Distance: 1, Symbols: []*parser.Symbol{{Name: "Bar"}}}},
		Map:   "a.go [seed]\n    Foo\n",
		Mode:  "keyword-only",
	}
	out := formatResearchResult(in, "/tmp/workspace", r)
	if strings.Contains(out, "<seeds>") {
		t.Errorf("compact mode must omit <seeds>, got:\n%s", out)
	}
	if strings.Contains(out, "<graph>") {
		t.Errorf("compact mode must omit <graph>, got:\n%s", out)
	}
	if !strings.Contains(out, "<map>") {
		t.Errorf("compact mode must still include <map>, got:\n%s", out)
	}
	if !strings.Contains(out, "<stats") {
		t.Errorf("compact mode must still include <stats>, got:\n%s", out)
	}
}

func TestFormatResearchResultNonCompact(t *testing.T) {
	// Regression: default (Compact=false) must still emit all sections.
	in := CodeResearchInput{Repo: "x", Query: "Foo"}
	r := &research.Result{
		Seeds: []research.SeedSymbol{{File: "a.go", Name: "Foo", Kind: "function"}},
		Graph: []research.LinkedFile{{RelPath: "b.go", Distance: 1}},
		Map:   "a.go [seed]\n    Foo\n",
		Mode:  "keyword-only",
	}
	out := formatResearchResult(in, "/tmp/workspace", r)
	for _, tag := range []string{"<seeds>", "<graph>", "<map>", "<stats"} {
		if !strings.Contains(out, tag) {
			t.Errorf("non-compact must include %s, got:\n%s", tag, out)
		}
	}
}

// Exercise the MCP handler, including the unexported, cross-package case.
// A high score alone is not evidence that two functions do the same thing.
func TestCodeResearchReuse(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"api/client.go":       "package api\nimport \"example.org/demo/billing\"\nfunc Run() { billing.Start() }\n",
		"billing/invoice.go":  "package billing\n" + goSum("invoiceTotal", "net") + "func Start() {}\n",
		"report/invoice.go":   "package report\n" + goSum("invoiceTotal", "net"),
		"report/unrelated.go": "package report\n" + goSum("other", "gross"),
	})
	old := codeResearchBuildFromRepo
	t.Cleanup(func() { codeResearchBuildFromRepo = old })
	called := 0
	codeResearchBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		called++
		return &callgraph.CallGraph{}, nil
	}
	in := CodeResearchInput{Repo: root, Query: "invoiceTotal", Language: "go", FindReuse: true, FromFile: "api/client.go", Compact: true}
	res, err := handleCodeResearch(t.Context(), in, analyze.Deps{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	body := textContentOf(t, res)
	var report reuseReport
	if err := xml.Unmarshal([]byte(body), &report); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	if called != 1 || len(report.Items) != 2 || report.From != in.FromFile || report.Mode != "reuse" {
		t.Fatalf("graph calls %d, output %s", called, body)
	}
	if report.Items[0].File != "billing/invoice.go" || report.Items[0].Relation != "import_hint" || report.Items[1].Relation != "no_direct_import_seen" {
		t.Fatal(body)
	}
	for _, item := range report.Items {
		if item.Name != "invoiceTotal" || item.Access != "package_only" || item.Line != 2 {
			t.Fatal(body)
		}
	}
	link := report.Items[1].Overlap
	if link == nil || link.File != report.Items[0].File || link.Measure != "same_text_except_name" || link.Percent != 100 {
		t.Fatal(body)
	}
	in.FromFile = "billing/invoice.go"
	in.Query = "Run"
	reverse, err := handleCodeResearch(t.Context(), in, analyze.Deps{}, nil)
	if err != nil || !strings.Contains(textContentOf(t, reverse), `relation="reverse_import_hint"`) {
		t.Fatalf("reverse import missing: %v %v", reverse, err)
	}
	in.FromFile = "../outside.go"
	bad, err := handleCodeResearch(t.Context(), in, analyze.Deps{}, nil)
	if err != nil || !bad.IsError {
		t.Fatalf("invalid origin accepted: %+v (%v)", bad, err)
	}
}

func TestCodeResearchReuseBudget(t *testing.T) {
	t.Parallel()
	c := research.ReuseCandidate{File: "a&b.go", Name: "Match", Line: 9, Reason: "matched <term>", Callers: []research.ReuseRef{{File: "x.go", Name: "Call", Line: 11}}}
	r := &research.Result{Reuse: []research.ReuseCandidate{c, {File: strings.Repeat("long", 200), Line: 9, Name: "Excess"}}}
	out := formatReuse(t.Context(), CodeResearchInput{FindReuse: true, MaxTokens: 128}, r)
	var result reuseReport
	if err := xml.Unmarshal([]byte(out), &result); err != nil || len(out) > 512 || !result.Truncated || len(result.Items) != 1 || result.Items[0].File != c.File || len(result.Items[0].Callers) != 1 {
		t.Fatalf("broken excerpt: %v %s", err, out)
	}
}

func TestCodeResearchReusePrefersSharedHelper(t *testing.T) {
	t.Parallel()
	r := &research.Result{Reuse: []research.ReuseCandidate{
		{Name: "First", File: "a.go", Relation: research.ReuseDirect, Callers: []research.ReuseRef{{Name: strings.Repeat("F", 600), File: "b.go"}}},
		{Name: "Second", File: "b.go", Relation: research.ReuseDirect},
		{Name: "Common", File: "shared.go", Relation: research.ReuseShared, Callers: []research.ReuseRef{{Name: "First", File: "a.go"}, {Name: "Second", File: "b.go"}}},
	}}
	out := formatReuse(t.Context(), CodeResearchInput{FindReuse: true, MaxTokens: 160}, r)
	var report reuseReport
	if err := xml.Unmarshal([]byte(out), &report); err != nil || !report.Truncated || len(report.Items) != 2 || report.Items[0].Name != "First" || report.Items[1].Name != "Common" || len(report.Items[1].Callers) == 0 {
		t.Fatalf("lost shared helper: %s", out)
	}
}

func TestCodeResearchReuseOverlapEvidence(t *testing.T) {
	t.Parallel()
	candidate := func(file, name, body string) research.ReuseCandidate {
		return research.ReuseCandidate{
			File: file, Line: 2, Name: name,
			Symbol: &parser.Symbol{Language: "go", Name: name, Kind: parser.KindFunction, Body: body},
		}
	}
	items := []research.ReuseCandidate{
		candidate("a.go", "ReadHosts", goLoadEdited("ReadHosts")),
		candidate("b.go", "LoadUsers", goLoad),
		candidate("c.go", "LoadCopy", strings.Replace(goLoad, "LoadUsers", "LoadCopy", 1)),
		candidate("d.go", "Count", goSum("Count", "units")),
	}
	links := reuseOverlaps(items)
	// Token normalization can make two non-identical bodies tie at 100%.
	tokenMatch := &reuseOverlap{Measure: "go_token_overlap", Percent: 100}
	exactMatch := &reuseOverlap{Measure: "same_text_except_name", Percent: 100}
	if bestOverlap(tokenMatch, exactMatch) != exactMatch || bestOverlap(exactMatch, tokenMatch) != exactMatch {
		t.Fatal("a normalized tie displaced identical text")
	}
	if links[0] != nil || links[3] != nil {
		t.Fatal("first item and unrelated code must not imply duplication")
	}
	if v := links[1]; v == nil || v.File != "a.go" || v.Measure != "go_token_overlap" || v.Percent < similarMinPercent {
		t.Fatalf("missing token overlap: %+v", v)
	}
	if v := links[2]; v == nil || v.File != "b.go" || v.Measure != "same_text_except_name" {
		t.Fatalf("identical text should outrank overlap: %+v", v)
	}
}

func TestCodeResearchReuseWireBudget(t *testing.T) {
	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })
	server := newTestServer(t)
	registerCodeResearch(server, Config{}, analyze.Deps{}, nil)
	var src strings.Builder
	src.WriteString("package p\n")
	for _, suffix := range "ABCDEFGH" {
		name := "reconcileOrders" + strings.Repeat("LongField", 128) + string(suffix)
		src.WriteString("func " + name + "() {}\n")
	}
	root := writeRepoFiles(t, map[string]string{"orders.go": src.String()})
	res := callSiteTool(t, server, codeResearchTool, map[string]any{"repo": root, "query": "reconcile orders", "find_reuse": true, "max_tokens": 50000})
	body := textContentOf(t, res)
	var parsed reuseReport
	if err := xml.Unmarshal([]byte(body), &parsed); err != nil || len(body) > mcpmeta.DefaultBudget || !parsed.Truncated || len(parsed.Items) == 0 {
		t.Fatalf("expected complete XML within transport budget: %d bytes, %d items, %v", len(body), len(parsed.Items), err)
	}
}
