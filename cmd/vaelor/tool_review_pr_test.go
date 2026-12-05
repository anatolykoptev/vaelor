package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/learnings"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/anatolykoptev/vaelor/internal/policy"
	"github.com/anatolykoptev/vaelor/internal/review"
)

// spyPersister implements learningsPersister and records every Upsert call.
type spyPersister struct {
	calls   []learnings.Record
	failAll bool
}

func (s *spyPersister) Upsert(_ context.Context, r learnings.Record) error {
	s.calls = append(s.calls, r)
	if s.failAll {
		return errors.New("boom")
	}
	return nil
}

// post/renderReview tests

func TestRenderReview(t *testing.T) {
	r := &review.DeltaResult{
		Risk:            review.RiskGuidance{RiskLevel: "medium", RiskScore: 0.5, Flags: []string{"touches api"}},
		UntestedSymbols: []string{"Svc.Foo"},
		Warnings:        []string{"type-aware enrichment is warming in the background; retry for the enhanced tier"},
	}
	findings := []policy.Finding{
		{Path: "main.go", Line: 10, Rule: "forbidden_import", Message: "use stdlib"},
	}
	body, comments := renderReview(r, findings)
	if !strings.Contains(body, "medium") {
		t.Fatal("body missing risk")
	}
	if !strings.Contains(body, "type-aware enrichment is warming") {
		t.Fatal("body missing analysis warning")
	}
	if len(comments) != 1 || comments[0].Path != "main.go" {
		t.Fatalf("bad comments: %+v", comments)
	}
	// Verify the type of comment is correct.
	_ = forge.InlineComment{}
}

// post/outcomeFromEvent tests

func TestOutcomeFromEvent(t *testing.T) {
	cases := []struct {
		event string
		want  string
	}{
		{"APPROVE", "good"},
		{"approve", "good"},
		{"REQUEST_CHANGES", "bad"},
		{"request_changes", "bad"},
		{"COMMENT", "neutral"},
		{"", "neutral"},
		{"SOMETHING_ELSE", "neutral"},
	}
	for _, c := range cases {
		if got := outcomeFromEvent(c.event); got != c.want {
			t.Errorf("outcomeFromEvent(%q) = %q, want %q", c.event, got, c.want)
		}
	}
}

// post/persistChangedSymbols tests

func TestPersistChangedSymbols_NilPersister_NoPanic(t *testing.T) {
	// Must not panic or error when persister is nil.
	syms := []review.ChangedSymbol{
		{Symbol: &parser.Symbol{Name: "Foo"}, ChangeType: review.ChangeModified},
	}
	persistChangedSymbols(context.Background(), nil, "owner/repo", "", "good", "/tmp", syms, nil)
}

func TestPersistChangedSymbols_CallsUpsertPerSymbol(t *testing.T) {
	sp := &spyPersister{}
	syms := []review.ChangedSymbol{
		{
			Symbol:     &parser.Symbol{Name: "Foo", File: "/repo/foo.go", StartLine: 1, EndLine: 10},
			ChangeType: review.ChangeModified,
		},
		{
			Symbol:     &parser.Symbol{Name: "Bar", File: "/repo/bar.go", StartLine: 1, EndLine: 5},
			ChangeType: review.ChangeAdded,
		},
	}
	persistChangedSymbols(
		context.Background(), sp,
		"owner/repo", "https://github.com/owner/repo/pull/42",
		"good", "/repo", syms, nil,
	)
	if len(sp.calls) != 2 {
		t.Fatalf("want 2 Upsert calls, got %d", len(sp.calls))
	}
	for i, want := range []string{"Foo", "Bar"} {
		if sp.calls[i].Symbol != want {
			t.Errorf("call[%d].Symbol = %q, want %q", i, sp.calls[i].Symbol, want)
		}
		if sp.calls[i].Repo != "owner/repo" {
			t.Errorf("call[%d].Repo = %q, want owner/repo", i, sp.calls[i].Repo)
		}
		if sp.calls[i].ReviewOutcome != "good" {
			t.Errorf("call[%d].ReviewOutcome = %q, want good", i, sp.calls[i].ReviewOutcome)
		}
		if sp.calls[i].PRURL != "https://github.com/owner/repo/pull/42" {
			t.Errorf("call[%d].PRURL wrong: %q", i, sp.calls[i].PRURL)
		}
	}
	// Without findings, Flag falls back to ChangeType; Note stays empty.
	if sp.calls[0].Flag != "modified" {
		t.Errorf("call[0].Flag = %q, want modified", sp.calls[0].Flag)
	}
	if sp.calls[1].Flag != "added" {
		t.Errorf("call[1].Flag = %q, want added", sp.calls[1].Flag)
	}
	if sp.calls[0].Note != "" {
		t.Errorf("call[0].Note = %q, want empty", sp.calls[0].Note)
	}
}

