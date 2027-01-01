package research

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/lextoken"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	maxDirectTerms     = 4
	maxReuseCandidates = 8
	maxReuseQueryTerms = 32
	maxReuseRefs       = 3
	maxSharedBonus     = 3
	minQueryShare      = 0.4
	// reservedShared slots go to shared helpers when there are any, so a long
	// list of direct matches cannot push them out.
	reservedShared = 3
	// maxReuseAnchors bounds the direct matches whose callees are considered.
	maxReuseAnchors = 16

	minReuseTermLen = 3
	// minReuseRatio drops direct matches scoring below this share of the best.
	minReuseRatio = 0.5

	// A helper with more than hubMinCallers callers is a hub, not evidence for
	// this query, when under hubMinShare of them are direct matches.
	hubMinCallers = 8
	hubMinShare   = 0.2

	weightName      = 1.0
	weightReceiver  = 0.8
	weightDoc       = 0.6
	weightContext   = 0.4 // signature and path: supporting evidence only
	weightDocTail   = 0.3
	docLeadWords    = 40
	typeFactor      = 0.8
	testFileFactor  = 0.5
	reuseScoreScale = 1e6
)

const (
	reuseNoGraphWarning     = "reuse: call graph unavailable, shared helpers and caller sites were not searched"
	reuseStaticCallsWarning = "reuse: callers were matched without type information, a missing caller does not mean there is none"
)

// reuseStopwords extends the canonical stopwords with words that describe the
// request ("find an existing helper") rather than the behaviour being sought.
var reuseStopwords = map[string]bool{
	"into": true, "onto": true, "does": true, "can": true, "all": true, "any": true,
	"has": true, "was": true, "were": true, "there": true, "whether": true, "who": true, "why": true,
	"use": true, "used": true, "uses": true, "using": true, "find": true, "our": true,
	"existing": true, "implementation": true, "implemented": true, "implement": true,
	"helper": true, "helpers": true, "reuse": true, "functions": true, "methods": true,
}

type reuseTerm struct{ word, stem string }

type reuseQuery struct {
	terms []reuseTerm
	// identifiers are lowercase compound names written in the query.
	identifiers map[string]bool
	// In code comparisons, a phrase can also be written as a single token.
	joined map[string][2]string
}

// reuseEntry is one in-scope symbol and its match against the query.
type reuseEntry struct {
	rel          string
	sym          *parser.Symbol
	weights      []float64 // best field weight per query term, nil when no term hit
	named        bool      // a term hit the name, receiver or corroborating public callee names
	inName       bool      // a term hit the name
	inDoc        bool
	exact        bool // the query spells this symbol's compound name
	hits         int
	score        float64
	callLead     string // direct support for a GitHub comparison
	bodyEvidence bool
	namedAction  bool // strong action and subject in a public declaration
	concrete     int  // ranking credit for public action and subject evidence
}

// hasEvidence reports whether something beyond path or signature matched.
func (e *reuseEntry) hasEvidence() bool { return e.named || e.inDoc || e.exact }

type reuseKey struct {
	rel, name, receiver string
	line                uint32
}

func keyForSymbol(rel string, s *parser.Symbol) reuseKey {
	return reuseKey{rel, s.Name, s.Receiver, s.StartLine}
}

// findReuse ranks existing implementations of the queried behaviour. Direct
// candidates match the query themselves. Shared candidates are called by direct
// matches, whatever they are named. It only reads the parsed data and the call
// graph Run already holds; symbols outside data (language, file glob, tests)
// are never returned, neither as candidates nor as callers.
func findReuse(q reuseQuery, data *analyze.ResearchData, direct []*reuseEntry, index map[reuseKey]*reuseEntry, cg *callgraph.CallGraph) []ReuseCandidate {
	anchors := direct[:min(len(direct), maxReuseAnchors)]
	callers := reuseCallers(direct, anchors, data, index, cg)
	shared := selectShared(anchors, callers)

	primary := direct[:min(len(direct), maxReuseCandidates-reservedShared)]
	shared = slices.DeleteFunc(shared, func(e *reuseEntry) bool { return slices.Contains(primary, e) })
	shared = shared[:min(len(shared), reservedShared)]
	picked := slices.Clone(primary)
	for _, e := range direct[len(primary):] {
		if len(picked)+len(shared) >= maxReuseCandidates {
			break
		}
		if !slices.Contains(shared, e) {
			picked = append(picked, e)
		}
	}

	out := make([]ReuseCandidate, 0, len(picked)+len(shared))
	for _, e := range picked {
		out = append(out, newReuseCandidate(e, ReuseDirect, q, anchors, callers[e]))
	}
	for _, e := range shared {
		out = append(out, newReuseCandidate(e, ReuseShared, q, anchors, callers[e]))
	}
	return out
}

