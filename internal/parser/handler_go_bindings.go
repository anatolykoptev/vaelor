package parser

import sitter "github.com/smacker/go-tree-sitter"

// goBindingIndex caches block-local Go bindings in one parsed file. Go's
// package-level functions share a namespace with block-local variables, so a
// local `worker := 1` must not make a later value-position `worker` resolve to
// the package function of that name.
type goBindingIndex struct {
	cache map[uintptr]map[string]bool
}

func newGoBindingIndex() *goBindingIndex {
	return &goBindingIndex{cache: make(map[uintptr]map[string]bool)}
}

func (idx *goBindingIndex) locallyBound(node *sitter.Node, src []byte) bool {
	name := node.Content(src)
	for scope := node.Parent(); scope != nil; scope = scope.Parent() {
		if !isGoScopeNode(scope) {
			continue
		}
		if idx.scopeNames(scope, src)[name] {
			return true
		}
	}
	return false
}

func isGoScopeNode(node *sitter.Node) bool {
	switch node.Type() {
	case "block", "for_statement", "if_statement", "switch_statement", "type_switch_statement", "select_statement",
		"function_declaration", "method_declaration", "func_literal":
		return true
	}
	return false
}

func isGoFunctionNode(node *sitter.Node) bool {
	switch node.Type() {
	case "function_declaration", "method_declaration", "func_literal":
		return true
	}
	return false
}

func (idx *goBindingIndex) scopeNames(scope *sitter.Node, src []byte) map[string]bool {
	key := scope.ID()
	if names, ok := idx.cache[key]; ok {
		return names
	}
	names := make(map[string]bool)
	if isGoFunctionNode(scope) {
		if params := scope.ChildByFieldName("parameters"); params != nil {
			collectGoParameterBindings(params, src, names)
		}
		if result := scope.ChildByFieldName("result"); result != nil {
			collectGoParameterBindings(result, src, names)
		}
		if receiver := scope.ChildByFieldName("receiver"); receiver != nil {
			collectGoParameterBindings(receiver, src, names)
		}
	} else {
		if scope.Type() == "type_switch_statement" {
			if alias := scope.ChildByFieldName("alias"); alias != nil {
				collectGoPlainIdentifiers(alias, src, names)
			}
		}
		collectGoBlockBindings(scope, src, names)
	}
	idx.cache[key] = names
	return names
}

func collectGoParameterBindings(params *sitter.Node, src []byte, bound map[string]bool) {
	for i := 0; i < int(params.NamedChildCount()); i++ {
		decl := params.NamedChild(i)
		if decl.Type() != "parameter_declaration" {
			continue
		}
		collectGoFieldIdentifiers(decl, "name", src, bound)
	}
}

// collectGoBlockBindings collects declarations owned directly by one block or
// statement scope. Nested blocks and nested functions are separate scopes.
func collectGoBlockBindings(scope *sitter.Node, src []byte, bound map[string]bool) {
	walkBindingScope(scope, func(node *sitter.Node) bool {
		if !sameBindingScopeNode(node, scope) && isGoScopeNode(node) {
			return false
		}
		switch node.Type() {
		case "short_var_declaration":
			if left := node.ChildByFieldName("left"); left != nil {
				collectGoPlainIdentifiers(left, src, bound)
			}
			return false
		case "var_declaration":
			for i := 0; i < int(node.NamedChildCount()); i++ {
				spec := node.NamedChild(i)
				if spec.Type() == "var_spec" {
					collectGoFieldIdentifiers(spec, "name", src, bound)
				}
			}
			return false
		case "range_clause":
			if left := node.ChildByFieldName("left"); left != nil {
				collectGoPlainIdentifiers(left, src, bound)
			}
			return false
		case "receive_statement":
			if left := node.ChildByFieldName("left"); left != nil {
				collectGoPlainIdentifiers(left, src, bound)
			}
			return false
		}
		return true
	})
}

func collectGoFieldIdentifiers(node *sitter.Node, field string, src []byte, bound map[string]bool) {
	for i := 0; i < int(node.ChildCount()); i++ {
		child := node.Child(i)
		if node.FieldNameForChild(i) == field && child.Type() == nodeIdentifier {
			bound[child.Content(src)] = true
		}
	}
}

func collectGoPlainIdentifiers(node *sitter.Node, src []byte, bound map[string]bool) {
	if node.Type() == nodeIdentifier {
		bound[node.Content(src)] = true
		return
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		collectGoPlainIdentifiers(node.NamedChild(i), src, bound)
	}
}
