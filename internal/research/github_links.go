package research

import (
	"go/token"
	"slices"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/lextoken"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	sharedSourceTerms = "shared_source_terms"
	sharedNameTerms   = "shared_name_terms"
	sharedCallNames   = "shared_call_names"
)

// CallMatch identifies matching static call names in the two cited files.
// Neither the type of the receiver nor runtime execution is established.
type CallMatch struct {
	Name       string `json:"name"`
	PublicLine uint32 `json:"public_line"`
	LocalLine  uint32 `json:"local_line"`
}

type linkEvidence struct {
	basis    string
	terms    []string
	calls    []CallMatch
	directed bool
}

// The public score already rewards words in names, receivers and calls.
// Treat their overlap as one context clue. Only aligned calls contribute
// independently, including those beyond the display limit.
func (l linkEvidence) publicBonus() float64 {
	return weightContext*float64(min(1, len(l.terms))) + 2*weightName*float64(len(l.calls))
}

// Direction helps choose a local declaration over a caller. The public
// score already includes its name and operation, so keep this bonus local.
func (l linkEvidence) targetScore() int {
	points := len(l.terms) + 2*len(l.calls)
	if l.directed {
		points += 2
	}
	return points
}

func (e *Example) linkEvidence(c LocalMatch, q reuseQuery) linkEvidence {
	link := e.termEvidence(c, q)
	if len(link.calls) != 0 || len(link.terms) < 2 || c.Language != e.source.language || e.oppositeAction {
		return link
	}
	// A pair can strengthen an existing link between methods on a
	// requested subject. Shared setup alone cannot introduce a link.
	left, _, method := strings.Cut(c.Symbol, ".")
	right, _, peer := strings.Cut(e.Implementation.Symbol, ".")
	if !method || !peer {
		return link
	}
	subjects := overlapTerms(q, right)
	for _, word := range overlapTerms(q, left) {
		if !taskVerb(word) && slices.Contains(subjects, word) {
			if pair := e.orderedPair(c); pair != nil {
				link.basis, link.calls = sharedCallNames, pair
			}
			break
		}
	}
	return link
}

// Use the original lines because the display shortlist moves topical
// calls forward. DirectCallSites already keeps distinct method names.
func (e *Example) orderedPair(c LocalMatch) []CallMatch {
	seen := make(map[string]CallMatch)
	for _, site := range e.callSites {
		other, ok := c.callNames[site.Name]
		if !ok || !sameReceiverName(site, other) {
			continue
		}
		if len(site.Name) > maxCallName || !operationCall(site, c.Language, baseName(e.Implementation.Symbol)) ||
			!operationCall(other, c.Language, baseName(c.Symbol)) {
			continue
		}
		cur := CallMatch{site.Name, site.Line, other.Line}
		if prev, ok := seen[site.Receiver]; ok {
			switch {
			case prev.PublicLine < cur.PublicLine && prev.LocalLine < cur.LocalLine:
				return []CallMatch{prev, cur}
			case prev.PublicLine > cur.PublicLine && prev.LocalLine > cur.LocalLine:
				return []CallMatch{cur, prev}
			}
		}
		seen[site.Receiver] = cur
	}
	return nil
}

func sameReceiverName(a, b parser.CallSite) bool {
	return a.Receiver == b.Receiver && len(a.Receiver) >= minReuseTermLen &&
		token.IsIdentifier(a.Receiver) && a.ReceiverModule == "" && b.ReceiverModule == ""
}

func (e *Example) termEvidence(c LocalMatch, q reuseQuery) linkEvidence {
	names := overlapTerms(parseReuseQuery(e.Implementation.Symbol), c.Symbol)
	link := linkEvidence{}
	if len(names) >= 2 {
		link.basis, link.terms = sharedNameTerms, names
	}
	if c.Language != e.source.language || len(q.terms) == 0 {
		return link
	}
	// Compare only the operation vocabulary in the request. A long source
	// outline must not manufacture a link from incidental shared words.
	local := c.operationTerms(q)
	public, calls := e.operationTerms(q, c)
	link.calls = calls
	var both []string
	action, exact := q.subjectAction(c.Symbol, public)
	if exact && public[action] == "" {
		// A question can ask for reading while both sides spell the
		// action Parse. Only report a verb actually present in both.
		both = append(both, action)
	}
	for _, term := range q.terms {
		if local[term.word] != "" && public[term.word] != "" {
			both = append(both, term.word)
		}
	}
	if len(both) >= 2 && len(both) > len(link.terms) {
		link.basis, link.terms = "shared_call_terms", both
	}
	if len(link.calls) > 0 {
		link.basis = sharedCallNames
	}
	if link.basis != "" {
		link.directed = action != ""
		return link
	}
	if e.oppositeAction {
		return linkEvidence{}
	}
	return q.identifierLink(c.source, e.source, local, public)
}

