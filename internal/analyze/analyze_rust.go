package analyze

import "strings"

// addRustImports handles Rust use declarations for the import graph.
func addRustImports(graph importGraph, langs importLanguages, pkg string, imports []string, includeStdlib bool) {
	for _, imp := range imports {
		if imp == "" {
			continue
		}
		imp = strings.Trim(imp, "\"'{}")
		if !includeStdlib && isRustStdlib(imp) {
			continue
		}
		if strings.HasPrefix(imp, "self::") {
			continue
		}
		addGraphImport(graph, langs, pkg, imp, "rust")
	}
}

// isRustStdlib returns true for Rust standard library imports.
func isRustStdlib(imp string) bool {
	root, _, _ := strings.Cut(imp, "::")
	switch root {
	case "std", "core", "alloc":
		return true
	}
	return false
}
