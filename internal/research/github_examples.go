package research

import (
	"cmp"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/lextoken"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	maxSignatureRunes = 180
	maxExampleCalls   = 5
)

// Use the same field weights across projects. Estimating a separate IDF
// from each sample rewards incidental declarations in larger files.
func scoreSample(query reuseQuery, entries []*reuseEntry, ops map[*parser.Symbol]taskOperations) {
	uniform := make([]float64, len(query.terms))
	for i := range uniform {
		uniform[i] = 1
	}
	for _, e := range entries {
		if e.hasEvidence() {
			weightActionName(query, e)
			if e.namedAction {
				// Give the requested action one extra name weight. Do not
				// add a hit or present a phrase as an exact identifier.
				e.weights[0] += weightName
			}
			e.score = reuseScore(e, uniform, float64(len(uniform)))
			if !e.named && !e.exact {
				// A description without a matching declaration or call
				// is supporting context, even when it mentions every term.
				e.score *= weightContext
			}
			// selectDirect drops entries below half the best score.
			// Include call evidence before applying that threshold.
			ops[e.sym].rank(query, e)
			e.score += weightName * float64(e.concrete)
		}
	}
}

// When another word already matches the name, distinguish the verb in
// CollectRows from a mention of "collection" in every entry's file path.
// This only reweights existing hits and cannot introduce a new candidate.
func weightActionName(query reuseQuery, e *reuseEntry) {
	if !e.inName || e.exact {
		return
	}
	for i, term := range query.terms {
		const minVerb = 4
		if e.weights[i] == 0 || e.weights[i] == weightName || !strings.HasSuffix(term.stem, "tion") {
			continue
		}
		verb := strings.TrimSuffix(term.stem, "ion")
		if len(verb) >= minVerb {
			name := make(map[string]bool)
			addStems(name, e.sym.Name)
			if name[verb] {
				e.weights[i] = weightName
			}
		}
	}
}

func (q GitHubQuery) implementationQuery() reuseQuery {
	query := parseReuseQuery(q.Symbol + " " + q.Query)
	query.joined = joinedTerms(q.Query)
	if q.Symbol != "" {
		name := q.Symbol[strings.LastIndexByte(q.Symbol, '.')+1:]
		query.identifiers[strings.ToLower(name)] = true
	}
	return query
}

// A long question may bury the requested direction in incidental detail.
// A FrameQueue.ReadFrame names both the action and its object. Require
// a third term from the declaration itself, before calls or body text
// can promote a weak signature, path or comment.
func namesTaskAction(q reuseQuery, e *reuseEntry) bool {
	const minDeclared = 3
	if !e.inName || e.exact || e.hits < minDeclared || !taskVerb(q.terms[0].word) {
		return false
	}
	parts := lextoken.SplitIdentifier(e.sym.Name)
	if len(parts) < 2 || !strings.EqualFold(parts[0], q.terms[0].word) {
		return false
	}
	names, declared := 0, 0
	for _, w := range e.weights {
		switch w {
		case weightName:
			names++
			declared++
		case weightReceiver:
			declared++
		}
	}
	return names >= 2 && declared >= minDeclared
}

// An explicit symbol is a constraint. Never substitute another declaration.
func implementationMatches(q GitHubQuery, data *analyze.ResearchData) (reuseQuery, []*reuseEntry, bool) {
	query := q.implementationQuery()
	entries, _ := collectReuseSymbols(query, data)
	entries = slices.DeleteFunc(entries, func(e *reuseEntry) bool {
		return !callable(e.sym) || sampleTestFile(e.rel) || (q.Symbol != "" && q.Symbol != e.sym.Name && q.Symbol != qualifiedName(e.sym.Receiver, e.sym.Name))
	})
	ops := matchingOperations(query, data)
	for _, e := range entries {
		if !e.named && !e.exact && e.hits >= minCallTerms {
			if i, lead := supportedTerm(query, e, directSites(data, e.rel, e.sym)); i >= 0 {
				e.named, e.weights[i], e.callLead = true, weightName, lead
			}
		}
		if q.Symbol == "" {
			e.namedAction = namesTaskAction(query, e)
			ops[e.sym].implementationTerms(query, e)
			ops[e.sym].qualifyPublic(query, e)
		}
	}
	scoreSample(query, entries, ops)
	direct := selectDirect(query, entries)
	sourceOnly := len(direct) == 0 && q.Symbol == ""
	if sourceOnly {
		direct = sourceTermMatches(query, entries)
	}
	return query, direct[:min(len(direct), maxReuseCandidates)], sourceOnly
}

