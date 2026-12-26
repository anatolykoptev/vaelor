package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/review"
)

const (
	maxOxRedReportBytes = 4 << 20

	// Limits of the rendered lists and strings; totals are always stated.
	maxOxRedTests = 20
	maxOxRedFiles = 10
	maxOxRedLines = 10
	maxOxRedRunes = 120

	// Limits of the condensed renderings (see renderDelta).
	condensedOxRedTests = 5
	condensedOxRedFiles = 3

	oxredRed          = "RED"
	oxredNotRed       = "NOT_RED"
	oxredInconclusive = "INCONCLUSIVE"
)

// oxredVerdicts maps each overall verdict to its exit code and to what it does
// and does not establish.
var oxredVerdicts = map[string]struct {
	exit    int
	meaning string
}{
	oxredRed:          {0, "eligible tests caught a revert or a confirmed mutation"},
	oxredNotRed:       {10, "tests did not fail with the change reverted"},
	"PARTIAL":         {11, "only part of the change or its tests was shown red"},
	"BUILD_ONLY":      {12, "reverting the change only broke the build; no test was observed failing at run time"},
	"HEAD_FAILS":      {13, "head did not pass setup, build or tests. Check reason_class before judging the change"},
	"NO_TESTS":        {14, "no tests to run for this range; nothing was proven"},
	"UNSUPPORTED":     {15, "OxRed does not support this change; nothing was proven"},
	"HOLDOUT_FAILS":   {16, "holdout tests failed"},
	"REGRESSION":      {17, "OxRed reported a regression"},
	"FLAGGED":         {18, "OxRed flagged the change for inspection"},
	oxredInconclusive: {19, "the run reached no conclusion; this is neither a pass nor a failure"},
	"NO_PROD_CHANGE":  {20, "no production change in this range; nothing to prove"},
	"POLICY_FAIL":     {22, "an OxRed policy check failed"},
}

// oxredTokenRE admits enum-like values only, so a field that should hold one
// cannot carry free text into the response.
var oxredTokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

type oxRedFileLines struct {
	File  string `json:"file"`
	Lines []int  `json:"lines"`
}

// oxredReport is the part of an OxRed JSON report that is used. Free-text
// fields other than coverage.reason are not even decoded.
type oxredReport struct {
	Tool        string   `json:"tool"`
	Repo        string   `json:"repo"`
	BaseRef     string   `json:"base_ref"`
	MergeBase   string   `json:"merge_base"`
	Head        string   `json:"head"`
	Verdict     string   `json:"verdict"`
	ReasonClass string   `json:"reason_class"`
	ExitCode    *int     `json:"exit_code"`
	Duration    *float64 `json:"duration_s"`
	Sandbox     string   `json:"sandbox"`
	Gates       string   `json:"gates"`
	Tests       []struct {
		Executed  []oxRedFileLines `json:"executed"`
		ID        string           `json:"id"`
		Adapter   string           `json:"adapter"`
		Name      string           `json:"name"`
		Unit      string           `json:"unit"`
		Verdict   string           `json:"verdict"`
		DecidedBy string           `json:"decided_by"`
		Exempt    bool             `json:"exempt"`
	} `json:"tests"`
	Coverage *struct {
		PerTest   *oxRedMeasurement `json:"per_test"`
		Supported bool              `json:"supported"`
		Covered   int               `json:"covered"`
		Total     int               `json:"total"`
		Reason    string            `json:"reason"`
	} `json:"coverage"`
	Uncovered []oxRedFileLines `json:"uncovered"`
	Findings  []struct {
		Detector          string `json:"detector"`
		File              string `json:"file"`
		Line              int    `json:"line"`
		Equivalence       string `json:"equivalence"`
		EquivalenceReason string `json:"equivalence_reason"`
	} `json:"findings"`
	LineMutants *xmlOxRedMutants `json:"line_mutants"`
}

