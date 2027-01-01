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
	// classBases maps file\x00class to the direct base names parsed from the
	// class signature. classFiles records which files declare each class name;
	// methods carry only the class name, so a definition file is needed before
	// inherited methods can be attributed without cross-file name merging.
	classBases map[string][]string
	classFiles map[string][]string
}

func newPyResolver(byFile map[string][]*parser.Symbol) *pyResolver {
	mods := make(map[string]bool)
	p := &pyResolver{
		repoModules: mods,
		byFile:      byFile,
		classBases:  make(map[string][]string),
		classFiles:  make(map[string][]string),
	}
	for file, symbols := range byFile {
		if filepath.Ext(file) == ".py" {
			mods[pyModuleName(file)] = true
		}
		for _, sym := range symbols {
			if sym.Kind != parser.KindClass || sym.Language != langPython {
				continue
			}
			p.classBases[pyClassKey(file, sym.Name)] = pythonClassBases(sym.Signature)
			p.classFiles[sym.Name] = append(p.classFiles[sym.Name], file)
		}
	}
	return p
}

func pyClassKey(file, name string) string { return file + "\x00" + name }

// pythonClassBases parses the simple base names from a one-line class signature
// (`class Child(Base, Mixin):`). Keyword-only class arguments are ignored.
func pythonClassBases(signature string) []string {
	open := strings.IndexByte(signature, '(')
	if open < 0 {
		return nil
	}
	close := strings.IndexByte(signature[open+1:], ')')
	if close < 0 {
		return nil
	}
	inside := signature[open+1 : open+1+close]
	var out []string
	for _, part := range strings.Split(inside, ",") {
		part = strings.TrimSpace(part)
		if part == "" || strings.Contains(part, "=") {
			continue
		}
		out = append(out, pyModuleTail(part))
	}
	return out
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
	for _, part := range strings.Split(strings.Trim(cs.ReceiverModule, "."), ".") {
		if p.repoModules[part] {
			return false
		}
	}
	for _, sym := range p.byFile[cs.File] {
		if sym.Name == cs.Receiver || sym.Name == pyModuleTail(cs.ReceiverModule) {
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
		if sym.File == cs.File {
			return true, false
		}
		return p.bareImport(cs, sym, byName)
	}

	if isPythonSuperReceiver(cs.Receiver) {
		// super() is resolved in one pass before ordinary resolution; never let
		// the typeless fallback turn it into the overriding method itself.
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

	if sym.Kind == parser.KindMethod {
		if sym.Receiver == cs.Receiver || p.importedClassBinds(cs, sym) {
			return true, false
		}
	}
	if sym.Kind == parser.KindFunction && p.moduleFunctionBinds(cs, sym) {
		return true, false
	}

	if sym.Kind != parser.KindMethod || len(byName[cs.Name]) != 1 || gocodescip.IsStdlibMethod(cs.Name) {
		return false, false
	}
	return true, true
}

// importedClassBinds reports whether ReceiverModule names an imported class of
// sym's receiver (`from models import User; User.reload()`). ReceiverModule is
// the object path (`models.User`); comparing only its final segment without
// the module would merge same-named classes, comparing the whole path without
// the final segment misses the class entirely.
func (p *pyResolver) importedClassBinds(cs *parser.CallSite, sym *parser.Symbol) bool {
	if cs.ReceiverModule == "" {
		return false
	}
	object := strings.Trim(cs.ReceiverModule, ".")
	className := pyModuleTail(object)
	if className == "" || sym.Receiver != className {
		return false
	}
	module := strings.TrimSuffix(object[:len(object)-len(className)], ".")
	if module == "" || module == object {
		return false
	}
	return pythonModuleEvidenceMatches(cs.File, module, sym.File)
}

// moduleFunctionBinds reports whether the qualified receiver is import
// evidence for the module that owns sym. ReceiverModule keeps the full object
// path (`import pkg; pkg.sub.fn()` -> `pkg.sub`), so the intermediate module
// segment is not lost.
func (p *pyResolver) moduleFunctionBinds(cs *parser.CallSite, sym *parser.Symbol) bool {
	if cs.ReceiverModule != "" && pythonModuleEvidenceMatches(cs.File, cs.ReceiverModule, sym.File) {
		return true
	}
	if module, imported := cs.ImportNames[cs.Receiver]; imported {
		return pythonModuleEvidenceMatches(cs.File, module, sym.File)
	}
	return false
}

// bareImport reports whether cs.Name was brought into the calling file by a
// from-import of sym's module (`from utils import helper` or a wildcard). A
// name re-exported by a local package is not proven by the importing file, but
// when it is the only candidate inside that package it is retained as a
// heuristic instead of being dropped.
func (p *pyResolver) bareImport(cs *parser.CallSite, sym *parser.Symbol, byName map[string][]*parser.Symbol) (bool, bool) {
	var modules []string
	if module, ok := cs.ImportNames[cs.Name]; ok {
		modules = append(modules, module)
	}
	if module, ok := cs.ImportNames["*"]; ok {
		modules = append(modules, module)
	}
	for _, module := range modules {
		if pythonModuleEvidenceMatches(cs.File, module, sym.File) {
			return true, false
		}
		if pythonPackageContains(cs.File, module, sym.File) && uniquePythonPackageCandidate(cs, module, byName) {
			return true, true
		}
	}
	return false, false
}

func uniquePythonPackageCandidate(cs *parser.CallSite, module string, byName map[string][]*parser.Symbol) bool {
	count := 0
	for _, candidate := range byName[cs.Name] {
		if candidate.Kind == parser.KindFunction && pythonPackageContains(cs.File, module, candidate.File) {
			count++
		}
	}
	return count == 1
}

// importsSymbolModule reports whether the calling file imports the module that
// owns sym. It is deliberately module-granular: either a direct import or a
// from-import of that module satisfies the production-to-test boundary.
func (p *pyResolver) importsSymbolModule(cs *parser.CallSite, sym *parser.Symbol) bool {
	for _, module := range cs.ImportNames {
		if pythonModuleEvidenceMatches(cs.File, module, sym.File) || pythonPackageContains(cs.File, module, sym.File) {
			return true
		}
	}
	if cs.ReceiverModule == "" {
		return false
	}
	if pythonModuleEvidenceMatches(cs.File, cs.ReceiverModule, sym.File) {
		return true
	}
	object := strings.Trim(cs.ReceiverModule, ".")
	tail := pyModuleTail(object)
	if len(tail) == len(object) {
		return false
	}
	module := strings.TrimSuffix(object[:len(object)-len(tail)], ".")
	return pythonModuleEvidenceMatches(cs.File, module, sym.File)
}

func pyModuleTail(path string) string {
	path = strings.Trim(path, ".")
	return path[strings.LastIndexByte(path, '.')+1:]
}

// pythonModuleEvidenceMatches reports whether module denotes targetFile as a
// module. Absolute module paths are matched as suffixes because the repo root
// is not part of BuildCallGraph's input; relative paths are resolved from the
// importing file's directory.
func pythonModuleEvidenceMatches(callerFile, module, targetFile string) bool {
	module = strings.TrimSpace(module)
	if module == "" || module == "*" {
		return false
	}
	if strings.HasPrefix(module, ".") {
		return pythonRelativeModuleMatches(callerFile, module, targetFile)
	}
	want := strings.Split(strings.Trim(module, "."), ".")
	parts := pythonModulePathParts(targetFile)
	if len(want) == 0 || len(want) > len(parts) {
		return false
	}
	for i := range want {
		if want[len(want)-1-i] != parts[len(parts)-1-i] {
			return false
		}
	}
	return true
}

func pythonModulePathParts(file string) []string {
	clean := filepath.ToSlash(filepath.Clean(file))
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) == 0 {
		return nil
	}
	base := parts[len(parts)-1]
	if base == "__init__.py" {
		parts = parts[:len(parts)-1]
	} else if strings.HasSuffix(base, ".py") {
		parts[len(parts)-1] = strings.TrimSuffix(base, ".py")
	} else {
		return nil
	}
	return parts
}

func pythonRelativeModuleParts(callerFile, module string) (string, []string) {
	dots := 0
	for dots < len(module) && module[dots] == '.' {
		dots++
	}
	rest := strings.Trim(module[dots:], ".")
	dir := filepath.Dir(callerFile)
	for i := 1; i < dots; i++ {
		dir = filepath.Dir(dir)
	}
	if rest == "" {
		return dir, nil
	}
	return dir, strings.Split(rest, ".")
}

func pythonRelativeModuleMatches(callerFile, module, targetFile string) bool {
	base, parts := pythonRelativeModuleParts(callerFile, module)
	target := filepath.Clean(targetFile)
	if len(parts) == 0 {
		return target == filepath.Join(base, "__init__.py")
	}
	prefix := base
	if len(parts) > 1 {
		prefix = filepath.Join(append([]string{base}, parts[:len(parts)-1]...)...)
	}
	leaf := parts[len(parts)-1]
	return target == filepath.Join(prefix, leaf+".py") || target == filepath.Join(prefix, leaf, "__init__.py")
}

// pythonPackageContains reports whether targetFile sits inside the package
// denoted by module. This is evidence for a possible re-export, not for an
// exact module object, so callers use it only for heuristic edges.
func pythonPackageContains(callerFile, module, targetFile string) bool {
	target := filepath.Clean(targetFile)
	if strings.HasPrefix(module, ".") {
		base, parts := pythonRelativeModuleParts(callerFile, module)
		dir := base
		if len(parts) > 0 {
			dir = filepath.Join(append([]string{base}, parts...)...)
		}
		return pathWithin(dir, target)
	}

	parts := strings.Split(strings.Trim(module, "."), ".")
	if len(parts) == 0 || parts[0] == "" {
		return false
	}
	for dir := filepath.Dir(target); ; dir = filepath.Dir(dir) {
		if pathEndsWithParts(dir, parts) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
	}
}

func pathEndsWithParts(dir string, parts []string) bool {
	clean := filepath.ToSlash(filepath.Clean(dir))
	elems := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	if len(parts) > len(elems) {
		return false
	}
	for i := range parts {
		if parts[len(parts)-1-i] != elems[len(elems)-1-i] {
			return false
		}
	}
	return true
}

func pathWithin(dir, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(dir), filepath.Clean(target))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func isPythonSuperReceiver(receiver string) bool {
	return receiver == "super" || strings.HasPrefix(receiver, "super(")
}

// resolveSuper resolves `super().method()` through the caller class's direct
// bases. A single method found in the base graph is exact; competing inherited
// implementations keep the first base in priority order but are heuristic.
// The overriding method on the calling class is deliberately never considered.
func (p *pyResolver) resolveSuper(cs *parser.CallSite, caller *parser.Symbol, byName map[string][]*parser.Symbol) callResolution {
	if caller == nil || caller.Receiver == "" {
		return callResolution{}
	}
	bases := p.classBases[pyClassKey(caller.File, caller.Receiver)]
	if len(bases) == 0 {
		return callResolution{}
	}

	var priority *parser.Symbol
	all := make(map[*parser.Symbol]bool)
	for _, base := range bases {
		baseFile, ok := p.pythonClassFile(caller.File, base)
		if !ok {
			continue
		}
		if priority == nil {
			priority = p.priorityBaseMethod(baseFile, base, cs.Name, byName, make(map[string]bool))
		}
		p.collectBaseMethods(baseFile, base, cs.Name, byName, make(map[string]bool), all)
	}
	if priority == nil {
		return callResolution{}
	}
	return callResolution{sym: priority, heuristic: len(all) != 1}
}

func (p *pyResolver) pythonClassFile(nearFile, name string) (string, bool) {
	files := p.classFiles[name]
	if len(files) == 0 {
		return "", false
	}
	for _, file := range files {
		if file == nearFile {
			return file, true
		}
	}
	return files[0], len(files) == 1
}

func (p *pyResolver) directClassMethods(file, className, method string, byName map[string][]*parser.Symbol) []*parser.Symbol {
	var out []*parser.Symbol
	for _, sym := range byName[method] {
		if sym.Kind == parser.KindMethod && sym.Receiver == className && sym.File == file {
			out = append(out, sym)
		}
	}
	return out
}

func (p *pyResolver) priorityBaseMethod(file, className, method string, byName map[string][]*parser.Symbol, seen map[string]bool) *parser.Symbol {
	key := pyClassKey(file, className)
	if seen[key] {
		return nil
	}
	seen[key] = true
	if direct := p.directClassMethods(file, className, method, byName); len(direct) > 0 {
		return direct[0]
	}
	for _, base := range p.classBases[key] {
		baseFile, ok := p.pythonClassFile(file, base)
		if !ok {
			continue
		}
		if found := p.priorityBaseMethod(baseFile, base, method, byName, seen); found != nil {
			return found
		}
	}
	return nil
}

func (p *pyResolver) collectBaseMethods(file, className, method string, byName map[string][]*parser.Symbol, seen map[string]bool, out map[*parser.Symbol]bool) {
	key := pyClassKey(file, className)
	if seen[key] {
		return
	}
	seen[key] = true
	for _, sym := range p.directClassMethods(file, className, method, byName) {
		out[sym] = true
	}
	for _, base := range p.classBases[key] {
		baseFile, ok := p.pythonClassFile(file, base)
		if ok {
			p.collectBaseMethods(baseFile, base, method, byName, seen, out)
		}
	}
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
