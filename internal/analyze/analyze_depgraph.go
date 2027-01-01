package analyze

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/fsutil"
	"github.com/anatolykoptev/vaelor/internal/goutil"
	"github.com/anatolykoptev/vaelor/internal/ingest"
)

// importGraph maps a package path to the set of packages it imports.
type importGraph map[string]map[string]struct{}

// importMetadata records which language declared each package-level import.
// Import resolution rules differ by language: a bare Python package can be
// local, while the same bare JavaScript package name is external unless an
// alias proves otherwise. Rust super:: imports also depend on the kind of file
// that declared them, so their resolution bases are kept beside the languages.
type importMetadata map[string]map[string]*importInfo

type importInfo struct {
	languages      map[string]struct{}
	rustSuperBases map[string]struct{}
}

// buildImportGraph builds a package-level import graph from parse results.
func buildImportGraph(root string, results []fileParseResult, includeStdlib bool) importGraph {
	graph, _ := buildImportGraphWithLanguages(root, results, includeStdlib)
	return graph
}

// buildImportGraphWithLanguages builds the import graph and remembers the
// language of every import for the dependency graph's resolver.
func buildImportGraphWithLanguages(root string, results []fileParseResult, includeStdlib bool) (importGraph, importMetadata) {
	graph := make(importGraph)
	langs := make(importMetadata)

	for _, pr := range results {
		if pr.result == nil || len(pr.result.Imports) == 0 {
			continue
		}
		pkg := goutil.PackageDir(root, pr.file.Path)
		if pr.result.Language == "rust" {
			addRustImports(graph, langs, pkg, rustSuperBase(root, pr.file.Path), pr.result.Imports, includeStdlib)
		} else {
			addImports(graph, langs, pkg, pr.result.Language, pr.result.Imports, includeStdlib)
		}
	}

	return graph, langs
}

func importInfoFor(langs importMetadata, pkg, dep string) *importInfo {
	if _, ok := langs[pkg]; !ok {
		langs[pkg] = make(map[string]*importInfo)
	}
	if langs[pkg][dep] == nil {
		langs[pkg][dep] = &importInfo{}
	}
	return langs[pkg][dep]
}

func recordImportLanguage(langs importMetadata, pkg, dep, language string) {
	if langs == nil || language == "" {
		return
	}
	info := importInfoFor(langs, pkg, dep)
	if info.languages == nil {
		info.languages = make(map[string]struct{})
	}
	info.languages[language] = struct{}{}
}

func recordRustSuperBase(langs importMetadata, pkg, dep, base string) {
	if langs == nil || base == "" {
		return
	}
	info := importInfoFor(langs, pkg, dep)
	if info.rustSuperBases == nil {
		info.rustSuperBases = make(map[string]struct{})
	}
	info.rustSuperBases[base] = struct{}{}
}

func addGraphImport(graph importGraph, langs importMetadata, pkg, dep, language string) {
	if _, ok := graph[pkg]; !ok {
		graph[pkg] = make(map[string]struct{})
	}
	graph[pkg][dep] = struct{}{}
	recordImportLanguage(langs, pkg, dep, language)
}

// addImports inserts all valid imports for a package into the graph.
func addImports(graph importGraph, langs importMetadata, pkg, language string, imports []string, includeStdlib bool) {
	for _, imp := range imports {
		if imp == "" {
			continue
		}
		if !includeStdlib && goutil.IsStdlibImport(imp) {
			continue
		}
		addGraphImport(graph, langs, pkg, imp, language)
	}
}

// filterNonLocalStdlibImports applies the historical bare-path filter only to
// imports resolution could not prove local. A local Python package named
// logging therefore survives while an unresolved import os is still hidden
// unless include_stdlib is set.
func filterNonLocalStdlibImports(parsed parsedImportGraph, imports importMetadata) {
	for pkg, deps := range parsed.graph {
		for dep := range deps {
			if _, local := parsed.localEdges[pkg][dep]; local {
				continue
			}
			if info := imports[pkg][dep]; info != nil {
				if _, rust := info.languages["rust"]; rust {
					if isRustStdlib(dep) {
						delete(deps, dep)
					}
					continue
				}
			}
			if goutil.IsStdlibImport(dep) {
				delete(deps, dep)
			}
		}
	}
}

func resolveGoModuleImport(dep string, modules map[string]string) (string, bool) {
	for mod := dep; mod != "." && mod != "/"; mod = path.Dir(mod) {
		if dir, ok := modules[mod]; ok {
			return filepath.Join(dir, strings.TrimPrefix(dep, mod)), dir != ""
		}
	}
	return "", false
}

