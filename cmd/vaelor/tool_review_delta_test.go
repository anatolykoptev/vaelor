package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/review"
)

// buildLargeImpacted returns n synthetic impacted symbols with varied
// distance/confidence so ranking behaviour is actually exercised (not just
// count truncation on an already-uniform slice).
func buildLargeImpacted(n int) []review.ImpactedSymbol {
	out := make([]review.ImpactedSymbol, n)
	for i := 0; i < n; i++ {
		out[i] = review.ImpactedSymbol{
			Name:       fmt.Sprintf("Symbol%03d", i),
			File:       fmt.Sprintf("pkg/file%03d.go", i%40),
			Distance:   1 + i%5, // distances 1..5, cycling
			Confidence: float64(100-i%100) / 100.0,
			ChangedBy:  "ChangedFn",
		}
	}
	return out
}

// TestBuildDeltaXML_NoWarningsOmitsElement keeps the warm path byte-identical:
// an empty warnings channel must not materialize even an empty <warnings>
// element in review XML.
func TestBuildDeltaXML_NoWarningsOmitsElement(t *testing.T) {
	resp := buildDeltaXML(&review.DeltaResult{})
	data, err := xml.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(data), "<warnings") {
		t.Fatalf("warm path must omit warnings element, got: %s", firstN(string(data), 300))
	}
}

// TestCapImpactedSymbols_DefaultCapsTo50WithHonestMarker builds a 300-entry
// impacted list (the shape #391 dogfooding hit on a real multi-day delta) and
// asserts the default response caps to maxReviewImpacted, reports the TRUE
// total (300, not the capped count), and marks truncated=true — nothing is
// silently dropped.
func TestCapImpactedSymbols_DefaultCapsTo50WithHonestMarker(t *testing.T) {
	result := &review.DeltaResult{
		ImpactedSymbols: buildLargeImpacted(300),
		Risk:            review.RiskGuidance{RiskLevel: "medium"},
	}
	resp := buildDeltaXML(result)

	capped := capImpactedSymbols(resp.ImpactedSymbols.Symbols, maxReviewImpacted, false)

	if capped.Total != 300 {
		t.Fatalf("Total = %d, want 300 (true count, unaffected by capping)", capped.Total)
	}
	if capped.Shown != maxReviewImpacted {
		t.Fatalf("Shown = %d, want %d", capped.Shown, maxReviewImpacted)
	}
	if len(capped.Symbols) != maxReviewImpacted {
		t.Fatalf("len(Symbols) = %d, want %d", len(capped.Symbols), maxReviewImpacted)
	}
	if !capped.Truncated {
		t.Fatal("Truncated = false, want true (300 > 50)")
	}

	// Ranking check: the shown entries must be the most meaningful ones —
	// distance 1 (closest) sorted ahead of any higher-distance entry, and
	// within equal distance, higher confidence first. A naive source-order
	// prefix would NOT guarantee this since input cycles distance 1..5.
	for i := 1; i < len(capped.Symbols); i++ {
		prev, cur := capped.Symbols[i-1], capped.Symbols[i]
		if prev.Distance > cur.Distance {
			t.Fatalf("entries not distance-ranked: [%d].Distance=%d > [%d].Distance=%d", i-1, prev.Distance, i, cur.Distance)
		}
		if prev.Distance == cur.Distance && prev.Confidence < cur.Confidence {
			t.Fatalf("entries not confidence-ranked within equal distance: [%d].Confidence=%v < [%d].Confidence=%v",
				i-1, prev.Confidence, i, cur.Confidence)
		}
	}

	// The XML itself must carry the marker as attributes on <impacted_symbols>,
	// not bury it in prose — a consumer parsing XML must see it structurally.
	resp.ImpactedSymbols = capped
	data, err := xml.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	out := string(data)
	if !strings.Contains(out, `total="300"`) {
		t.Errorf("marshaled XML missing total=\"300\": %s", firstN(out, 400))
	}
	if !strings.Contains(out, `shown="50"`) {
		t.Errorf("marshaled XML missing shown=\"50\": %s", firstN(out, 400))
	}
	if !strings.Contains(out, `truncated="true"`) {
		t.Errorf("marshaled XML missing truncated=\"true\": %s", firstN(out, 400))
	}
}

