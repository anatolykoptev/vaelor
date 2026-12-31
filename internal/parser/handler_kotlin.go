//nolint:dupl // Language handlers are intentionally similar — each links a separate C grammar.
package parser

import (
	_ "embed"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/kotlin"
)

//go:embed queries/kotlin.scm
var kotlinQueryBytes []byte

//go:embed queries/kotlin_calls.scm
var kotlinCallsQueryBytes []byte

//go:embed queries/kotlin_rels.scm
var kotlinRelsQueryBytes []byte

// kotlinHandler implements LanguageHandler for Kotlin source files.
type kotlinHandler struct {
	parserBase
}

// kotlinLang is the singleton Kotlin language handler, registered on package init.
var kotlinLang = &kotlinHandler{}

func init() {
	kotlinLang.parserBase = newParserBase("kotlin", func() Capabilities {
		lang := kotlin.GetLanguage()
		return Capabilities{
			SitterLanguage:     lang,
			TagsQuery:          mustCompileQuery(kotlinQueryBytes, lang, "kotlin.scm"),
			CallsQuery:         mustCompileQuery(kotlinCallsQueryBytes, lang, "kotlin_calls.scm"),
			RelationshipsQuery: mustCompileQuery(kotlinRelsQueryBytes, lang, "kotlin_rels.scm"),
			MapCapture:         kotlinLang.MapCapture,
		}
	})
	registerHandler(kotlinLang)
}

func (h *kotlinHandler) Extensions() []string { return []string{".kt", ".kts"} }

// MapCapture converts a tree-sitter capture to a Symbol for Kotlin.
func (h *kotlinHandler) MapCapture(captureName string, node *sitter.Node, source []byte) *Symbol {
	switch captureName {
	case captureClass:
		// The Kotlin grammar uses class_declaration for both class and interface
		// declarations (with an "interface" keyword child instead of "class").
		// Disambiguate at MapCapture time so the tags query needs no separate pattern.
		if kotlinIsInterface(node) {
			return h.symbolFromIdentifier(node, firstChildOfType(node, "type_identifier"), source, KindInterface)
		}
		return h.symbolFromIdentifier(node, firstChildOfType(node, "type_identifier"), source, KindClass)
	case captureFunction:
		return h.symbolFromIdentifier(node, firstChildOfType(node, "simple_identifier"), source, KindFunction)
	case captureMethod:
		return h.symbolFromIdentifier(node, firstChildOfType(node, "simple_identifier"), source, KindMethod)
	case captureVar:
		return h.mapVar(node, source)
	case captureType:
		return h.symbolFromIdentifier(node, firstChildOfType(node, "type_identifier"), source, KindType)
	}
	return nil
}

// kotlinIsInterface reports whether a class_declaration node was declared with
// the "interface" keyword. The Kotlin grammar represents both class and interface
// declarations as class_declaration; the distinguishing child is an unnamed token
// of type "interface" vs "class".
func kotlinIsInterface(node *sitter.Node) bool {
	count := int(node.ChildCount())
	for i := range count {
		child := node.Child(i)
		if child != nil && child.Type() == "interface" {
			return true
		}
	}
	return false
}

func (h *kotlinHandler) mapVar(node *sitter.Node, source []byte) *Symbol {
	// property_declaration: (variable_declaration (simple_identifier) ...) — drill one level.
	varDecl := firstChildOfType(node, "variable_declaration")
	if varDecl == nil {
		return nil
	}
	nameNode := firstChildOfType(varDecl, "simple_identifier")
	return h.symbolFromIdentifier(node, nameNode, source, KindVar)
}