// xmlOxRed represents an imported or locally executed OxRed run. Only local,
// same-range evidence may change static guidance.
type xmlOxRed struct {
	raw         *oxredReport
	PerTest     *xmlPerTest `xml:"per_test,omitempty"`
	Status      string      `xml:"status,attr"`
	Source      string      `xml:"source,attr"`
	Trust       string      `xml:"trust,attr"`
	Reason      string      `xml:"reason,attr,omitempty"`
	ReasonClass string      `xml:"reason_class,attr,omitempty"`
	Scope       string      `xml:"scope,attr,omitempty"`
	Verdict     string      `xml:"verdict,attr,omitempty"`
	Duration    *float64    `xml:"duration_s,attr,omitempty"`
	Sandbox     string      `xml:"sandbox,attr,omitempty"`
	Gates       string      `xml:"gates,attr,omitempty"`

	Meaning   string             `xml:"meaning,omitempty"`
	Range     *xmlOxRedRange     `xml:"range,omitempty"`
	Tests     *xmlOxRedTests     `xml:"tests,omitempty"`
	Coverage  *xmlOxRedCoverage  `xml:"coverage,omitempty"`
	Uncovered *xmlOxRedUncovered `xml:"uncovered,omitempty"`
	Mutants   *xmlOxRedMutants   `xml:"line_mutants,omitempty"`
}

type xmlOxRedRange struct {
	Comparison string `xml:"comparison,attr"` // same or different
	Base       string `xml:"base,attr"`
	MergeBase  string `xml:"merge_base,attr"`
	Head       string `xml:"head,attr"`
	Note       string `xml:"note,omitempty"`
}

type xmlOxRedTests struct {
	Total        int            `xml:"total,attr"`
	Shown        int            `xml:"shown,attr"`
	Truncated    bool           `xml:"truncated,attr,omitempty"`
	Red          int            `xml:"red,attr"`
	NotRed       int            `xml:"not_red,attr"`
	Inconclusive int            `xml:"inconclusive,attr"`
	Other        int            `xml:"other,attr"`
	Exempt       int            `xml:"exempt,attr"`
	Tests        []xmlOxRedTest `xml:"test"`
}

type xmlOxRedTest struct {
	Name      string `xml:"name,attr"`
	Unit      string `xml:"unit,attr,omitempty"`
	Adapter   string `xml:"adapter,attr,omitempty"`
	Verdict   string `xml:"verdict,attr"`
	DecidedBy string `xml:"decided_by,attr,omitempty"`
	Exempt    bool   `xml:"exempt,attr,omitempty"`
}

// xmlOxRedCoverage is the run's aggregate, not coverage of any one symbol.
// Covered and Total are absent when coverage was not measured.
type xmlOxRedCoverage struct {
	Scope      string `xml:"scope,attr"`
	Supported  bool   `xml:"supported,attr"`
	Covered    *int   `xml:"covered,attr,omitempty"`
	Total      *int   `xml:"total,attr,omitempty"`
	Incomplete bool   `xml:"incomplete,attr"`
}

type xmlOxRedUncovered struct {
	TotalFiles int                `xml:"total_files,attr"`
	TotalLines int                `xml:"total_lines,attr"`
	Shown      int                `xml:"shown,attr"`
	Truncated  bool               `xml:"truncated,attr,omitempty"`
	Files      []xmlUncoveredFile `xml:"file"`
}

type xmlUncoveredFile struct {
	Path       string `xml:"path,attr"`
	Lines      string `xml:"lines,attr"`
	TotalLines int    `xml:"total_lines,attr"`
	Truncated  bool   `xml:"truncated,attr,omitempty"`
}

type xmlSurvivor struct {
	Equivalence string `xml:"equivalence,attr,omitempty"`
	Reason      string `xml:"reason,attr,omitempty"`
	Path        string `xml:"path,attr"`
	Line        int    `xml:"line,attr"`
}

