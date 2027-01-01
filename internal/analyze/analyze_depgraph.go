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

// importLanguages records which language declared each package-level import.
// Import resolution rules differ by language: a bare Python package can be
// local, while the same bare JavaScript package name is external unless an
// alias proves otherwise.
type importLanguages map[string]map[string]map[string]struct{}

// buildImportGraph builds a package-level import graph from parse results.
func buildImportGraph(root string, results []fileParseResult, includeStdlib bool) importGraph {
	graph, _ := buildImportGraphWithLanguages(root, results, includeStdlib)
	return graph
}

// buildImportGraphWithLanguages builds the import graph and remembers the
// language of every import for the dependency graph's resolver.
func buildImportGraphWithLanguages(root string, results []fileParseResult, includeStdlib bool) (importGraph, importLanguages) {
	graph := make(importGraph)
	langs := make(importLanguages)

	for _, pr := range results {
		if pr.result == nil || len(pr.result.Imports) == 0 {
			continue
		}
		pkg := goutil.PackageDir(root, pr.file.Path)
		if pr.result.Language == "rust" {
			addRustImports(graph, langs, pkg, pr.result.Imports, includeStdlib)
		} else {
			addImports(graph, langs, pkg, pr.result.Language, pr.result.Imports, includeStdlib)
		}
	}

	return graph, langs
}

func recordImportLanguage(langs importLanguages, pkg, dep, language string) {
	if langs == nil || language == "" {
		return
	}
	if _, ok := langs[pkg]; !ok {
		langs[pkg] = make(map[string]map[string]struct{})
	}
	if _, ok := langs[pkg][dep]; !ok {
		langs[pkg][dep] = make(map[string]struct{})
	}
	langs[pkg][dep][language] = struct{}{}
}

func addGraphImport(graph importGraph, langs importLanguages, pkg, dep, language string) {
	if _, ok := graph[pkg]; !ok {
		graph[pkg] = make(map[string]struct{})
	}
	graph[pkg][dep] = struct{}{}
	recordImportLanguage(langs, pkg, dep, language)
}

// addImports inserts all valid imports for a package into the graph.
func addImports(graph importGraph, langs importLanguages, pkg, language string, imports []string, includeStdlib bool) {
	for _, imp := range imports {
		if imp == "" {
			continue
		}
		if !includeStdlib && language == "go" && goutil.IsStdlibImport(imp) {
			continue
		}
		addGraphImport(graph, langs, pkg, imp, language)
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

// focusedImportGraph walks breadth-first from the packages that have a file in
// focus and returns the imports of every package fewer than depth imports away.
// parse runs once per level, so only the packages shown are read.
func focusedImportGraph(
	root string, files []*ingest.File, focus string, depth int,
	parse func([]*ingest.File) parsedImportGraph,
) importGraph {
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
	for ; depth > 0 && len(frontier) > 0; depth-- {
		var level []*ingest.File
		for _, pkg := range frontier {
			level = append(level, pkgFiles[pkg]...)
		}
		frontier = nil
		parsed := parse(level)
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
	return graph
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
func renderGraph(graph importGraph, format string) (string, error) {
	switch format {
	case "mermaid", "":
		return renderMermaid(graph), nil
	case "dot":
		return renderDot(graph), nil
	case "json":
		return renderJSON(graph)
	case "summary":
		return renderSummary(graph), nil
	default:
		return "", fmt.Errorf("unsupported format %q: use mermaid, dot, json, or summary", format)
	}
}

// renderMermaid renders the graph as a Mermaid diagram.
func renderMermaid(graph importGraph) string {
	var sb strings.Builder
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
func renderDot(graph importGraph) string {
	var sb strings.Builder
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

// renderJSON renders the graph as a JSON adjacency list.
func renderJSON(graph importGraph) (string, error) {
	out := make(map[string][]string, len(graph))
	for pkg, deps := range graph {
		out[pkg] = goutil.SortedSetKeys(deps)
	}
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