func parseReuseQuery(query string) reuseQuery {
	q := reuseQuery{identifiers: make(map[string]bool)}
	seen := make(map[string]bool)
	add := func(word string) {
		if len(q.terms) >= maxReuseQueryTerms || len(word) < minReuseTermLen || lextoken.IsStopword(word) || reuseStopwords[word] {
			return
		}
		if stem := stemWord(word); !seen[stem] {
			seen[stem] = true
			q.terms = append(q.terms, reuseTerm{word: word, stem: stem})
		}
	}
	for _, raw := range identifierWords(query) {
		if len(q.terms) >= maxReuseQueryTerms {
			break
		}
		parts := lextoken.SplitIdentifier(raw)
		if len(parts) > 1 {
			q.identifiers[strings.ToLower(raw)] = true
		}
		for _, part := range parts {
			add(part)
		}
	}
	return q
}

// Collect the field matches once. The local corpus and small independent
// public samples have different amounts of information about word frequency.
func collectReuseSymbols(q reuseQuery, data *analyze.ResearchData) ([]*reuseEntry, map[reuseKey]*reuseEntry) {
	var entries []*reuseEntry
	index := make(map[reuseKey]*reuseEntry)
	for _, f := range data.Files {
		if langutil.IsGeneratedFile(f.RelPath) {
			continue
		}
		rel := filepath.ToSlash(f.RelPath)
		pathStems := make(map[string]bool)
		addStems(pathStems, path.Base(path.Dir(rel))+" "+strings.TrimSuffix(path.Base(rel), path.Ext(rel)))
		for _, sym := range data.FileSymbols[f.RelPath] {
			if sym == nil || !isReusableKind(sym.Kind) {
				continue
			}
			key := keyForSymbol(rel, sym)
			if index[key] != nil {
				continue
			}
			e := &reuseEntry{rel: rel, sym: sym}
			matchReuseSymbol(e, q, pathStems)
			index[key] = e
			entries = append(entries, e)
		}
	}

	return entries, index
}

// Within one checkout, words used across the whole repository count less.
func scoreReuseSymbols(q reuseQuery, data *analyze.ResearchData, github bool) ([]*reuseEntry, map[reuseKey]*reuseEntry) {
	entries, index := collectReuseSymbols(q, data)
	var ops map[*parser.Symbol]taskOperations
	if github {
		ops = matchingOperations(q, data)
		entries = comparisonEntries(q, entries, ops)
	}
	df := make([]int, len(q.terms))
	for _, e := range entries {
		countMatchedTerms(df, e.weights)
	}
	idf := make([]float64, len(q.terms))
	var idfSum float64
	for i, n := range df {
		idf[i] = math.Log(1 + float64(len(entries))/float64(1+n))
		idfSum += idf[i]
	}
	for _, e := range entries {
		if !e.hasEvidence() {
			continue
		}
		e.score = reuseScore(e, idf, idfSum)
		if github {
			ops[e.sym].rank(q, e)
		}
	}
	return entries, index
}

func countMatchedTerms(df []int, weights []float64) {
	for i, w := range weights {
		if w > 0 {
			df[i]++
		}
	}
}