// goModuleDirs maps each module path declared by a go.mod in dirs or their
// parents to its directory relative to root, or to "" when two declare it.
func goModuleDirs(root string, dirs map[string]struct{}) map[string]string {
	modules := make(map[string]string)
	seen := make(map[string]struct{})
	for dir := range dirs {
		for ; ; dir = filepath.Dir(dir) {
			if _, ok := seen[dir]; ok {
				break
			}
			seen[dir] = struct{}{}
			rel := filepath.Join(dir, "go.mod")
			data, err := fsutil.ReadRepoFile(root, rel, maxGoModBytes)
			fsutil.ReportRefusal("dep_graph.go_mod", rel, err)
			if m := goModuleLine.FindSubmatch(data); m != nil {
				mod := string(m[1])
				if _, dup := modules[mod]; dup {
					modules[mod] = "" // two candidates: keep the import path
				} else {
					modules[mod] = dir
				}
			}
			if dir == "." {
				break
			}
		}
	}
	return modules
}

const maxGoModBytes = 1 << 20

var goModuleLine = regexp.MustCompile(`(?m)^module\s*\(?\s*"?([^\s"()]+)`)

// depGraphMeta is the additive partial-graph notice emitted beside every
// output format. Expanded names the packages whose imports were read; a
// dependency at the depth boundary is only a leaf for this rendering, not
// proof that it has no imports.
type depGraphMeta struct {
	Notice    string   `json:"notice"`
	Focus     string   `json:"focus,omitempty"`
	Depth     int      `json:"depth,omitempty"`
	Expanded  []string `json:"expanded,omitempty"`
	Truncated []string `json:"truncated,omitempty"`
}

func newDepGraphMeta(focus string, depth int, expanded, truncated []string) *depGraphMeta {
	if focus == "" && len(truncated) == 0 {
		return nil
	}
	meta := &depGraphMeta{
		Focus:     focus,
		Depth:     depth,
		Expanded:  slices.Clone(expanded),
		Truncated: slices.Clone(truncated),
	}
	if focus == "" {
		meta.Notice = "Partial graph: dependencies not expanded because their files are past the walk cap: " + strings.Join(truncated, ", ")
		return meta
	}

	what := strings.Join(expanded, ", ")
	if what == "" {
		what = "no packages"
	}
	meta.Notice = fmt.Sprintf("Partial graph: focus %q expanded %s at depth %d; unexpanded dependencies are leaves", focus, what, depth)
	if len(truncated) > 0 {
		meta.Notice += "; dependencies not expanded because their files are past the walk cap: " + strings.Join(truncated, ", ")
	}
	return meta
}

// importGraphWalk is the result of the breadth-first focused walk.
type importGraphWalk struct {
	graph      importGraph
	expanded   []string
	localEdges map[string]map[string]struct{}
}

// focusedImportGraph walks breadth-first from the packages that have a file in
// focus and returns the imports of every package fewer than depth imports away.
// parse runs once per level, so only the packages shown are read.
func focusedImportGraph(
	root string, files []*ingest.File, focus string, depth int,
	parse func([]*ingest.File) parsedImportGraph,
) importGraphWalk {
	pkgFiles := make(map[string][]*ingest.File)
	seen := make(map[string]bool)
	var frontier []string
	for _, f := range files {
		pkg := goutil.PackageDir(root, f.Path)
		pkgFiles[pkg] = append(pkgFiles[pkg], f)
		if !seen[pkg] && ingest.MatchFocus(focus, f.RelPath) {
			seen[pkg] = true
			frontier = append(frontier, pkg)
		}
	}

	graph := make(importGraph)
	localEdges := make(map[string]map[string]struct{})
	var expanded []string
	for ; depth > 0 && len(frontier) > 0; depth-- {
		var level []*ingest.File
		expanded = append(expanded, frontier...)
		for _, pkg := range frontier {
			level = append(level, pkgFiles[pkg]...)
		}
		frontier = nil
		parsed := parse(level)
		for pkg, edges := range parsed.localEdges {
			if localEdges[pkg] == nil {
				localEdges[pkg] = make(map[string]struct{}, len(edges))
			}
			for dep := range edges {
				localEdges[pkg][dep] = struct{}{}
			}
		}
		for pkg, deps := range parsed.graph {
			graph[pkg] = deps
			for dep := range deps {
				if _, local := parsed.localEdges[pkg][dep]; !local {
					continue
				}
				if !seen[dep] && pkgFiles[dep] != nil {
					seen[dep] = true
					frontier = append(frontier, dep)
				}
			}
		}
	}
	sort.Strings(expanded)
	return importGraphWalk{graph: graph, expanded: expanded, localEdges: localEdges}
}

