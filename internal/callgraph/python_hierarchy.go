package callgraph

import (
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

// PythonClass identifies one Python class declaration. The file is part of
// the identity: Python class names are module-scoped, not repository-wide.
type PythonClass struct {
	File string
	Name string
}

// PythonHierarchy holds the inheritance links between a repository's Python
// classes. parents is ordered as the base list was written; children is the
// reverse index used for instance-dispatch approximation.
type PythonHierarchy struct {
	parents  map[PythonClass][]PythonClass
	children map[PythonClass][]PythonClass
}

// NewPythonHierarchy builds Python inheritance links from parser type
// relationships. A duplicate base name with no import or same-file evidence is
// ambiguous: its links are present only when guess is set, so callers can use
// them as low-confidence possibilities rather than facts.
func NewPythonHierarchy(symbols []*parser.Symbol, rels []parser.TypeRelationship, files []string, guess bool) PythonHierarchy {
	classes := make(map[string][]PythonClass)
	for _, sym := range symbols {
		if sym.Kind == parser.KindClass && sym.Language == langPython {
			classes[sym.Name] = append(classes[sym.Name], PythonClass{File: sym.File, Name: sym.Name})
		}
	}

	h := PythonHierarchy{parents: map[PythonClass][]PythonClass{}, children: map[PythonClass][]PythonClass{}}
	repoFiles := pythonRepositoryFiles(symbols, files)
	for _, rel := range rels {
		if rel.Kind != parser.RelExtends || filepath.Ext(rel.File) != ".py" {
			continue
		}
		child := PythonClass{File: rel.File, Name: rel.Subject}
		for _, parent := range pythonBaseCandidates(rel, classes, repoFiles, guess) {
			if parent == child {
				continue
			}
			h.parents[child] = appendPythonClassOnce(h.parents[child], parent)
			h.children[parent] = appendPythonClassOnce(h.children[parent], child)
		}
	}
	return h
}

func appendPythonClassOnce(list []PythonClass, class PythonClass) []PythonClass {
	for _, existing := range list {
		if existing == class {
			return list
		}
	}
	return append(list, class)
}

// pythonBaseCandidates resolves one extends relationship to class
// declarations. Dotted bases (`models.Model`) are strict: module evidence
// decides or the base is external/unresolved, because a local namesake is not
// the qualified object. For a simple base a same-file declaration shadows an
// import; otherwise import evidence selects the defining module. Only after
// those forms of evidence are exhausted does the name-only ambiguity rule apply.
func pythonBaseCandidates(rel parser.TypeRelationship, classes map[string][]PythonClass, repoFiles map[string]bool, guess bool) []PythonClass {
	bases := classes[rel.Target]
	if len(bases) == 0 {
		return nil
	}

	dotted := strings.Contains(rel.TargetPath, ".")
	if dotted && rel.TargetModule != "" {
		moduleBases := pythonModuleBaseCandidates(rel.File, rel.TargetModule, bases)
		if len(moduleBases) > 0 {
			return choosePythonBases(moduleBases, guess)
		}
		if pythonRepositoryModule(rel.File, rel.TargetModule, repoFiles) {
			return choosePythonBases(bases, guess)
		}
		return nil
	}
	for _, base := range bases {
		if base.File == rel.File {
			return []PythonClass{base}
		}
	}
	if rel.TargetModule != "" {
		moduleBases := pythonModuleBaseCandidates(rel.File, rel.TargetModule, bases)
		if len(moduleBases) > 0 {
			return choosePythonBases(moduleBases, guess)
		}
		if pythonRepositoryModule(rel.File, rel.TargetModule, repoFiles) {
			return choosePythonBases(bases, guess)
		}
		return nil
	}
	return choosePythonBases(bases, guess)
}

func pythonRepositoryFiles(symbols []*parser.Symbol, files []string) map[string]bool {
	out := make(map[string]bool, len(files)+len(symbols))
	for _, file := range files {
		if filepath.Ext(file) == ".py" {
			out[filepath.Clean(file)] = true
		}
	}
	for _, sym := range symbols {
		if sym != nil && sym.Language == langPython {
			out[filepath.Clean(sym.File)] = true
		}
	}
	return out
}

// pythonRepositoryModule reports whether module is part of the repository.
// Relative imports are repository-local by construction. Absolute imports are
// matched against every indexed Python file, including import-only facade
// modules that contribute no symbols of their own.
func pythonRepositoryModule(callerFile, module string, repoFiles map[string]bool) bool {
	if module == "" {
		return false
	}
	if strings.HasPrefix(module, ".") {
		return true
	}
	for file := range repoFiles {
		if pythonModuleEvidenceMatches(callerFile, module, file) || pythonPackageContains(callerFile, module, file) {
			return true
		}
	}
	return false
}

func choosePythonBases(bases []PythonClass, guess bool) []PythonClass {
	if len(bases) > 1 && !guess {
		return nil
	}
	return bases
}

func pythonModuleBaseCandidates(callerFile, module string, bases []PythonClass) []PythonClass {
	var out []PythonClass
	for _, base := range bases {
		if pythonModuleEvidenceMatches(callerFile, module, base.File) {
			out = append(out, base)
		}
	}
	return out
}

// DispatchClasses returns every class whose method may receive a self/cls
// call written in from: every descendant the instance may be, followed by the
// ancestors through which each of those instances resolves attributes. The
// order is deterministic but significant only within each ancestor chain.
func (h PythonHierarchy) DispatchClasses(from PythonClass) []PythonClass {
	out := make([]PythonClass, 0, 1)
	seen := make(map[PythonClass]bool)
	for _, instance := range pythonClassClosure(h.children, from) {
		for _, owner := range pythonClassClosure(h.parents, instance) {
			if !seen[owner] {
				seen[owner] = true
				out = append(out, owner)
			}
		}
	}
	return out
}

// pythonClassClosure returns from and every class reachable from it over links.
func pythonClassClosure(links map[PythonClass][]PythonClass, from PythonClass) []PythonClass {
	out := []PythonClass{from}
	seen := map[PythonClass]bool{from: true}
	for i := 0; i < len(out); i++ {
		for _, next := range links[out[i]] {
			if !seen[next] {
				seen[next] = true
				out = append(out, next)
			}
		}
	}
	return out
}