func TestPersistChangedSymbols_DerivesFlagAndNoteFromFinding(t *testing.T) {
	sp := &spyPersister{}
	syms := []review.ChangedSymbol{
		{
			Symbol:     &parser.Symbol{Name: "Foo", File: "/repo/foo.go", StartLine: 10, EndLine: 30},
			ChangeType: review.ChangeModified,
		},
	}
	// Finding on file foo.go at line 15 (inside Foo's range) should win over fallback.
	findings := []policy.Finding{
		{Path: "foo.go", Line: 15, Rule: "forbidden_import", Message: "use stdlib"},
	}
	persistChangedSymbols(
		context.Background(), sp,
		"owner/repo", "https://github.com/owner/repo/pull/42",
		"bad", "/repo", syms, findings,
	)
	if len(sp.calls) != 1 {
		t.Fatalf("want 1 Upsert call, got %d", len(sp.calls))
	}
	if sp.calls[0].Flag != "forbidden_import" {
		t.Errorf("Flag = %q, want forbidden_import", sp.calls[0].Flag)
	}
	if sp.calls[0].Note != "use stdlib" {
		t.Errorf("Note = %q, want 'use stdlib'", sp.calls[0].Note)
	}
}

func TestPersistChangedSymbols_FindingOutsideRange_UsesFallback(t *testing.T) {
	sp := &spyPersister{}
	syms := []review.ChangedSymbol{
		{
			Symbol:     &parser.Symbol{Name: "Foo", File: "/repo/foo.go", StartLine: 10, EndLine: 30},
			ChangeType: review.ChangeModified,
		},
	}
	// Finding on foo.go, but line 100 is outside Foo's [10,30] range.
	findings := []policy.Finding{
		{Path: "foo.go", Line: 100, Rule: "forbidden_import", Message: "use stdlib"},
	}
	persistChangedSymbols(
		context.Background(), sp,
		"owner/repo", "",
		"neutral", "/repo", syms, findings,
	)
	if len(sp.calls) != 1 {
		t.Fatalf("want 1 call, got %d", len(sp.calls))
	}
	if sp.calls[0].Flag != "modified" {
		t.Errorf("Flag = %q, want modified (fallback)", sp.calls[0].Flag)
	}
}

func TestPersistChangedSymbols_UpsertErrorDoesNotPanic(t *testing.T) {
	sp := &spyPersister{failAll: true}
	syms := []review.ChangedSymbol{
		{Symbol: &parser.Symbol{Name: "Foo", File: "/repo/foo.go"}, ChangeType: review.ChangeModified},
	}
	// Must not panic; errors are swallowed (logged via slog).
	persistChangedSymbols(context.Background(), sp, "r", "", "good", "/repo", syms, nil)
	if len(sp.calls) != 1 {
		t.Fatalf("want 1 call even on error, got %d", len(sp.calls))
	}
}