type xmlOxRedMutants struct {
	Locations        []xmlSurvivor `json:"-" xml:"survivor,omitempty"`
	Truncated        bool          `json:"-" xml:"locations_truncated,attr,omitempty"`
	Generated        int           `json:"generated" xml:"generated,attr"`
	Tried            int           `json:"tried" xml:"tried,attr"`
	Killed           int           `json:"killed" xml:"killed,attr"`
	KilledByExisting int           `json:"killed_by_existing" xml:"killed_by_existing,attr"`
	Survived         int           `json:"survived" xml:"survived,attr"`
	NotBuilt         int           `json:"not_built" xml:"not_built,attr"`
	Inconclusive     int           `json:"inconclusive" xml:"inconclusive,attr"`
}

// adaptOxRedReport checks the supplied report against the local checkout and
// renders it. Once the reviewed commits are resolved, the returned input names
// them by object ID, so the static review and the report comparison see the same
// commits even if a ref moves meanwhile. An unusable report never fails the
// review: it is returned as unavailable with a fixed reason.
func adaptOxRedReport(ctx context.Context, input ReviewDeltaInput, root string, mappings []analyze.PathMapping) (ReviewDeltaInput, *xmlOxRed) {
	if input.OxRedReport == "" {
		return input, nil
	}
	report, err := parseOxRedReport(input.OxRedReport)
	if err != nil {
		return input, unavailableOxRed(err.Error())
	}
	repo := strings.TrimPrefix(strings.TrimPrefix(input.Repo, "path="), "local:")
	if ingest.IsWordPressPlugin(repo) || forge.IsRemote(repo) {
		return input, unavailableOxRed("a report needs repo to be a local checkout")
	}
	if !isOxRedCheckout(ctx, root, rewritePath(report.Repo, mappings)) {
		return input, unavailableOxRed("report is for a different repository checkout")
	}
	base, head, mergeBase, err := resolveOxRedRange(ctx, root, input.Base, input.Head)
	if err != nil {
		return input, unavailableOxRed("reviewed commits or their merge base cannot be resolved locally")
	}
	input.Base, input.Head = base, head

	var stale []string
	for _, c := range []struct{ field, got, want string }{
		{"base_ref", report.BaseRef, base},
		{"merge_base", report.MergeBase, mergeBase},
		{"head", report.Head, head},
	} {
		if c.got != c.want {
			stale = append(stale, c.field)
		}
	}
	if len(stale) > 0 {
		return input, unavailableOxRed("stale report: " + strings.Join(stale, ", ") + " differ from the reviewed commits")
	}
	return input, renderOxRedReport(report)
}

// resolveOxRedRange pins base and head (defaults as in review_delta) to full
// commit IDs and finds their merge base. It reads local objects only and never
// fetches.
func resolveOxRedRange(ctx context.Context, root, base, head string) (baseSHA, headSHA, mergeBase string, err error) {
	if baseSHA, err = localCommit(ctx, root, cmp.Or(base, "HEAD~1")); err != nil {
		return "", "", "", fmt.Errorf("resolve base: %w", err)
	}
	if headSHA, err = localCommit(ctx, root, cmp.Or(head, "HEAD")); err != nil {
		return "", "", "", fmt.Errorf("resolve head: %w", err)
	}
	out, err := review.GitExec(ctx, root, "merge-base", baseSHA, headSHA)
	if err != nil {
		return "", "", "", fmt.Errorf("merge base: %w", err)
	}
	return baseSHA, headSHA, strings.TrimSpace(out), nil
}

func localCommit(ctx context.Context, root, ref string) (string, error) {
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	out, err := review.GitExec(ctx, root, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("rev-parse %q: %w", ref, err)
	}
	return strings.TrimSpace(out), nil
}

