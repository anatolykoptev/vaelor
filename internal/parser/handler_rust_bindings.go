package parser

import sitter "github.com/smacker/go-tree-sitter"

// rustBindingIndex caches local Rust bindings in one parsed file. Function
// paths and local variables use the same bare-identifier syntax in call
// arguments, so a local `callback` value must not resolve to a same-named fn.
type rustBindingIndex struct {
	cache map[uintptr]map[string]bool
}

func newRustBindingIndex() *rustBindingIndex {
	return &rustBindingIndex{cache: make(map[uintptr]map[string]bool)}
}

func (idx *rustBindingIndex) locallyBound(node *sitter.Node, src []byte) bool {
	name := node.Content(src)
	for scope := node.Parent(); scope != nil; scope = scope.Parent() {
		if !isRustScopeNode(scope) {
			continue
		}
		if idx.scopeNames(scope, src)[name] {
			return true
		}
	}
	return false
}

func isRustScopeNode(node *sitter.Node) bool {
	switch node.Type() {
	case "block", "function_item", "closure_expression", "for_expression", "if_expression", "while_expression", "match_arm":
		return true
	}
	return false
}

func (idx *rustBindingIndex) scopeNames(scope *sitter.Node, src []byte) map[string]bool {
	key := scope.ID()
	if names, ok := idx.cache[key]; ok {
		return names
	}
	names := make(map[string]bool)
	switch scope.Type() {
	case "function_item":
		if params := scope.ChildByFieldName("parameters"); params != nil {
			collectRustParameterBindings(params, src, names)
		}
	case "closure_expression":
		if params := scope.ChildByFieldName("parameters"); params != nil {
			collectRustPatternIdentifiers(params, src, names)
		}
	case "for_expression", "match_arm":
		if pattern := scope.ChildByFieldName("pattern"); pattern != nil {
			collectRustPatternIdentifiers(pattern, src, names)
		}
	case "if_expression", "while_expression":
		if condition := scope.ChildByFieldName("condition"); condition != nil && condition.Type() == "let_condition" {
			collectRustPatternIdentifiers(condition.ChildByFieldName("pattern"), src, names)
		}
	}
	collectRustBlockBindings(scope, src, names)
	idx.cache[key] = names
	return names
}

func collectRustParameterBindings(params *sitter.Node, src []byte, bound map[string]bool) {
	for i := 0; i < int(params.NamedChildCount()); i++ {
		param := params.NamedChild(i)
		if param.Type() != "parameter" {
			continue
		}
		collectRustPatternIdentifiers(param.ChildByFieldName("pattern"), src, bound)
	}
}

// collectRustBlockBindings collects let bindings owned directly by one scope.
// Nested blocks, functions and closures are separate scopes.
func collectRustBlockBindings(scope *sitter.Node, src []byte, bound map[string]bool) {
	walkBindingScope(scope, func(node *sitter.Node) bool {
		if !sameBindingScopeNode(node, scope) && isRustScopeNode(node) {
			return false
		}
		if node.Type() != "let_declaration" {
			return true
		}
		collectRustPatternIdentifiers(node.ChildByFieldName("pattern"), src, bound)
		return false
	})
}

func collectRustPatternIdentifiers(node *sitter.Node, src []byte, bound map[string]bool) {
	if node == nil {
		return
	}
	if node.Type() == nodeIdentifier || node.Type() == "shorthand_field_identifier" {
		bound[node.Content(src)] = true
		return
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		collectRustPatternIdentifiers(node.NamedChild(i), src, bound)
	}
}