func reuseScore(e *reuseEntry, idf []float64, idfSum float64) float64 {
	if len(idf) == 0 {
		// Only exact identifiers can have evidence when every subword is a stopword.
		return 1
	}
	var score float64
	for i, w := range e.weights {
		score += w * idf[i]
	}
	if e.exact {
		score += idfSum
	}
	score *= (1 + float64(e.hits)/float64(len(idf))) / 2
	if e.sym.Kind != parser.KindFunction && e.sym.Kind != parser.KindMethod {
		score *= typeFactor
	}
	if langutil.IsTestFile(e.rel) {
		score *= testFileFactor
	}
	return roundScore(score)
}

// matchReuseSymbol records the best field weight for each query term.
func matchReuseSymbol(e *reuseEntry, q reuseQuery, pathStems map[string]bool) {
	name, receiver := make(map[string]bool), make(map[string]bool)
	docLead, docTail, signature := make(map[string]bool), make(map[string]bool), make(map[string]bool)
	addStems(name, e.sym.Name)
	addStems(receiver, e.sym.Receiver)
	addStems(signature, e.sym.Signature)
	doc := strings.Fields(e.sym.DocComment)
	lead := min(len(doc), docLeadWords)
	addStems(docLead, strings.Join(doc[:lead], " "))
	addStems(docTail, strings.Join(doc[lead:], " "))

	e.exact = q.identifiers[strings.ToLower(e.sym.Name)]
	for i, term := range q.terms {
		var w float64
		switch {
		case name[term.stem]:
			w, e.named, e.inName = weightName, true, true
		case receiver[term.stem]:
			w, e.named = weightReceiver, true
		case docLead[term.stem]:
			w, e.inDoc = weightDoc, true
		case signature[term.stem] || pathStems[term.stem]:
			w = weightContext
		case docTail[term.stem]:
			w = weightDocTail
		default:
			continue
		}
		if e.weights == nil {
			e.weights = make([]float64, len(q.terms))
		}
		e.weights[i] = w
		e.hits++
	}
}

// selectDirect returns the entries strong enough to stand on their own, best first.
func selectDirect(q reuseQuery, entries []*reuseEntry) []*reuseEntry {
	var out []*reuseEntry
	best := make(map[string]int)
	for _, e := range entries {
		if !isDirectMatch(e, len(q.terms)) {
			continue
		}
		out = append(out, e)
		if e.exact {
			best[e.sym.Name] = max(best[e.sym.Name], e.hits)
		}
	}
	// An explicit identifier may occur on many receiver types. If extra
	// terms qualify that name, avoid seeding the graph with bare homonyms.
	out = slices.DeleteFunc(out, func(e *reuseEntry) bool {
		return e.exact && e.hits < best[e.sym.Name]
	})
	if len(out) == 0 {
		return nil
	}
	sortReuse(out, func(e *reuseEntry) float64 { return e.score })
	cutoff := out[0].score * minReuseRatio
	covered := make([]bool, len(q.terms))
	kept := out[:0]
	for _, e := range out {
		strong, complementary := declarationCoverage(e, covered)
		if e.score >= cutoff || complementary {
			kept = append(kept, e)
			for i, hit := range strong {
				covered[i] = covered[i] || hit
			}
		}
	}
	return kept
}

func declarationCoverage(e *reuseEntry, covered []bool) ([]bool, bool) {
	strong := make([]bool, len(covered))
	complementary := false
	for i, w := range e.weights {
		if w < weightDoc {
			continue
		}
		strong[i] = true
		complementary = complementary || !covered[i]
	}
	return strong, complementary
}

func isDirectMatch(e *reuseEntry, terms int) bool {
	if e.sym.HasTestAttribute() || isEntryPoint(e.sym) || e.score <= 0 {
		return false
	}
	if e.exact || e.namedAction {
		return true
	}
	if terms == 1 {
		return e.inName
	}
	return e.hits >= requiredTerms(terms, e.named)
}

// Two terms, or 40% of a longer query, capped so that prose can still match.
func requiredTerms(terms int, named bool) int {
	need := min(max(2, int(math.Ceil(minQueryShare*float64(terms)))), maxDirectTerms)
	if !named {
		// Documentation shares common words by chance: ask for one more.
		need = min(need+1, terms)
	}
	return need
}

