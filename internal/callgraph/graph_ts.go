package callgraph

import (
	"path/filepath"
	"regexp"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	langTypeScript = "typescript"
	langJavaScript = "javascript"
)

// tsResolver uses ES module import evidence captured at the call site. Its
// important exact case is the namespace import: `import * as dates from
// './dates'; dates.formatDate()` is evidence for dates.ts even when other
// files export formatDate, and even when the exported name is a builtin-like
// name such as parse.
type tsResolver struct {
	// dirs is every repository directory that contains an indexed file.
	// dirNames is the base-name index of those directories, used only to
	// recognise a bare single-segment specifier that may be repository-local.
	dirs     map[string]bool
	dirNames map[string]bool
	// The remaining fields serve only an unresolved argument reference to an
	// imported name; ordinary call resolution never consults them. files is
	// looked up by extensionless path and by index-module directory, and the
	// two caches keep each target read and answered once per build.
	files      []string
	byStem     map[string]int
	byIndexDir map[string]int
	nonFunc    map[tsImportedName]bool
	declared   map[string]map[string]bool
}

type tsImportedName struct{ file, name string }

func newTSResolver(symbols []*parser.Symbol, files []string) *tsResolver {
	seen := make(map[string]bool, len(files)+len(symbols))
	paths := make([]string, 0, len(files)+len(symbols))
	add := func(path string) {
		if path == "" || seen[path] {
			return
		}
		seen[path] = true
		paths = append(paths, filepath.Clean(path))
	}
	for _, file := range files {
		add(file)
	}
	for _, sym := range symbols {
		if sym != nil {
			add(sym.File)
		}
	}

	t := &tsResolver{
		dirs:       make(map[string]bool),
		dirNames:   make(map[string]bool),
		files:      paths,
		byStem:     make(map[string]int, len(paths)),
		byIndexDir: make(map[string]int),
		nonFunc:    make(map[tsImportedName]bool),
		declared:   make(map[string]map[string]bool),
	}
	for i, file := range paths {
		file = filepath.Clean(file)
		if stem := stripECMAScriptExtension(file); !hasKey(t.byStem, stem) {
			t.byStem[stem] = i
		}
		if dir := filepath.Dir(file); isECMAScriptIndexFile(file) && !hasKey(t.byIndexDir, dir) {
			t.byIndexDir[dir] = i
		}
	}
	if len(paths) == 0 {
		return t
	}
	root := tsCommonFileRoot(paths)
	for _, file := range paths {
		for dir := filepath.Dir(file); pathWithin(root, dir); dir = filepath.Dir(dir) {
			t.dirs[dir] = true
			if dir != root {
				t.dirNames[filepath.Base(dir)] = true
			}
			if dir == root {
				break
			}
		}
	}
	return t
}

func tsCommonFileRoot(paths []string) string {
	root := filepath.Dir(filepath.Clean(paths[0]))
	for _, file := range paths[1:] {
		dir := filepath.Dir(filepath.Clean(file))
		for !pathWithin(root, dir) {
			parent := filepath.Dir(root)
			if parent == root {
				return root
			}
			root = parent
		}
	}
	return root
}

// tsImportModule returns the ES module specifier evidenced for this call.
// Named imports bind the function name itself; namespace imports bind the
// receiver of a member call. Other receivers are values and carry no module
// evidence at this tier.
func tsImportModule(cs *parser.CallSite) (string, bool) {
	if cs.ReceiverModule != "" {
		return cs.ReceiverModule, true
	}
	if cs.Receiver == "" {
		module, ok := cs.ImportNames[cs.Name]
		return module, ok
	}
	return "", false
}