// dryRunBody runs reviewPRDryRun over a synthetic result and returns the
// serialized response text. deps.Learnings is nil so the learnings loop
// provably no-ops — otherwise a fixture carrying ChangedSymbols would hit
// a real DB and have "prior review" suggestions injected into the XML.
func dryRunBody(t *testing.T, input ReviewPRInput, r *review.DeltaResult) string {
	t.Helper()
	res, err := reviewPRDryRun(context.Background(), input, analyze.Deps{}, r)
	if err != nil {
		t.Fatalf("reviewPRDryRun: %v", err)
	}
	if res == nil {
		t.Fatal("nil result")
	}
	text := textContentOf(t, res)
	if text == "" {
		t.Fatal("empty result")
	}
	return text
}

// TestReviewPRDryRun_CapsImpactedSymbols is the #765 regression test: the
// dry-run path must apply the same maxReviewImpacted default cap as
// review_delta, reporting the TRUE total + truncated marker — a fixture of
// 300 (> cap) fails whether or not the cap exists.
func TestReviewPRDryRun_CapsImpactedSymbols(t *testing.T) {
	r := &review.DeltaResult{
		ImpactedSymbols: buildLargeImpacted(300),
		UntestedSymbols: []string{"Foo"},
		Risk:            review.RiskGuidance{RiskLevel: "medium", RiskScore: 0.5},
	}
	out := dryRunBody(t, ReviewPRInput{Repo: "o/r", PR: 1}, r)

	for _, want := range []string{`total="300"`, `shown="50"`, `truncated="true"`} {
		if !strings.Contains(out, want) {
			t.Errorf("response missing %s", want)
		}
	}
}

// TestReviewPRDryRun_FullImpactUncapped verifies the opt-in escape hatch:
// full_impact=true returns the complete list, same contract as review_delta.
func TestReviewPRDryRun_FullImpactUncapped(t *testing.T) {
	r := &review.DeltaResult{
		ImpactedSymbols: buildLargeImpacted(300),
	}
	out := dryRunBody(t, ReviewPRInput{Repo: "o/r", PR: 1, FullImpact: true}, r)

	if !strings.Contains(out, `total="300"`) || !strings.Contains(out, `shown="300"`) {
		t.Errorf("full_impact should report total=300 shown=300")
	}
	if strings.Contains(out, `truncated="true"`) {
		t.Error("full_impact must not report truncation")
	}
}

// TestReviewPRDryRun_UntestedRiskPrecedeImpacted is the #765 ordering
// guarantee: untested + risk must serialize BEFORE impacted_symbols so a
// transport/budget truncation drops the least discriminating section's tail
// rather than evicting the decision-relevant sections entirely.
func TestReviewPRDryRun_UntestedRiskPrecedeImpacted(t *testing.T) {
	r := &review.DeltaResult{
		ImpactedSymbols: buildLargeImpacted(300),
		UntestedSymbols: []string{"Foo"},
		Risk:            review.RiskGuidance{RiskLevel: "medium", RiskScore: 0.5},
	}
	out := dryRunBody(t, ReviewPRInput{Repo: "o/r", PR: 1}, r)

	idxUntested := strings.Index(out, "<untested>")
	idxRisk := strings.Index(out, "<risk ")
	idxImpacted := strings.Index(out, "<impacted_symbols")
	if idxUntested < 0 || idxRisk < 0 || idxImpacted < 0 {
		t.Fatalf("missing sections: untested=%d risk=%d impacted=%d", idxUntested, idxRisk, idxImpacted)
	}
	if idxUntested >= idxImpacted || idxRisk >= idxImpacted {
		t.Errorf("order wrong: untested=%d risk=%d impacted=%d — untested/risk must precede impacted_symbols",
			idxUntested, idxRisk, idxImpacted)
	}
}

// spyDryRunStore records Nearest/Upsert calls and returns canned priors.
type spyDryRunStore struct {
	nearestCalls []string
	upserts      []learnings.Record
	priors       []learnings.Record
}

func (s *spyDryRunStore) Nearest(_ context.Context, _, symbol string, _ int) ([]learnings.Record, error) {
	s.nearestCalls = append(s.nearestCalls, symbol)
	return s.priors, nil
}

