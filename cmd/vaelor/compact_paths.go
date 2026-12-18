package main

import (
	"path/filepath"

	"github.com/anatolykoptev/vaelor/internal/analyze"
)

// compactPath is the path a compact rendering shows for file: repo-relative
// and slash-separated when file lies inside root, a relative path unchanged,
// and anything else (a file outside the checkout) mapped back to its host
// path exactly as the default renderings do. It is the one rule behind the
// compact modes of understand, code_search, impact_analysis and call_trace.
func compactPath(root, file string, mappings []analyze.PathMapping) string {
	if !filepath.IsAbs(file) {
		return filepath.ToSlash(file)
	}
	if root != "" {
		if rel, err := filepath.Rel(root, file); err == nil && filepath.IsLocal(rel) {
			return filepath.ToSlash(rel)
		}
	}
	return reverseToHost(file, mappings)
}