// TestCapImpactedSymbols_FullImpactReturnsComplete verifies the opt-in
// full_impact path (full=true) returns every entry, uncapped, with
// Truncated=false — the escape hatch the default cap must not foreclose.
func TestCapImpactedSymbols_FullImpactReturnsComplete(t *testing.T) {
	result := &review.DeltaResult{
		ImpactedSymbols: buildLargeImpacted(300),
	}
	resp := buildDeltaXML(result)

	full := capImpactedSymbols(resp.ImpactedSymbols.Symbols, maxReviewImpacted, true)

	if full.Total != 300 {
		t.Fatalf("Total = %d, want 300", full.Total)
	}
	if full.Shown != 300 {
		t.Fatalf("Shown = %d, want 300 (uncapped)", full.Shown)
	}
	if len(full.Symbols) != 300 {
		t.Fatalf("len(Symbols) = %d, want 300", len(full.Symbols))
	}
	if full.Truncated {
		t.Fatal("Truncated = true, want false — full_impact must not report truncation")
	}

	// Every distinct symbol name from the input must be present — full means
	// full, not "capped at some other, larger number".
	seen := make(map[string]bool, len(full.Symbols))
	for _, s := range full.Symbols {
		seen[s.Name] = true
	}
	for i := 0; i < 300; i++ {
		name := fmt.Sprintf("Symbol%03d", i)
		if !seen[name] {
			t.Fatalf("full_impact dropped %s — opt-in list must be complete", name)
		}
	}
}

// TestCapImpactedSymbols_SmallListNotTruncated guards against a cap that
// fires even when there's nothing to truncate.
func TestCapImpactedSymbols_SmallListNotTruncated(t *testing.T) {
	result := &review.DeltaResult{
		ImpactedSymbols: buildLargeImpacted(5),
	}
	resp := buildDeltaXML(result)

	capped := capImpactedSymbols(resp.ImpactedSymbols.Symbols, maxReviewImpacted, false)
	if capped.Truncated {
		t.Fatal("Truncated = true for a 5-entry list under the 50 cap")
	}
	if capped.Total != 5 || capped.Shown != 5 || len(capped.Symbols) != 5 {
		t.Fatalf("got Total=%d Shown=%d len=%d, want all 5", capped.Total, capped.Shown, len(capped.Symbols))
	}
}

// TestBuildDeltaXML_ImpactedSymbolsCarriesFullBaseline verifies buildDeltaXML
// itself (used by both review_delta and review_pr) reports an honest,
// uncapped Total/Shown baseline — review_pr's dry-run path marshals this
// directly without calling capImpactedSymbols, so it must not silently
// under-report.
func TestBuildDeltaXML_ImpactedSymbolsCarriesFullBaseline(t *testing.T) {
	result := &review.DeltaResult{
		ImpactedSymbols: buildLargeImpacted(120),
	}
	resp := buildDeltaXML(result)
	if resp.ImpactedSymbols.Total != 120 {
		t.Fatalf("baseline Total = %d, want 120", resp.ImpactedSymbols.Total)
	}
	if resp.ImpactedSymbols.Shown != 120 {
		t.Fatalf("baseline Shown = %d, want 120", resp.ImpactedSymbols.Shown)
	}
	if resp.ImpactedSymbols.Truncated {
		t.Fatal("baseline Truncated = true, want false (buildDeltaXML never caps)")
	}
	if len(resp.ImpactedSymbols.Symbols) != 120 {
		t.Fatalf("len(Symbols) = %d, want 120", len(resp.ImpactedSymbols.Symbols))
	}
}

