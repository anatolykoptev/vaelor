package parser

import (
	_ "embed"
	"go/ast"
	goparser "go/parser"
	"go/token"
	"strings"
	"unicode"
	"unicode/utf8"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/golang"
)

const nodeTypeSourceFile = "source_file"

//go:embed queries/go.scm
var goQueryBytes []byte

//go:embed queries/go_calls.scm
var goCallsQueryBytes []byte

//go:embed queries/go_rels.scm
var goRelsQueryBytes []byte

// goHandler implements LanguageHandler for Go source files.
type goHandler struct {
	parserBase
}

// goLang is the singleton Go language handler, registered on package init.
var goLang = &goHandler{}

func init() {
	goLang.parserBase = newParserBase("go", func() Capabilities {
		lang := golang.GetLanguage()
		return Capabilities{
			SitterLanguage:     lang,
			TagsQuery:          mustCompileQuery(goQueryBytes, lang, "go.scm"),
			CallsQuery:         mustCompileQuery(goCallsQueryBytes, lang, "go_calls.scm"),
			RelationshipsQuery: mustCompileQuery(goRelsQueryBytes, lang, "go_rels.scm"),
			MapCapture:         goLang.MapCapture,
		}
	})
	registerHandler(goLang)
}

func (h *goHandler) Extensions() []string { return []string{".go"} }

// MapCapture converts a tree-sitter capture to a Symbol.
// Returns nil for captures that are not top-level declarations.
func (h *goHandler) MapCapture(captureName string, node *sitter.Node, source []byte) *Symbol {
	switch captureName {
	case captureFunction:
		return h.mapFunction(node, source)
	case captureMethod:
		return h.mapMethod(node, source)
	case captureType:
		return h.mapType(node, source)
	case captureConst:
		return h.mapConst(node, source)
	case captureVar:
		return h.mapVar(node, source)
	}
	return nil
}

func (h *goHandler) mapFunction(node *sitter.Node, source []byte) *Symbol {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	return &Symbol{
		Name:      nameNode.Content(source),
		Kind:      KindFunction,
		Language:  "go",
		StartLine: node.StartPoint().Row + 1,
		EndLine:   node.EndPoint().Row + 1,
		Signature: goCallableSignature(node, source),
	}
}

func (h *goHandler) mapMethod(node *sitter.Node, source []byte) *Symbol {
	nameNode := node.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	return &Symbol{
		Name:      nameNode.Content(source),
		Kind:      KindMethod,
		Language:  "go",
		Receiver:  goReceiverType(node, source),
		StartLine: node.StartPoint().Row + 1,
		EndLine:   node.EndPoint().Row + 1,
		Signature: goCallableSignature(node, source),
	}
}

// Preserve the compact first-line header. Anonymous structs and interfaces
// can have braces before the actual body of a Go function or method.
func goCallableSignature(node *sitter.Node, source []byte) string {
	end := node.EndByte()
	if body := node.ChildByFieldName("body"); body != nil {
		end = body.StartByte()
	}
	line, _, _ := strings.Cut(string(source[node.StartByte():end]), "\n")
	return strings.TrimSpace(line)
}

// goReceiverType extracts the receiver type name from a method_declaration
// receiver parameter list — "(s *Store)" → "Store", "(s Store[T])" →
// "Store". Empty when the receiver carries no type (grammar guarantees one
// exists, but a nil-proof walk costs less than a panic on an exotic node).
// Callers qualify methods as "Receiver.Name" (issue #867).
func goReceiverType(node *sitter.Node, source []byte) string {
	recv := node.ChildByFieldName("receiver")
	if recv == nil {
		return ""
	}
	decl := firstChildOfType(recv, "parameter_declaration")
	if decl == nil {
		return ""
	}
	typeNode := decl.ChildByFieldName("type")
	if typeNode == nil {
		return ""
	}
	t := typeNode.Content(source)
	t = strings.TrimPrefix(t, "*")
	if i := strings.IndexByte(t, '['); i >= 0 {
		t = t[:i]
	}
	return t
}