func (s *spyDryRunStore) Upsert(_ context.Context, r learnings.Record) error {
	s.upserts = append(s.upserts, r)
	return nil
}

// TestRecordDryRunLearnings exercises the loop the #818 fix routes through the
// startup-built store: one Nearest+Upsert per changed symbol, prior findings
// injected as suggestions, nil symbols skipped.
func TestRecordDryRunLearnings(t *testing.T) {
	spy := &spyDryRunStore{priors: []learnings.Record{
		{Symbol: "Foo", Flag: "high_surprise", PRURL: "https://github.com/o/r/pull/7"},
	}}
	result := &review.DeltaResult{
		ChangedSymbols: []review.ChangedSymbol{
			{Symbol: &parser.Symbol{Name: "Foo"}},
			{Symbol: &parser.Symbol{Name: "Bar"}},
			{Symbol: nil},
		},
		Risk: review.RiskGuidance{RiskLevel: "high", Flags: []string{"x"}},
	}
	recordDryRunLearnings(context.Background(), spy, ReviewPRInput{Repo: "o/r", PR: 9}, result)

	if len(spy.nearestCalls) != 2 || len(spy.upserts) != 2 {
		t.Fatalf("want Nearest+Upsert per non-nil symbol, got nearest=%v upserts=%d", spy.nearestCalls, len(spy.upserts))
	}
	for _, u := range spy.upserts {
		if u.RiskLevel != "high" || u.Repo != "o/r" || u.Flag != "x" ||
			u.PRURL != "https://github.com/o/r/pull/9" {
			t.Errorf("upsert fields wrong: %+v", u)
		}
	}
	if spy.upserts[0].Symbol != "Foo" || spy.upserts[1].Symbol != "Bar" {
		t.Errorf("upsert symbols = %q,%q; want Foo,Bar", spy.upserts[0].Symbol, spy.upserts[1].Symbol)
	}
	// Priors inject into suggestions for every symbol (2 symbols × 1 prior).
	if len(result.Risk.Suggestions) != 2 {
		t.Fatalf("want 2 suggestions, got %v", result.Risk.Suggestions)
	}
	if !strings.Contains(result.Risk.Suggestions[0], "high_surprise") {
		t.Errorf("suggestion missing prior flag: %q", result.Risk.Suggestions[0])
	}
}

// Mutation: tool_review_pr.go recordDryRunLearnings, slug := input.Repo (no learningsRepoKey) -> the URL case fails.
func TestRecordDryRunLearnings_NormalisesURLRepo(t *testing.T) {
	mkResult := func() *review.DeltaResult {
		return &review.DeltaResult{
			ChangedSymbols: []review.ChangedSymbol{
				{Symbol: &parser.Symbol{Name: "Foo"}},
			},
			Risk: review.RiskGuidance{RiskLevel: "low"},
		}
	}

	// URL input -> normalised owner/repo for learnings key and PR URL.
	spy := &spyDryRunStore{}
	result := mkResult()
	recordDryRunLearnings(context.Background(), spy, ReviewPRInput{Repo: "https://github.com/owner/repo", PR: 7}, result)
	if len(spy.upserts) != 1 {
		t.Fatalf("want 1 upsert, got %d", len(spy.upserts))
	}
	if spy.upserts[0].Repo != "owner/repo" {
		t.Errorf("upsert Repo = %q, want owner/repo", spy.upserts[0].Repo)
	}
	if spy.upserts[0].PRURL != "https://github.com/owner/repo/pull/7" {
		t.Errorf("upsert PRURL = %q, want https://github.com/owner/repo/pull/7", spy.upserts[0].PRURL)
	}

	// Bare owner/repo -> identical result.
	spy2 := &spyDryRunStore{}
	recordDryRunLearnings(context.Background(), spy2, ReviewPRInput{Repo: "owner/repo", PR: 7}, mkResult())
	if len(spy2.upserts) != 1 {
		t.Fatalf("want 1 upsert, got %d", len(spy2.upserts))
	}
	if spy2.upserts[0].Repo != "owner/repo" {
		t.Errorf("bare: upsert Repo = %q, want owner/repo", spy2.upserts[0].Repo)
	}
	if spy2.upserts[0].PRURL != "https://github.com/owner/repo/pull/7" {
		t.Errorf("bare: upsert PRURL = %q, want https://github.com/owner/repo/pull/7", spy2.upserts[0].PRURL)
	}

	// A value the parser rejects keeps its raw value.
	spy3 := &spyDryRunStore{}
	recordDryRunLearnings(context.Background(), spy3, ReviewPRInput{Repo: "not-a-valid-slug", PR: 7}, mkResult())
	if len(spy3.upserts) != 1 {
		t.Fatalf("want 1 upsert, got %d", len(spy3.upserts))
	}
	if spy3.upserts[0].Repo != "not-a-valid-slug" {
		t.Errorf("rejected value kept raw: upsert Repo = %q, want not-a-valid-slug", spy3.upserts[0].Repo)
	}
	if spy3.upserts[0].PRURL != "https://github.com/not-a-valid-slug/pull/7" {
		t.Errorf("rejected value PRURL = %q, want raw-slug URL", spy3.upserts[0].PRURL)
	}
}