// TestSizeReduction_BeforeAfterDemo renders the SAME 300-impacted-symbol
// synthetic delta with the old shape (full_impact=true, i.e. what every
// response looked like before this change) vs the new default (capped), and
// logs the char-count drop. Not a pass/fail assertion beyond "after < before"
// — it exists to make the #391 size reduction visible in `go test -v` output.
func TestSizeReduction_BeforeAfterDemo(t *testing.T) {
	result := &review.DeltaResult{
		ChangedFiles: []review.FileDiff{
			{Path: "internal/review/delta.go", Added: 40, Removed: 12},
		},
		ImpactedSymbols: buildLargeImpacted(300),
		Risk:            review.RiskGuidance{RiskLevel: "medium", RiskScore: 0.5},
	}
	resp := buildDeltaXML(result)

	before := resp
	before.ImpactedSymbols = capImpactedSymbols(resp.ImpactedSymbols.Symbols, maxReviewImpacted, true) // full_impact=true == pre-#391 shape
	beforeData, err := xml.Marshal(before)
	if err != nil {
		t.Fatalf("marshal before: %v", err)
	}

	after := resp
	after.ImpactedSymbols = capImpactedSymbols(resp.ImpactedSymbols.Symbols, maxReviewImpacted, false) // new default
	afterData, err := xml.Marshal(after)
	if err != nil {
		t.Fatalf("marshal after: %v", err)
	}

	beforeLen, afterLen := len(beforeData), len(afterData)
	t.Logf("#391 size demo (300 impacted_symbols): before=%d chars, after=%d chars, drop=%d chars (%.0f%%)",
		beforeLen, afterLen, beforeLen-afterLen, 100*float64(beforeLen-afterLen)/float64(beforeLen))

	if afterLen >= beforeLen {
		t.Fatalf("expected capped default (%d) < full (%d)", afterLen, beforeLen)
	}
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func deltaGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := review.GitExec(t.Context(), dir, args...)
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(out)
}

func commitDeltaFile(t *testing.T, dir, name, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	deltaGit(t, dir, "add", ".")
	deltaGit(t, dir, "commit", "-m", "add "+name)
}

// oxredFixture is a v0.2.13 report for main..feature, plus free-text fields
// that must never reach the response.
func oxredFixture(t *testing.T, dir string) map[string]any {
	t.Helper()
	return map[string]any{
		"tool": "oxred", "repo": dir,
		"base_ref":   deltaGit(t, dir, "rev-parse", "main"),
		"merge_base": deltaGit(t, dir, "merge-base", "main", "feature"),
		"head":       deltaGit(t, dir, "rev-parse", "feature"),
		"verdict":    "PARTIAL", "exit_code": 11, "reason_class": "judged", "duration_s": 67, "sandbox": "on", "gates": "on",
		"tests": []map[string]any{
			{"id": ".::TestRed", "adapter": "go", "name": "TestRed", "unit": ".", "verdict": "RED", "decided_by": "revert"},
			{"id": ".::TestFoo", "adapter": "go", "name": "TestFoo", "unit": ".", "verdict": "NOT_RED", "decided_by": "fine_revert", "output": "LEAK-output"},
		},
		"coverage":     map[string]any{"supported": true, "covered": 3, "total": 4, "reason": "LEAK-reason"},
		"uncovered":    []map[string]any{{"file": "x.go", "lines": []int{70}}},
		"line_mutants": map[string]any{"generated": 7, "tried": 7, "killed": 6, "survived": 1},
		"findings":     []map[string]any{{"detector": "surviving_mutant", "file": "x.go", "line": 48, "text": "LEAK-mutant"}, {"detector": "other", "file": "LEAK-other", "line": 1}},
		"command":      "LEAK-command",
	}
}

func oxredJSON(t *testing.T, report map[string]any) string {
	t.Helper()
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// reviewWithOxRed reviews main..feature through the production handler and the
// wrapper's budget shaping.
func reviewWithOxRed(t *testing.T, dir, report string) (string, xmlDeltaResponse) {
	t.Helper()
	orig := reviewDeltaBuildFromRepo
	defer func() { reviewDeltaBuildFromRepo = orig }()
	reviewDeltaBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{Tier: "basic"}, nil
	}
	res, err := handleReviewDelta(t.Context(),
		ReviewDeltaInput{Repo: dir, Base: "main", Head: "feature", OxRedReport: report}, analyze.Deps{}, nil, "")
	if err != nil {
		t.Fatalf("handleReviewDelta: %v", err)
	}
	if res.IsError {
		t.Fatalf("tool error: %s", textContentOf(t, res))
	}
	applyBudgetAndTook(res, time.Millisecond, mcpmeta.Envelope{})
	text := textContentOf(t, res)
	return text, parseDelta(t, text)
}