// isEntryPoint reports functions the runtime calls and nobody can reuse.
func isEntryPoint(sym *parser.Symbol) bool {
	return sym.Kind == parser.KindFunction && (sym.Name == "main" || sym.Name == "init")
}

// reuseCallers maps each direct match and each callee of an anchor to its
// distinct in-scope callers, with the first call line of each.
func reuseCallers(
	direct, anchors []*reuseEntry,
	data *analyze.ResearchData,
	index map[reuseKey]*reuseEntry,
	cg *callgraph.CallGraph,
) map[*reuseEntry]map[*reuseEntry]uint32 {
	callers := make(map[*reuseEntry]map[*reuseEntry]uint32)
	if cg == nil || len(cg.Edges) == 0 {
		return callers
	}
	isAnchor := make(map[*reuseEntry]bool, len(anchors))
	for _, e := range anchors {
		isAnchor[e] = true
	}
	for _, e := range direct {
		callers[e] = make(map[*reuseEntry]uint32)
	}

	calls := scopedReuseCalls(data, index, cg)
	for _, c := range calls {
		if isAnchor[c.caller] && callers[c.callee] == nil {
			callers[c.callee] = make(map[*reuseEntry]uint32)
		}
	}
	for _, c := range calls {
		sites := callers[c.callee]
		if sites == nil {
			continue
		}
		if prev, ok := sites[c.caller]; !ok || c.line < prev {
			sites[c.caller] = c.line
		}
	}
	return callers
}

type reuseCall struct {
	caller, callee *reuseEntry
	line           uint32
}

func scopedReuseCalls(data *analyze.ResearchData, index map[reuseKey]*reuseEntry, cg *callgraph.CallGraph) []reuseCall {
	relOf := make(map[string]string, len(data.Files))
	for _, f := range data.Files {
		relOf[f.Path] = filepath.ToSlash(f.RelPath)
	}
	// The graph comes from its own, possibly cached, parse. Requiring the same
	// file, name and line drops stale and out-of-scope endpoints.
	lookup := func(sym *parser.Symbol) *reuseEntry {
		rel, ok := relOf[sym.File]
		if !ok {
			rel = filepath.ToSlash(sym.File)
		}
		return index[keyForSymbol(rel, sym)]
	}

	var calls []reuseCall
	names := newNameCounts(cg.Symbols)
	for i := range cg.Edges {
		edge := &cg.Edges[i]
		if edge.Caller == nil || edge.Callee == nil || !names.supports(edge) {
			continue
		}
		caller, callee := lookup(edge.Caller), lookup(edge.Callee)
		if caller == nil || callee == nil || caller == callee {
			continue
		}
		line := edge.Line
		if line == 0 {
			line = caller.sym.StartLine
		}
		calls = append(calls, reuseCall{caller, callee, line})
	}
	return calls
}

type scopedName struct{ scope, name string }

// nameCounts counts same-named functions per file and per directory, the
// scopes in which name-based call resolution takes the first match.
type nameCounts struct{ byFile, byDir map[scopedName]int }

func newNameCounts(symbols []*parser.Symbol) nameCounts {
	c := nameCounts{byFile: make(map[scopedName]int), byDir: make(map[scopedName]int)}
	for _, sym := range symbols {
		if sym != nil && (sym.Kind == parser.KindFunction || sym.Kind == parser.KindMethod) {
			c.byFile[scopedName{sym.File, sym.Name}]++
			c.byDir[scopedName{filepath.Dir(sym.File), sym.Name}]++
		}
	}
	return c
}

// supports reports whether the edge names its callee rather than guessing one:
// interface dispatch lists possible targets, and a name shared within the
// directory needs a receiver that settles which declaration is meant.
func (c nameCounts) supports(edge *callgraph.CallEdge) bool {
	callee := edge.Callee
	if edge.IsInterface || (callee.Kind != parser.KindFunction && callee.Kind != parser.KindMethod) {
		return false
	}
	if c.byDir[scopedName{filepath.Dir(callee.File), callee.Name}] <= 1 {
		return true
	}
	sameFile := edge.Caller.File == callee.File
	switch edge.Receiver {
	case "":
		// A bare Go call can only name a function, unique within its package.
		if callee.Language == "go" {
			return callee.Kind == parser.KindFunction
		}
		return sameFile && c.byFile[scopedName{callee.File, callee.Name}] == 1
	case "self", "this":
		return sameFile && callee.Receiver != "" && callee.Receiver == edge.Caller.Receiver
	}
	return callee.Receiver != "" && baseTypeName(edge.Receiver) == baseTypeName(callee.Receiver)
}

