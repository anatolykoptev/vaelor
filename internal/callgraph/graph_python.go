package callgraph

import (
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/parser"
	gocodescip "github.com/anatolykoptev/vaelor/internal/scip"
)

const langPython = "python"

// pyResolver carries the per-build facts the Python qualified-call rules need.
type pyResolver struct {
	// repoModules is every module name the repo itself defines (file base name
	// without .py, or the package directory for __init__.py). A stdlib-looking
	// receiver that is also a repo module is not treated as the library.
	repoModules map[string]bool
	byFile      map[string][]*parser.Symbol
}

func newPyResolver(byFile map[string][]*parser.Symbol) *pyResolver {
	mods := make(map[string]bool)
	for file := range byFile {
		if filepath.Ext(file) == ".py" {
			mods[pyModuleName(file)] = true
		}
	}
	return &pyResolver{repoModules: mods, byFile: byFile}
}

// pyModuleName is the module a Python file defines: its base name without the
// extension, or the package directory for __init__.py.
func pyModuleName(file string) string {
	base := strings.TrimSuffix(filepath.Base(file), ".py")
	if base == "__init__" {
		return filepath.Base(filepath.Dir(file))
	}
	return base
}

// external reports whether cs is a call into a module the file imports and the
// repo does not shadow. ReceiverModule is extraction-time import evidence, so
// this covers third-party modules as well as the standard library; a repo
// module of the same name or a same-file symbol shadowing it keeps local
// resolution open.
func (p *pyResolver) external(cs *parser.CallSite) bool {
	if p == nil || cs.Receiver == "" || cs.ReceiverModule == "" {
		return false
	}
	if cs.Receiver == "builtins" {
		return true
	}
	for _, part := range strings.Split(strings.Trim(cs.Receiver, "."), ".") {
		if p.repoModules[part] {
			return false
		}
	}
	for _, sym := range p.byFile[cs.File] {
		if sym.Name == cs.Receiver || sym.Name == pyModuleTail(cs.Receiver) {
			return false
		}
	}
	return true
}

// admit reports whether sym may be the target of cs and whether that binding
// is heuristic. Bare Python names are module-scope: they bind in the same file
// or through a from-import, never merely because another file uses the name.
// `self.m()` / `cls.m()` target a method of the caller's own class exactly; a
// unique inherited-looking method is heuristic. A module function needs module
// plus import evidence. Any other receiver is unknown: only a repo-wide
// unique, non-stdlib name may bind, and then only as a heuristic.
func (p *pyResolver) admit(cs *parser.CallSite, caller, sym *parser.Symbol, byName map[string][]*parser.Symbol) (bool, bool) {
	if cs.Receiver == "" {
		if sym.Kind != parser.KindFunction {
			return false, false
		}
		if sym.File == cs.File || p.bareImport(cs, sym) {
			return true, false
		}
		return false, false
	}

	switch cs.Receiver {
	case "self", "cls":
		if sym.Kind != parser.KindMethod {
			return false, false
		}
		if caller != nil && caller.Receiver != "" && sym.File == caller.File && sym.Receiver == caller.Receiver {
			return true, false
		}
		// An inherited method is a real possible target, but the typeless tier
		// does not know the class hierarchy. Keep only the unambiguous one and
		// report it as heuristic rather than certain.
		if len(byName[cs.Name]) == 1 && !gocodescip.IsStdlibMethod(cs.Name) {
			return true, true
		}
		return false, false
	}

	if sym.Kind == parser.KindMethod && sym.Receiver == cs.Receiver {
		return true, false
	}
	if sym.Kind == parser.KindFunction && pyModuleName(sym.File) == pyModuleTail(cs.Receiver) {
		if cs.ReceiverModule != "" {
			return true, false
		}
		if _, imported := cs.ImportNames[cs.Receiver]; imported {
			return true, false
		}
		return false, false
	}

	if sym.Kind != parser.KindMethod || len(byName[cs.Name]) != 1 || gocodescip.IsStdlibMethod(cs.Name) {
		return false, false
	}
	return true, true
}

// bareImport reports whether cs.Name was brought into the calling file by a
// from-import of sym's module (`from utils import helper` or a wildcard).
func (p *pyResolver) bareImport(cs *parser.CallSite, sym *parser.Symbol) bool {
	if module, ok := cs.ImportNames[cs.Name]; ok && pyModuleTail(module) == pyModuleName(sym.File) {
		return true
	}
	module, ok := cs.ImportNames["*"]
	return ok && pyModuleTail(module) == pyModuleName(sym.File)
}

// importsSymbolModule reports whether the calling file imports the module that
// owns sym. It is deliberately module-granular: either a direct import or a
// from-import of that module satisfies the production-to-test boundary.
func (p *pyResolver) importsSymbolModule(cs *parser.CallSite, sym *parser.Symbol) bool {
	target := pyModuleName(sym.File)
	if target == "" {
		return false
	}
	for visible, module := range cs.ImportNames {
		if visible == target || pyModuleTail(module) == target {
			return true
		}
	}
	return cs.ReceiverModule != "" && pyModuleTail(cs.ReceiverModule) == target
}

func pyModuleTail(path string) string {
	path = strings.Trim(path, ".")
	return path[strings.LastIndexByte(path, '.')+1:]
}

// pythonTierNoteText is short on purpose: the understand ladder's last rung
// clips a warning to ~100 bytes, and this one must survive it whole.
const pythonTierNoteText = "python: no typed resolution; calls matched by name, callers may be incomplete"

// PythonTierNote is the agent-facing note for a Python answer taken from a
// graph whose Python calls were not resolved by a typed indexer, or "" when
// none applies. It describes the outcome rather than the cause: scip-python may
// be missing, refused on an untrusted checkout, over the size cap, or have run
// and returned no edges, and all of them leave the same name-matched edges.
//
// Backend decides, not Tier: a go/types-enhanced graph (a Go+Python repo) is
// still untyped for Python, while a SCIP-enhanced one has typed edges.
func PythonTierNote(cg *CallGraph) string {
	if cg == nil || cg.Backend == BackendSCIP {
		return ""
	}
	if cg.Tier == tierBasic || (cg.Tier == tierEnhanced && cg.Backend == BackendGoTypes) {
		return pythonTierNoteText
	}
	return ""
}
