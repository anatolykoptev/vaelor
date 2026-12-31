package research

import (
	"fmt"
	"math"
	"path"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	sameSourceLink  = "same_source"
	ambiguousTarget = "ambiguous_local_target"
	ignoredTestStem = "test"
)

// One-shot parsing leaves the comparison service's optional BodyHash unset.
// Compare the bounded source in memory. Never normalise spaces inside literals.
type sourceIdentity struct{ language, signature, body string }

func identity(s *parser.Symbol) sourceIdentity {
	return sourceIdentity{s.Language, s.Signature, strings.TrimSpace(s.Body)}
}

// Location is the comparison target shown in both full and compact results.
func (m LocalMatch) Location() string {
	return fmt.Sprintf("%s:%d %s", m.File, m.Line, m.Symbol)
}

// With no checkout, point at evidence that can be inspected immediately.
// A requested local comparison with no match still needs a local target.
func (e *Example) inspectPublic(r *GitHubReport, query reuseQuery) {
	e.noteEvidence(r)
	e.Action = "inspect_implementation"
	e.CallsToInspect = e.CallCitations(e.source.language, func(name string) bool {
		return len(overlapTerms(query, name)) > 0
	})
	switch {
	case e.Test != nil:
		e.NextCheck = "Read the assertion in " + e.Test.Symbol + " and trace it to " + e.Implementation.Symbol + "."
	case e.Delegate != nil:
		e.NextCheck = "Follow the call from " + e.Implementation.Symbol + " to " + e.Delegate.Symbol + "."
	case e.RelatedTest != nil:
		e.NextCheck = "Check whether " + e.RelatedTest.Symbol + " exercises " + e.Implementation.Symbol + "."
	default:
		e.NextCheck = "Check the inputs and failure paths of " + e.Implementation.Symbol + "."
	}
}

func (e *Example) compare(r *GitHubReport) float64 {
	e.noteEvidence(r)
	target, link := e.localTarget(r)
	e.CompareWith, e.LinkBasis = "", link.basis
	e.SharedTerms = link.terms
	e.SharedCalls = link.calls[:min(len(link.calls), maxCallsToInspect)]
	switch link.basis {
	case "":
		e.Action = "locate_local_target"
		e.NextCheck = "Identify the local entry point and its expected behavior first."
		return 0
	case ambiguousTarget:
		e.Action = "disambiguate_local_target"
		e.NextCheck = "Narrow the local query to Receiver.Method or restrict file_glob."
		return 0
	}
	e.Action = "compare_behavior"
	if e.LinkBasis == sameSourceLink {
		e.Action = "check_existing_copy"
	}
	if e.source.language != target.Language {
		e.Limitations = append(e.Limitations, "different_language")
		if e.Test != nil {
			e.Action = "port_test_case"
		}
	}
	e.compareCalls(target)
	e.CompareWith = target.Location()
	e.NextCheck = e.localCheck(target)
	if e.Delegate != nil {
		e.NextCheck = "Inspect " + e.Delegate.Symbol + " behind " + e.Implementation.Symbol + ". " + e.NextCheck
	}
	return link.publicBonus()
}

func (e *Example) noteEvidence(r *GitHubReport) {
	for _, project := range r.Projects {
		if project.Repo == e.Repo && (project.License == "" || project.License == "NOASSERTION") {
			e.Limitations = append(e.Limitations, "license_unknown")
		}
	}
	if e.Test == nil {
		e.Limitations = append(e.Limitations, "no_linked_test_in_sample")
	} else {
		e.Limitations = append(e.Limitations, "static_test_link_only")
	}
}

func (e *Example) localCheck(target LocalMatch) string {
	localCheck := "Add a focused regression case for " + target.Symbol
	if target.Test != "" {
		localCheck = "Check the assertion in " + target.Test
	}
	switch {
	case e.Action == "check_existing_copy":
		return localCheck + " to confirm the existing implementation covers this case."
	case e.Test != nil:
		return localCheck + " against the behavior in " + e.Test.Symbol + "."
	case e.RelatedTest != nil:
		return "Inspect " + e.RelatedTest.Symbol + " for a relevant case before changing " + target.Symbol + "."
	default:
		return localCheck + " before adapting " + e.Implementation.Symbol + "."
	}
}

// Keep a literal scope/name pair in the private request (e.g. "cache load")
// ahead of variants such as MustLoad. It can break a tie between supported
// links, never create one. A repeated scope is itself ambiguous.
func (r *GitHubReport) preferLocalScope(query string) {
	if len(r.Local) < 2 || r.Local[0].named {
		return
	}
	words := identifierWords(strings.ToLower(query))
	match := -1
	for i, c := range r.Local {
		scope, name, method := strings.Cut(strings.ToLower(c.Symbol), ".")
		if !method {
			scope, name = strings.ToLower(path.Base(path.Dir(c.File))), scope
		}
		if len(scope) < minReuseTermLen || !adjacentWords(words, scope, name) {
			continue
		}
		if match >= 0 {
			return
		}
		match = i
	}
	if match >= 0 {
		r.Local[match].scoped = true
		r.promoteLocal(match)
	}
}

