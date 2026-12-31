package main

import (
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/review"
)

type oxRedMeasurement struct {
	Eligible int `json:"eligible" xml:"eligible,attr"`
	Measured int `json:"measured" xml:"measured,attr"`
}

type xmlPerTest struct {
	oxRedMeasurement
	Total     int            `xml:"total,attr"`
	Truncated bool           `xml:"truncated,attr,omitempty"`
	Hits      []xmlExecution `xml:"hit"`
}

type xmlExecution struct {
	Test      string `xml:"test,attr"`
	Unit      string `xml:"unit,attr"`
	File      string `xml:"file,attr"`
	Symbol    string `xml:"symbol,attr"`
	Start     uint32 `xml:"start,attr"`
	Lines     string `xml:"lines,attr"`
	Truncated bool   `xml:"truncated,attr,omitempty"`
	Static    bool   `xml:"static,attr"`
	Applied   bool   `xml:"applied,attr"`
}

// Decode evidence before display truncation. Resolve only locally collected
// links from tests with a confirmed RED verdict. Imported JSON cannot grant
// itself that permission, even when its revision IDs match.
func (o *xmlOxRed) executions() map[string][]review.TestExecution {
	if !o.sameReviewRange() {
		return nil
	}
	r := o.raw
	c := r.Coverage
	if c == nil || !c.Supported || c.PerTest == nil {
		return nil
	}
	trusted := o.localGatedRun()
	out := make(map[string][]review.TestExecution)
	for _, t := range r.Tests {
		if t.Adapter != "go" || t.Exempt || t.Name == "" || !fs.ValidPath(t.Unit) {
			continue
		}
		for _, f := range t.Executed {
			out[f.File] = append(out[f.File], review.TestExecution{
				Test: t.Name, Unit: t.Unit, Lines: f.Lines, Resolve: trusted && t.Verdict == oxredRed,
			})
		}
	}
	o.PerTest = &xmlPerTest{oxRedMeasurement: *c.PerTest}
	return out
}

func (o *xmlOxRed) sameReviewRange() bool {
	return o != nil && o.raw != nil && o.Range != nil && o.Range.Comparison == "same"
}

func (o *xmlOxRed) localGatedRun() bool {
	return o.Source == oxRedSourceLocal && o.Trust == "process" && o.Sandbox == "on" && o.Gates == "on"
}

func (r *oxredReport) validExecutions() bool {
	c := r.Coverage
	if c == nil || c.PerTest == nil {
		return true
	}
	p := c.PerTest
	if p.Measured < 0 || p.Measured > p.Eligible || p.Eligible > len(r.Tests) {
		return false
	}
	withHits := 0
	for _, t := range r.Tests {
		if len(t.Executed) == 0 {
			continue
		}
		withHits++
		if !c.Supported || !validHitFiles(t.Executed, c.Covered) {
			return false
		}
	}
	return withHits <= p.Measured
}

func validHitFiles(files []oxRedFileLines, covered int) bool {
	seen := make(map[string]bool)
	for _, f := range files {
		if seen[f.File] || !fs.ValidPath(f.File) || !strings.HasSuffix(f.File, ".go") || len(f.Lines) == 0 {
			return false
		}
		seen[f.File] = true
		covered -= len(f.Lines)
		if covered < 0 || f.Lines[0] <= 0 || !slices.IsSorted(f.Lines) {
			return false
		}
		for i := 1; i < len(f.Lines); i++ {
			if f.Lines[i] == f.Lines[i-1] {
				return false
			}
		}
	}
	return true
}

func (o *xmlOxRed) linkExecutions(matches []review.ExecutionMatch) {
	if o == nil || o.PerTest == nil {
		return
	}
	p := o.PerTest
	p.Total = len(matches)
	p.Truncated = p.Total > maxOxRedTests
	for _, m := range matches[:min(len(matches), maxOxRedTests)] {
		lines := make([]string, min(len(m.Lines), maxOxRedLines))
		for i := range lines {
			lines[i] = strconv.Itoa(m.Lines[i])
		}
		p.Hits = append(p.Hits, xmlExecution{
			Test: truncateRunes(m.Test, maxOxRedRunes), Unit: truncateRunes(m.Unit, maxOxRedRunes),
			File: truncateRunes(m.File, maxOxRedRunes), Symbol: truncateRunes(m.Symbol, maxOxRedRunes),
			Start: m.Start, Lines: strings.Join(lines, ","), Truncated: len(lines) < len(m.Lines),
			Static: m.Static, Applied: m.Applied,
		})
	}
}

func (o *xmlOxRed) executionGaps() map[string][]review.ExecutionGap {
	if !o.sameReviewRange() || !o.localGatedRun() {
		return nil
	}
	gaps := make(map[string][]review.ExecutionGap)
	for _, f := range o.raw.Findings {
		if f.Detector == "surviving_mutant" && f.Equivalence != "equivalent" {
			gaps[f.File] = append(gaps[f.File], review.ExecutionGap{Line: f.Line, Kind: "surviving mutation"})
		}
	}
	for _, f := range o.raw.Uncovered {
		for _, n := range f.Lines {
			gaps[f.File] = append(gaps[f.File], review.ExecutionGap{Line: n, Kind: "uncovered line"})
		}
	}
	return gaps
}
