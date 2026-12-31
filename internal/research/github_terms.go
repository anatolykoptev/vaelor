package research

import (
	"strings"
	"text/scanner"

	"github.com/anatolykoptev/vaelor/internal/clean"
	"github.com/anatolykoptev/vaelor/internal/lextoken"
)

const pythonLanguage = "python"

// Code can spell two adjacent task words as one identifier. This expansion
// stays local, including when the public and private questions differ.
func joinedTerms(queries ...string) map[string][2]string {
	joined := make(map[string][2]string)
	for _, text := range queries {
		prev := ""
		for _, word := range identifierWords(strings.ToLower(text)) {
			if len(word) < 2 || len(word) > maxCallName || lextoken.IsStopword(word) || reuseStopwords[word] {
				prev = ""
				continue
			}
			if prev != "" {
				joined[stemWord(prev+word)] = [2]string{stemWord(prev), stemWord(word)}
			}
			prev = word
		}
	}
	return joined
}

// Extract supporting words from identifiers in the bounded source we
// already have. Strings and comments must not turn into call evidence.
func (q reuseQuery) sourceWords(s sourceIdentity) map[string]bool {
	body := strings.TrimPrefix(s.body, s.signature)
	var scan scanner.Scanner
	if s.language == pythonLanguage {
		// Go's scanner resumes at a newline inside a Python docstring,
		// turning embedded examples into apparent implementation terms.
		body = pythonCode(body)
	} else {
		body = clean.StripComments(body, s.language)
	}
	scan.Init(strings.NewReader(body))
	// A sampled snippet can be incomplete or use non-Go syntax. Keep
	// scanning identifiers without writing source diagnostics to stderr.
	scan.Error = func(*scanner.Scanner, string) {}
	words := make(map[string]bool)
	// Ignore argument positions and leave each callee to the parser.
	// The field in row.Lock.Value() is useful context, while the method
	// in row.Lock() is not. Inspect tokens so whitespace makes no difference.
	depth := 0
	for ch := scan.Scan(); ch != scanner.EOF; {
		if depth == 0 && ch == scanner.Ident {
			name := scan.TokenText()
			ch = scan.Scan()
			if ch != '(' {
				q.addTerms(words, name)
			}
			continue
		}
		switch ch {
		case '(':
			depth++
		case ')':
			depth = max(0, depth-1)
		}
		ch = scan.Scan()
	}
	return words
}

// Mask comments and strings in one pass. Quoted hashes and escaped quotes
// do not change the following code. A truncated literal ends at the sample.
func pythonCode(body string) string {
	var code strings.Builder
	for {
		i := strings.IndexAny(body, "#'\"")
		if i < 0 {
			code.WriteString(body)
			return code.String()
		}
		code.WriteString(body[:i])
		code.WriteByte(' ')
		if body[i] == '#' {
			_, body, _ = strings.Cut(body[i:], "\n")
		} else {
			body = afterPythonLiteral(body[i:])
		}
	}
}

func afterPythonLiteral(s string) string {
	const triple = 3
	quote := s[:1]
	if len(s) >= triple && s[1] == s[0] && s[2] == s[0] {
		quote = s[:triple]
	}
	for i := len(quote); i < len(s); i++ {
		switch {
		case s[i] == '\\':
			i++
		case strings.HasPrefix(s[i:], quote):
			return s[i+len(quote):]
		}
	}
	return ""
}

// A field access can explain what a generic operation acts on. Require
// existing declaration evidence plus a name or a relevant direct call
// before reading identifiers. Keep them at the weight of a signature.
func (ops taskOperations) supportIdentifiers(q reuseQuery, e *reuseEntry, public bool) map[string]bool {
	if e.exact || e.hits == 0 || len(q.terms) < minCallTerms ||
		(!public && e.hits == len(q.terms)) ||
		(!e.named && len(ops.operationHits) == 0) {
		return nil
	}
	words := q.sourceWords(identity(e.sym))
	for i, term := range q.terms {
		// A field can corroborate a public declaration. When a direct
		// call is the only anchor, leave that term for call completion.
		if e.weights[i] == 0 && (ops.operationHits[term.word] == "" || public && e.hasEvidence()) && words[term.stem] {
			e.weights[i] = weightContext
			e.hits++
			e.bodyEvidence = true
		}
	}
	return words
}

