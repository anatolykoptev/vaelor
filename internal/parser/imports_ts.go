package parser

import (
	"path/filepath"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
)

// tsImportIndex is the module-import evidence of one TypeScript/JavaScript
// file. modules maps every visible imported name to its module specifier;
// namespaces marks the subset bound by `import * as name`, which is the only
// form that makes `name.member()` a module-qualified call.
type tsImportIndex struct {
	modules    map[string]string
	namespaces map[string]bool
}

func isECMAScriptImportPath(path string) bool {
	switch filepath.Ext(path) {
	case ".ts", ".cts", ".mts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return true
	}
	return false
}

func newTSImportIndex(root *sitter.Node, source []byte) *tsImportIndex {
	idx := &tsImportIndex{
		modules:    make(map[string]string),
		namespaces: make(map[string]bool),
	}
	for i := 0; i < int(root.NamedChildCount()); i++ {
		child := root.NamedChild(i)
		if child.Type() == "import_statement" {
			addTSImport(idx, child, source)
		}
	}
	return idx
}

func addTSImport(idx *tsImportIndex, stmt *sitter.Node, source []byte) {
	sourceNode := stmt.ChildByFieldName("source")
	if sourceNode == nil {
		return
	}
	specifier := trimQuotes(sourceNode.Content(source))
	if specifier == "" {
		return
	}

	var clause *sitter.Node
	for i := 0; i < int(stmt.NamedChildCount()); i++ {
		child := stmt.NamedChild(i)
		if child.Type() == "import_clause" {
			clause = child
			break
		}
	}
	if clause == nil {
		return
	}

	for i := 0; i < int(clause.NamedChildCount()); i++ {
		child := clause.NamedChild(i)
		switch child.Type() {
		case nodeIdentifier:
			// Default import: import Factory from './factory'.
			idx.modules[child.Content(source)] = specifier
		case "namespace_import":
			for j := 0; j < int(child.NamedChildCount()); j++ {
				name := child.NamedChild(j)
				if name.Type() == nodeIdentifier {
					visible := name.Content(source)
					idx.modules[visible] = specifier
					idx.namespaces[visible] = true
				}
			}
		case "named_imports":
			addTSNamedImports(idx, child, source, specifier)
		}
	}
}

func addTSNamedImports(idx *tsImportIndex, node *sitter.Node, source []byte, specifier string) {
	for i := 0; i < int(node.NamedChildCount()); i++ {
		spec := node.NamedChild(i)
		if spec.Type() != "import_specifier" {
			continue
		}
		name := spec.ChildByFieldName("name")
		if name == nil {
			continue
		}
		visible := name.Content(source)
		if alias := spec.ChildByFieldName("alias"); alias != nil {
			visible = alias.Content(source)
		}
		idx.modules[visible] = specifier
	}
}

// tsReceiverModule returns the module specifier when method's receiver is a
// namespace import alias (`dates` in `dates.formatDate()`). Named and default
// imports are values, not module namespaces, so they carry no such evidence.
func tsReceiverModule(method *sitter.Node, source []byte, imports *tsImportIndex) string {
	if imports == nil {
		return ""
	}
	member := method.Parent()
	if member == nil {
		return ""
	}
	object := member.ChildByFieldName("object")
	if object == nil || object.Type() != nodeIdentifier {
		return ""
	}
	name := object.Content(source)
	if !imports.namespaces[name] {
		return ""
	}
	return strings.TrimSpace(imports.modules[name])
}