// baseTypeName reduces "*pkg.Type[T]" to "Type".
func baseTypeName(s string) string {
	s, _, _ = strings.Cut(strings.TrimLeft(s, "*&"), "[")
	return s[strings.LastIndexAny(s, ".:")+1:]
}

// selectShared ranks the callees of anchors. A helper needs two callers to be
// shared, and either two of them are direct matches or it matches the query a
// little itself. Hubs that everything calls are dropped or ranked down.
func selectShared(anchors []*reuseEntry, callers map[*reuseEntry]map[*reuseEntry]uint32) []*reuseEntry {
	scores := make(map[*reuseEntry]float64)
	var out []*reuseEntry
	for e, sites := range callers {
		if e.sym.HasTestAttribute() || isEntryPoint(e.sym) || len(sites) < 2 {
			continue
		}
		var n int
		var sum float64
		for _, a := range anchors { // slice order keeps the float sum stable
			if _, ok := sites[a]; ok {
				n++
				sum += a.score
			}
		}
		if n == 0 || (n == 1 && !e.hasEvidence()) {
			continue
		}
		share := float64(n) / float64(len(sites))
		if len(sites) > hubMinCallers && share < hubMinShare {
			continue
		}
		score := sum / float64(n) * math.Sqrt(share) * (1 + 0.25*float64(min(n-1, maxSharedBonus)))
		scores[e] = roundScore(score + 0.25*e.score)
		out = append(out, e)
	}
	sortReuse(out, func(e *reuseEntry) float64 { return scores[e] })
	return out
}

func newReuseCandidate(
	e *reuseEntry, relation string, q reuseQuery, anchors []*reuseEntry, sites map[*reuseEntry]uint32,
) ReuseCandidate {
	var fromDirect int
	for _, a := range anchors {
		if _, ok := sites[a]; ok {
			fromDirect++
		}
	}
	return ReuseCandidate{
		Symbol:      e.sym,
		File:        e.rel,
		Name:        e.sym.Name,
		Kind:        string(e.sym.Kind),
		Receiver:    e.sym.Receiver,
		Line:        int(e.sym.StartLine),
		Relation:    relation,
		Reason:      reuseReason(e, relation, q, fromDirect),
		Callers:     reuseRefs(anchors, sites),
		CallerCount: len(sites),
	}
}

func reuseReason(e *reuseEntry, relation string, q reuseQuery, fromDirect int) string {
	if relation == ReuseShared {
		return fmt.Sprintf("referenced by %d matching implementations", fromDirect)
	}
	var words []string
	for i, w := range e.weights {
		if w > 0 {
			words = append(words, q.terms[i].word)
		}
	}
	reason := "named in the query"
	if len(words) > 0 {
		reason = fmt.Sprintf("matches %s (%d/%d)", strings.Join(words, ", "), len(words), len(q.terms))
	}
	if e.bodyEvidence {
		reason += ", includes body identifiers"
	}
	if e.callLead != "" {
		reason += ", calls " + e.callLead
	}
	if fromDirect > 0 {
		reason += fmt.Sprintf(", referenced by %d matching implementations", fromDirect)
	}
	return reason
}