// resolveImport resolves a call whose binding comes from an ES import before
// the proximity tiers run. A direct module target is exact. When the module
// cannot produce that target, a repository-unique name — or a name unique
// below a relative directory import — is kept as heuristic; only specifiers
// that are positively external end resolution with no edge.
func (t *tsResolver) resolveImport(cs *parser.CallSite, byName map[string][]*parser.Symbol) (resolution callResolution, done bool) {
	module, ok := tsImportModule(cs)
	if !ok {
		return callResolution{}, false
	}
	if t.externalModule(module) {
		return callResolution{}, true
	}
	for _, sym := range byName[cs.Name] {
		if sym.Kind == parser.KindFunction && ecmaImportTargetsFile(cs.File, module, sym.File) {
			return callResolution{sym: sym}, true
		}
	}
	if sym := t.uniqueImportDirSymbol(cs, module, byName); sym != nil {
		return callResolution{sym: sym, heuristic: true}, true
	}
	if cs.IsArgRef && t.importDefinesNonFunction(cs, module, byName) {
		return callResolution{}, true
	}
	return callResolution{}, false
}

// importDefinesNonFunction reports whether the imported target file itself
// defines the referenced name as a value/type rather than a callable. That
// evidence matters only for argument references: a real call keeps the
// ordinary resolver behaviour, while a value reference must not fall through
// to an unrelated same-named function elsewhere in the repository.
func (t *tsResolver) importDefinesNonFunction(cs *parser.CallSite, module string, byName map[string][]*parser.Symbol) bool {
	target, ok := t.importedFile(cs.File, module)
	if !ok {
		return false
	}
	key := tsImportedName{target, cs.Name}
	if answer, ok := t.nonFunc[key]; ok {
		return answer
	}
	answer := t.definesNonFunction(target, cs.Name, byName)
	t.nonFunc[key] = answer
	return answer
}

// importedFile returns the first indexed file that a relative specifier
// targets, matching ecmaImportTargetsFile without scanning every file.
func (t *tsResolver) importedFile(callerFile, specifier string) (string, bool) {
	if !strings.HasPrefix(specifier, ".") {
		return "", false
	}
	base := filepath.Clean(filepath.Join(filepath.Dir(callerFile), filepath.FromSlash(specifier)))
	i, ok := t.byStem[stripECMAScriptExtension(base)]
	if j, index := t.byIndexDir[base]; index && (!ok || j < i) {
		i, ok = j, true
	}
	if !ok {
		return "", false
	}
	return t.files[i], true
}

func (t *tsResolver) definesNonFunction(target, name string, byName map[string][]*parser.Symbol) bool {
	for _, sym := range byName[name] {
		if filepath.Clean(sym.File) == filepath.Clean(target) {
			return !isFuncOrMethod(sym)
		}
	}
	vars, ok := t.declared[target]
	if !ok {
		data, err := (*readRepoFilePrefix.Load())(filepath.Dir(target), filepath.Base(target), maxFileBytes)
		if err == nil {
			vars = tsSourceVariables(data)
		}
		t.declared[target] = vars
	}
	return vars[name]
}