func (h *goHandler) mapType(node *sitter.Node, source []byte) *Symbol {
	// type_declaration → type_spec → name + type body
	typeSpec := firstChildOfType(node, "type_spec")
	if typeSpec == nil {
		return nil
	}
	nameNode := typeSpec.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}

	kind := detectTypeKind(typeSpec)
	return &Symbol{
		Name:      nameNode.Content(source),
		Kind:      kind,
		Language:  "go",
		StartLine: node.StartPoint().Row + 1,
		EndLine:   node.EndPoint().Row + 1,
		Signature: extractSignature(node, source),
	}
}

func (h *goHandler) mapConst(node *sitter.Node, source []byte) *Symbol {
	return mapGoValue(node, source, "const_spec", KindConst)
}

func (h *goHandler) mapVar(node *sitter.Node, source []byte) *Symbol {
	return mapGoValue(node, source, "var_spec", KindVar)
}

// mapGoValue maps a package-level const or var declaration to a Symbol named
// after its first spec of type specType.
func mapGoValue(node *sitter.Node, source []byte, specType string, kind NodeKind) *Symbol {
	// Skip function-local declarations.
	if parent := node.Parent(); parent != nil && parent.Type() != nodeTypeSourceFile {
		return nil
	}
	spec := firstChildOfType(node, specType)
	if spec == nil {
		return nil
	}
	nameNode := spec.ChildByFieldName("name")
	if nameNode == nil {
		return nil
	}
	return &Symbol{
		Name:      nameNode.Content(source),
		Kind:      kind,
		Language:  "go",
		StartLine: node.StartPoint().Row + 1,
		EndLine:   node.EndPoint().Row + 1,
		Signature: extractSignature(spec, source), // spec, not node — avoids "const (" for blocks
	}
}

// IsGoTest checks the file, name and signature of a Go test declaration.
// Directory exclusions and build constraints depend on the checkout.
func (s *Symbol) IsGoTest() bool {
	if s.Language != "go" || s.Kind != KindFunction || s.Receiver != "" || !strings.HasSuffix(s.File, "_test.go") {
		return false
	}
	suffix, ok := strings.CutPrefix(s.Name, "Test")
	if first, _ := utf8.DecodeRuneInString(suffix); !ok || (suffix != "" && unicode.IsLower(first)) {
		return false
	}
	return hasTestSignature(s.Signature)
}

// hasTestSignature reports whether signature is a function taking one *T or
// *pkg.T and returning nothing, the rule the go command applies to tests.
func hasTestSignature(signature string) bool {
	file, err := goparser.ParseFile(token.NewFileSet(), "", "package p\n"+signature+" {}", goparser.SkipObjectResolution)
	if err != nil || len(file.Decls) != 1 {
		return false
	}
	fn, ok := file.Decls[0].(*ast.FuncDecl)
	if !ok || fn.Recv != nil || fn.Type.TypeParams != nil || fn.Type.Results.NumFields() != 0 || fn.Type.Params.NumFields() != 1 {
		return false
	}
	pointer, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch param := pointer.X.(type) {
	case *ast.Ident:
		return param.Name == "T"
	case *ast.SelectorExpr:
		return param.Sel.Name == "T"
	}
	return false
}

// extractSignature returns the first line of the declaration, up to (not including) the opening brace.
func extractSignature(node *sitter.Node, source []byte) string {
	text := node.Content(source)
	// Take only the first line for brevity (signature header).
	firstLine := text
	if idx := strings.IndexByte(text, '\n'); idx >= 0 {
		firstLine = text[:idx]
	}
	// Strip trailing brace + whitespace if present on the same line.
	if idx := strings.IndexByte(firstLine, '{'); idx >= 0 {
		firstLine = strings.TrimRight(firstLine[:idx], " \t")
	}
	return strings.TrimSpace(firstLine)
}

// detectTypeKind inspects a type_spec node to return KindStruct or KindInterface
// (falling back to KindType for aliases, etc.).
func detectTypeKind(typeSpec *sitter.Node) NodeKind {
	typeBody := typeSpec.ChildByFieldName("type")
	if typeBody == nil {
		return KindType
	}
	switch typeBody.Type() {
	case "struct_type":
		return KindStruct
	case "interface_type":
		return KindInterface
	default:
		return KindType
	}
}