// reuseRefs picks the caller sites to show: direct matches first, and different
// files before a second caller from the same file.
func reuseRefs(anchors []*reuseEntry, sites map[*reuseEntry]uint32) []ReuseRef {
	ordered := make([]*reuseEntry, 0, len(sites))
	for _, a := range anchors {
		if _, ok := sites[a]; ok {
			ordered = append(ordered, a)
		}
	}
	anchored := len(ordered)
	for e := range sites {
		if !slices.Contains(ordered[:anchored], e) {
			ordered = append(ordered, e)
		}
	}
	sortReuse(ordered[anchored:], func(*reuseEntry) float64 { return 0 })

	var first, rest []*reuseEntry
	files := make(map[string]bool)
	for _, e := range ordered {
		if files[e.rel] {
			rest = append(rest, e)
			continue
		}
		files[e.rel] = true
		first = append(first, e)
	}
	ordered = slices.Concat(first, rest)
	ordered = ordered[:min(len(ordered), maxReuseRefs)]

	var refs []ReuseRef
	for _, e := range ordered {
		refs = append(refs, ReuseRef{File: e.rel, Name: e.sym.Name, Receiver: e.sym.Receiver, Line: int(sites[e])})
	}
	return refs
}

// sortReuse orders by score, then by position, which is a total order.
func sortReuse(entries []*reuseEntry, score func(*reuseEntry) float64) {
	slices.SortFunc(entries, func(a, b *reuseEntry) int {
		return cmp.Or(
			cmp.Compare(score(b), score(a)),
			cmp.Compare(a.rel, b.rel),
			cmp.Compare(a.sym.StartLine, b.sym.StartLine),
			cmp.Compare(a.sym.Name, b.sym.Name),
		)
	})
}

func isReusableKind(k parser.NodeKind) bool {
	switch k {
	case parser.KindFunction, parser.KindMethod, parser.KindStruct, parser.KindClass, parser.KindType:
		return true
	}
	return false
}

func roundScore(s float64) float64 { return math.Round(s*reuseScoreScale) / reuseScoreScale }

// identifierWords splits text on everything that cannot be part of an identifier.
func identifierWords(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func addStems(set map[string]bool, text string) {
	reuseQuery{}.addTerms(set, text)
}

func (q reuseQuery) addTerms(set map[string]bool, text string) {
	for _, word := range identifierWords(text) {
		for _, part := range lextoken.SplitIdentifier(word) {
			stem := stemWord(part)
			set[stem] = true
			if joined, ok := q.joined[stem]; ok {
				set[joined[0]], set[joined[1]] = true, true
			}
		}
	}
}

// stemWord folds the inflections that separate a question from a doc comment
// ("converted"/"converts", "retries"/"retry", "parsing"/"parse"). It is applied
// to both sides, so a stem only has to be consistent, not a real word.
func stemWord(w string) string {
	const minStem = 4
	switch {
	case len(w) > minStem && (strings.HasSuffix(w, "ies") || strings.HasSuffix(w, "ied")):
		return w[:len(w)-len("ies")] + "y"
	case strings.HasSuffix(w, "s") && len(w) >= minStem &&
		!strings.HasSuffix(w, "ss") && !strings.HasSuffix(w, "us") && !strings.HasSuffix(w, "is"):
		w = strings.TrimSuffix(w, "s")
	}
	for _, suffix := range []string{"ing", "ed"} {
		base, ok := strings.CutSuffix(w, suffix)
		if !ok || len(base) < minStem {
			continue
		}
		if n := len(base); base[n-1] == base[n-2] && !strings.ContainsRune("lsfz", rune(base[n-1])) {
			base = base[:n-1] // mapped → map
		}
		return strings.TrimSuffix(base, "e")
	}
	if len(w) >= minStem {
		w = strings.TrimSuffix(w, "e")
	}
	return w
}

func (in Input) reuseQuery() reuseQuery {
	q := parseReuseQuery(in.Query)
	if in.githubComparison {
		q.joined = joinedTerms(in.Query)
	}
	return q
}

// runReuseSearch only uses the parsed files and a local call graph. A caller
// can supply a relative source file to see existing dependency directions.
func runReuseSearch(ctx context.Context, in Input, deps Deps) (*Result, *analyze.ResearchData, error) {
	out := &Result{Mode: "reuse"}
	q := in.reuseQuery()
	if len(q.terms) == 0 && len(q.identifiers) == 0 && in.FromFile == "" && !in.localComparison {
		return out, nil, ctx.Err()
	}
	deps.AnalyzeDeps.OneShotResearch = in.StaticCalls
	data, err := analyze.AnalyzeForReuse(ctx, in.Root, in.Language, in.FileGlob, in.IncludeTests, in.FromFile != "", deps.AnalyzeDeps)
	if err != nil {
		return nil, nil, fmt.Errorf("analyze: %w", err)
	}
	if in.FromFile != "" {
		if _, ok := data.FileSymbols[in.FromFile]; !ok {
			return nil, nil, errors.New("from_file must identify a parsed file within the search scope")
		}
	}
	if in.StaticCalls && data.FilesOverCap > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("reuse: %d files over the file limit were not searched", data.FilesOverCap))
	}
	if in.StaticCalls && data.FilesOverSize > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("reuse: %d files over the per-file byte limit were not searched", data.FilesOverSize))
	}
	if in.StaticCalls && data.FilesOverRepoCap > 0 {
		out.Warnings = append(out.Warnings, fmt.Sprintf("reuse: %d files over the total byte limit were not searched", data.FilesOverRepoCap))
	}
	entries, index := scoreReuseSymbols(q, data, in.githubComparison)
	direct := selectDirect(q, entries)
	if in.localComparison {
		direct = preferLiteralTargets(strings.TrimSpace(in.Query), entries, direct)
	}
	if len(direct) == 0 {
		return out, nil, ctx.Err()
	}
	cg, note := reuseGraph(ctx, in, deps, data, direct)
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if note != "" {
		out.Warnings = append(out.Warnings, note)
	}
	out.Reuse = findReuse(q, data, direct, index, cg)
	for i, c := range out.Reuse {
		out.Reuse[i].Placement = placement(in.FromFile, c.File, data.FileImports)
	}
	return out, data, nil
}

