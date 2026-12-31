package parser

import (
	"context"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
)

// serdeCallbackKeys are the Serde attribute keys whose string value is a path
// to a function. `with` is absent: it names a module.
var serdeCallbackKeys = map[string]bool{
	"default":             true,
	"skip_serializing_if": true,
	"serialize_with":      true,
	"deserialize_with":    true,
	"getter":              true,
}

// RustSerdeCallbacks returns the function paths named by Serde attributes on a
// Rust type and its fields or variants, e.g. "fallback" or "Self::fallback".
// It parses the symbol's own Attributes and Body, so field attributes are only
// seen when the file was parsed with ParseOpts.IncludeBody.
func RustSerdeCallbacks(sym *Symbol) []string {
	if sym.Language != rustLang.Language() || (sym.Kind != KindStruct && sym.Kind != KindType) {
		return nil
	}
	text := strings.Join(sym.Attributes, "\n") + "\n" + sym.Body
	if !strings.Contains(text, "serde") {
		return nil
	}
	source := []byte(text)
	root, closeTree, err := parseTree(context.Background(), rustLang.Capabilities().SitterLanguage, source, nil)
	if err != nil {
		return nil
	}
	defer closeTree()
	return collectSerdeCallbacks(root, source)
}

// collectSerdeCallbacks finds every serde(...) argument list below node,
// including one nested in cfg_attr(...). Comments and strings have no
// token_tree nodes, so attribute-like text inside them never matches.
func collectSerdeCallbacks(node *sitter.Node, source []byte) []string {
	var paths []string
	prev := ""
	for i := range int(node.ChildCount()) {
		child := node.Child(i)
		if child.Type() == "token_tree" && prev == "serde" {
			paths = append(paths, serdeCallbackPaths(child, source)...)
		} else {
			paths = append(paths, collectSerdeCallbacks(child, source)...)
		}
		prev = child.Content(source)
	}
	return paths
}

// serdeCallbackPaths reads the `key = "path"` pairs of one serde(...) list.
func serdeCallbackPaths(args *sitter.Node, source []byte) []string {
	var paths []string
	key := ""
	for i := range int(args.ChildCount()) {
		child := args.Child(i)
		if isCommentNode(child) {
			continue
		}
		switch child.Type() {
		case "=":
		case "string_literal", "raw_string_literal":
			if serdeCallbackKeys[key] {
				paths = append(paths, rustStringContent(child, source))
			}
		default:
			key = child.Content(source)
		}
	}
	return paths
}

// rustStringContent returns the text between a string literal's delimiters.
func rustStringContent(literal *sitter.Node, source []byte) string {
	for i := range int(literal.ChildCount()) {
		if child := literal.Child(i); child.Type() == "string_content" {
			return child.Content(source)
		}
	}
	return ""
}

// hasVisibilityModifier checks if a Rust node has a `pub` visibility modifier.
func hasVisibilityModifier(node *sitter.Node) bool {
	count := int(node.ChildCount())
	for i := range count {
		child := node.Child(i)
		if child != nil && child.Type() == "visibility_modifier" {
			return true
		}
	}
	return false
}

// extractRustAttributes collects #[...] attribute items preceding a node.
func extractRustAttributes(node *sitter.Node, source []byte) []string {
	parent := node.Parent()
	if parent == nil {
		return nil
	}
	idx := nodeIndex(node, parent)
	var attrs []string
	for i := idx - 1; i >= 0; i-- {
		sib := parent.Child(i)
		if sib == nil {
			break
		}
		switch sib.Type() {
		case "attribute_item":
			attrs = append(attrs, sib.Content(source))
		case "line_comment", "block_comment":
			continue
		default:
			goto done
		}
	}
done:
	// Reverse to preserve source order.
	for i, j := 0, len(attrs)-1; i < j; i, j = i+1, j-1 {
		attrs[i], attrs[j] = attrs[j], attrs[i]
	}
	return attrs
}

// nodeIndex returns the index of node within parent's children.
func nodeIndex(node, parent *sitter.Node) int {
	count := int(parent.ChildCount())
	for i := range count {
		if parent.Child(i) == node {
			return i
		}
	}
	return -1
}

// IsRustTest requires an explicit test attribute. A cfg(test) helper can
// live in test-only code without being a runnable test.
func (s *Symbol) IsRustTest() bool {
	if s.Language != rustLang.Language() || s.Kind != KindFunction {
		return false
	}
	_, runnable := s.rustTestFlags()
	return runnable
}

// Match attribute paths, not arbitrary text in docs or cfg(not(test)).
// Only recognize a direct test predicate. Nested cfg conditions can also
// enable the declaration in a production build.
func (s *Symbol) rustTestFlags() (testOnly, runnable bool) {
	for _, attr := range s.Attributes {
		attr = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(attr, "#["), "]"))
		path, args, _ := strings.Cut(attr, "(")
		// A name-value attribute such as #[doc = "See foo::test()"]
		// can contain a path in its value. Test options follow the '('.
		if strings.Contains(path, "=") {
			continue
		}
		path = strings.TrimSpace(path)
		if path == "cfg" && strings.TrimSpace(strings.TrimSuffix(args, ")")) == testAttributeName {
			testOnly = true
		}
		if i := strings.LastIndex(path, "::"); i >= 0 {
			path = strings.TrimSpace(path[i+2:])
		}
		switch path {
		case testAttributeName, "rstest", "test_case", "wasm_bindgen_test":
			return true, true
		}
	}
	return testOnly, false
}

// RustImplType reduces a parser receiver ("Trait for Type<T>") to "Type".
func RustImplType(receiver string) string {
	if _, implType, ok := strings.Cut(receiver, " for "); ok {
		receiver = implType
	}
	name, _, _ := strings.Cut(receiver, "<")
	return name
}

// implReceiver extracts the receiver type from a method's parent impl_item.
// Returns "Type" for plain impl, "Trait for Type" for trait impl.
func implReceiver(methodNode *sitter.Node, source []byte) string {
	declList := methodNode.Parent()
	if declList == nil || declList.Type() != "declaration_list" {
		return ""
	}
	implNode := declList.Parent()
	if implNode == nil || implNode.Type() != "impl_item" {
		return ""
	}
	typeNode := implNode.ChildByFieldName("type")
	if typeNode == nil {
		return ""
	}
	typeName := typeNode.Content(source)
	traitNode := implNode.ChildByFieldName("trait")
	if traitNode != nil {
		return traitNode.Content(source) + " for " + typeName
	}
	return typeName
}