// Prefer the declaration's own action. For a neutral helper, only count
// callers that name a requested subject. A reader and a writer can share
// a helper, so any positive caller outweighs an opposing one.
func (q reuseQuery) oppositeAction(name string, sites []referenceSite, calls []parser.CallSite) bool {
	if len(q.terms) < 2 {
		return false
	}
	want := taskDirection(q.terms[0].word)
	if want == "" {
		return false
	}
	if own := q.actionOnSubject(name); own != "" {
		return own != want
	}
	opposite := false
	for _, site := range sites {
		if site.sym.HasTestAttribute() || sampleTestFile(site.file) {
			continue
		}
		if action := q.actionOnSubject(site.sym.Name); action != "" {
			if action == want {
				return false
			}
			opposite = true
		}
	}
	return opposite && !slices.ContainsFunc(calls, func(call parser.CallSite) bool {
		return !call.IsArgRef && q.actionOnSubject(call.Name) == want
	})
}

func (q reuseQuery) actionOnSubject(name string) string {
	parts := lextoken.SplitIdentifier(name)
	if len(parts) > 1 && taskDirection(parts[0]) != "" {
		for _, word := range overlapTerms(q, name) {
			if !taskVerb(word) {
				return taskDirection(parts[0])
			}
		}
	}
	return ""
}

// Prefer the local operation over its callers. Match the object and
// direction in one public identifier, never across unrelated calls.
func (q reuseQuery) subjectAction(symbol string, public operationHits) (string, bool) {
	want := taskDirection(q.terms[0].word)
	if want == "" {
		return "", false
	}
	parts := lextoken.SplitIdentifier(baseName(symbol))
	if len(parts) < 2 || taskDirection(parts[0]) != want {
		return "", false
	}
	for _, word := range overlapTerms(q, baseName(symbol)) {
		if taskVerb(word) || public[word] == "" {
			continue
		}
		name := baseName(public[word])
		peer := lextoken.SplitIdentifier(name)
		if len(peer) > 1 && taskDirection(peer[0]) == want && slices.Contains(overlapTerms(q, name), word) {
			return parts[0], parts[0] == peer[0]
		}
	}
	return "", false
}

func (c LocalMatch) operationTerms(q reuseQuery) operationHits {
	hits := operationHits{}
	hits.record(overlapTerms(q, c.Symbol), c.Symbol)
	for _, site := range c.callNames {
		if operationCall(site, c.Language, baseName(c.Symbol)) {
			hits.record(overlapTerms(q, site.Name), site.Name)
		}
	}
	return hits
}

func (e *Example) operationTerms(q reuseQuery, c LocalMatch) (operationHits, []CallMatch) {
	hits := operationHits{}
	hits.record(overlapTerms(q, e.Implementation.Symbol), e.Implementation.Symbol)
	var calls []CallMatch
	for _, site := range e.callSites {
		if !operationCall(site, c.Language, baseName(e.Implementation.Symbol)) {
			continue
		}
		hits.record(overlapTerms(q, site.Name), site.Name)
		other, ok := c.callNames[site.Name]
		if ok && alignedCall(q, site, other, c, e.Implementation.Symbol) {
			calls = append(calls, CallMatch{site.Name, site.Line, other.Line})
		}
	}
	return hits, calls
}

func baseName(symbol string) string {
	return symbol[strings.LastIndexByte(symbol, '.')+1:]
}

func alignedCall(q reuseQuery, site, other parser.CallSite, c LocalMatch, public string) bool {
	if !operationCall(other, c.Language, baseName(c.Symbol)) || len(site.Name) > maxCallName {
		return false
	}
	qualifier := func(s parser.CallSite) string {
		if s.ReceiverModule != "" {
			return s.ReceiverModule
		}
		return s.Receiver
	}
	prefix := qualifier(site)
	if prefix != qualifier(other) {
		return false
	}
	// A bare verb can be ubiquitous. A qualifier alone is meaningful
	// only if both declarations explicitly name the requested subject.
	name := qualifiedName(prefix, site.Name)
	if len(parseReuseQuery(name).terms) < 2 {
		return false
	}
	if len(overlapTerms(q, site.Name)) > 0 {
		return true
	}
	for _, term := range overlapTerms(q, prefix) {
		if !taskVerb(term) && slices.Contains(overlapTerms(q, baseName(c.Symbol)), term) &&
			slices.Contains(overlapTerms(q, baseName(public)), term) {
			return true
		}
	}
	return false
}

// Preserve the local rows referenced by the visible comparisons, then fill
// unused slots in local ranking order. The wire budget stays at three.
func (out *GitHubReport) limitLocalMatches() {
	if len(out.Local) <= githubMaxRepos {
		return
	}
	keep := make(map[string]bool)
	if len(out.PrivateExamples) > 0 && out.PrivateExamples[0].CompareWith != "" {
		keep[out.PrivateExamples[0].CompareWith] = true
	}
	for _, e := range out.Examples {
		if e.CompareWith != "" && len(keep) < githubMaxRepos {
			keep[e.CompareWith] = true
		}
	}
	for _, c := range out.Local {
		if len(keep) < githubMaxRepos {
			keep[c.Location()] = true
		}
	}
	shown := out.Local[:0]
	for _, c := range out.Local {
		if keep[c.Location()] {
			shown = append(shown, c)
		}
	}
	out.Local = shown
}
