package research

import (
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"path"
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/lextoken"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const maxCallsToInspect = 3

// A signature alone may match many operations. Count an existing term
// as name evidence when two distinct direct callees corroborate it. The
// declaration must already supply at least two other terms.
const minCallTerms = 3

func supportedTerm(query reuseQuery, e *reuseEntry, calls []parser.CallSite) (int, string) {
	first := make(map[string]string)
	for _, c := range calls {
		if !operationCall(c, e.sym.Language, e.sym.Name) {
			continue
		}
		for _, word := range overlapTerms(query, c.Name) {
			if first[word] == "" {
				first[word] = c.Name
				continue
			}
			for i, term := range query.terms {
				if term.word == word && e.weights[i] > 0 {
					const maxName = 48
					return i, shortText(first[word], maxName) + " and " + shortText(c.Name, maxName)
				}
			}
		}
	}
	return -1, ""
}

// Compound Go fields can point to a sibling implementation with a
// different vocabulary. Require both the type and its fields to match
// the question. Only filenames in the already verified tree can be read.
func siblingHints(data *analyze.ResearchData, query reuseQuery) map[string]bool {
	hints := map[string]bool{}
	for file, symbols := range data.FileSymbols {
		for _, s := range symbols {
			if s.Kind != parser.KindStruct || s.Language != "go" || len(overlapTerms(query, s.Name)) == 0 {
				continue
			}
			fields := structFieldNames(s.Body)
			if len(overlapTerms(query, strings.Join(fields, " "))) == 0 {
				continue
			}
			for _, field := range fields {
				if parts := lextoken.SplitIdentifier(field); len(parts) > 1 {
					hints[path.Join(path.Dir(file), parts[0]+".go")] = true
				}
			}
		}
	}
	return hints
}

func structFieldNames(body string) []string {
	f, err := goparser.ParseFile(token.NewFileSet(), "", "package p\n"+body, goparser.SkipObjectResolution)
	if err != nil || len(f.Decls) != 1 {
		return nil
	}
	decl, ok := f.Decls[0].(*ast.GenDecl)
	if !ok || len(decl.Specs) != 1 {
		return nil
	}
	spec, ok := decl.Specs[0].(*ast.TypeSpec)
	if !ok {
		return nil
	}
	s, ok := spec.Type.(*ast.StructType)
	if !ok {
		return nil
	}
	var fields []string
	for _, field := range s.Fields.List {
		for _, name := range field.Names {
			fields = append(fields, name.Name)
		}
	}
	return fields
}

func directSites(data *analyze.ResearchData, file string, s *parser.Symbol) []parser.CallSite {
	if data == nil {
		return nil
	}
	file = filepath.FromSlash(file)
	return DirectCallSites(data.FileSymbols[file], data.FileCalls[file], s)
}

// DirectCallSites keeps one call per name in source order. A reference or
// a line shared by multiple owners cannot establish a call to compare.
func DirectCallSites(symbols []*parser.Symbol, calls []parser.CallSite, s *parser.Symbol) []parser.CallSite {
	if s == nil {
		return nil
	}
	seen := make(map[string]bool)
	var sites []parser.CallSite
	for _, c := range calls {
		if c.IsArgRef || c.Name == "" || seen[c.Name] || c.Line < s.StartLine || c.Line > s.EndLine {
			continue
		}
		if enclosingFunction(symbols, c.Line) != s || signatureConversion(s, c) {
			continue
		}
		sites = append(sites, c)
		seen[c.Name] = true
	}
	return sites
}

func (e *Example) addLeads(p ProjectScan, data *analyze.ResearchData, entry *reuseEntry, query reuseQuery) {
	calls := directSites(data, entry.rel, entry.sym)
	// Keep the source outline short without limiting the evidence used
	// for ranking, local comparisons and revision-specific citations.
	var other []parser.CallSite
	for i, c := range calls {
		if i < maxExampleCalls {
			e.Calls = append(e.Calls, c.Name)
		}
		terms := overlapTerms(query, c.Name)
		if len(terms) == 0 {
			other = append(other, c)
			continue
		}
		e.callSites = append(e.callSites, c)
	}
	e.callSites = append(e.callSites, other...)
	e.Delegate = p.helperLead(entry, calls, data.FileSymbols[entry.rel], query)
}

func (e *Example) compareCalls(target LocalMatch) {
	if !target.named || e.LinkBasis == sameSourceLink {
		return
	}
	e.CallsToInspect = e.CallCitations(target.Language, func(name string) bool {
		_, ok := target.callNames[name]
		return !ok
	})
}

// CallCitations filters the complete same-language call sample before
// applying the display limit. Each comparison has its own baseline.
func (e *Example) CallCitations(language string, include func(string) bool) []Citation {
	if e.source.language != language {
		return nil
	}
	page, _, _ := strings.Cut(e.Implementation.URL, "#")
	var citations []Citation
	for _, site := range e.callSites {
		if !include(site.Name) {
			continue
		}
		citations = append(citations, Citation{
			Symbol: site.Name, URL: fmt.Sprintf("%s#L%d", page, site.Line), Evidence: "external_call_name_only",
		})
		if len(citations) == maxCallsToInspect {
			break
		}
	}
	return citations
}

// A wrapper may score highly on its public name even when a helper owns
// the detail in the query. Follow one conservative, same-file Go call. No
// disk-backed resolver is used for a path supplied by a public repository.
func (p ProjectScan) helperLead(entry *reuseEntry, calls []parser.CallSite, symbols []*parser.Symbol, query reuseQuery) *Citation {
	s := entry.sym
	if s.Language != "go" || len(calls) == 0 {
		return nil
	}
	receiver := receiverVariable(s)
	var best *parser.Symbol
	score := 0
	seen := make(map[string]bool)
	addStems(seen, s.Body)
	for _, site := range calls {
		next := sameFileCallee(site, s, receiver, symbols)
		if next == nil {
			continue
		}
		words := make(map[string]bool)
		addStems(words, next.Body)
		hits := 0
		for _, term := range query.terms {
			if !seen[term.stem] && words[term.stem] {
				hits++
			}
		}
		switch {
		case hits > score:
			best, score = next, hits
		case hits == score:
			best = nil
		}
	}
	if best == nil {
		return nil
	}
	c := p.cite(entry.rel, best, best.StartLine, best.EndLine)
	c.Evidence = "same_file_callee_by_name"
	return &c
}

func sameFileCallee(site parser.CallSite, caller *parser.Symbol, receiver string, symbols []*parser.Symbol) *parser.Symbol {
	var match *parser.Symbol
	for _, s := range symbols {
		if !callable(s) || s.Name != site.Name {
			continue
		}
		if match != nil || s == caller {
			return nil
		}
		match = s
	}
	if match == nil {
		return nil
	}
	if site.Receiver == "" && match.Receiver == "" {
		return match
	}
	if receiver != "" && site.Receiver == receiver && caller.Receiver == match.Receiver {
		return match
	}
	return nil
}

func receiverVariable(s *parser.Symbol) string {
	if s.Receiver == "" {
		return ""
	}
	fn := goSignature(s)
	if fn == nil || fn.Recv == nil || len(fn.Recv.List) != 1 || len(fn.Recv.List[0].Names) != 1 {
		return ""
	}
	return fn.Recv.List[0].Names[0].Name
}

func goSignature(s *parser.Symbol) *ast.FuncDecl {
	f, err := goparser.ParseFile(token.NewFileSet(), "", "package p\n"+s.Signature, goparser.SkipObjectResolution)
	if err != nil || len(f.Decls) != 1 {
		return nil
	}
	fn, _ := f.Decls[0].(*ast.FuncDecl)
	return fn
}

// Go uses call syntax for conversions. Accept a direct parameter or result
// type as evidence only with the same qualifier. A parameter name alone can
// identify a callable value. Filter before deduplication by short name.
func signatureConversion(s *parser.Symbol, site parser.CallSite) bool {
	if s.Language != "go" || !strings.Contains(s.Signature, site.Name) ||
		(site.Receiver != "" && !strings.Contains(s.Signature, site.Receiver)) {
		return false
	}
	fn := goSignature(s)
	if fn == nil {
		return false
	}
	// A value in the function scope can shadow the type or its package.
	identifier := site.Receiver
	if identifier == "" {
		identifier = site.Name
	}
	matched := false
	for _, fields := range []*ast.FieldList{fn.Recv, fn.Type.Params, fn.Type.Results} {
		if fields == nil {
			continue
		}
		for _, field := range fields.List {
			if fieldNamesValue(field, identifier) {
				return false
			}
			matched = matched || sameGoType(field.Type, site)
		}
	}
	return matched
}

func fieldNamesValue(field *ast.Field, name string) bool {
	for _, id := range field.Names {
		if id.Name == name {
			return true
		}
	}
	return false
}

func sameGoType(expr ast.Expr, site parser.CallSite) bool {
	switch t := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return site.Receiver == "" && t.Name == site.Name
	case *ast.SelectorExpr:
		pkg, ok := t.X.(*ast.Ident)
		return ok && pkg.Name == site.Receiver && t.Sel.Name == site.Name
	}
	return false
}