func TestHandleReviewDelta_OxRedReport(t *testing.T) {
	dir := deltaTestGitRepo(t)
	plain, without := reviewWithOxRed(t, dir, "")
	if strings.Contains(plain, "<oxred") {
		t.Fatalf("no report was supplied, got: %s", plain)
	}

	report := oxredFixture(t, dir)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	report["repo"] = link
	text, got := reviewWithOxRed(t, dir, oxredJSON(t, report))

	if strings.Contains(text, "LEAK") {
		t.Errorf("free text from the report leaked: %s", text)
	}
	if !reflect.DeepEqual(got.Risk, without.Risk) || !reflect.DeepEqual(got.Untested, without.Untested) ||
		!reflect.DeepEqual(got.ChangedSymbols, without.ChangedSymbols) {
		t.Error("the report changed the static review")
	}
	o := got.OxRed
	if o == nil || o.Status != "available" {
		t.Fatalf("report not available: %s", text)
	}
	if o.Verdict != "PARTIAL" || o.ReasonClass != "judged" || o.Source != "supplied" || o.Trust != "unverified" ||
		o.Scope != "committed range only" || o.Sandbox != "on" || o.Gates != "on" || o.Duration == nil || *o.Duration != 67 {
		t.Errorf("headline = %+v", o)
	}
	if o.Range.Comparison != "same" {
		t.Errorf("range = %+v", o.Range)
	}
	wantFirst := xmlOxRedTest{Name: "TestFoo", Unit: ".", Adapter: "go", Verdict: "NOT_RED", DecidedBy: "fine_revert"}
	if o.Tests.Total != 2 || o.Tests.Red != 1 || o.Tests.NotRed != 1 || o.Tests.Tests[0] != wantFirst {
		t.Errorf("tests = %+v", o.Tests)
	}
	if c := o.Coverage; !c.Supported || !c.Incomplete || c.Covered == nil || *c.Covered != 3 || *c.Total != 4 {
		t.Errorf("coverage = %+v", c)
	}
	if o.Uncovered.TotalLines != 1 || o.Uncovered.Files[0].Path != "x.go" || o.Uncovered.Files[0].Lines != "70" {
		t.Errorf("uncovered = %+v", o.Uncovered)
	}
	if !slices.Equal(o.Mutants.Locations, []xmlSurvivor{{Path: "x.go", Line: 48}}) {
		t.Errorf("survivor locations = %v", o.Mutants.Locations)
	}
	if o.Mutants.Killed != 6 || o.Mutants.Survived != 1 {
		t.Errorf("mutants = %+v", o.Mutants)
	}
}

func TestHandleReviewDelta_OxRedEquivalence(t *testing.T) {
	dir := deltaTestGitRepo(t)
	report := oxredFixture(t, dir)
	report["line_mutants"] = map[string]int{"generated": 3, "tried": 3, "survived": 3}
	report["findings"] = []map[string]any{
		{"detector": "surviving_mutant", "file": "x.go", "line": 4, "equivalence": "candidate", "equivalence_reason": "single_group"},
		{"detector": "surviving_mutant", "file": "x.go", "line": 6, "equivalence": "equivalent", "equivalence_reason": "LEAK raw data"},
		{"detector": "surviving_mutant", "file": "x.go", "line": 8, "equivalence": "LEAK", "equivalence_reason": "LEAK"},
	}
	text, got := reviewWithOxRed(t, dir, oxredJSON(t, report))
	want := []xmlSurvivor{
		{Path: "x.go", Line: 4, Equivalence: "candidate", Reason: "single_group"},
		{Path: "x.go", Line: 6, Equivalence: "equivalent", Reason: "unrecognized"},
		{Path: "x.go", Line: 8},
	}
	if strings.Contains(text, "LEAK") || got.OxRed == nil || got.OxRed.Mutants == nil || got.OxRed.Mutants.Survived != 3 || !slices.Equal(got.OxRed.Mutants.Locations, want) {
		t.Fatalf("unexpected survivor evidence: %s", text)
	}
}

