package impact

import (
	"cmp"
	"context"
	"log/slog"
	"math"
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
	maxHiddenCandidates = 500 // text matches examined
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

// HiddenCaller is an unconfirmed reference found via text search. It is a
// candidate to check, never part of the affected counts or the risk.
type HiddenCaller struct {
	File       string  `json:"file"`
	Line       int     `json:"line"`
	Text       string  `json:"text"`
	Kind       string  `json:"kind"`       // code, unparsed, string or import
	Confidence float64 `json:"confidence"` // by kind, higher when one declaration has the name

	near int // how close the file is to the target's
}

// FindHiddenCallers searches for uses of target that the call graph might have
// missed (callbacks, registration tables, dispatch by name). A match is left
// out only when its syntax proves it is no reference; dropped counts those by
// reason. truncated reports that only part of the matches was examined.
func FindHiddenCallers(ctx context.Context, client *oxcodes.Client, root string, target *parser.Symbol, symbols []*parser.Symbol) (hidden []HiddenCaller, dropped map[string]int, truncated bool) {
	if client == nil || target == nil || target.Name == "" {
		return nil, nil, false
	}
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

	// A name declared once points at the target more surely.
	bonus := 0.3
	if slices.ContainsFunc(symbols, func(s *parser.Symbol) bool {
		return s.Name == target.Name && (s.File != target.File || s.StartLine != target.StartLine)
	}) {
		bonus = 0
	}
	c := &classifier{ctx: ctx, root: root, target: target, files: map[string]*sourceFile{}}
	defer c.close()
	dropped = make(map[string]int)
	for _, m := range found.Matches {
		if ctx.Err() != nil {
			return hidden, dropped, true
		}
		path := m.File
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		kind, reason := c.classify(path, m)
		if reason != "" {
			dropped[reason]++
			continue
		}
		h := HiddenCaller{File: m.File, Line: m.Line, Text: m.Text, Kind: kind,
			Confidence: math.Round((kindConfidence[kind]+bonus)*10) / 10}
		switch {
		case path == target.File:
			h.near = 2
		case filepath.Dir(path) == filepath.Dir(target.File):
			h.near = 1
		}
		hidden = append(hidden, h)
	}
	return hidden, dropped, found.Truncated
}

// The confidence of a kind also orders the list.
var kindConfidence = map[string]float64{kindCode: 0.6, kindUnparsed: 0.5, kindString: 0.4, kindImport: 0.2}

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

// An unparsed line that starts like a comment probably is one, so it goes last.
// "#" and "*" can also open real code, so such a line is never dropped.
func likelyComment(h HiddenCaller) int {
	text := strings.TrimSpace(h.Text)
	if h.Kind == kindUnparsed && slices.ContainsFunc([]string{"//", "/*", "*", "#", "<!--"},
		func(marker string) bool { return strings.HasPrefix(text, marker) }) {
		return 1
	}
	return 0
}

// rankHidden orders candidates by kind, then by closeness to the target, and
// keeps the first maxHiddenCallers. totals counts all of them by kind.
func rankHidden(hidden []HiddenCaller) (listed []HiddenCaller, totals map[string]int) {
	slices.SortFunc(hidden, func(a, b HiddenCaller) int {
		return cmp.Or(cmp.Compare(kindConfidence[b.Kind], kindConfidence[a.Kind]),
			cmp.Compare(likelyComment(a), likelyComment(b)), cmp.Compare(b.near, a.near),
			cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line))
	})
	totals = make(map[string]int)
	for _, h := range hidden {
		totals[h.Kind]++
	}
	listed = hidden[:min(len(hidden), maxHiddenCallers)]
	for i := range listed {
		listed[i].Text = truncateSnippetLine(listed[i].Text)
	}
	return listed, totals
}
