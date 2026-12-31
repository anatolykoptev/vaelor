//nolint:dupl // Language handlers are intentionally similar — each links a separate C grammar.
package parser

import (
	_ "embed"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/swift"
)

//go:embed queries/swift.scm
var swiftQueryBytes []byte

//go:embed queries/swift_calls.scm
var swiftCallsQueryBytes []byte

//go:embed queries/swift_rels.scm
var swiftRelsQueryBytes []byte

// swiftHandler implements LanguageHandler for Swift source files.
type swiftHandler struct {
	parserBase
}

// swiftLang is the singleton Swift language handler, registered on package init.
var swiftLang = &swiftHandler{}

func init() {
	swiftLang.parserBase = newParserBase("swift", func() Capabilities {
		lang := swift.GetLanguage()
		return Capabilities{
			SitterLanguage:     lang,
			TagsQuery:          mustCompileQuery(swiftQueryBytes, lang, "swift.scm"),
			CallsQuery:         mustCompileQuery(swiftCallsQueryBytes, lang, "swift_calls.scm"),
			RelationshipsQuery: mustCompileQuery(swiftRelsQueryBytes, lang, "swift_rels.scm"),
			MapCapture:         swiftLang.MapCapture,
		}
	})
	registerHandler(swiftLang)
}

func (h *swiftHandler) Extensions() []string { return []string{".swift"} }

// MapCapture converts a tree-sitter capture to a Symbol for Swift.
func (h *swiftHandler) MapCapture(captureName string, node *sitter.Node, source []byte) *Symbol {
	switch captureName {
	case captureClass:
		// The Swift grammar uses class_declaration for class, struct, enum, actor,
		// and extension declarations. Disambiguate at MapCapture time.
		// protocol_declaration is a separate node and maps to KindInterface.
		if swiftIsExtension(node) {
			// Extensions don't create a new type — skip the container itself.
			// Methods inside the extension body are captured via captureMethod.
			return nil
		}
		return h.symbolFromIdentifier(node, firstChildOfType(node, "type_identifier"), source, KindClass)
	case captureInterface:
		return h.symbolFromIdentifier(node, firstChildOfType(node, "type_identifier"), source, KindInterface)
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

// swiftIsExtension reports whether a class_declaration node uses the "extension"
// keyword. In the Swift grammar, class, struct, enum, actor, and extension all
// parse as class_declaration; the distinguishing first keyword child differs.
// This mirrors kotlinIsInterface from handler_kotlin.go.
func swiftIsExtension(node *sitter.Node) bool {
	count := int(node.ChildCount())
	for i := range count {
		child := node.Child(i)
		if child != nil && child.Type() == "extension" {
			return true
		}
	}
	return false
}

func (h *swiftHandler) mapVar(node *sitter.Node, source []byte) *Symbol {
	// property_declaration: (pattern (simple_identifier) ...) — drill via pattern child.
	patternNode := firstChildOfType(node, "pattern")
	if patternNode == nil {
		return nil
	}
	nameNode := firstChildOfType(patternNode, "simple_identifier")
	return h.symbolFromIdentifier(node, nameNode, source, KindVar)
}