func TestHandleReviewDelta_OxRedUnavailableKeepsReview(t *testing.T) {
	dir := deltaTestGitRepo(t)
	with := func(key string, value any) string {
		report := oxredFixture(t, dir)
		report[key] = value
		return oxredJSON(t, report)
	}
	head := deltaGit(t, dir, "rev-parse", "feature")
	for _, tc := range []struct{ name, report, reason string }{
		{"path instead of text", filepath.Join(dir, "report.json"), "malformed"},
		{"other tool", with("tool", "LEAK"), "not an OxRed report"},
		{"unknown verdict", with("verdict", "LEAK"), "unrecognized verdict"},
		{"verdict contradicts exit code", with("verdict", "RED"), "disagree"},
		{"impossible coverage", with("coverage", map[string]any{"supported": true, "covered": 5, "total": 4}), "impossible"},
		{"impossible mutation totals", with("line_mutants", map[string]any{"generated": 1, "tried": 1, "killed": 1, "survived": 1}), "impossible"},
		{"too large", strings.Repeat(" ", maxOxRedReportBytes+1), "4 MiB"},
		{"other repository", with("repo", t.TempDir()), "different repository"},
		{"relative repository", with("repo", "."), "different repository"},
		{"stale base", with("base_ref", head), "stale report: base_ref differ"},
		{"stale merge base", with("merge_base", head), "stale report: merge_base differ"},
		{"abbreviated head", with("head", head[:12]), "stale report: head differ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, got := reviewWithOxRed(t, dir, tc.report)
			if got.OxRed == nil || got.OxRed.Status != "unavailable" || !strings.Contains(got.OxRed.Reason, tc.reason) {
				t.Errorf("oxred = %+v, want unavailable: %s", got.OxRed, tc.reason)
			}
			if got.OxRed != nil && (got.OxRed.Verdict != "" || got.OxRed.Tests != nil) {
				t.Errorf("an unavailable report still shows results: %+v", got.OxRed)
			}
			if strings.Contains(text, "LEAK") {
				t.Errorf("report text leaked: %s", text)
			}
			if len(got.ChangedFiles) != 1 || len(got.ChangedSymbols) == 0 {
				t.Errorf("static review lost: %s", text)
			}
		})
	}
}

func TestAdaptOxRedReport_RejectsRemoteRepo(t *testing.T) {
	dir := deltaTestGitRepo(t)
	_, got := adaptOxRedReport(t.Context(),
		ReviewDeltaInput{Repo: "owner/repo", Base: "main", Head: "feature", OxRedReport: oxredJSON(t, oxredFixture(t, dir))}, dir, nil)
	if got == nil || got.Status != "unavailable" || !strings.Contains(got.Reason, "local checkout") {
		t.Errorf("oxred = %+v", got)
	}
}

func TestHandleReviewDelta_OxRedDivergentRange(t *testing.T) {
	dir := deltaTestGitRepo(t)
	commitDeltaFile(t, dir, "main_only.go", "package main\nfunc MainOnly() {}\n")

	_, got := reviewWithOxRed(t, dir, oxredJSON(t, oxredFixture(t, dir)))
	o := got.OxRed
	if o == nil || o.Status != "available" {
		t.Fatalf("oxred = %+v", o)
	}
	if o.Range.Comparison != "different" || o.Range.Note == "" || o.Range.Base == o.Range.MergeBase {
		t.Errorf("range = %+v", o.Range)
	}
}

func TestResolveOxRedRange(t *testing.T) {
	dir := deltaTestGitRepo(t)
	fork := deltaGit(t, dir, "rev-parse", "main")
	commitDeltaFile(t, dir, "main_only.go", "package main\nfunc MainOnly() {}\n")
	tip := deltaGit(t, dir, "rev-parse", "main")
	feature := deltaGit(t, dir, "rev-parse", "feature")
	deltaGit(t, dir, "tag", "-a", "v1", "-m", "v1", "feature")

	for _, tc := range []struct{ name, base, head, wantBase, wantHead string }{
		{"defaults", "", "", fork, tip},
		{"divergent, annotated tag peeled", "main", "v1", tip, feature},
	} {
		base, head, mergeBase, err := resolveOxRedRange(t.Context(), dir, tc.base, tc.head)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if base != tc.wantBase || head != tc.wantHead || mergeBase != fork {
			t.Errorf("%s: got %s %s %s", tc.name, base, head, mergeBase)
		}
	}
	for _, bad := range []string{"--all", "-h", "missing", "main..feature", "main:main.go"} {
		if _, _, _, err := resolveOxRedRange(t.Context(), dir, bad, "main"); err == nil {
			t.Errorf("base %q must be rejected", bad)
		}
		if _, _, _, err := resolveOxRedRange(t.Context(), dir, "main", bad); err == nil {
			t.Errorf("head %q must be rejected", bad)
		}
	}
}