// reuseGraph returns the call graph for the request and a note on its limits.
func reuseGraph(ctx context.Context, in Input, deps Deps, data *analyze.ResearchData, direct []*reuseEntry) (*callgraph.CallGraph, string) {
	if in.StaticCalls {
		return staticReuseGraph(data, direct, in.localComparison), reuseStaticCallsWarning
	}
	if in.IncludeCallGraph && deps.BuildCallGraph != nil {
		if cg, err := deps.BuildCallGraph(ctx, in.Root); err == nil && cg != nil {
			return cg, callgraph.WarmNote(cg.Warm, cg.WarmCause)
		}
	}
	return nil, reuseNoGraphWarning
}

// staticReuseGraph resolves only the calls findReuse can read: those naming a
// direct match, or naming something an anchor calls. A resolved callee always
// carries the name written at the call site, so no relevant edge is lost.
func staticReuseGraph(data *analyze.ResearchData, direct []*reuseEntry, excludeArgRefs bool) *callgraph.CallGraph {
	names := make(map[string]bool)
	for _, e := range direct {
		names[e.sym.Name] = true
	}
	for _, e := range direct[:min(len(direct), maxReuseAnchors)] {
		for _, c := range data.FileCalls[filepath.FromSlash(e.rel)] {
			if c.Line >= e.sym.StartLine && c.Line <= e.sym.EndLine {
				names[c.Name] = true
			}
		}
	}
	var symbols []*parser.Symbol
	var calls []parser.CallSite
	for _, f := range data.Files {
		symbols = append(symbols, data.FileSymbols[f.RelPath]...)
		for _, c := range data.FileCalls[f.RelPath] {
			// Filter before reuseCallers keeps the first site per caller.
			if names[c.Name] && (!excludeArgRefs || !c.IsArgRef) {
				calls = append(calls, c)
			}
		}
	}
	return callgraph.BuildCallGraphWithOpts(symbols, calls, callgraph.BuildOpts{RequireGoReceiver: true})
}

// Import links are package-level approximations (suffix matching), never
// proof of reachability or permission to import an internal package.
func placement(from, file string, imports map[string][]string) string {
	switch {
	case from == "":
		return ""
	case from == file:
		return "same_file"
	case path.Dir(from) == path.Dir(file):
		return "same_directory"
	case slices.Contains(imports[file], from):
		return "reverse_import_hint"
	case slices.Contains(imports[from], file):
		return "import_hint"
	default:
		return "no_direct_import_seen"
	}
}