func (r *GitHubReport) promoteLocal(i int) {
	first := r.Local[i]
	copy(r.Local[1:i+1], r.Local[:i])
	r.Local[0] = first
}

// Put the selected pair together in the two lists. With no firm link
// or an explicitly named target, keep the private search order.
func (r *GitHubReport) alignLocalOrder() {
	if len(r.Examples) == 0 || r.Examples[0].CompareWith == "" || len(r.Local) < 2 || r.Local[0].named {
		return
	}
	for i, c := range r.Local {
		if c.Location() == r.Examples[0].CompareWith {
			r.promoteLocal(i)
			return
		}
	}
}

func adjacentWords(words []string, a, b string) bool {
	for i := 1; i < len(words); i++ {
		if words[i-1] == a && words[i] == b {
			return true
		}
	}
	return false
}

// Exact copies and explicit selectors precede inference. When two candidates
// have the same evidence, source order is not a reason to choose one.
func (e *Example) localTarget(r *GitHubReport) (LocalMatch, linkEvidence) {
	for _, c := range r.Local {
		if e.source.body != "" && c.source == e.source {
			return c, linkEvidence{basis: sameSourceLink}
		}
	}
	if len(r.Local) > 0 && r.Local[0].named {
		if len(r.Local) > 1 && r.Local[1].named {
			return LocalMatch{}, linkEvidence{basis: ambiguousTarget}
		}
		terms := overlapTerms(parseReuseQuery(e.Implementation.Symbol), r.Local[0].Symbol)
		return r.Local[0], linkEvidence{basis: "named_local_target", terms: terms}
	}
	var target LocalMatch
	var best linkEvidence
	var tied bool
	for _, c := range r.Local {
		link := e.linkEvidence(c, r.linkQuery)
		score := link.targetScore()
		switch {
		case score > best.targetScore():
			best, target, tied = link, c, false
		case score > 0 && score == best.targetScore() && !target.scoped:
			tied = true
		}
	}
	if tied {
		return LocalMatch{}, linkEvidence{basis: ambiguousTarget}
	}
	return target, best
}

func overlapTerms(query reuseQuery, name string) []string {
	words := make(map[string]bool)
	query.addTerms(words, name)
	var shared []string
	for _, term := range query.terms {
		if term.stem != ignoredTestStem && words[term.stem] {
			shared = append(shared, term.word)
		}
	}
	return shared
}

// A paired test with a related name is useful when the implementation is
// reached indirectly. It never earns a call-site bonus or a coverage claim.
func (p ProjectScan) relatedTest(data *analyze.ResearchData, entry *reuseEntry, query reuseQuery) *Citation {
	var best *Citation
	score := 1
	for _, f := range data.Files {
		if !sampleTestFile(f.RelPath) || !pairedTest(entry.rel, f.RelPath) {
			continue
		}
		for _, s := range data.FileSymbols[f.RelPath] {
			if !callable(s) || !(referenceSite{file: f.RelPath, sym: s}).isTest() {
				continue
			}
			if hits := len(overlapTerms(query, s.Name)); hits > score {
				score = hits
				c := p.cite(f.RelPath, s, s.StartLine, s.EndLine)
				c.Evidence = "paired_file_and_name_only"
				best = &c
			}
		}
	}
	return best
}

// Follow at most one caller in the same parsed checkout. A local test can
// exercise a private helper via an exported method. Retain the intermediate
// location so the agent can check both links without another project scan.
func (m *LocalMatch) linkLocalCalls(refs []ReuseRef, data *analyze.ResearchData, q reuseQuery) {
	for _, ref := range refs {
		if data == nil || ref.Line < 1 || int64(ref.Line) > math.MaxUint32 {
			continue
		}
		caller := enclosingFunction(data.FileSymbols[ref.File], uint32(ref.Line))
		if caller == nil || caller.Name != ref.Name {
			continue
		}
		where := fmt.Sprintf("%s:%d %s", ref.File, ref.Line, qualifiedName(ref.Receiver, ref.Name))
		if sampleTestFile(ref.File) {
			if testFunction(caller) && m.TestLink != callByName {
				m.Test, m.TestLink = where, callByName
			}
			continue
		}
		if m.Caller == "" {
			m.Caller = where
		}
		if m.Test != "" {
			continue
		}
		candidates := sampleReferences(data, ref.File, caller)
		if test, _ := relevantTest(candidates, q); test != nil {
			m.Caller = where
			m.Test = fmt.Sprintf("%s:%d %s", test.file, test.line, qualifiedName(test.sym.Receiver, test.sym.Name))
			m.TestLink = ViaCallerByName
		}
	}
}