// TestHandleReviewDelta_OxRedSurvivesCondensation reviews a diff too large to
// list, with a report too large to list, and expects one valid document that
// still states both true totals.
func TestHandleReviewDelta_OxRedSurvivesCondensation(t *testing.T) {
	const files, tests = 150, 500
	for _, tc := range []struct {
		name, testName string
		wantShown      int
	}{
		{"ordinary names", "TestCase%03d", condensedOxRedTests},
		{"names that expand when escaped", "%03d\n\x1b<&]]>" + strings.Repeat("\"", 200), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := deltaTestGitRepo(t)
			deltaGit(t, dir, "checkout", "feature")
			for i := range files {
				src := fmt.Sprintf("package main\n\nfunc Generated%03d() {}\n", i)
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("generated_part_%03d.go", i)), []byte(src), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			commitDeltaFile(t, dir, "last.go", "package main\n")
			deltaGit(t, dir, "checkout", "main")

			report := oxredFixture(t, dir)
			var cases, uncovered []map[string]any
			for i := range tests {
				name := fmt.Sprintf(tc.testName, i)
				cases = append(cases, map[string]any{"name": name, "unit": name, "verdict": "NOT_RED", "decided_by": "LEAK free text"})
				uncovered = append(uncovered, map[string]any{"file": name, "lines": []int{1, 2}})
			}
			report["tests"], report["uncovered"] = cases, uncovered

			text, got := reviewWithOxRed(t, dir, oxredJSON(t, report))
			if len(text) > mcpmeta.DefaultBudget {
				t.Errorf("response is %d bytes, budget %d", len(text), mcpmeta.DefaultBudget)
			}
			if got.Summary == nil || got.Summary.Files != files+2 {
				t.Errorf("summary = %+v", got.Summary)
			}
			o := got.OxRed
			if o == nil || o.Verdict != "PARTIAL" || o.Tests == nil || o.Uncovered == nil {
				t.Fatalf("oxred evidence dropped: %s", firstN(text, 600))
			}
			if o.Tests.Total != tests || o.Tests.NotRed != tests || !o.Tests.Truncated ||
				o.Tests.Shown != tc.wantShown || len(o.Tests.Tests) != tc.wantShown {
				t.Errorf("tests total=%d shown=%d listed=%d", o.Tests.Total, o.Tests.Shown, len(o.Tests.Tests))
			}
			if o.Uncovered.TotalFiles != tests || o.Uncovered.TotalLines != 2*tests || !o.Uncovered.Truncated {
				t.Errorf("uncovered files=%d lines=%d", o.Uncovered.TotalFiles, o.Uncovered.TotalLines)
			}
			if strings.Contains(text, "LEAK") {
				t.Error("free text from decided_by leaked")
			}
		})
	}
}

