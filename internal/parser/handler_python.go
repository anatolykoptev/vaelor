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

// pythonImportInfo is the import evidence visible at one call site: bindings
// maps each visible name to the full dotted object it imports (for a qualified
// receiver), modules maps it to the module it came from (for import evidence).
type pythonImportInfo struct {
	bindings map[string]string
	modules  map[string]string
}

func (info *pythonImportInfo) bind(visible, objectPath, modulePath string) {
	if visible == "" || modulePath == "" {
		return
	}
	if info.bindings == nil {
		info.bindings = make(map[string]string)
		info.modules = make(map[string]string)
	}
	info.bindings[visible] = objectPath
	info.modules[visible] = modulePath
}

// pythonModuleImports handles module-scope imports in their three forms:
// "import pkg.mod [as m]", "from pkg import mod [as m]" and comma-separated
// variants. For an unaliased dotted import Python binds the first component
// (`import os.path` binds `os`).
func pythonModuleImports(root *sitter.Node, source []byte) pythonImportInfo {
	var info pythonImportInfo
	scanPythonScopedImports(root, source, &info)
	return info
}

func addPythonImport(info *pythonImportInfo, stmt *sitter.Node, source []byte) {
	switch stmt.Type() {
	case "import_statement":
		for j := 0; j < int(stmt.NamedChildCount()); j++ {
			child := stmt.NamedChild(j)
			switch child.Type() {
			case "dotted_name":
				path := child.Content(source)
				visible := path
				if idx := strings.IndexByte(visible, '.'); idx >= 0 {
					visible = visible[:idx]
				}
				info.bind(visible, path, path)
			case "aliased_import":
				name, alias := child.ChildByFieldName("name"), child.ChildByFieldName("alias")
				if name != nil && alias != nil {
					info.bind(alias.Content(source), name.Content(source), name.Content(source))
				}
			}
		}
	case "import_from_statement":
		moduleNode := stmt.ChildByFieldName("module_name")
		if moduleNode == nil {
			return
		}
		modulePath := moduleNode.Content(source)
		// The module name is the first named child; the rest are the imported names.
		for j := 1; j < int(stmt.NamedChildCount()); j++ {
			child := stmt.NamedChild(j)
			switch child.Type() {
			case "dotted_name":
				name := child.Content(source)
				visible := name[strings.LastIndexByte(name, '.')+1:]
				info.bind(visible, joinPythonImport(modulePath, name), modulePath)
			case "aliased_import":
				name, alias := child.ChildByFieldName("name"), child.ChildByFieldName("alias")
				if name != nil && alias != nil {
					info.bind(alias.Content(source), joinPythonImport(modulePath, name.Content(source)), modulePath)
				}
			case "wildcard_import":
				info.bind("*", modulePath, modulePath)
			}
		}
	}
}

// pythonImportIndex caches the visible import sets by innermost function. An
// import inside a Python function binds that name in the whole function scope,
// and an enclosing function's binding is visible to a nested function as a
// closure. Treating only module imports would lose those real edges.
type pythonImportIndex struct {
	base  pythonImportInfo
	cache map[uint32]pythonImportInfo
}

func newPythonImportIndex(root *sitter.Node, source []byte) *pythonImportIndex {
	return &pythonImportIndex{base: pythonModuleImports(root, source), cache: make(map[uint32]pythonImportInfo)}
}

func (idx *pythonImportIndex) importsAt(node *sitter.Node, source []byte) pythonImportInfo {
	var scopes []*sitter.Node
	for scope := node.Parent(); scope != nil; scope = scope.Parent() {
		if scope.Type() == "function_definition" || scope.Type() == "lambda" {
			scopes = append(scopes, scope)
		}
	}
	if len(scopes) == 0 {
		return idx.base
	}
	key := scopes[0].StartByte()
	if info, ok := idx.cache[key]; ok {
		return info
	}

	var local pythonImportInfo
	for i := len(scopes) - 1; i >= 0; i-- { // outermost first, so inner imports shadow outer ones
		scanPythonScopedImports(pythonScopeBody(scopes[i]), source, &local)
	}
	if len(local.bindings) == 0 {
		idx.cache[key] = idx.base
		return idx.base
	}
	merged := pythonImportInfo{
		bindings: make(map[string]string, len(idx.base.bindings)+len(local.bindings)),
		modules:  make(map[string]string, len(idx.base.modules)+len(local.modules)),
	}
	for name, path := range idx.base.bindings {
		merged.bindings[name] = path
	}
	for name, path := range idx.base.modules {
		merged.modules[name] = path
	}
	for name, path := range local.bindings {
		merged.bindings[name] = path
	}
	for name, path := range local.modules {
		merged.modules[name] = path
	}
	idx.cache[key] = merged
	return merged
}

func scanPythonScopedImports(node *sitter.Node, source []byte, info *pythonImportInfo) {
	if node == nil {
		return
	}
	switch node.Type() {
	case "import_statement", "import_from_statement":
		addPythonImport(info, node, source)
		return
	case "function_definition", "class_definition", "lambda":
		return
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		scanPythonScopedImports(node.NamedChild(i), source, info)
	}
}

