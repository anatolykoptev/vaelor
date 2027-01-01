package analyze

import (
	"path/filepath"
	"strings"
)

// addRustImports handles Rust use declarations for the import graph.
func addRustImports(graph importGraph, langs importMetadata, pkg, superBase string, imports []string, includeStdlib bool) {
	for _, raw := range imports {
		for _, imp := range expandRustUsePaths(raw) {
			if imp == "" {
				continue
			}
			if path, _, ok := strings.Cut(imp, " as "); ok {
				imp = path
			}
			imp = strings.Trim(imp, "\"'")
			if !includeStdlib && isRustStdlib(imp) {
				continue
			}
			if strings.HasPrefix(imp, "self::") {
				continue
			}
			addGraphImport(graph, langs, pkg, imp, "rust")
			if strings.HasPrefix(imp, "super::") {
				recordRustSuperBase(langs, pkg, imp, superBase)
			}
		}
	}
}

// rustSuperBase returns the directory represented by the first super in a
// use declaration in filePath. In Rust, mod.rs, lib.rs and main.rs are the
// module of their directory; every other file is a child module, so its first
// super is the module of the directory containing that file.
func rustSuperBase(root, filePath string) string {
	rel, err := filepath.Rel(root, filePath)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	dir := filepath.Dir(rel)
	switch filepath.Base(rel) {
	case "mod.rs", "lib.rs", "main.rs":
		return filepath.Dir(dir)
	default:
		return dir
	}
}

// expandRustUsePaths expands Rust use-tree brace groups into one use path per
// item. Tree-sitter captures the whole argument, so without this crate::{db,
// cfg} reaches the graph as one malformed path.
func expandRustUsePaths(imp string) []string {
	imp = strings.TrimSpace(imp)
	imp = strings.TrimSuffix(imp, ";")
	if imp == "" {
		return nil
	}
	return expandRustUsePath(imp)
}

func expandRustUsePath(imp string) []string {
	imp = strings.TrimSpace(imp)
	open := strings.IndexByte(imp, '{')
	if open < 0 {
		return []string{imp}
	}
	closeBrace := rustUseCloseBrace(imp, open)
	if closeBrace < 0 {
		return []string{imp}
	}

	prefix := strings.TrimSpace(imp[:open])
	var out []string
	for _, item := range splitRustUseItems(imp[open+1 : closeBrace]) {
		for _, expanded := range expandRustUsePath(item) {
			out = append(out, joinRustUsePath(prefix, expanded))
		}
	}
	return out
}

func rustUseCloseBrace(s string, open int) int {
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func splitRustUseItems(s string) []string {
	s = stripRustUseComments(s)
	var out []string
	start, depth := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			if depth == 0 {
				if item := strings.TrimSpace(s[start:i]); item != "" {
					out = append(out, item)
				}
				start = i + 1
			}
		}
	}
	if item := strings.TrimSpace(s[start:]); item != "" {
		out = append(out, item)
	}
	return out
}

func stripRustUseComments(s string) string {
	if !strings.Contains(s, "//") && !strings.Contains(s, "/*") {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '/' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			depth := 1
			i += 2
			for i < len(s) && depth > 0 {
				if i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if i+1 < len(s) && s[i] == '*' && s[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			out.WriteByte(' ')
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func joinRustUsePath(prefix, item string) string {
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "::")
	item = strings.TrimSpace(item)
	if prefix == "" {
		return item
	}
	if item == "" {
		return prefix
	}
	return prefix + "::" + item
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