// isOxRedCheckout reports whether reported is the top level of root's checkout,
// under any symlinked or differently cased spelling.
func isOxRedCheckout(ctx context.Context, root, reported string) bool {
	if !filepath.IsAbs(reported) {
		return false
	}
	top, err := review.GitExec(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	want, err := os.Stat(strings.TrimRight(top, "\r\n"))
	if err != nil {
		return false
	}
	got, err := os.Stat(reported)
	return err == nil && os.SameFile(want, got)
}

// parseOxRedReport decodes and validates a report. Its errors are fixed texts
// that never quote the input.
func parseOxRedReport(text string) (*oxredReport, error) {
	if len(text) > maxOxRedReportBytes {
		return nil, errors.New("report exceeds 4 MiB")
	}
	var r oxredReport
	if err := json.Unmarshal([]byte(text), &r); err != nil {
		return nil, errors.New("malformed report: not the expected JSON (pass the report text, not a path)")
	}
	if r.Tool != "oxred" {
		return nil, errors.New("not an OxRed report")
	}
	verdict, known := oxredVerdicts[r.Verdict]
	if !known {
		return nil, errors.New("malformed report: unrecognized verdict")
	}
	if r.ExitCode == nil || *r.ExitCode != verdict.exit {
		return nil, errors.New("malformed report: verdict and exit_code disagree")
	}
	if !r.validCounts() || !r.validExecutions() {
		return nil, errors.New("malformed report: impossible counts")
	}
	return &r, nil
}

func (r *oxredReport) validCounts() bool {
	if r.Duration != nil && *r.Duration < 0 {
		return false
	}
	if c := r.Coverage; c != nil && (c.Covered < 0 || c.Covered > c.Total) {
		return false
	}
	if r.LineMutants != nil && !r.LineMutants.validCounts() {
		return false
	}
	for _, u := range r.Uncovered {
		if len(u.Lines) > 0 && slices.Min(u.Lines) < 1 {
			return false
		}
	}
	return true
}

func (m *xmlOxRedMutants) validCounts() bool {
	if m.Tried < 0 || m.Tried > m.Generated {
		return false
	}
	// The five outcomes partition tried mutants. Subtract to avoid overflow.
	remaining := m.Tried
	for _, count := range [...]int{m.Killed, m.KilledByExisting, m.Survived, m.NotBuilt, m.Inconclusive} {
		if count < 0 || count > remaining {
			return false
		}
		remaining -= count
	}
	return remaining == 0
}

func unavailableOxRed(reason string) *xmlOxRed {
	return &xmlOxRed{Status: "unavailable", Source: "supplied", Trust: "unverified", Reason: reason}
}

func renderOxRedReport(r *oxredReport) *xmlOxRed {
	out := &xmlOxRed{
		raw:    r,
		Status: "available", Source: "supplied", Trust: "unverified",
		Scope:       "committed range only",
		Verdict:     r.Verdict,
		ReasonClass: oxredToken(r.ReasonClass),
		Duration:    r.Duration,
		Sandbox:     cmp.Or(oxredToken(r.Sandbox), "unreported"),
		Gates:       cmp.Or(oxredToken(r.Gates), "unreported"),
		Meaning:     oxredVerdicts[r.Verdict].meaning,
		Range: &xmlOxRedRange{
			Comparison: "same", Base: r.BaseRef, MergeBase: r.MergeBase, Head: r.Head,
		},
		Tests:     renderOxRedTests(r),
		Uncovered: renderOxRedUncovered(r),
		Mutants:   renderOxRedMutants(r),
	}
	if r.BaseRef != r.MergeBase {
		out.Range.Comparison = "different"
		out.Range.Note = "OxRed tested merge_base..head; this review diffs base..head. " +
			"The branches diverged, so the two cover different changes and must not be combined."
	}
	if c := r.Coverage; c != nil {
		out.Coverage = &xmlOxRedCoverage{Scope: "aggregate", Supported: c.Supported, Incomplete: c.Reason != ""}
		if c.Supported {
			out.Coverage.Covered, out.Coverage.Total = &c.Covered, &c.Total
		}
	}
	return trimOxRed(out, maxOxRedTests, maxOxRedFiles)
}

// Keep locations from structured findings only. Multiple mutants can share
// a line, and a report can omit findings, so the tally stays independent.
func renderOxRedMutants(r *oxredReport) *xmlOxRedMutants {
	if r.LineMutants == nil {
		return nil
	}
	out := *r.LineMutants
	for _, f := range r.Findings {
		if f.Detector != "surviving_mutant" || f.File == "" || f.Line < 1 {
			continue
		}
		if len(out.Locations) == maxOxRedFiles {
			out.Truncated = true
			break
		}
		loc := xmlSurvivor{Path: truncateRunes(f.File, maxOxRedRunes), Line: f.Line}
		// Only pass structured annotations. Imported reports remain unverified.
		if f.Equivalence == "equivalent" || f.Equivalence == "candidate" {
			loc.Equivalence = f.Equivalence
			loc.Reason = oxredToken(f.EquivalenceReason)
		}
		out.Locations = append(out.Locations, loc)
	}
	return &out
}

// renderOxRedTests lists the tests that need attention first: not shown red,
// then red, then exempt.
func renderOxRedTests(r *oxredReport) *xmlOxRedTests {
	out := &xmlOxRedTests{Total: len(r.Tests), Shown: len(r.Tests)}
	for _, t := range r.Tests {
		switch t.Verdict {
		case oxredRed:
			out.Red++
		case oxredNotRed:
			out.NotRed++
		case oxredInconclusive:
			out.Inconclusive++
		default:
			out.Other++
		}
		if t.Exempt {
			out.Exempt++
		}
		out.Tests = append(out.Tests, xmlOxRedTest{
			Name:      truncateRunes(cmp.Or(t.Name, t.ID, "unnamed"), maxOxRedRunes),
			Unit:      truncateRunes(t.Unit, maxOxRedRunes),
			Adapter:   oxredToken(t.Adapter),
			Verdict:   cmp.Or(oxredToken(t.Verdict), "unreported"),
			DecidedBy: oxredToken(t.DecidedBy),
			Exempt:    t.Exempt,
		})
	}
	rank := func(t xmlOxRedTest) int {
		switch {
		case t.Exempt:
			return 2
		case t.Verdict == oxredRed:
			return 1
		default:
			return 0
		}
	}
	slices.SortStableFunc(out.Tests, func(a, b xmlOxRedTest) int { return cmp.Compare(rank(a), rank(b)) })
	return out
}

func renderOxRedUncovered(r *oxredReport) *xmlOxRedUncovered {
	if len(r.Uncovered) == 0 {
		return nil
	}
	out := &xmlOxRedUncovered{TotalFiles: len(r.Uncovered), Shown: len(r.Uncovered)}
	for _, u := range r.Uncovered {
		out.TotalLines += len(u.Lines)
		shown := min(len(u.Lines), maxOxRedLines)
		lines := make([]string, shown)
		for i, line := range u.Lines[:shown] {
			lines[i] = strconv.Itoa(line)
		}
		out.Files = append(out.Files, xmlUncoveredFile{
			Path:       truncateRunes(u.File, maxOxRedRunes),
			Lines:      strings.Join(lines, ","),
			TotalLines: len(u.Lines),
			Truncated:  shown < len(u.Lines),
		})
	}
	return out
}

// trimOxRed returns a copy with shorter lists, keeping their true totals.
func trimOxRed(o *xmlOxRed, tests, files int) *xmlOxRed {
	if o == nil {
		return nil
	}
	out := *o
	if o.PerTest != nil && len(o.PerTest.Hits) > tests {
		p := *o.PerTest
		p.Hits, p.Truncated = p.Hits[:tests], true
		out.PerTest = &p
	}
	if o.Tests != nil && o.Tests.Shown > tests {
		t := *o.Tests
		t.Tests, t.Shown, t.Truncated = t.Tests[:tests], tests, true
		out.Tests = &t
	}
	if o.Uncovered != nil && o.Uncovered.Shown > files {
		u := *o.Uncovered
		u.Files, u.Shown, u.Truncated = u.Files[:files], files, true
		out.Uncovered = &u
	}
	if o.Mutants != nil && len(o.Mutants.Locations) > files {
		m := *o.Mutants
		m.Locations, m.Truncated = m.Locations[:files], true
		out.Mutants = &m
	}
	return &out
}

// oxredToken passes an enum-like value through and hides anything else.
func oxredToken(s string) string {
	if s == "" || oxredTokenRE.MatchString(s) {
		return s
	}
	return "unrecognized"
}