// truncatedLocalDeps names proven-local dependency packages missing from the
// walked file list. repoDir confirms that the target is present in the
// checkout: a go.mod can name a package directory even when no file from it
// survived the capped ingest walk.
func truncatedLocalDeps(root string, files []*ingest.File, localEdges map[string]map[string]struct{}, resolver *depGraphImportResolver) []string {
	present := make(map[string]struct{}, len(files))
	for _, f := range files {
		present[goutil.PackageDir(root, f.Path)] = struct{}{}
	}
	truncated := make(map[string]struct{})
	for _, deps := range localEdges {
		for dep := range deps {
			if _, ok := present[dep]; ok {
				continue
			}
			if resolver.repoDir(resolver.actualPkgDir(dep)) {
				truncated[dep] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(truncated))
	for dep := range truncated {
		out = append(out, dep)
	}
	sort.Strings(out)
	return out
}

// mergeFiles returns files plus the entries of extra that it does not list.
// Neither slice is modified: both may belong to the ingest cache.
func mergeFiles(files, extra []*ingest.File) []*ingest.File {
	listed := make(map[string]bool, len(files))
	for _, f := range files {
		listed[f.RelPath] = true
	}
	out := slices.Clip(files)
	for _, f := range extra {
		if !listed[f.RelPath] {
			out = append(out, f)
		}
	}
	return out
}

// renderGraph formats the import graph in the requested output format.
func renderGraph(graph importGraph, format string, partial *depGraphMeta) (string, error) {
	switch format {
	case "mermaid", "":
		return renderMermaid(graph, partial), nil
	case "dot":
		return renderDot(graph, partial), nil
	case "json":
		return renderJSON(graph, partial)
	case "summary":
		return renderSummary(graph, partial), nil
	default:
		return "", fmt.Errorf("unsupported format %q: use mermaid, dot, json, or summary", format)
	}
}

// renderMermaid renders the graph as a Mermaid diagram.
func renderMermaid(graph importGraph, partial *depGraphMeta) string {
	var sb strings.Builder
	if partial != nil {
		fmt.Fprintf(&sb, "%% %s\n", partial.Notice)
	}
	sb.WriteString("graph TD\n")

	pkgs := sortedKeys(graph)
	for _, pkg := range pkgs {
		deps := graph[pkg]
		safeFrom := mermaidID(pkg)
		if len(deps) == 0 {
			fmt.Fprintf(&sb, "    %s\n", safeFrom)
			continue
		}
		sortedDeps := goutil.SortedSetKeys(deps)
		for _, dep := range sortedDeps {
			safeDep := mermaidID(dep)
			fmt.Fprintf(&sb, "    %s --> %s\n", safeFrom, safeDep)
		}
	}
	return sb.String()
}

// renderDot renders the graph in Graphviz DOT format.
func renderDot(graph importGraph, partial *depGraphMeta) string {
	var sb strings.Builder
	if partial != nil {
		fmt.Fprintf(&sb, "// %s\n", partial.Notice)
	}
	sb.WriteString("digraph deps {\n")
	sb.WriteString("    rankdir=LR;\n")

	pkgs := sortedKeys(graph)
	for _, pkg := range pkgs {
		deps := graph[pkg]
		sortedDeps := goutil.SortedSetKeys(deps)
		for _, dep := range sortedDeps {
			fmt.Fprintf(&sb, "    %q -> %q;\n", pkg, dep)
		}
	}
	sb.WriteString("}\n")
	return sb.String()
}

// renderJSON renders a complete graph as the historical top-level adjacency
// list. A partial graph uses an envelope instead: mixing metadata into the
// adjacency object can overwrite a real package named partial and gives one
// key a non-list value.
func renderJSON(graph importGraph, partial *depGraphMeta) (string, error) {
	adjacency := make(map[string][]string, len(graph))
	for pkg, deps := range graph {
		adjacency[pkg] = goutil.SortedSetKeys(deps)
	}
	if partial == nil {
		b, err := json.Marshal(adjacency)
		if err != nil {
			return "", fmt.Errorf("marshal graph: %w", err)
		}
		return string(b), nil
	}
	out := struct {
		Graph   map[string][]string `json:"graph"`
		Partial *depGraphMeta       `json:"partial"`
	}{Graph: adjacency, Partial: partial}
	b, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("marshal graph: %w", err)
	}
	return string(b), nil
}

// mermaidID converts an arbitrary string to a valid Mermaid node ID.
func mermaidID(s string) string {
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "-", "_")
	s = strings.ReplaceAll(s, ".", "_")
	return s
}

// sortedKeys returns sorted keys of an importGraph map.
func sortedKeys(m importGraph) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
