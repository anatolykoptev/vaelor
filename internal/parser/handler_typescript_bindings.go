package parser

import (
	"sort"

	sitter "github.com/smacker/go-tree-sitter"
)

// tsBindingIndex holds the non-function local bindings of TypeScript and
// JavaScript scopes in one parsed file. It exists for reference-position
// captures: without it a local value such as a destructured `size` or an Error
// object named `error` can be mistaken for a same-named function elsewhere in
// the repository.
type tsBindingIndex struct {
	root *sitter.Node
	// spans maps a name to the byte ranges of the outermost scopes binding it,
	// in source order and disjoint. It is built on the first lookup: asking
	// each reference for its parents is quadratic on minified sources.
	spans map[string][]byteSpan
}

type byteSpan struct{ start, end uint32 }

func newTSBindingIndex(root *sitter.Node) *tsBindingIndex {
	return &tsBindingIndex{root: root}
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

func (idx *tsBindingIndex) build(src []byte) {
	idx.spans = make(map[string][]byteSpan)
	walkBindingScope(idx.root, func(scope *sitter.Node) bool {
		if !isTSScopeNode(scope) {
			return true
		}
		span := byteSpan{scope.StartByte(), scope.EndByte()}
		for name := range scopeNames(scope, src) {
			// Pre-order: a span starting inside the previous one is nested in it.
			if prev := idx.spans[name]; len(prev) == 0 || span.start >= prev[len(prev)-1].end {
				idx.spans[name] = append(prev, span)
			}
		}
		return true
	})
}

func isTSScopeNode(node *sitter.Node) bool {
	switch node.Type() {
	case "program", "statement_block", "for_statement", "for_in_statement", "catch_clause",
		"function_declaration", "function_expression", "arrow_function", "method_definition",
		"generator_function_declaration", "generator_function":
		return true
	}
	return false
}

func isTSFunctionScope(node *sitter.Node) bool {
	switch node.Type() {
	case "function_declaration", "function_expression", "arrow_function", "method_definition",
		"generator_function_declaration", "generator_function":
		return true
	}
	return false
}

func scopeNames(scope *sitter.Node, src []byte) map[string]bool {
	names := make(map[string]bool)
	if isTSFunctionScope(scope) {
		if params := scope.ChildByFieldName("parameters"); params != nil {
			collectTSPatternBindings(params, src, names)
		}
		if param := scope.ChildByFieldName("parameter"); param != nil {
			collectTSPatternBindings(param, src, names)
		}
		collectTSFunctionVarBindings(scope, src, names)
	} else {
		collectTSBlockBindings(scope, src, names)
		if scope.Type() == "catch_clause" {
			if param := scope.ChildByFieldName("parameter"); param != nil {
				collectTSPatternBindings(param, src, names)
			}
		}
		if scope.Type() == "for_in_statement" {
			if left := scope.ChildByFieldName("left"); left != nil {
				collectTSPatternBindings(left, src, names)
			}
		}
	}
	return names
}

// collectTSBlockBindings collects let/const bindings owned directly by one
// program, block, for or catch scope. Nested blocks and functions are separate
// scopes and are not descended into.
func collectTSBlockBindings(scope *sitter.Node, src []byte, bound map[string]bool) {
	walkBindingScope(scope, func(node *sitter.Node) bool {
		if !sameBindingScopeNode(node, scope) && isTSScopeNode(node) {
			return false
		}
		if node.Type() != "lexical_declaration" && !(scope.Type() == "program" && node.Type() == "variable_declaration") {
			return true
		}
		collectTSDeclarationBindings(node, src, bound)
		return false
	})
}

// collectTSFunctionVarBindings collects var bindings throughout a function
// scope. var is function-scoped even when declared inside a nested block;
// nested functions still own their vars.
func collectTSFunctionVarBindings(scope *sitter.Node, src []byte, bound map[string]bool) {
	walkBindingScope(scope, func(node *sitter.Node) bool {
		if !sameBindingScopeNode(node, scope) && isTSFunctionScope(node) {
			return false
		}
		if node.Type() != "variable_declaration" {
			return true
		}
		collectTSDeclarationBindings(node, src, bound)
		return false
	})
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