// TestRecordDryRunLearnings_GitLabDoesNotShareGitHubKey: a GitLab
// two-segment repo and the GitHub repo with the same path must not share a
// learnings key, and the PR URLs must be derived from the forge — not from a
// GitHub-shaped template.
func TestRecordDryRunLearnings_GitLabDoesNotShareGitHubKey(t *testing.T) {
	mkResult := func() *review.DeltaResult {
		return &review.DeltaResult{
			ChangedSymbols: []review.ChangedSymbol{
				{Symbol: &parser.Symbol{Name: "Foo"}},
			},
			Risk: review.RiskGuidance{RiskLevel: "low"},
		}
	}

	gitlabSpy := &spyDryRunStore{}
	gitlabResult := mkResult()
	recordDryRunLearnings(context.Background(), gitlabSpy, ReviewPRInput{Repo: "https://gitlab.com/owner/repo", PR: 9}, gitlabResult)
	if len(gitlabSpy.upserts) != 1 {
		t.Fatalf("want 1 GitLab upsert, got %d", len(gitlabSpy.upserts))
	}

	githubSpy := &spyDryRunStore{}
	githubResult := mkResult()
	recordDryRunLearnings(context.Background(), githubSpy, ReviewPRInput{Repo: "https://github.com/owner/repo", PR: 9}, githubResult)
	if len(githubSpy.upserts) != 1 {
		t.Fatalf("want 1 GitHub upsert, got %d", len(githubSpy.upserts))
	}

	githubKey := githubSpy.upserts[0].Repo
	gitlabKey := gitlabSpy.upserts[0].Repo
	if githubKey != "owner/repo" {
		t.Errorf("GitHub key = %q, want owner/repo", githubKey)
	}
	if gitlabKey != "gitlab.com/owner/repo" {
		t.Errorf("GitLab key = %q, want gitlab.com/owner/repo", gitlabKey)
	}
	if gitlabKey == githubKey {
		t.Errorf("GitLab and GitHub share a learnings key %q", gitlabKey)
	}
	if githubSpy.upserts[0].PRURL != "https://github.com/owner/repo/pull/9" {
		t.Errorf("GitHub PRURL = %q, want https://github.com/owner/repo/pull/9", githubSpy.upserts[0].PRURL)
	}
	if gitlabSpy.upserts[0].PRURL != "https://gitlab.com/owner/repo/-/merge_requests/9" {
		t.Errorf("GitLab PRURL = %q, want https://gitlab.com/owner/repo/-/merge_requests/9", gitlabSpy.upserts[0].PRURL)
	}
}
