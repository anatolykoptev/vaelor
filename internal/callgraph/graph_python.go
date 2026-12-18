package callgraph

import (
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

const langPython = "python"

// pyExternalModules are standard-library modules that are practically never
// used as a variable or attribute name, so a call qualified by one of them
// (`json.dumps(x)`, `subprocess.run(...)`) is a call into the library, not into
// a repo symbol that happens to share the callee's name. The set is
// deliberately short: modules whose names double as common variables (`queue`,
// `time`, `copy`, `types`, `string`, `parser`, `token`, `code`, …) are left out,
// and third-party packages are not listed because that needs the file's imports.
// Anything not listed keeps the pre-existing name matching.
var pyExternalModules = setOf(
	"abc", "argparse", "ast", "asyncio", "base64", "binascii", "bisect",
	"collections", "concurrent", "configparser", "contextlib", "csv", "ctypes",
	"dataclasses", "datetime", "decimal", "difflib", "email", "enum", "errno",
	"fnmatch", "fractions", "functools", "glob", "gzip", "hashlib", "heapq",
	"hmac", "html", "http", "importlib", "inspect", "itertools", "json",
	"logging", "math", "multiprocessing", "os", "pathlib", "pickle", "platform",
	"pprint", "random", "re", "secrets", "shlex", "shutil", "signal", "socket",
	"sqlite3", "ssl", "statistics", "struct", "subprocess", "sys", "tempfile",
	"textwrap", "threading", "traceback", "typing", "unittest", "urllib",
	"uuid", "warnings", "weakref", "xml", "zipfile", "zlib",
)

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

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

// external reports whether cs is a call into a standard-library module that the
// repo does not shadow: the receiver is a listed stdlib module, no repo file or
// package carries that name, and the calling file does not define a symbol with
// that name (`json = MyCodec()`).
func (p *pyResolver) external(cs *parser.CallSite) bool {
	if p == nil || cs.Receiver == "" || !pyExternalModules[cs.Receiver] {
		return false
	}
	if p.repoModules[cs.Receiver] {
		return false
	}
	for _, sym := range p.byFile[cs.File] {
		if sym.Name == cs.Receiver {
			return false
		}
	}
	return true
}

// admit reports whether sym may be the target of cs. An unqualified call keeps
// every candidate. A qualified call `recv.name()` is an attribute lookup, so a
// module-level function is the target only when recv is that function's own
// module (`utils.helper()` → utils.py); `self.m()` / `cls.m()` target a method.
// Aliased imports (`import pkg.mod as m; m.f()`) therefore do not bind a
// module-level function — without import data the receiver cannot be tied to
// the module, and a missing edge is cheaper than a wrong one.
func (p *pyResolver) admit(cs *parser.CallSite, sym *parser.Symbol) bool {
	if cs.Receiver == "" {
		return true
	}
	switch cs.Receiver {
	case "self", "cls":
		return sym.Kind == parser.KindMethod
	}
	if sym.Kind == parser.KindFunction {
		return pyModuleName(sym.File) == cs.Receiver
	}
	return true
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
	if cg.Tier == "basic" || (cg.Tier == "enhanced" && cg.Backend == BackendGoTypes) {
		return pythonTierNoteText
	}
	return ""
}