// An input type can spell the action as an agent noun (read vs Reader).
// A fused phrase (e.g. "shut down") gets a single name hit, with
// independent evidence required from the rest of the declaration.
func (q reuseQuery) declarationTerms(e *reuseEntry) {
	if e.hits == 0 || e.exact || len(q.terms) < minCallTerms {
		return
	}
	for _, part := range lextoken.SplitIdentifier(e.sym.Name) {
		pair := q.joined[stemWord(part)]
		for i, t := range q.terms {
			if e.weights[i] != 0 {
				continue
			}
			switch {
			case pair[0] == t.stem || pair[1] == t.stem:
				e.weights[i] = weightName
				e.inName, e.named = true, true
				if len(pair[0]) < minReuseTermLen || len(pair[1]) < minReuseTermLen {
					e.concrete++
				}
			case taskVerb(t.word) && part == t.stem+"er":
				e.weights[i] = weightContext
			default:
				continue
			}
			e.hits++
			break
		}
	}
}

// Prefer code that handles multiple parts of the requested object over
// descriptions and forwarding functions. A single call, repeated terms
// and generic verbs alone do not demonstrate this.
func (ops taskOperations) implementationTerms(q reuseQuery, e *reuseEntry) {
	q.declarationTerms(e)
	words := ops.supportIdentifiers(q, e, true)
	if words == nil || (!e.inName && len(ops.operationHits) < 2) {
		return
	}
	subjects, namedSubject := ops.subjectEvidence(q, e, words)
	// A generic method of a topical receiver must add detail beyond
	// that receiver and its documentation.
	if subjects < 2 || !e.inName && !e.bodyEvidence {
		return
	}
	e.concrete += min(subjects, maxDirectTerms)
	if e.inName && namedSubject && ops.handlesSubject(q, e.sym.Name) {
		e.concrete += 2
	}
}

func (ops taskOperations) subjectEvidence(q reuseQuery, e *reuseEntry, words map[string]bool) (int, bool) {
	var subjects, identifiers int
	var namedSubject bool
	for i, t := range q.terms {
		if taskVerb(t.word) {
			continue
		}
		namedSubject = namedSubject || e.weights[i] == weightName
		if words[t.stem] {
			identifiers++
		}
		if words[t.stem] || ops.operationHits[t.word] != "" {
			subjects++
		}
	}
	if identifiers == 0 {
		return 0, false
	}
	return subjects, namedSubject
}

// A requested read and a writer can mention the same fields. Require
// both the direction and an object in the same direct operation.
func (ops taskOperations) handlesSubject(q reuseQuery, name string) bool {
	want := taskDirection(q.terms[0].word)
	if want == "" {
		return false
	}
	// A direction already expressed in the name receives its name
	// weight. Look through a neutral declaration such as HandleFrame.
	if parts := lextoken.SplitIdentifier(name); len(parts) > 0 && taskDirection(parts[0]) != "" {
		return false
	}
	for _, t := range q.terms[1:] {
		call := ops.operationHits[t.word]
		if call == "" || taskVerb(t.word) {
			continue
		}
		parts := lextoken.SplitIdentifier(baseName(call))
		if len(parts) > 0 && taskDirection(parts[0]) == want {
			return true
		}
	}
	return false
}

// At least one shared term has to come from a name or direct operation.
// Fields alone do not establish an association.
func (q reuseQuery) identifierLink(a, b sourceIdentity, local, public operationHits) linkEvidence {
	left, right := q.sourceWords(a), q.sourceWords(b)
	var terms []string
	anchored := false
	for _, t := range q.terms {
		if t.stem == ignoredTestStem {
			continue
		}
		l, r := local[t.word] != "", public[t.word] != ""
		if (l || left[t.stem]) && (r || right[t.stem]) {
			anchored = anchored || l || r
			terms = append(terms, t.word)
		}
	}
	if !anchored || len(terms) < 2 {
		return linkEvidence{}
	}
	return linkEvidence{basis: sharedSourceTerms, terms: terms}
}
