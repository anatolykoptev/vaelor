package review

import (
	"fmt"
	"slices"
	"sort"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

// TestExecution is one isolated test's positive hits in a single production
// file. The caller supplies sorted, unique, one-based head lines. Resolve
// permits the evidence to fill a missing static link in this review.
type TestExecution struct {
	Unit, Test string
	Lines      []int
	Resolve    bool
}

// ExecutionMatch shows which changed lines of one declaration ran. Execution
// alone does not establish that a test asserted the declaration's behavior.
type ExecutionMatch struct {
	Unit, Test, File, Symbol string
	Start, End               uint32
	Lines                    []int
	Static, Applied          bool
	trusted                  bool // Local evidence can identify gaps even for an existing static link.
}

// Go declarations can share a line separated by a semicolon. A line-only
// profile cannot tell which declaration ran on a shared boundary.
type boundary struct {
	file string
	line int
}

func matchExecutions(cs ChangedSymbol, runs []TestExecution, static bool) []ExecutionMatch {
	s := cs.Symbol
	if len(runs) == 0 || s.Language != languageGo || (s.Kind != parser.KindFunction && s.Kind != parser.KindMethod) {
		return nil
	}
	name := s.Name
	if s.Receiver != "" {
		name = s.Receiver + "." + name
	}
	var matches []ExecutionMatch
	for _, run := range runs {
		start, _ := slices.BinarySearch(run.Lines, int(s.StartLine))
		var lines []int
		for _, n := range run.Lines[start:] {
			if n > int(s.EndLine) {
				break
			}
			// Git hunks are sorted and inclusive. A nearby unchanged
			// statement in this function must never create a link.
			ranges := cs.FileDiff.LineRanges
			i := sort.Search(len(ranges), func(i int) bool { return ranges[i].End >= n })
			if (cs.sharedStart && n == int(s.StartLine)) || (cs.sharedEnd && n == int(s.EndLine)) {
				continue
			}
			if i < len(ranges) && ranges[i].Start <= n {
				lines = append(lines, n)
			}
		}
		if len(lines) > 0 {
			matches = append(matches, ExecutionMatch{Unit: run.Unit, Test: run.Test,
				File: cs.FileDiff.Path, Symbol: name, Start: s.StartLine, End: s.EndLine, Lines: lines,
				Static: static, Applied: run.Resolve && !static, trusted: run.Resolve})
		}
	}
	return matches
}

// ExecutionGap is an unresolved finding from the same local run.
type ExecutionGap struct {
	Line int
	Kind string
}

// A visit can replace a missing static link, but it cannot clear an
// uncovered branch or surviving mutation in that declaration.
func matchedGaps(matches []ExecutionMatch, gaps map[string][]ExecutionGap) []string {
	var out []string
	seen := make(map[boundary]bool)
	for _, m := range matches {
		k := boundary{m.File, int(m.Start)}
		if !m.trusted || seen[k] {
			continue
		}
		seen[k] = true
		for _, g := range gaps[m.File] {
			if g.Line >= int(m.Start) && g.Line <= int(m.End) {
				out = append(out, fmt.Sprintf("%s:%d (%s, %s)", m.File, g.Line, m.Symbol, g.Kind))
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
