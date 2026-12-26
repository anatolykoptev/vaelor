package analyze

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/lextoken"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// Symbol scoring constants.
const (
	// Match quality weights (Signal 1).
	matchExact   = 100
	matchPrefix  = 50
	matchContain = 25
	matchFuzzy   = 10

	// Visibility weights (Signal 2).
	visExported   = 30
	visUnexported = 10

	// Kind weights (Signal 3).
	kindStructWeight = 25
	kindFuncWeight   = 20
	kindMethodWeight = 15
	kindConstWeight  = 10
	kindOtherWeight  = 5
)

// scoreSymbol computes a per-symbol relevance score from three cheap signals:
// match quality (exact > prefix > contains > fuzzy), visibility (exported > unexported),
// and kind weight (struct/interface > func/type > method > const > other).
// isWildcard should be true for "*" or "" queries to skip match quality scoring.
func scoreSymbol(sym *parser.Symbol, query string, isWildcard bool) float64 {
	var score float64

	if !isWildcard {
		lowerName := strings.ToLower(sym.Name)
		lowerQuery := strings.ToLower(query)
		switch {
		case lowerName == lowerQuery:
			score += matchExact
		case strings.HasPrefix(lowerName, lowerQuery):
			score += matchPrefix
		case strings.Contains(lowerName, lowerQuery):
			score += matchContain
		default:
			score += matchFuzzy
		}
	}

	if len(sym.Name) > 0 && unicode.IsUpper(rune(sym.Name[0])) {
		score += visExported
	} else {
		score += visUnexported
	}

	switch sym.Kind {
	case parser.KindStruct, parser.KindInterface, parser.KindClass:
		score += kindStructWeight
	case parser.KindFunction, parser.KindType:
		score += kindFuncWeight
	case parser.KindMethod:
		score += kindMethodWeight
	case parser.KindConst:
		score += kindConstWeight
	default:
		score += kindOtherWeight
	}

	return score
}

const defaultSymbolLimit = 100
const maxSymbolLimit = 500

// fileScoreScale rounds file scores before comparison: PageRank sums floats in
// map order, and that noise must not reorder matches between two pages.
const fileScoreScale = 1e9

// Match tiers, best last. A better tier always ranks first.
const (
	tierNone          = iota
	tierWordsReceiver // every query word occurs in the receiver or name
	tierWords         // every query word occurs in the name
	tierJoined        // the query words joined are the name
	tierPattern       // the pattern matches, ignoring case
	tierExact         // the name or Receiver.Name is the query
)

// symbolMatcher matches symbols against one query.
type symbolMatcher struct {
	query     string
	pattern   *regexp.Regexp
	qualified bool     // the query has a dot, so Receiver.Name is matched too
	words     []string // set only for a multiword query without wildcards
}

func newSymbolMatcher(query string) (symbolMatcher, error) {
	pattern, err := wildcardToRegexp(query)
	if err != nil {
		return symbolMatcher{}, fmt.Errorf("invalid query pattern: %w", err)
	}
	m := symbolMatcher{query: query, pattern: pattern, qualified: strings.Contains(query, ".")}
	if fields := strings.Fields(query); len(fields) > 1 && !strings.Contains(query, "*") {
		m.words = queryWords(fields)
	}
	return m, nil
}

// queryWords splits identifiers inside a multiword query into subwords. The
// shared splitter drops one-letter parts ("OAuth" gives "auth"), so a field
// that would lose characters stays whole.
func queryWords(fields []string) []string {
	var words []string
	for _, field := range fields {
		for _, part := range strings.FieldsFunc(field, func(r rune) bool { return r == '_' || r == '.' }) {
			sub := lextoken.SplitIdentifier(part)
			if len(strings.Join(sub, "")) != len(part) {
				sub = []string{part}
			}
			words = append(words, sub...)
		}
	}
	return words
}

// tier returns how well sym matches, tierNone when it does not.
func (m symbolMatcher) tier(sym *parser.Symbol) int {
	qualifiedName := sym.Name
	if m.qualified && sym.Receiver != "" {
		qualifiedName = sym.Receiver + "." + sym.Name
	}
	switch {
	case sym.Name == m.query || qualifiedName == m.query:
		return tierExact
	case m.pattern.MatchString(sym.Name) || m.pattern.MatchString(qualifiedName):
		return tierPattern
	case len(m.words) == 0:
		return tierNone
	case strings.EqualFold(strings.ReplaceAll(sym.Name, "_", ""), strings.Join(m.words, "")):
		return tierJoined
	}
	return m.wordTier(sym)
}

// wordTier matches a multiword query. At least one word must be in the name:
// a query that names only the receiver would list all its methods.
func (m symbolMatcher) wordTier(sym *parser.Symbol) int {
	inName := 0
	for _, word := range m.words {
		switch {
		case containsWord(sym.Name, word):
			inName++
		case !containsWord(sym.Receiver, word):
			return tierNone
		}
	}
	switch inName {
	case 0:
		return tierNone
	case len(m.words):
		return tierWords
	}
	return tierWordsReceiver
}