func TestOxRedPerTestEvidence(t *testing.T) {
	dir := deltaTestGitRepo(t)
	report := oxredFixture(t, dir)
	coverage := report["coverage"].(map[string]any)
	coverage["per_test"] = map[string]int{"measured": 2, "eligible": 2}
	tests := report["tests"].([]map[string]any)
	lines := []map[string]any{{"file": "feature_only.go", "lines": []int{2}}}
	tests[0]["executed"], tests[1]["executed"] = lines, lines

	_, got := reviewWithOxRed(t, dir, oxredJSON(t, report))
	p := got.OxRed.PerTest
	if p == nil || p.Measured != 2 || p.Eligible != 2 || p.Total != 2 || len(p.Hits) != 2 ||
		p.Hits[0].Applied || p.Hits[1].Applied || len(got.Untested) != 1 {
		t.Fatalf("unverified hits: %+v, untested %v", p, got.Untested)
	}
	short := trimOxRed(got.OxRed, 1, 1).PerTest
	if short.Total != 2 || len(short.Hits) != 1 || !short.Truncated || len(p.Hits) != 2 {
		t.Fatalf("lost totals or mutated the original: %+v", short)
	}
	r, err := parseOxRedReport(oxredJSON(t, report))
	if err != nil {
		t.Fatal(err)
	}
	local := renderOxRedReport(r)
	local.Source, local.Trust = oxRedSourceLocal, "process"
	runs := local.executions()["feature_only.go"]
	if len(runs) != 2 || !runs[0].Resolve || runs[1].Resolve {
		t.Fatalf("only RED should resolve a missing link: %+v", runs)
	}
	local.Sandbox = "off"
	if local.executions()["feature_only.go"][0].Resolve {
		t.Fatal("unsandboxed evidence resolved a missing link")
	}
	local = renderOxRedReport(r)
	local.Range.Comparison = "different"
	if local.executions() != nil || local.PerTest != nil {
		t.Fatal("combined divergent changes")
	}
	for _, bad := range [][]int{{}, {-1}, {2, 2}, {2, 1}} {
		lines[0]["lines"] = bad
		if _, err = parseOxRedReport(oxredJSON(t, report)); err == nil {
			t.Errorf("accepted invalid lines %v", bad)
		}
	}
}

func TestOxRedExecutionKeepsRisk(t *testing.T) {
	dir := deltaTestGitRepo(t)
	orig := reviewDeltaBuildFromRepo
	defer func() { reviewDeltaBuildFromRepo = orig }()
	reviewDeltaBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{Tier: "basic"}, nil
	}
	report := oxredFixture(t, dir)
	report["coverage"].(map[string]any)["per_test"] = map[string]int{"eligible": 2, "measured": 1}
	report["tests"].([]map[string]any)[0]["executed"] = []map[string]any{{"file": "feature_only.go", "lines": []int{2}}}
	finding := report["findings"].([]map[string]any)[0]
	finding["file"], finding["line"] = "feature_only.go", 2
	for _, status := range []string{"", "candidate", "equivalent"} {
		finding["equivalence"] = status
		in := ReviewDeltaInput{Repo: dir, Base: "main", Head: "feature", OxRedReport: oxredJSON(t, report)}
		res, err := runReviewDelta(t.Context(), in, analyze.Deps{}, nil, "", deltaOxRedCLI)
		if err != nil {
			t.Fatal(err)
		}
		got := parseDelta(t, textContentOf(t, res))
		warn := status != "equivalent"
		if len(got.Untested) != 0 || (got.Risk.Level == "medium") != warn ||
			strings.Contains(strings.Join(got.Risk.Flags, " "), "feature_only.go:2 (FeatureOnly, surviving mutation)") != warn {
			t.Errorf("equivalence %q, untested=%v risk=%+v", status, got.Untested, got.Risk)
		}
	}
}

func TestOxRedCondensedExecutionLinks(t *testing.T) {
	resp := buildDeltaXML(&review.DeltaResult{ImpactedSymbols: buildLargeImpacted(300)})
	const total = condensedOxRedTests + 2
	p := &xmlPerTest{Total: total}
	for i := range total {
		p.Hits = append(p.Hits, xmlExecution{
			Test: "TestFeature", File: "feature.go", Symbol: fmt.Sprintf("helper%d", i), Lines: "12",
		})
	}
	resp.OxRed = &xmlOxRed{Status: "available", PerTest: p}
	got := parseDelta(t, renderDelta(resp, ""))
	if !got.ImpactedSymbols.Truncated || got.OxRed == nil || got.OxRed.PerTest == nil {
		t.Fatal("expected a condensed review with execution evidence")
	}
	links := got.OxRed.PerTest
	if links.Truncated || links.Total != total || len(links.Hits) != total || links.Hits[total-1] != p.Hits[total-1] {
		t.Fatalf("execution links lost despite available space: %+v", links)
	}
}
