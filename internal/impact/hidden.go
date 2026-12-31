package impact

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	maxHiddenCandidates = 200 // text matches examined
	maxHiddenCallers    = 30  // entries listed
)

// dropConfirmedCalls removes the text matches that only repeat a call edge the
// graph already has. A match on such a line stays when the line also mentions
// name outside a call, as in register(name, name()).
func dropConfirmedCalls(hidden []HiddenCaller, calls []callgraph.CallEdge, name, root string) []HiddenCaller {
	if len(hidden) == 0 || len(calls) == 0 {
		return hidden
	}
	type site struct {
		file string
		line int
	}
	at := func(file string, line int) site {
		if !filepath.IsAbs(file) {
			file = filepath.Join(root, file)
		}
		return site{filepath.Clean(file), line}
	}
	confirmed := make(map[site]bool, len(calls))
	for _, e := range calls {
		// An edge without a caller is not listed anywhere else.
		if e.Caller != nil {
			confirmed[at(e.Caller.File, int(e.Line))] = true
		}
	}
	mention := regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b(?:\s*\()?`)
	return slices.DeleteFunc(hidden, func(h HiddenCaller) bool {
		if !confirmed[at(h.File, h.Line)] {
			return false
		}
		// A lone mention is the edge itself, even without parentheses (Ruby).
		found := mention.FindAllString(h.Text, -1)
		return len(found) < 2 || !slices.ContainsFunc(found, func(m string) bool { return !strings.HasSuffix(m, "(") })
	})
}

// HiddenCaller is an unconfirmed reference found via text search. It is
// evidence to check, never part of the affected counts or the risk.
type HiddenCaller struct {
	File       string  `json:"file"`
	Line       int     `json:"line"`
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence"` // 0.2-0.9, by the evidence
}

// FindHiddenCallers searches for uses of target that the call graph might have
// missed (callbacks, registration tables, dispatch by name). A match is listed
// only when the code at that place can refer to target; the rest are counted by
// reason in dropped. symbols supply the class hierarchy for receiver checks.
// truncated reports that the search itself returned only part of the matches.
func FindHiddenCallers(ctx context.Context, client *oxcodes.Client, root string, target *parser.Symbol, symbols []*parser.Symbol) (hidden []HiddenCaller, dropped map[string]int, truncated bool) {
	if client == nil || target == nil || target.Name == "" {
		return nil, nil, false
	}
	// One plain search: comments, strings and code are told apart here.
	found, err := client.Search(ctx, oxcodes.SearchInput{
		Root:          root,
		Pattern:       wordPattern(target.Name),
		IsRegex:       true,
		MaxResults:    maxHiddenCandidates,
		CaseSensitive: true,
	})
	if err != nil {
		slog.Warn("impact: ox-codes search failed", "symbol", target.Name, "err", err)
		return nil, nil, false
	}

	c := newClassifier(ctx, root, target, symbols)
	defer c.close()
	seen := make(map[string]bool)
	dropped = make(map[string]int)
	for _, m := range found.Matches {
		key := m.File + ":" + fmt.Sprint(m.Line)
		if seen[key] {
			continue
		}
		seen[key] = true
		confidence, reason := c.classify(m)
		if reason != "" {
			dropped[reason]++
			continue
		}
		hidden = append(hidden, HiddenCaller{File: m.File, Line: m.Line, Text: m.Text, Confidence: confidence})
	}
	return hidden, dropped, found.Truncated
}

// wordPattern matches name as a whole word. \b only works next to a word
// character, so a name such as Ruby's save! keeps that end open.
func wordPattern(name string) string {
	p := regexp.QuoteMeta(name)
	if r, _ := utf8.DecodeRuneInString(name); isWordRune(r) {
		p = `\b` + p
	}
	if r, _ := utf8.DecodeLastRuneInString(name); isWordRune(r) {
		p += `\b`
	}
	return p
}

// limitHidden keeps the strongest maxHiddenCallers entries and counts the rest.
func limitHidden(hidden []HiddenCaller, dropped map[string]int) []HiddenCaller {
	slices.SortStableFunc(hidden, func(a, b HiddenCaller) int { return cmp.Compare(b.Confidence, a.Confidence) })
	if len(hidden) > maxHiddenCallers {
		dropped["over_limit"] += len(hidden) - maxHiddenCallers
		hidden = hidden[:maxHiddenCallers]
	}
	return hidden
}
