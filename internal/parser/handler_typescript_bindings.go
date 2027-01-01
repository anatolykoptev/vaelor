package parser

import (
	"cmp"
	"slices"
	"sort"
	"strings"
	"sync"

	sitter "github.com/smacker/go-tree-sitter"
)

// tsBindingIndex holds the non-function local bindings of TypeScript and
// JavaScript scopes in one parsed file. It exists for reference-position
// captures: without it a local value such as a destructured `size` or an Error
// object named `error` can be mistaken for a same-named function elsewhere in
// the repository.
type tsBindingIndex struct {
	lang *sitter.Language
	root *sitter.Node
	// spans maps a name to the byte ranges of the outermost scopes binding it,
	// in source order and disjoint. It is built on the first lookup.
	spans map[string][]byteSpan
}

type byteSpan struct{ start, end uint32 }

func newTSBindingIndex(lang *sitter.Language, root *sitter.Node) *tsBindingIndex {
	return &tsBindingIndex{lang: lang, root: root}
}

// locallyBound reports whether node names a non-function local binding visible
// from its position. Function declarations and variables initialized directly
// to function/arrow expressions are not marked: those bindings are the function
// references this analysis is meant to keep.
func (idx *tsBindingIndex) locallyBound(node *sitter.Node, src []byte) bool {
	if idx.spans == nil {
		idx.build(src)
	}
	spans := idx.spans[node.Content(src)]
	start := node.StartByte()
	i := sort.Search(len(spans), func(i int) bool { return spans[i].start > start })
	return i > 0 && node.EndByte() <= spans[i-1].end
}

type tsBindingScope struct {
	node     *sitter.Node
	kind     string
	span     byteSpan
	function bool
	names    map[string]bool
}

// build visits only the scope and declaration nodes, found by a query so the
// rest of the tree is never walked from Go.
func (idx *tsBindingIndex) build(src []byte) {
	idx.spans = make(map[string][]byteSpan)
	query := tsBindingQuery(idx.lang)
	if query == nil {
		return
	}
	cursor := sitter.NewQueryCursor()
	defer cursor.Close()
	cursor.Exec(query, idx.root)
	var nodes []*sitter.Node
	for {
		match, ok := cursor.NextMatch()
		if !ok {
			break
		}
		for _, capture := range match.Captures {
			nodes = append(nodes, capture.Node)
		}
	}
	// Pre-order: an outer node sorts before the nodes it contains.
	slices.SortStableFunc(nodes, func(a, b *sitter.Node) int {
		if c := cmp.Compare(a.StartByte(), b.StartByte()); c != 0 {
			return c
		}
		return cmp.Compare(b.EndByte(), a.EndByte())
	})

	var scopes, open []*tsBindingScope
	for _, node := range nodes {
		start, end := node.StartByte(), node.EndByte()
		for len(open) > 0 && open[len(open)-1].span.end <= start {
			open = open[:len(open)-1]
		}
		switch kind := node.Type(); kind {
		case "lexical_declaration":
			if len(open) > 0 && !open[len(open)-1].function {
				collectTSDeclarationBindings(node, src, open[len(open)-1].names)
			}
		case "variable_declaration":
			if owner := tsVarOwner(open); owner != nil {
				collectTSDeclarationBindings(node, src, owner.names)
			}
		default:
			scope := &tsBindingScope{node: node, kind: kind, span: byteSpan{start, end},
				function: isTSFunctionScope(node), names: make(map[string]bool)}
			collectTSScopeHeaderBindings(scope, src)
			scopes, open = append(scopes, scope), append(open, scope)
		}
	}
	for _, scope := range scopes {
		for name := range scope.names {
			// A span starting inside the previous one is nested in it.
			if prev := idx.spans[name]; len(prev) == 0 || scope.span.start >= prev[len(prev)-1].end {
				idx.spans[name] = append(prev, scope.span)
			}
		}
	}
}

// tsVarOwner returns the scope a var declaration binds in: the program when it
// sits directly in it, otherwise the nearest enclosing function.
func tsVarOwner(open []*tsBindingScope) *tsBindingScope {
	if len(open) > 0 && open[len(open)-1].kind == "program" {
		return open[len(open)-1]
	}
	for i := len(open) - 1; i >= 0; i-- {
		if open[i].function {
			return open[i]
		}
	}
	return nil
}