func joinPythonImport(modulePath, name string) string {
	if modulePath == "" {
		return name
	}
	return strings.TrimSuffix(modulePath, ".") + "." + name
}

// pythonReceiverModule only infers a local variable from an immediately
// preceding literal assignment in the same block. Crossing intervening
// statements would require tracking reassignments and control flow.
func pythonReceiverModule(method *sitter.Node, src []byte, bindings map[string]string) string {
	attr := method.Parent()
	if attr == nil {
		return ""
	}
	obj := attr.ChildByFieldName("object")
	if obj == nil {
		return ""
	}
	if obj.Type() == nodeIdentifier {
		name := obj.Content(src)
		if value := previousPythonValue(attr.Parent(), name, src); value != nil {
			return pythonLiteralModule(value)
		}
		if pythonIdentifierLocallyBound(obj, src) {
			return ""
		}
		return bindings[name]
	}
	if root := pythonAttributeRoot(obj, src); root != "" {
		if module := bindings[root]; module != "" {
			return module
		}
	}
	return pythonLiteralModule(obj)
}

func pythonAttributeRoot(node *sitter.Node, src []byte) string {
	for node != nil && node.Type() == "attribute" {
		object := node.ChildByFieldName("object")
		if object == nil {
			return ""
		}
		node = object
	}
	if node != nil && node.Type() == nodeIdentifier {
		return node.Content(src)
	}
	return ""
}

// pythonIdentifierLocallyBound reports whether node names a local variable or
// parameter in an enclosing Python function or lambda. The typeless call tier
// cannot promote such a value to a function reference merely because a symbol
// elsewhere has the same name.
func pythonIdentifierLocallyBound(node *sitter.Node, src []byte) bool {
	name := node.Content(src)
	for scope := node.Parent(); scope != nil; scope = scope.Parent() {
		if scope.Type() != "function_definition" && scope.Type() != "lambda" {
			continue
		}
		if pythonScopeBinds(scope, name, src) {
			return true
		}
	}
	return false
}

func pythonScopeBody(scope *sitter.Node) *sitter.Node {
	if body := scope.ChildByFieldName("body"); body != nil {
		return body
	}
	for i := int(scope.NamedChildCount()) - 1; i >= 0; i-- {
		child := scope.NamedChild(i)
		if child.Type() != "parameters" && child.Type() != "lambda_parameters" && child.Type() != nodeIdentifier {
			return child
		}
	}
	return nil
}

func pythonScopeBinds(scope *sitter.Node, name string, src []byte) bool {
	for i := 0; i < int(scope.NamedChildCount()); i++ {
		child := scope.NamedChild(i)
		if child.Type() == "parameters" || child.Type() == "lambda_parameters" {
			if pythonParametersBind(child, name, src) {
				return true
			}
		}
	}
	body := pythonScopeBody(scope)
	if pythonNodeDeclaresGlobal(body, name, src) {
		return false
	}
	return pythonNodeBinds(body, name, src)
}

func pythonNodeDeclaresGlobal(node *sitter.Node, name string, src []byte) bool {
	if node == nil {
		return false
	}
	switch node.Type() {
	case "function_definition", "class_definition", "lambda":
		return false
	case "global_statement":
		for i := 0; i < int(node.NamedChildCount()); i++ {
			child := node.NamedChild(i)
			if child.Type() == nodeIdentifier && child.Content(src) == name {
				return true
			}
		}
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		if pythonNodeDeclaresGlobal(node.NamedChild(i), name, src) {
			return true
		}
	}
	return false
}

func pythonParametersBind(params *sitter.Node, name string, src []byte) bool {
	for i := 0; i < int(params.NamedChildCount()); i++ {
		param := params.NamedChild(i)
		candidate := param
		if param.Type() != nodeIdentifier && param.NamedChildCount() > 0 {
			candidate = param.NamedChild(0)
		}
		if candidate != nil && candidate.Type() == nodeIdentifier && candidate.Content(src) == name {
			return true
		}
	}
	return false
}

func pythonNodeBinds(node *sitter.Node, name string, src []byte) bool {
	if node == nil {
		return false
	}
	switch node.Type() {
	case "function_definition", "class_definition", "lambda":
		return false
	case "assignment", "augmented_assignment", "for_statement":
		if left := node.ChildByFieldName("left"); pythonBindingTargetHas(left, name, src) {
			return true
		}
	case "as_pattern_target":
		return pythonBindingTargetHas(node, name, src)
	case "named_expression":
		if node.NamedChildCount() > 0 {
			return pythonBindingTargetHas(node.NamedChild(0), name, src)
		}
		return false
	}
	for i := 0; i < int(node.NamedChildCount()); i++ {
		if pythonNodeBinds(node.NamedChild(i), name, src) {
			return true
		}
	}
	return false
}

func pythonBindingTargetHas(node *sitter.Node, name string, src []byte) bool {
	if node == nil {
		return false
	}
	if node.Type() == nodeIdentifier {
		return node.Content(src) == name
	}
	switch node.Type() {
	case "pattern_list", "tuple", "list", "parenthesized_expression", "as_pattern_target":
		for i := 0; i < int(node.NamedChildCount()); i++ {
			if pythonBindingTargetHas(node.NamedChild(i), name, src) {
				return true
			}
		}
	}
	return false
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