// A signature such as (url, user_agent) may fit many operations. In the
// absence of a strong match, require another independent term in the source
// and at least three terms in total. This is a reading lead, not a resolution.
func sourceTermMatches(query reuseQuery, entries []*reuseEntry) []*reuseEntry {
	const minHits = 3
	if len(query.terms) < minHits {
		return nil
	}
	var hits []*reuseEntry
	for _, e := range entries {
		if e.hits == 0 || isEntryPoint(e.sym) || e.sym.HasTestAttribute() || e.sym.Body == "" {
			continue
		}
		terms := map[string]bool{}
		body := e.sym.Body
		if e.sym.Language == pythonLanguage {
			body = pythonCode(body)
		}
		addStems(terms, body)
		before := e.hits
		for i, t := range query.terms {
			if e.weights[i] == 0 && terms[t.stem] {
				e.hits++
				e.weights[i] = weightContext
			}
		}
		if e.hits > before && e.hits >= minHits && 3*e.hits >= 2*len(query.terms) {
			e.score = weightContext * float64(e.hits) / float64(len(query.terms))
			hits = append(hits, e)
		}
	}
	sortReuse(hits, func(e *reuseEntry) float64 { return e.score })
	return hits
}

func (p ProjectScan) examples(query reuseQuery, direct []*reuseEntry, data *analyze.ResearchData) []Example {
	var out []Example
	for _, e := range direct {
		s := e.sym
		x := Example{Repo: p.Repo, Implementation: p.cite(e.rel, s, s.StartLine, s.EndLine),
			Why: reuseReason(e, ReuseDirect, query, 0), Signature: shortText(s.Signature, maxSignatureRunes),
			score: e.score, namedAction: e.namedAction || e.exact, source: identity(s)}
		x.addLeads(p, data, e, query)
		var subjectTest bool
		sites := sampleReferences(data, e.rel, e.sym)
		x.oppositeAction = query.oppositeAction(s.Name, sites, x.callSites)
		x.Caller, x.Test, subjectTest = p.references(data, sites, query)
		if x.Caller != nil {
			x.score *= 1.1
		}
		// An indirect test and its caller are one chain. A direct
		// test should outweigh it when the text match is tied.
		switch {
		case x.Test == nil:
			x.RelatedTest = p.relatedTest(data, e, query)
		case x.Test.Evidence == callByName:
			x.score *= 1.3
		default:
			x.score *= 1.05
		}
		// A test naming a subject in its body is useful context for
		// review. Cap its weight at one documentation hit.
		if subjectTest {
			x.score += weightDoc
		}
		// Prefer the underlying implementation when a second declaration
		// with this name calls through to it. Keep both for inspection.
		if slices.Contains(x.Calls, s.Name) && slices.ContainsFunc(direct, func(other *reuseEntry) bool {
			return e != other && other.sym.Name == s.Name
		}) {
			x.score *= 0.5
			x.Why += ", calls another site with the same name"
		}
		out = append(out, x)
	}
	return out
}

func callable(s *parser.Symbol) bool {
	return s != nil && (s.Kind == parser.KindFunction || s.Kind == parser.KindMethod)
}

func (p ProjectScan) cite(file string, s *parser.Symbol, start, end uint32) Citation {
	u := url.URL{Scheme: "https", Host: "github.com", Path: "/" + p.Repo + "/blob/" + p.Commit + "/" + file, Fragment: fmt.Sprintf("L%d", start)}
	if end > start {
		u.Fragment += fmt.Sprintf("-L%d", end)
	}
	return Citation{Symbol: qualifiedName(s.Receiver, s.Name), URL: u.String()}
}

// A reference must name a declaration unambiguously within the sample.
// Allow exact Go test siblings when another package has a homonym.
func referencesTo(data *analyze.ResearchData, file, name string) (unique, uniqueInPackage bool) {
	total, inPackage := 0, 0
	for _, f := range data.Files {
		for _, s := range data.FileSymbols[f.RelPath] {
			if !callable(s) || s.Name != name {
				continue
			}
			total++
			if path.Dir(file) == path.Dir(f.RelPath) {
				inPackage++
			}
		}
	}
	return total == 1, inPackage == 1
}

type referenceSite struct {
	file string
	sym  *parser.Symbol
	line uint32
}

func sampleReferences(data *analyze.ResearchData, file string, target *parser.Symbol) []referenceSite {
	unique, uniqueInPackage := referencesTo(data, file, target.Name)
	var sites []referenceSite
	for _, f := range data.Files {
		paired := target.Language == "go" && uniqueInPackage && pairedTest(file, f.RelPath)
		if !unique && !paired {
			continue
		}
		for _, c := range data.FileCalls[f.RelPath] {
			if c.Name != target.Name || c.IsArgRef {
				continue
			}
			parent := enclosingFunction(data.FileSymbols[f.RelPath], c.Line)
			if parent != nil && parent != target {
				sites = append(sites, referenceSite{f.RelPath, parent, c.Line})
			}
		}
	}
	return sites
}

func (p ProjectScan) reference(site referenceSite, kind string) *Citation {
	c := p.cite(site.file, site.sym, site.line, site.line)
	c.Evidence = kind
	return &c
}

// Never report a helper that happens to live in a test file as a test.
func (s referenceSite) isTest() bool {
	if s.sym.HasTestAttribute() {
		return true
	}
	if !sampleTestFile(s.file) {
		return false
	}
	return testFunction(s.sym) ||
		((s.sym.Language == "java" || s.sym.Language == "kotlin") && strings.Contains(s.sym.Body, "@Test"))
}

