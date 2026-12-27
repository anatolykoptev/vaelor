package main

import (
	"context"
	"encoding/xml"
	"go/token"

	"slices"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/research"
)

// A separate, bounded view avoids repeating the map, graph and seeds. A
// missing match is not proof that the requested functionality is absent.
type reuseReport struct {
	XMLName   xml.Name    `xml:"response"`
	Tool      string      `xml:"tool,attr"`
	Mode      string      `xml:"mode,attr"`
	From      string      `xml:"from_file,attr,omitempty"`
	Found     int         `xml:"candidates,attr"`
	Truncated bool        `xml:"truncated,attr,omitempty"`
	Warnings  []string    `xml:"warning"`
	Items     []reuseItem `xml:"implementation"`
}

type reuseItem struct {
	File       string        `xml:"file,attr"`
	Line       int           `xml:"line,attr"`
	Name       string        `xml:"name,attr"`
	Receiver   string        `xml:"receiver,attr,omitempty"`
	Match      string        `xml:"match,attr"`
	Kind       string        `xml:"kind,attr"`
	References int           `xml:"references,attr,omitempty"`
	Relation   string        `xml:"relation,attr,omitempty"`
	Access     string        `xml:"access,attr,omitempty"`
	Why        string        `xml:"why,attr"`
	Callers    []reuseCaller `xml:"referenced_by"`
	Overlap    *reuseOverlap `xml:"compare_with,omitempty"`
}

type reuseCaller struct {
	Receiver string `xml:"receiver,attr,omitempty"`
	File     string `xml:"file,attr"`
	Line     int    `xml:"line,attr"`
	Name     string `xml:"name,attr"`
}

type reuseOverlap struct {
	File    string `xml:"file,attr"`
	Line    int    `xml:"line,attr"`
	Name    string `xml:"name,attr"`
	Measure string `xml:"measure,attr"`
	Percent int    `xml:"percent,attr"`
}

func formatReuse(ctx context.Context, input CodeResearchInput, r *research.Result) string {
	report := reuseReport{Tool: codeResearchTool, Mode: "reuse", From: input.FromFile, Found: len(r.Reuse), Warnings: r.Warnings}
	if len(r.Reuse) == 0 {
		report.Warnings = append(report.Warnings, "No strong implementation match in scope. Try other terms or widen the scope before adding code.")
	}
	// Show the strongest shared helper immediately after the best direct
	// match. A short budget must not hide it behind less relevant callers.
	ranked := slices.Clone(r.Reuse)
	if first := slices.IndexFunc(ranked, func(c research.ReuseCandidate) bool { return c.Relation == research.ReuseShared }); first > 1 {
		shared := ranked[first]
		copy(ranked[2:first+1], ranked[1:first])
		ranked[1] = shared
	}
	matches := reuseOverlaps(ranked)
	for i, c := range ranked {
		row := reuseItem{
			File: c.File, Line: c.Line, Name: c.Name, Receiver: c.Receiver,
			Why: c.Reason, Match: c.Relation, Kind: c.Kind, References: c.CallerCount,
			Relation: c.Placement, Overlap: matches[i],
		}
		if c.Symbol != nil && c.Symbol.Language == similarLanguage && !token.IsExported(c.Name) {
			row.Access = "package_only"
		}
		for _, caller := range c.Callers {
			row.Callers = append(row.Callers, reuseCaller{File: caller.File, Line: caller.Line, Name: caller.Name, Receiver: caller.Receiver})
		}
		report.Items = append(report.Items, row)
	}
	return fitReuse(report, input.MaxTokens, xmlBodyBudget(ctx, mcpmeta.DefaultBudget))
}

// Preserve whole declarations and valid XML, even when paths need escaping.
// Drop extra caller samples on the last row before removing that row.
func fitReuse(report reuseReport, maxTokens, limit int) string {
	const bytesPerToken = 4
	if maxTokens > 0 && maxTokens < limit/bytesPerToken {
		limit = maxTokens * bytesPerToken
	}
	for {
		out := xmlMarshalFragment(report)
		n := len(report.Items)
		if len(out) <= limit {
			return out
		}
		report.Truncated = true
		if n == 0 {
			// An escaped origin path can itself be larger than the response.
			report.From = ""
			report.Warnings = nil
			return xmlMarshalFragment(report)
		}
		last := &report.Items[n-1]
		switch {
		case len(last.Callers) > 1:
			last.Callers = last.Callers[:len(last.Callers)-1]
		case n == 2 && last.Match == research.ReuseShared && len(report.Items[0].Callers) > 0:
			report.Items[0].Callers = nil
		default:
			report.Items = report.Items[:n-1]
		}
	}
}

// Compare only shortlisted implementations. A link always points backward
// to a retained declaration. No transitive or semantic equivalence is implied.
func reuseOverlaps(candidates []research.ReuseCandidate) []*reuseOverlap {
	out := make([]*reuseOverlap, len(candidates))
	words := make(interner[string])
	runs := make(interner[[similarShingleTokens]int])
	texts := make([]string, len(candidates))
	sets := make([][]int, len(candidates))
	for i, c := range candidates {
		s := c.Symbol
		if s == nil || !isExactDupCandidate(s, s.Language) {
			continue
		}
		texts[i] = maskDeclaredName(s.Body, s.Name)
		if s.Language == similarLanguage {
			sets[i] = shingleIDs(goTokens(s.Body), words, runs)
		}
		for j, prev := range candidates[:i] {
			if prev.Symbol == nil || prev.Symbol.Language != s.Language || texts[j] == "" {
				continue
			}
			link := compareReuse(prev, texts[i] == texts[j], sets[i], sets[j])
			out[i] = bestOverlap(out[i], link)
			if texts[i] == texts[j] {
				break
			}
		}
	}
	return out
}

func bestOverlap(current, next *reuseOverlap) *reuseOverlap {
	if next != nil && (current == nil || next.Percent > current.Percent || next.Measure == "same_text_except_name") {
		return next
	}
	return current
}

func compareReuse(prev research.ReuseCandidate, exact bool, a, b []int) *reuseOverlap {
	if exact {
		return &reuseOverlap{File: prev.File, Line: prev.Line, Name: prev.Name, Measure: "same_text_except_name", Percent: similarIdentical}
	}
	if min(len(a), len(b)) < similarMinShingles {
		return nil
	}
	_, pct := similarity(a, b)
	if pct < similarMinPercent {
		return nil
	}
	return &reuseOverlap{File: prev.File, Line: prev.Line, Name: prev.Name, Measure: "go_token_overlap", Percent: pct}
}
