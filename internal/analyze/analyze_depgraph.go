package analyze

import (
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/fsutil"
	"github.com/anatolykoptev/vaelor/internal/goutil"
	"github.com/anatolykoptev/vaelor/internal/importresolve"
)

// importGraph maps a package path to the set of packages it imports.
type importGraph map[string]map[string]struct{}

// buildImportGraph builds a package-level import graph from parse results.
func buildImportGraph(root string, results []fileParseResult, includeStdlib bool) importGraph {
	graph := make(importGraph)

	for _, pr := range results {
		if pr.result == nil || len(pr.result.Imports) == 0 {
			continue
		}
		pkg := goutil.PackageDir(root, pr.file.Path)
		if pr.result.Language == "rust" {
			addRustImports(graph, pkg, pr.result.Imports, includeStdlib)
		} else {
			addImports(graph, pkg, pr.result.Imports, includeStdlib)
		}
	}

	return graph
}

// addImports inserts all valid imports for a package into the graph.
func addImports(graph importGraph, pkg string, imports []string, includeStdlib bool) {
	if _, ok := graph[pkg]; !ok {
		graph[pkg] = make(map[string]struct{})
	}
	for _, imp := range imports {
		if imp == "" {
			continue
		}
		if !includeStdlib && goutil.IsStdlibImport(imp) {
			continue
		}
		if strings.HasSuffix(imp, "/"+pkg) {
			continue
		}
		graph[pkg][imp] = struct{}{}
	}
}

// resolveLocalImports renames each import of a package in this repository to the
// directory that keys the package in the graph. Cycle detection and the root
// list need both ends of an edge to use the same name. A Go import is local when
// a go.mod in the repository declares its module, a relative import when its
// target exists. Any other import keeps its path: matching by suffix would turn
// github.com/pkg/errors into a local pkg/errors.
func resolveLocalImports(graph importGraph, root string, results []fileParseResult) importGraph {
	pkgDirs := make(map[string]struct{})
	fileSet := make(map[string]struct{}, len(results))
	for _, pr := range results {
		pkgDirs[filepath.Dir(pr.file.RelPath)] = struct{}{}
		fileSet[pr.file.RelPath] = struct{}{}
	}
	modules := goModuleDirs(root, pkgDirs)
	r := importresolve.New(pkgDirs, fileSet, importresolve.Config{})
	rootPkg := goutil.PackageDir(root, filepath.Join(root, "file"))

	localDir := func(dep, pkg string) (string, bool) {
		if strings.HasPrefix(dep, "./") || strings.HasPrefix(dep, "../") {
			if pkg == rootPkg {
				pkg = "."
			}
			return r.Resolve(dep, pkg)
		}
		for mod := dep; mod != "." && mod != "/"; mod = path.Dir(mod) {
			if dir, ok := modules[mod]; ok {
				return filepath.Join(dir, strings.TrimPrefix(dep, mod)), dir != ""
			}
		}
		return "", false
	}

	out := make(importGraph, len(graph))
	for pkg, deps := range graph {
		out[pkg] = make(map[string]struct{}, len(deps))
		for dep := range deps {
			if dir, ok := localDir(dep, pkg); ok {
				if dep = dir; dep == "." {
					dep = rootPkg
				}
			}
			if dep != pkg {
				out[pkg][dep] = struct{}{}
			}
		}
	}
	return out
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

// filterGraph returns a subgraph reachable from focus within maxDepth hops.
// maxDepth <= 0 means no limit.
func filterGraph(graph importGraph, focus string, maxDepth int) importGraph {
	result := make(importGraph)
	visited := make(map[string]int)

	var walk func(node string, depth int)
	walk = func(node string, depth int) {
		if _, seen := visited[node]; seen {
			return
		}
		if maxDepth > 0 && depth > maxDepth {
			return
		}
		visited[node] = depth

		deps, ok := graph[node]
		if !ok {
			return
		}
		result[node] = deps
		for dep := range deps {
			walk(dep, depth+1)
		}
	}

	for pkg := range graph {
		if strings.Contains(pkg, focus) {
			walk(pkg, 0)
		}
	}

	return result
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