// collectTSScopeHeaderBindings adds the names a scope binds outside its
// declarations: parameters, a catch parameter and a for-in/of variable.
func collectTSScopeHeaderBindings(scope *tsBindingScope, src []byte) {
	var fields []string
	switch {
	case scope.function:
		fields = []string{"parameters", "parameter"}
	case scope.kind == "catch_clause":
		fields = []string{"parameter"}
	case scope.kind == "for_in_statement":
		fields = []string{"left"}
	}
	for _, field := range fields {
		collectTSPatternBindings(scope.node.ChildByFieldName(field), src, scope.names)
	}
}

var tsBindingQueries sync.Map // *sitter.Language -> *sitter.Query

// tsBindingQuery matches every scope and declaration node the grammar has; the
// TypeScript, TSX and Flow grammars do not all define the same node types.
func tsBindingQuery(lang *sitter.Language) *sitter.Query {
	if q, ok := tsBindingQueries.Load(lang); ok {
		return q.(*sitter.Query)
	}
	// Naming a node type the grammar lacks fails the whole query, and compiling
	// one is expensive, so ask the grammar for its types first.
	defined := make(map[string]bool)
	for i := range lang.SymbolCount() {
		if symbol := sitter.Symbol(i); lang.SymbolType(symbol) == sitter.SymbolTypeRegular {
			defined[lang.SymbolName(symbol)] = true
		}
	}
	var pattern strings.Builder
	for _, kind := range []string{
		"program", "statement_block", "for_statement", "for_in_statement", "catch_clause",
		"function_declaration", "function_expression", "arrow_function", "method_definition",
		"generator_function_declaration", "generator_function",
		"lexical_declaration", "variable_declaration",
	} {
		if defined[kind] {
			pattern.WriteString("(" + kind + ") @n\n")
		}
	}
	query, err := sitter.NewQuery([]byte(pattern.String()), lang)
	if err != nil {
		return nil
	}
	actual, _ := tsBindingQueries.LoadOrStore(lang, query)
	return actual.(*sitter.Query)
}

func isTSFunctionScope(node *sitter.Node) bool {
	switch node.Type() {
	case "function_declaration", "function_expression", "arrow_function", "method_definition",
		"generator_function_declaration", "generator_function":
		return true
	}
	return false
}

func collectTSDeclarationBindings(decl *sitter.Node, src []byte, bound map[string]bool) {
	for i := 0; i < int(decl.NamedChildCount()); i++ {
		declarator := decl.NamedChild(i)
		if declarator.Type() != "variable_declarator" {
			continue
		}
		name := declarator.ChildByFieldName("name")
		value := declarator.ChildByFieldName("value")
		if name != nil && name.Type() == nodeIdentifier && isTSFunctionValue(value) {
			continue
		}
		collectTSPatternBindings(name, src, bound)
	}
}

func isTSFunctionValue(node *sitter.Node) bool {
	if node == nil {
		return false
	}
	switch node.Type() {
	case "arrow_function", "function_expression", "function":
		return true
	}
	return false
}

func collectTSPatternBindings(node *sitter.Node, src []byte, bound map[string]bool) {
	if node == nil {
		return
	}
	switch node.Type() {
	case nodeIdentifier:
		bound[node.Content(src)] = true
		return
	case "shorthand_property_identifier_pattern":
		bound[node.Content(src)] = true
		return
	case "required_parameter", "optional_parameter":
		collectTSPatternBindings(node.ChildByFieldName("pattern"), src, bound)
		return
	case "assignment_pattern", "object_assignment_pattern":
		collectTSPatternBindings(node.ChildByFieldName("left"), src, bound)
		return
	case "pair_pattern":
		collectTSPatternBindings(node.ChildByFieldName("value"), src, bound)
		return
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		collectTSPatternBindings(node.NamedChild(i), src, bound)
	}
}

func sameBindingScopeNode(a, b *sitter.Node) bool {
	return a.Type() == b.Type() && a.StartByte() == b.StartByte() && a.EndByte() == b.EndByte()
}

// walkBindingScope performs one pre-order walk. visit returns whether the walk may
// descend into the current node.
func walkBindingScope(root *sitter.Node, visit func(*sitter.Node) bool) {
	cursor := sitter.NewTreeCursor(root)
	defer cursor.Close()

	depth := 0
	for {
		node := cursor.CurrentNode()
		descend := visit(node)
		if descend && cursor.GoToFirstChild() {
			depth++
			continue
		}
		for {
			if depth > 0 && cursor.GoToNextSibling() {
				break
			}
			if depth == 0 {
				return
			}
			cursor.GoToParent()
			depth--
			if cursor.GoToNextSibling() {
				break
			}
		}
	}
}
