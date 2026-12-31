package parser

import (
	_ "embed"
	"strings"
	"unicode"
	"unicode/utf8"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/python"
)

//go:embed queries/python.scm
var pythonQueryBytes []byte

//go:embed queries/python_calls.scm
var pythonCallsQueryBytes []byte

//go:embed queries/python_rels.scm
var pythonRelsQueryBytes []byte

// pythonHandler implements LanguageHandler for Python source files.
type pythonHandler struct {
	parserBase
}

// pyLang is the singleton Python language handler, registered on package init.
var pyLang = &pythonHandler{}

func init() {
	pyLang.parserBase = newParserBase("python", func() Capabilities {
		lang := python.GetLanguage()
		return Capabilities{
			SitterLanguage:     lang,
			TagsQuery:          mustCompileQuery(pythonQueryBytes, lang, "python.scm"),
			CallsQuery:         mustCompileQuery(pythonCallsQueryBytes, lang, "python_calls.scm"),
			RelationshipsQuery: mustCompileQuery(pythonRelsQueryBytes, lang, "python_rels.scm"),
			MapCapture:         pyLang.MapCapture,
		}
	})
	registerHandler(pyLang)
}

func (h *pythonHandler) Extensions() []string { return []string{".py"} }

// MapCapture converts a tree-sitter capture to a Symbol for Python.
func (h *pythonHandler) MapCapture(captureName string, node *sitter.Node, source []byte) *Symbol {
	var sym *Symbol
	switch captureName {
	case captureFunction:
		sym = h.mapFunction(node, source)
	case captureClass:
		sym = h.mapClass(node, source)
	case captureMethod:
		sym = h.mapMethod(node, source)
	case captureVar:
		return h.mapVariable(node, source)
	}
	if sym != nil {
		sym.DocComment = pythonDocSummary(node, source)
	}
	return sym
}

const pythonExpression = "expression_statement"

// Only a string literal as the first statement can document a definition.
// Keep the summary line. Examples and doctests often contain unrelated code.
func pythonDocSummary(node *sitter.Node, source []byte) string {
	body := node.ChildByFieldName("body")
	if body == nil {
		return ""
	}
	stmt := body.NamedChild(0)
	for stmt != nil && isCommentNode(stmt) {
		stmt = stmt.NextNamedSibling()
	}
	if stmt == nil || stmt.Type() != pythonExpression || stmt.NamedChildCount() != 1 {
		return ""
	}
	literal := stmt.NamedChild(0)
	if literal.Type() != "string" || literal.HasError() || literal.NamedChildCount() < 2 {
		return ""
	}
	open := literal.NamedChild(0)
	closeQuote := literal.NamedChild(int(literal.NamedChildCount()) - 1)
	if open.Type() != "string_start" || closeQuote.Type() != "string_end" || strings.ContainsAny(open.Content(source), "bBfFtT") {
		return ""
	}
	text := strings.TrimSpace(string(source[open.EndByte():closeQuote.StartByte()]))
	summary, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(summary)
}

func (h *pythonHandler) mapFunction(node *sitter.Node, source []byte) *Symbol {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(source)
	return &Symbol{
		Name:       name,
		Kind:       KindFunction,
		Language:   "python",
		StartLine:  node.StartPoint().Row + 1,
		EndLine:    node.EndPoint().Row + 1,
		Signature:  extractSignature(node, source),
		IsPublic:   isPythonPublic(name),
		Attributes: extractPythonDecorators(node, source),
	}
}

func (h *pythonHandler) mapClass(node *sitter.Node, source []byte) *Symbol {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(source)
	return &Symbol{
		Name:       name,
		Kind:       KindClass,
		Language:   "python",
		StartLine:  node.StartPoint().Row + 1,
		EndLine:    node.EndPoint().Row + 1,
		Signature:  extractSignature(node, source),
		IsPublic:   isPythonPublic(name),
		Attributes: extractPythonDecorators(node, source),
	}
}

func (h *pythonHandler) mapMethod(node *sitter.Node, source []byte) *Symbol {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(source)
	return &Symbol{
		Name:       name,
		Kind:       KindMethod,
		Language:   "python",
		StartLine:  node.StartPoint().Row + 1,
		EndLine:    node.EndPoint().Row + 1,
		Signature:  extractSignature(node, source),
		Receiver:   enclosingPythonClass(node, source),
		IsPublic:   isPythonPublic(name),
		Attributes: extractPythonDecorators(node, source),
	}
}

func (h *pythonHandler) mapVariable(node *sitter.Node, source []byte) *Symbol {
	// node is the assignment; left child is the identifier captured as symbol.name.
	nameNode := node.ChildByFieldName("left")
	if nameNode == nil {
		return nil
	}
	name := nameNode.Content(source)
	kind := KindVar
	if isAllCaps(name) {
		kind = KindConst
	}
	return &Symbol{
		Name:      name,
		Kind:      kind,
		Language:  "python",
		StartLine: node.StartPoint().Row + 1,
		EndLine:   node.EndPoint().Row + 1,
		Signature: extractSignature(node, source),
		IsPublic:  isPythonPublic(name),
	}
}

