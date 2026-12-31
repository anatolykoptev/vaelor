package research

import (
	"go/token"
	"slices"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// A call to a common utility, a recursive reference or a type conversion
// does not independently identify the operation. Keep these in the source
// outline, but do not use them to promote examples or associate functions.
func operationCall(site parser.CallSite, language, owner string) bool {
	if site.Name == owner || site.IsArgRef ||
		(site.Receiver == "" && callgraph.IsBuiltinCallName(language, site.Name)) {
		return false
	}
	switch strings.ToLower(site.Name) {
	case "new", "get", "set", "do", "run", "close", "lock", "unlock", "rlock", "runlock",
		"error", "errorf", "debug", "debugf", "info", "infof", "warn", "warnf", "log",
		"print", "println", "printf", "sprintf", "string", "tostring", "background", "todo":
		return false
	}
	return true
}

const maxCallName = 80

// Store the first direct witness per query term, independent of the
// five-name display limit. Distinct calls repeating a word still count once.
type operationHits map[string]string

func (hits operationHits) record(terms []string, name string) {
	for _, word := range terms {
		if hits[word] == "" {
			hits[word] = name
		}
	}
}

// Tokenize each callee name once per request. Resolve an owner only when
// that name matches the question. This also reaches terse declarations
// without scanning or tokenizing every function body.
func matchingOperations(q reuseQuery, data *analyze.ResearchData) map[*parser.Symbol]taskOperations {
	out := make(map[*parser.Symbol]taskOperations)
	terms := make(map[string][]string)
	for file, calls := range data.FileCalls {
		if sampleTestFile(file) {
			continue
		}
		for _, site := range calls {
			if site.IsArgRef || site.Name == "" {
				continue
			}
			words, ok := terms[site.Name]
			if !ok {
				words = overlapTerms(q, site.Name)
				terms[site.Name] = words
			}
			if len(words) == 0 {
				continue
			}
			owner := enclosingFunction(data.FileSymbols[file], site.Line)
			if owner != nil && operationCall(site, owner.Language, owner.Name) && !signatureConversion(owner, site) {
				out[owner] = out[owner].withSite(q, words, site)
			}
		}
	}
	return out
}

type taskOperations struct {
	operationHits
	qualified bool
}

// Only consider a qualifier if the operation itself matches. An incidental
// receiver shared across multiple operations is insufficient on its own.
func (ops taskOperations) withSite(q reuseQuery, words []string, site parser.CallSite) taskOperations {
	if ops.operationHits == nil {
		ops.operationHits = operationHits{}
	}
	if token.IsIdentifier(site.Receiver) {
		for _, word := range overlapTerms(q, site.Receiver) {
			if !slices.Contains(words, word) {
				ops.qualified = true
				name := qualifiedName(site.Receiver, site.Name)
				ops.record(words, name)
				ops.record([]string{word}, name)
			}
		}
	}
	ops.record(words, site.Name)
	return ops
}

// Report at most two different witnesses, in query order. One compound
// identifier, even if repeated, is not two independent calls.
func (hits operationHits) describe(q reuseQuery) (string, bool) {
	var first string
	for _, term := range q.terms {
		name := hits[term.word]
		if name == "" || name == first {
			continue
		}
		if first != "" {
			return shortText(first, maxCallName) + " and " + shortText(name, maxCallName), true
		}
		first = name
	}
	return shortText(first, maxCallName), false
}

// A single shared operation should not displace a more specific source
// lead on a long question. It can still complete the very last missing
// term or support an already qualified declaration during ranking.
func (ops taskOperations) qualifyPublic(q reuseQuery, e *reuseEntry) {
	hits := ops.operationHits
	if e.hasEvidence() && e.hits >= requiredTerms(len(q.terms), e.named) {
		return
	}
	if len(hits) < 2 && e.hits+1 != len(q.terms) {
		return
	}
	// A failed promotion must not seed the weaker body-text fallback.
	// Its independent anchor must still come from the declaration.
	total := e.hits
	for i, term := range q.terms {
		if hits[term.word] != "" && (e.weights == nil || e.weights[i] == 0) {
			total++
		}
	}
	if total >= requiredTerms(len(q.terms), true) {
		ops.complete(q, e)
	}
}

// Credit a missing term once. Without a matching name or two contextual
// terms, require two distinct calls that explain different task terms.
func (ops taskOperations) complete(q reuseQuery, e *reuseEntry) {
	hits := ops.operationHits
	if e.exact || len(hits) == 0 || len(q.terms) < 2 {
		return
	}
	lead, independent := hits.describe(q)
	if !e.named && e.hits < 2 && !independent && !ops.qualified {
		return
	}
	if e.weights == nil {
		e.weights = make([]float64, len(q.terms))
	}
	for i, term := range q.terms {
		if e.weights[i] == 0 && hits[term.word] != "" {
			e.weights[i] = weightReceiver
			e.hits++
			e.named, e.callLead = true, lead
		}
	}
}

// Prefer a matching operation to a mere name or description. An existing
// word gets a bounded boost. A word credited during selection is never
// rewarded a second time.
func (hits operationHits) rank(q reuseQuery, e *reuseEntry) {
	if e.exact || len(hits) == 0 || e.callLead != "" {
		return
	}
	missing := 0
	for i, term := range q.terms {
		if hits[term.word] != "" && e.weights[i] == 0 {
			missing++
		}
	}
	const corroborationCap = 0.4
	bonus := float64(missing) / float64(len(q.terms))
	if e.hits >= 2 {
		// An additional call matching a new term must not erase the
		// previous corroboration. Take the stronger signal only once.
		bonus = max(bonus, min(corroborationCap, float64(len(hits))/float64(len(q.terms))))
	}
	if bonus > 0 {
		e.score *= 1 + bonus
		e.callLead, _ = hits.describe(q)
	}
}

// Keep tests and types in the caller index but out of the local shortlist.
func comparisonEntries(q reuseQuery, entries []*reuseEntry, ops map[*parser.Symbol]taskOperations) []*reuseEntry {
	entries = slices.DeleteFunc(entries, func(e *reuseEntry) bool {
		return !callable(e.sym) || sampleTestFile(e.rel) || e.sym.HasTestAttribute()
	})
	for _, e := range entries {
		ops[e.sym].supportIdentifiers(q, e, false)
		ops[e.sym].complete(q, e)
	}
	return entries
}