// containsWord reports whether word occurs in name, ignoring case, starting and
// ending on subword boundaries: "auth" is in "OAuthToken" but not in "Author".
func containsWord(name, word string) bool {
	runes := []rune(name)
	size := utf8.RuneCountInString(word)
	for start := 0; start+size <= len(runes); start++ {
		end := start + size
		if isWordBoundary(runes, start) && isWordBoundary(runes, end) &&
			strings.EqualFold(string(runes[start:end]), word) {
			return true
		}
	}
	return false
}

// isWordBoundary reports whether a subword may start or end before position i.
func isWordBoundary(name []rune, i int) bool {
	if i == 0 || i == len(name) {
		return true
	}
	prev, cur := name[i-1], name[i]
	switch {
	case unicode.IsLower(cur):
		return !unicode.IsLetter(prev)
	case unicode.IsUpper(cur) && unicode.IsUpper(prev):
		return i+1 < len(name) && unicode.IsLower(name[i+1])
	}
	return !unicode.IsDigit(cur) || !unicode.IsDigit(prev)
}

// SearchSymbols returns the symbols of one SearchSymbolPage window.
func SearchSymbols(ctx context.Context, input SymbolSearchInput) ([]*parser.Symbol, error) {
	page, err := SearchSymbolPage(ctx, input)
	return page.Symbols, err
}

// scoredSymbol is a match with its sort keys, most significant first.
type scoredSymbol struct {
	sym       *parser.Symbol
	tier      int
	fileScore float64
	symScore  float64
}

// SearchSymbolPage searches for symbols matching the query across the repository.
// Better name matches come first, then symbols from structurally important files
// (BM25F + PageRank + exact match fusion). Every match is ranked before the
// window is cut, so a page never hides a better candidate.
func SearchSymbolPage(ctx context.Context, input SymbolSearchInput) (SymbolSearchPage, error) {
	matcher, err := newSymbolMatcher(input.Query)
	if err != nil {
		return SymbolSearchPage{}, err
	}

	var langs []string
	if input.Language != "" {
		langs = []string{input.Language}
	}

	ingestResult, err := ingest.IngestRepo(ctx, ingest.IngestOpts{
		Root:         input.Root,
		Languages:    langs,
		MaxFileBytes: defaultMaxFileBytes,
		ExcludeTests: true,
	})
	if err != nil {
		return SymbolSearchPage{}, fmt.Errorf("ingest repo: %w", err)
	}

	parseResults := parseFilesParallel(ctx, ingestResult.Files, input.IncludeBody, nil)
	_, fileScores := prioritizeFilesWithScores(input.Root, ingestResult.Files, parseResults, extractQueryTerms(input.Query))

	candidates := collectCandidates(parseResults, fileScores, matcher, input.Kind)
	slices.SortStableFunc(candidates, compareCandidates)

	limit := input.Limit
	if limit <= 0 {
		limit = defaultSymbolLimit
	}
	start := min(max(input.Offset, 0), len(candidates))
	end := min(start+min(limit, maxSymbolLimit), len(candidates))
	page := SymbolSearchPage{Symbols: make([]*parser.Symbol, 0, end-start), Total: len(candidates)}
	for _, c := range candidates[start:end] {
		page.Symbols = append(page.Symbols, c.sym)
	}
	return page, nil
}

// collectCandidates scores every symbol that passes the matcher and kind filter.
func collectCandidates(results []fileParseResult, fileScores map[string]float64, matcher symbolMatcher, kind parser.NodeKind) []scoredSymbol {
	isWildcard := matcher.query == "" || matcher.query == "*"
	var candidates []scoredSymbol
	for _, pr := range results {
		if pr.file == nil || pr.result == nil {
			continue
		}
		fileScore := math.Round(fileScores[pr.file.RelPath] * fileScoreScale)
		for _, sym := range pr.result.Symbols {
			if kind != "" && sym.Kind != kind {
				continue
			}
			tier := matcher.tier(sym)
			if tier == tierNone {
				continue
			}
			candidates = append(candidates, scoredSymbol{
				sym:       sym,
				tier:      tier,
				fileScore: fileScore,
				symScore:  scoreSymbol(sym, matcher.query, isWildcard),
			})
		}
	}
	return candidates
}

// compareCandidates orders better matches first; file and line break ties so
// that consecutive pages agree on the order.
func compareCandidates(a, b scoredSymbol) int {
	return cmp.Or(
		cmp.Compare(b.tier, a.tier),
		cmp.Compare(b.fileScore, a.fileScore),
		cmp.Compare(b.symScore, a.symScore),
		cmp.Compare(a.sym.File, b.sym.File),
		cmp.Compare(a.sym.StartLine, b.sym.StartLine),
	)
}