// enclosingPythonClass returns the name of the class whose body directly holds
// the method node (through an optional decorated_definition), or "" when the
// node is not a direct class member. Recording it as Symbol.Receiver is what
// lets a qualified "Class.method" query match a Python method, the way
// "Type.Method" matches a Go one.
func enclosingPythonClass(node *sitter.Node, source []byte) string {
	parent := node.Parent()
	if parent != nil && parent.Type() == "decorated_definition" {
		parent = parent.Parent()
	}
	if parent == nil || parent.Type() != "block" {
		return ""
	}
	class := parent.Parent()
	if class == nil || class.Type() != "class_definition" {
		return ""
	}
	nameNode := class.ChildByFieldName("name")
	if nameNode == nil {
		return ""
	}
	return nameNode.Content(source)
}

// extractPythonDecorators extracts decorator names from a decorated_definition parent node.
func extractPythonDecorators(node *sitter.Node, source []byte) []string {
	parent := node.Parent()
	if parent == nil || parent.Type() != "decorated_definition" {
		return nil
	}
	var attrs []string
	count := int(parent.ChildCount())
	for i := range count {
		child := parent.Child(i)
		if child != nil && child.Type() == "decorator" {
			text := strings.TrimSpace(child.Content(source))
			attrs = append(attrs, text)
		}
	}
	return attrs
}

// isPythonPublic returns true if a Python name is public by convention.
// Names starting with underscore are private; all others are public.
func isPythonPublic(name string) bool {
	if name == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(name)
	return r != '_' || unicode.IsUpper(r)
}

// isAllCaps returns true if name consists entirely of uppercase letters and underscores.
func isAllCaps(name string) bool {
	if name == "" {
		return false
	}
	hasLetter := false
	for _, r := range name {
		if unicode.IsUpper(r) {
			hasLetter = true
		} else if r != '_' && !unicode.IsDigit(r) {
			return false
		}
	}
	return hasLetter
}

// pythonModuleAliases handles module-scope "import pkg.mod as m" and
// "from pkg import mod as m". Local imports have a narrower scope.
func pythonModuleAliases(root *sitter.Node, source []byte) map[string]string {
	var aliases map[string]string
	for i := 0; i < int(root.NamedChildCount()); i++ {
		stmt := root.NamedChild(i)
		if stmt.Type() != "import_statement" && stmt.Type() != "import_from_statement" {
			continue
		}
		for j := 0; j < int(stmt.NamedChildCount()); j++ {
			child := stmt.NamedChild(j)
			if child.Type() != "aliased_import" {
				continue
			}
			name, alias := child.ChildByFieldName("name"), child.ChildByFieldName("alias")
			if name == nil || alias == nil {
				continue
			}
			if aliases == nil {
				aliases = make(map[string]string)
			}
			path := name.Content(source)
			aliases[alias.Content(source)] = path[strings.LastIndexByte(path, '.')+1:]
		}
	}
	return aliases
}

// pythonReceiverModule only infers a local variable from an immediately
// preceding literal assignment in the same block. Crossing intervening
// statements would require tracking reassignments and control flow.
func pythonReceiverModule(method *sitter.Node, src []byte, aliases map[string]string) string {
	attr := method.Parent()
	if attr == nil {
		return ""
	}
	obj := attr.ChildByFieldName("object")
	if obj == nil {
		return ""
	}
	if obj.Type() != nodeIdentifier {
		return pythonLiteralModule(obj)
	}
	name := obj.Content(src)
	if value := previousPythonValue(attr.Parent(), name, src); value != nil {
		return pythonLiteralModule(value)
	}
	return aliases[name]
}

func pythonLiteralModule(value *sitter.Node) string {
	switch value.Type() {
	case "list", "dictionary", "set", "tuple", "string":
		return "builtins"
	}
	return ""
}

func previousPythonValue(call *sitter.Node, name string, src []byte) *sitter.Node {
	if call == nil || call.Type() != "call" {
		return nil
	}
	stmt := call.Parent()
	if stmt == nil || stmt.Type() != pythonExpression {
		return nil
	}
	prev := stmt.PrevNamedSibling()
	if prev == nil || prev.Type() != pythonExpression {
		return nil
	}
	assign := prev.NamedChild(0)
	if assign == nil || assign.Type() != "assignment" {
		return nil
	}
	if left := assign.ChildByFieldName("left"); left == nil || left.Content(src) != name {
		return nil
	}
	return assign.ChildByFieldName("right")
}