func testFunction(s *parser.Symbol) bool {
	switch s.Language {
	case "go":
		return s.IsGoTest()
	case pythonLanguage:
		return strings.HasPrefix(s.Name, "test_")
	default:
		return strings.HasPrefix(strings.ToLower(s.Name), "test")
	}
}

func relevantTest(sites []referenceSite, query reuseQuery) (best *referenceSite, subject bool) {
	bestScore := -1
	// Several calls in the same test share a body. Score it once and
	// keep the first call site for the citation.
	seen := make(map[*parser.Symbol]bool)
	for i, site := range sites {
		if seen[site.sym] || !site.isTest() {
			continue
		}
		seen[site.sym] = true
		// A generic entry point can fan out to unrelated cases. Prefer
		// a test using the requested object over a verb in the test name.
		words := query.sourceWords(identity(site.sym))
		matches := 0
		for _, term := range query.terms {
			if !taskVerb(term.word) && words[term.stem] {
				matches++
			}
		}
		score := pathScore(query, site.sym.Name) + matches*exactTermMatch
		if score > bestScore {
			best = &sites[i]
			bestScore = score
			subject = matches > 0
		}
	}
	return best, subject
}

// Calls by name provide reading leads, never evidence of coverage. A test
// reached through one caller must link both hops and say so explicitly.
func (p ProjectScan) references(data *analyze.ResearchData, sites []referenceSite, query reuseQuery) (caller, test *Citation, subject bool) {
	best, subject := relevantTest(sites, query)
	if best != nil {
		test = p.reference(*best, callByName)
	}
	visited := make(map[*parser.Symbol]bool)
	for _, site := range sites {
		if site.sym.HasTestAttribute() || sampleTestFile(site.file) || visited[site.sym] {
			continue
		}
		if caller == nil {
			caller = p.reference(site, callByName)
		}
		if test != nil || len(visited) >= maxReuseCandidates {
			break
		}
		visited[site.sym] = true
		upstream := sampleReferences(data, site.file, site.sym)
		if via, relevant := relevantTest(upstream, query); via != nil {
			return p.reference(site, callByName), p.reference(*via, ViaCallerByName), relevant
		}
	}
	return caller, test, subject
}

func enclosingFunction(symbols []*parser.Symbol, line uint32) *parser.Symbol {
	var nearest *parser.Symbol
	var ambiguous bool
	for _, s := range symbols {
		if !callable(s) || s.StartLine > line || s.EndLine < line {
			continue
		}
		switch {
		case nearest == nil || nearest.EndLine-nearest.StartLine > s.EndLine-s.StartLine:
			nearest, ambiguous = s, false
		case nearest.EndLine-nearest.StartLine == s.EndLine-s.StartLine:
			ambiguous = true
		}
	}
	if ambiguous {
		return nil
	}
	return nearest
}

// Prefer one strong example per project before filling remaining slots.
// Collapse exact copies only. Similarity alone cannot establish equivalence.
func (out *GitHubReport) selectExamples(q GitHubQuery, publicOnly bool) {
	all := out.Examples
	out.Examples = []Example{}
	rankLocal := !publicOnly && q.Symbol == "" && len(out.Local) > 0 && !out.Local[0].named
	if rankLocal {
		// The first example from each project wins a place before the
		// display limit. Compare the bounded shortlist while the stronger
		// local links are still available, after all public requests.
		for i := range all {
			e := &all[i]
			bonus := e.compare(out)
			if !slices.Contains(e.Limitations, sourceTermLead) {
				e.score += bonus
			}
		}
	}
	slices.SortStableFunc(all, func(a, b Example) int {
		if a.matchPriority() != b.matchPriority() {
			return cmp.Compare(b.matchPriority(), a.matchPriority())
		}
		return cmp.Or(cmp.Compare(b.score, a.score), strings.Compare(a.Implementation.URL, b.Implementation.URL))
	})
	seen := make(map[sourceIdentity]bool)
	projects := make(map[string]bool)
	var rest []Example
	for _, ex := range all {
		if ex.source.body != "" && seen[ex.source] {
			continue
		}
		seen[ex.source] = true
		if projects[ex.Repo] {
			rest = append(rest, ex)
			continue
		}
		projects[ex.Repo] = true
		out.Examples = append(out.Examples, ex)
	}
	out.Examples = append(out.Examples, rest...)
	if len(out.Examples) > q.Limit {
		out.Examples = out.Examples[:q.Limit]
		out.Truncated = true
	}
	if publicOnly {
		query := q.implementationQuery()
		for i := range out.Examples {
			out.Examples[i].inspectPublic(out, query)
		}
	} else if !rankLocal {
		for i := range out.Examples {
			out.Examples[i].compare(out)
		}
	}
	out.limitLocalMatches()
	out.alignLocalOrder()
}

// The two sides of a protocol can share names and calls. Keep the
// requested action ahead of an inferred match in the opposite direction.
func (e *Example) matchPriority() int {
	if e.LinkBasis == sameSourceLink {
		return 2
	}
	if e.namedAction {
		return 1
	}
	return 0
}