// tsVariableDecl matches the module-level bindings the symbol tier
// deliberately does not represent (`export const item = 1`).
var tsVariableDecl = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?(?:declare[ \t]+)?(?:const|let|var)[ \t]+([^ \t\n:,=]+)(?:[ \t]*[:,=]|[ \t]*$)`)

// tsSourceVariables returns the names source declares with const, let or var.
func tsSourceVariables(source []byte) map[string]bool {
	names := make(map[string]bool)
	for _, match := range tsVariableDecl.FindAllSubmatch(source, -1) {
		names[string(match[1])] = true
	}
	return names
}

func hasKey(m map[string]int, key string) bool {
	_, ok := m[key]
	return ok
}

// unresolvedImport reports whether import evidence exists but did not yield a
// direct target or a positive external module. The ordinary proximity tiers may
// still bind such a call, but only heuristically.
func (t *tsResolver) unresolvedImport(cs *parser.CallSite) bool {
	module, ok := tsImportModule(cs)
	return ok && !t.externalModule(module)
}

func (t *tsResolver) externalModule(module string) bool {
	if strings.HasPrefix(module, "node:") {
		return true
	}
	if isBareSingleSegmentModule(module) && !t.dirNames[module] {
		return true
	}
	return false
}

func isBareSingleSegmentModule(module string) bool {
	return module != "" && !strings.HasPrefix(module, ".") && !strings.ContainsAny(module, `/\`)
}

// uniqueImportDirSymbol returns the single function with cs's name below the
// directory named by a relative directory import. Re-exports make that target
// file different from the directory's index module, so this evidence is
// heuristic rather than exact.
func (t *tsResolver) uniqueImportDirSymbol(cs *parser.CallSite, module string, byName map[string][]*parser.Symbol) *parser.Symbol {
	if !strings.HasPrefix(module, ".") {
		return nil
	}
	dir := filepath.Clean(filepath.Join(filepath.Dir(cs.File), filepath.FromSlash(module)))
	if !t.dirs[dir] {
		return nil
	}
	var found *parser.Symbol
	count := 0
	for _, sym := range byName[cs.Name] {
		if sym.Kind != parser.KindFunction || !pathWithin(dir, sym.File) {
			continue
		}
		found = sym
		count++
	}
	if count == 1 {
		return found
	}
	return nil
}

func isECMAScriptLanguage(lang string) bool {
	return lang == langTypeScript || lang == langJavaScript
}

func (t *tsResolver) admit(cs *parser.CallSite, sym *parser.Symbol, byName map[string][]*parser.Symbol) (bool, bool) {
	// A property read through a value (`user.password`, `table.rows`) is not
	// evidence for an unrelated module-level function of the same name. Keep
	// namespace-import members exact and instance methods heuristic, but do not
	// promote arbitrary object properties to top-level functions merely because
	// the name is repo-wide unique.
	if cs.IsArgRef && cs.Receiver != "" && cs.ReceiverModule == "" && sym.Kind == parser.KindFunction {
		return false, false
	}
	if !genericAdmit(cs, sym, byName) {
		return false, false
	}
	return true, genericHeuristic(cs, sym)
}

// importsSymbolModule reports whether any ES import visible at the call site
// resolves to sym's file. It is used at the production/test boundary; the
// resolver itself uses the same evidence for exact edges.
func (t *tsResolver) importsSymbolModule(cs *parser.CallSite, sym *parser.Symbol) bool {
	for _, module := range cs.ImportNames {
		if ecmaImportTargetsFile(cs.File, module, sym.File) {
			return true
		}
	}
	return cs.ReceiverModule != "" && ecmaImportTargetsFile(cs.File, cs.ReceiverModule, sym.File)
}

// ecmaImportTargetsFile resolves a relative ES module specifier against the
// importing file and compares it with targetFile. Extensionless specifiers and
// TypeScript's `.js` -> `.ts` source mapping are both accepted; non-relative
// package specifiers carry no repository-file evidence at this tier.
func ecmaImportTargetsFile(callerFile, specifier, targetFile string) bool {
	if specifier == "" || !strings.HasPrefix(specifier, ".") {
		return false
	}
	base := filepath.Clean(filepath.Join(filepath.Dir(callerFile), filepath.FromSlash(specifier)))
	target := filepath.Clean(targetFile)
	if target == base || stripECMAScriptExtension(target) == stripECMAScriptExtension(base) {
		return true
	}
	return isECMAScriptIndexFile(target) && filepath.Dir(target) == base
}

func stripECMAScriptExtension(path string) string {
	for _, ext := range []string{".d.ts", ".tsx", ".cts", ".mts", ".ts", ".jsx", ".mjs", ".cjs", ".js"} {
		if strings.HasSuffix(path, ext) {
			return strings.TrimSuffix(path, ext)
		}
	}
	return path
}

func isECMAScriptIndexFile(path string) bool {
	return filepath.Base(stripECMAScriptExtension(path)) == "index"
}
