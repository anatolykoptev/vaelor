// Package callgraph builds and queries call relationships between functions.
package callgraph

import (
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
	gocodescip "github.com/anatolykoptev/vaelor/internal/scip"
)

const (
	tierBasic    = "basic"
	tierEnhanced = "enhanced"
	langRust     = "rust"
)

// CallEdge is a resolved (or unresolved) call from one function to another.
type CallEdge struct {
	Caller      *parser.Symbol // function containing the call
	Callee      *parser.Symbol // target function (nil if unresolved)
	CalleeName  string         // original name from source
	Receiver    string         // qualifier if method call
	Line        uint32         // 1-based call site line
	IsInterface bool           // true when resolved via interface dispatch (go/types or SCIP)
	IsArgRef    bool           // true when the callee is referenced as a value rather than invoked at this site
	// Heuristic is true when Callee was bound by a repo-wide name-only guess.
	// false means the edge has syntax, import, receiver, or type evidence.
	Heuristic bool
}

// CallGraph holds all call relationships for a repository.
type CallGraph struct {
	Edges         []CallEdge
	Symbols       []*parser.Symbol
	TypeRels      []parser.TypeRelationship // interface/extends/embeds relationships
	Files         []string                  // indexed repository files, including files without symbols
	HookCallbacks []string                  // function names registered as hook callbacks
	Tier          string                    // "basic" (tree-sitter), "enhanced" (go/types merged), "full" (future)
	Backend       string                    // resolution backend: "tree-sitter", "tree-sitter+go/types", "tree-sitter+scip"
	// Warm records the go/types warm state this graph was built under
	// (issue #746). It is stamped ONCE before the graph enters cgCache and
	// is never mutated on a cached entry — when the per-root registry
	// (goTypesWarm) disagrees with the stamp, callers get a shallow copy
	// with the live state instead. The authority is the registry; this
	// field is the rendered note's payload so consumers never consult the
	// registry themselves.
	//
	//   - ""         (WarmNone)    — no warm pending: enhanced, or the
	//     synchronous load succeeded with zero typed edges (basic-final)
	//   - "warming"  (WarmPending) — a background go/types load is in
	//     flight; a retry will return the enhanced tier
	//   - "failed"   (WarmFailed)  — the last warm failed durably; a retry
	//     returns the same basic-tier graph until the failed record
	//     expires (cgCacheTTL)
	//
	// Use WarmNote to render the agent-facing string for a state.
	Warm WarmState
	// WarmCause is stamped alongside Warm when the stamp is WarmPending:
	// which wait (priming export data vs queued for the memory budget)
	// degraded this graph, so WarmNote can say the real reason (issue
	// #894). Same write-once rules as Warm; empty when the degrade was
	// neither wait or the entry predates the cause field.
	WarmCause WarmCause
	// UsesIndex maps a target file's relative path to a list of relative paths
	// of Astro files that render it as a component (<Foo />). Populated by
	// ResolveTemplateRefs during BuildFromRepo. Enables impact_analysis to
	// report file-level USES callers for Astro components.
	UsesIndex map[string][]string
	// ExternalMethods are Go methods that may be callbacks through an
	// external interface, including typed option wrappers. Outside code can call
	// them, so they are live without an edge. Empty when type information is
	// unavailable.
	ExternalMethods []*parser.Symbol
}

// BuildOpts controls how parser.CallSite entries are converted into call
// graph edges.
type BuildOpts struct {
	// RequireGoReceiver suppresses same-name method guesses when reporting
	// Go callers without a subsequent type-aware resolution pass.
	RequireGoReceiver bool

	// IncludeFieldAccess keeps heuristic argref/field-access call sites even
	// when they don't resolve to a known function symbol. Default false —
	// unresolved CallSite.IsArgRef entries are dropped to avoid reporting
	// vars (`ctx`, `localPath`) and member access (`opts.Slug`) as callees.
	IncludeFieldAccess bool
	// Sources optionally maps a file path (as in Symbol.File and
	// CallSite.File) to the bytes the parse step already read. The Go resolver
	// takes a file's header and declarations from here instead of opening the
	// file again; a file not in the map is read from disk, as when it is nil.
	// Pass only bytes the parse step itself read: that adds no read of a
	// repo-controlled path, and the resolver then sees the same bytes the
	// symbols came from.
	Sources map[string][]byte
	// TypeRels carries the parser's type relationships into resolution.
	// Python self/cls and super() binding uses the same hierarchy that
	// dead-code dispatch later reads from the returned graph.
	TypeRels []parser.TypeRelationship

	// Files is the indexed repository file list. It includes empty and
	// import-only modules, which Python re-export resolution needs but the
	// symbol table cannot represent.
	Files []string
}

// BuildCallGraph resolves call sites against the symbol table.
// Resolution: same-file -> same-package (directory) -> global name match.
//
// Heuristic argref sites (parser.CallSite.IsArgRef==true) are dropped when
// they don't resolve to a function/method symbol — this filters noise like
// member access (`opts.Slug`) and local variable references (`ctx`,
// `localPath`) that the parser captures inside argument lists.
func BuildCallGraph(symbols []*parser.Symbol, calls []parser.CallSite) *CallGraph {
	return BuildCallGraphWithOpts(symbols, calls, BuildOpts{})
}

// BuildCallGraphWithOpts is BuildCallGraph with explicit options.
func BuildCallGraphWithOpts(symbols []*parser.Symbol, calls []parser.CallSite, opts BuildOpts) *CallGraph {
	byName := indexByName(symbols)
	byFile := indexByFile(symbols)
	byDir := indexByDir(symbols)
	gr := newGoResolver(byFile, byDir, byName, opts.Sources)
	py := newPyResolver(byFile, symbols, opts.TypeRels, opts.Files)
	ts := newTSResolver(symbols, opts.Files)
	rustModules := rustLocalModuleRoots(byName)

	edges := make([]CallEdge, 0, len(calls))
	moduleCallers := make(map[string]*parser.Symbol)
	var moduleCallerOrder []*parser.Symbol
	moduleCaller := func(file string) *parser.Symbol {
		if caller := moduleCallers[file]; caller != nil {
			return caller
		}
		caller := syntheticModuleCaller(file)
		moduleCallers[file] = caller
		moduleCallerOrder = append(moduleCallerOrder, caller)
		return caller
	}
	for i := range calls {
		cs := &calls[i]
		if cs.IsArgRef && cs.IsLocalRef && !opts.IncludeFieldAccess {
			recordCallee(cs.File, "argref_dropped_unresolved")
			continue
		}
		caller := findCaller(byFile[cs.File], cs.Line)
		resolution := resolveCall(cs, caller, byFile, byDir, byName, gr, py, ts, rustModules)
		callee := resolution.sym
		if callee != nil && productionTestEdgeBlocked(cs, callee, gr, py, ts, byName) {
			callee = nil
			resolution.heuristic = false
		} else if callee != nil && productionTestEdgeHeuristic(cs, callee, gr, py, ts, byName) {
			resolution.heuristic = true
		}
		if opts.RequireGoReceiver && callee != nil && callee.Language == langGo &&
			callee.Kind == parser.KindMethod && !gr.supportsMethod(cs, callee) {
			callee = nil
			resolution.heuristic = false
		}

		if cs.IsArgRef {
			if callee != nil {
				recordCallee(cs.File, "argref_kept")
			} else if opts.IncludeFieldAccess {
				recordCallee(cs.File, "argref_kept_legacy")
			} else {
				// Unresolved argref — drop to avoid reporting member access
				// and locals as callees. This is the noise filter.
				recordCallee(cs.File, "argref_dropped_unresolved")
				continue
			}
		} else {
			recordCallee(cs.File, "call")
		}

		if caller == nil && cs.IsArgRef {
			caller = moduleCaller(cs.File)
		}
		edges = append(edges, CallEdge{
			Caller:     caller,
			Callee:     callee,
			CalleeName: cs.Name,
			Receiver:   cs.Receiver,
			Line:       cs.Line,
			IsArgRef:   cs.IsArgRef,
			Heuristic:  callee != nil && resolution.heuristic,
		})
	}
	outSymbols := symbols
	if len(moduleCallerOrder) > 0 {
		outSymbols = make([]*parser.Symbol, 0, len(symbols)+len(moduleCallerOrder))
		outSymbols = append(outSymbols, symbols...)
		outSymbols = append(outSymbols, moduleCallerOrder...)
	}
	return &CallGraph{Edges: edges, Symbols: outSymbols, TypeRels: opts.TypeRels, Files: opts.Files}
}

func syntheticModuleCaller(file string) *parser.Symbol {
	return &parser.Symbol{
		Name:      parser.ModuleCallerName,
		Kind:      parser.KindModule,
		Language:  parser.DetectLanguageFromPath(file),
		File:      file,
		StartLine: 1,
		EndLine:   1,
	}
}

// findCaller returns the narrowest function/method containing the given line.
func findCaller(fileSymbols []*parser.Symbol, line uint32) *parser.Symbol {
	var best *parser.Symbol
	for _, sym := range fileSymbols {
		if sym.Kind != parser.KindFunction && sym.Kind != parser.KindMethod {
			continue
		}
		if line >= sym.StartLine && line <= sym.EndLine {
			if best == nil || (sym.EndLine-sym.StartLine) < (best.EndLine-best.StartLine) {
				best = sym
			}
		}
	}
	return best
}

// callResolution is one candidate binding plus whether it rests only on a
// repo-wide name match. Exact resolutions have syntax, import, receiver, or
// type evidence; heuristic ones may be useful but must never read as certain.
type callResolution struct {
	sym       *parser.Symbol
	heuristic bool
}

// resolveCall finds the target symbol. Priority: same file -> same dir ->
// global UNIQUE name match.
//
// No edge over a wrong edge (issue #793): the global tier emits only an
// unambiguous name. A bare `x.Close()`/`main()` matching 2+ same-named repo
// symbols resolves to nil rather than the previous closest-directory guess —
// the guess bound every caller to one arbitrary candidate, which is how 8
// distinct `Close` methods merged 349 callers into one answer and poisoned
// PageRank/who_calls/surprises. Unqualified calls to language builtins
// (`len`, `append`, `print`, …) skip the global tier entirely: a repo
// symbol that shares a builtin's name is not the call's target. Same-file
// and same-package resolution still run first, so a package that genuinely
// shadows a builtin keeps working.
func resolveCall(cs *parser.CallSite, caller *parser.Symbol, byFile, byDir, byName map[string][]*parser.Symbol, gr *goResolver, py *pyResolver, ts *tsResolver, rustModules map[string]bool) callResolution {
	lang := parser.DetectLanguageFromPath(cs.File)
	if lang == langGo {
		return gr.resolve(cs)
	}
	name := cs.Name
	if lang == langRust && cs.IsArgRef && cs.ReceiverModule != "" {
		if resolved := resolveRustQualified(cs, caller, byName); resolved.sym != nil {
			return resolved
		}
		if rustReferenceBlocked(cs, rustModules) {
			return callResolution{}
		}
		return rustUniqueReferenceFallback(cs, byName)
	}
	admit := func(sym *parser.Symbol) (bool, bool) {
		if !isFuncOrMethod(sym) || !genericAdmit(cs, sym, byName) {
			return false, false
		}
		return true, genericHeuristic(cs, sym)
	}
	if lang == langPython {
		// super() has receiver evidence that the name-only tiers cannot use:
		// resolve it through the base classes or not at all, never to the
		// overriding method on the calling class.
		if isPythonSuperReceiver(cs.Receiver) {
			return py.resolveSuper(cs, caller, byName)
		}
		// A qualified Python call binds only a symbol its qualifier can reach
		// (graph_python.go); an imported external-module qualifier binds nothing
		// in the repo.
		if py.external(cs) {
			return callResolution{}
		}
		admit = func(sym *parser.Symbol) (bool, bool) {
			if !isFuncOrMethod(sym) {
				return false, false
			}
			return py.admit(cs, caller, sym, byName)
		}
	}
	tsMissingImport := false
	if isECMAScriptLanguage(lang) {
		admit = func(sym *parser.Symbol) (bool, bool) {
			if !isFuncOrMethod(sym) {
				return false, false
			}
			return ts.admit(cs, sym, byName)
		}
		// ES import evidence names the module object, not merely a name that may
		// recur in this directory. Resolve that module before the proximity tiers.
		// When the module cannot produce a direct target the proximity tiers still
		// run, but their answer is heuristic: missing module evidence must not
		// erase an edge the typeless resolver would otherwise have made.
		if imported, done := ts.resolveImport(cs, byName); done {
			return imported
		}
		tsMissingImport = ts.unresolvedImport(cs)
	}
	downgradeMissingImport := func(resolution callResolution) callResolution {
		if tsMissingImport && resolution.sym != nil {
			resolution.heuristic = true
		}
		return resolution
	}

	if syms, ok := byFile[cs.File]; ok {
		if found := findResolutionWhere(syms, name, admit); found.sym != nil {
			return downgradeMissingImport(found)
		}
	}

	dir := filepath.Dir(cs.File)
	if syms, ok := byDir[dir]; ok {
		if found := findResolutionWhere(syms, name, admit); found.sym != nil {
			return downgradeMissingImport(found)
		}
	}

	// Unqualified language builtins never resolve cross-package (issue
	// #793): `len(x)` is not a call to the repo's own `len` — that edge is
	// what gave a random set.go:len thousands of phantom callers.
	if cs.Receiver == "" && IsBuiltinCallName(parser.DetectLanguageFromPath(cs.File), name) {
		return callResolution{}
	}

	// Global: only when the name is unique across the whole repo (issue
	// #793). A closest-dir pick among 2+ same-named functions silently
	// merges call sites of unrelated `Close`/`main`/`handle` symbols —
	// the edge poisons PageRank, who_calls and surprises far more than a
	// missing edge does.
	if cands := byName[name]; len(cands) == 1 {
		if ok, heuristic := admit(cands[0]); ok {
			return downgradeMissingImport(callResolution{sym: cands[0], heuristic: heuristic})
		}
	}

	return callResolution{}
}

func resolveRustQualified(cs *parser.CallSite, caller *parser.Symbol, byName map[string][]*parser.Symbol) callResolution {
	qualifier := cs.Receiver
	if qualifier == "Self" {
		if caller == nil || caller.Kind != parser.KindMethod {
			return callResolution{}
		}
		qualifier = parser.RustImplType(caller.Receiver)
		if qualifier == "" {
			return callResolution{}
		}
	}
	for _, sym := range byName[cs.Name] {
		if !isFuncOrMethod(sym) {
			continue
		}
		if rustQualifierAdmit(qualifier, sym) {
			return callResolution{sym: sym}
		}
	}
	return callResolution{}
}

// rustUniqueReferenceFallback is the argument-reference-only last resort for
// a qualified Rust function value. The qualifier did not prove the target, so
// only a repository-wide unique function/method name may bind, and even then
// the edge is heuristic.
func rustUniqueReferenceFallback(cs *parser.CallSite, byName map[string][]*parser.Symbol) callResolution {
	candidates := byName[cs.Name]
	if len(candidates) != 1 || !isFuncOrMethod(candidates[0]) {
		return callResolution{}
	}
	return callResolution{sym: candidates[0], heuristic: true}
}

// rustReferenceBlocked suppresses fallback guesses for qualifiers that are
// overwhelmingly not repository targets: primitive and std/core/alloc types
// or modules, and lowercase crate-like qualifiers with no local Rust module
// of that name, and capitalized qualifiers that are not a repository type
// (`Default::default`). Local modules and types may still use the unique-name
// fallback.
func rustReferenceBlocked(cs *parser.CallSite, localModules map[string]bool) bool {
	first := cs.ReceiverModule
	if idx := strings.Index(first, "::"); idx >= 0 {
		first = first[:idx]
	}
	if first == "" {
		return true
	}
	switch first {
	case "std", "core", "alloc",
		"bool", "char", "str",
		"i8", "i16", "i32", "i64", "i128", "isize",
		"u8", "u16", "u32", "u64", "u128", "usize",
		"f32", "f64",
		"String", "Vec", "Option", "Result",
		"Box", "Rc", "Arc", "Cell", "RefCell",
		"Mutex", "RwLock", "HashMap", "HashSet",
		"BTreeMap", "BTreeSet", "VecDeque", "LinkedList",
		"BinaryHeap", "Cow", "Pin",
		"borrow", "cell", "collections", "env", "error",
		"fmt", "fs", "hash", "io", "iter", "mem",
		"net", "ops", "option", "path", "process",
		"ptr", "rc", "result", "slice", "sync",
		"thread", "time", "vec":
		return true
	case "crate", "self", "super", "Self":
		return false
	}
	return !localModules[first]
}

func rustLocalModuleRoots(byName map[string][]*parser.Symbol) map[string]bool {
	roots := make(map[string]bool)
	for _, symbols := range byName {
		for _, sym := range symbols {
			if sym.Language != langRust && filepath.Ext(sym.File) != ".rs" {
				continue
			}
			switch sym.Kind {
			case parser.KindModule, parser.KindStruct, parser.KindType, parser.KindInterface:
				roots[sym.Name] = true
			}
			if sym.Module != "" {
				root, _, _ := strings.Cut(sym.Module, "::")
				roots[root] = true
			}
			stem := strings.TrimSuffix(filepath.Base(sym.File), filepath.Ext(sym.File))
			if stem != "" && stem != "main" && stem != "lib" && stem != "mod" {
				roots[stem] = true
			}
			// Nested file modules normally live below src/. Their directories
			// are module path segments even when the intermediate mod.rs file
			// declares no symbols itself.
			parts := strings.Split(filepath.ToSlash(sym.File), "/")
			for i, part := range parts {
				if part != "src" || i+1 >= len(parts)-1 {
					continue
				}
				for _, dir := range parts[i+1 : len(parts)-1] {
					roots[dir] = true
				}
				break
			}
		}
	}
	return roots
}

func rustQualifierAdmit(qualifier string, sym *parser.Symbol) bool {
	if sym.Kind == parser.KindMethod {
		implType := parser.RustImplType(sym.Receiver)
		if implType == "" {
			return false
		}
		if qualifier == implType {
			return true
		}
		if suffix := "::" + implType; strings.HasSuffix(qualifier, suffix) {
			module := strings.TrimSuffix(qualifier, suffix)
			return rustModulePathMatches(module, sym)
		}
		return false
	}
	return rustModulePathMatches(qualifier, sym)
}

func rustModulePathMatches(qualifier string, sym *parser.Symbol) bool {
	qualifier = strings.TrimPrefix(qualifier, "crate::")
	if qualifier == "" {
		return false
	}
	for _, module := range rustSymbolModulePaths(sym) {
		if qualifier == module {
			return true
		}
	}
	return false
}

func rustSymbolModulePaths(sym *parser.Symbol) []string {
	var paths []string
	stem := strings.TrimSuffix(filepath.Base(sym.File), filepath.Ext(sym.File))
	fileModule := stem != "" && stem != "main" && stem != "lib" && stem != "mod"
	if sym.Module != "" {
		paths = append(paths, sym.Module)
		if fileModule {
			paths = append(paths, stem+"::"+sym.Module)
		}
		return paths
	}
	if fileModule {
		paths = append(paths, stem)
	}
	return paths
}

// genericAdmit applies the receiver rule shared by languages without a
// language-specific resolver: an unknown value receiver may bind only a
// repo-wide unique, non-stdlib method/function name. Instance and type/class
// receivers carry their own evidence and stay exact.
func genericAdmit(cs *parser.CallSite, sym *parser.Symbol, byName map[string][]*parser.Symbol) bool {
	if cs.Receiver == "" {
		return true
	}
	switch cs.Receiver {
	case "self", "this", "cls":
		return true
	}
	if sym.Receiver != "" && sym.Receiver == cs.Receiver {
		return true
	}
	if unknownReceiverProximityAdmit(cs, sym, byName) {
		return true
	}
	return len(byName[cs.Name]) == 1 && !gocodescip.IsStdlibMethod(cs.Name)
}

// unknownReceiverProximityAdmit is the shared typeless proximity rule for a
// value receiver whose type is unknown: keep a same-file candidate, else the
// single candidate in the caller's directory. Known builtin methods stay
// unresolved because the receiver's own type is the overwhelming likelihood.
func unknownReceiverProximityAdmit(cs *parser.CallSite, sym *parser.Symbol, byName map[string][]*parser.Symbol) bool {
	if cs.Receiver == "" || gocodescip.IsStdlibMethod(cs.Name) {
		return false
	}
	switch cs.Receiver {
	case "self", "this", "cls":
		return false
	}
	if sym.File == cs.File {
		return true
	}
	dir := filepath.Dir(cs.File)
	if filepath.Dir(sym.File) != dir {
		return false
	}
	count := 0
	for _, candidate := range byName[cs.Name] {
		if isFuncOrMethod(candidate) && filepath.Dir(candidate.File) == dir {
			count++
		}
	}
	return count == 1
}

// genericHeuristic reports whether a generic-tier binding is only a name
// match. Bare same-file calls and receiver-evidence calls are exact;
// everything else is heuristic.
func genericHeuristic(cs *parser.CallSite, sym *parser.Symbol) bool {
	if cs.Receiver == "" {
		return sym.File != cs.File
	}
	switch cs.Receiver {
	case "self", "this", "cls":
		return false
	}
	return sym.Receiver == "" || sym.Receiver != cs.Receiver
}

func findResolutionWhere(symbols []*parser.Symbol, name string, admit func(*parser.Symbol) (bool, bool)) callResolution {
	for _, sym := range symbols {
		if sym.Name != name {
			continue
		}
		if ok, heuristic := admit(sym); ok {
			return callResolution{sym: sym, heuristic: heuristic}
		}
	}
	return callResolution{}
}

// productionTestEdgeBlocked reports the cross-file test boundary violation:
// a production caller must never acquire a test helper by name alone. Import
// evidence keeps the edge in every language that carries it at this tier.
// Languages without import evidence keep a repo-wide unique name as heuristic
// instead of dropping a real edge the typeless tier cannot disprove.
func productionTestEdgeBlocked(cs *parser.CallSite, callee *parser.Symbol, gr *goResolver, py *pyResolver, ts *tsResolver, byName map[string][]*parser.Symbol) bool {
	if callee == nil || callgraphTestFile(cs.File) || !callgraphTestFile(callee.File) {
		return false
	}
	if productionTestImportEvidence(cs, callee, gr, py, ts) {
		return false
	}
	lang := parser.DetectLanguageFromPath(cs.File)
	return productionTestImportEvidenceKnown(lang) || len(byName[cs.Name]) != 1
}

// productionTestEdgeHeuristic reports whether a surviving production-to-test
// edge is only a typeless unique-name guess. Explicit import evidence stays
// exact; the no-import-evidence fallback does not.
func productionTestEdgeHeuristic(cs *parser.CallSite, callee *parser.Symbol, gr *goResolver, py *pyResolver, ts *tsResolver, byName map[string][]*parser.Symbol) bool {
	if callee == nil || callgraphTestFile(cs.File) || !callgraphTestFile(callee.File) {
		return false
	}
	if productionTestImportEvidence(cs, callee, gr, py, ts) {
		return false
	}
	lang := parser.DetectLanguageFromPath(cs.File)
	return !productionTestImportEvidenceKnown(lang) && len(byName[cs.Name]) == 1
}

func productionTestImportEvidence(cs *parser.CallSite, callee *parser.Symbol, gr *goResolver, py *pyResolver, ts *tsResolver) bool {
	switch lang := parser.DetectLanguageFromPath(cs.File); {
	case lang == langGo:
		return gr.importsSymbolPackage(cs, callee)
	case lang == langPython:
		return py.importsSymbolModule(cs, callee)
	case isECMAScriptLanguage(lang):
		return ts.importsSymbolModule(cs, callee)
	}
	return false
}

func productionTestImportEvidenceKnown(lang string) bool {
	return lang == langGo || lang == langPython || isECMAScriptLanguage(lang)
}

// callgraphTestFile reuses the shared test-file predicate with one Go carveout:
// its Python-style `test_` prefix must not mark production Go files such as
// test_execution.go as test-only code. Go test directories and `_test.go`
// keep the shared meaning.
func callgraphTestFile(path string) bool {
	base := filepath.Base(path)
	if filepath.Ext(path) == ".go" && strings.HasPrefix(base, "test_") && !strings.HasSuffix(base, "_test.go") {
		// Keep the shared directory rule while ignoring the Python-style prefix:
		// a neutral basename in the same directory is test code only when the
		// directory itself is.
		neutral := filepath.Join(filepath.Dir(path), "probe.go")
		return langutil.IsTestFile(neutral)
	}
	return langutil.IsTestFile(path)
}

func isFuncOrMethod(sym *parser.Symbol) bool {
	return sym.Kind == parser.KindFunction || sym.Kind == parser.KindMethod
}

// findByNameWhere returns the first symbol called name that satisfies ok.
func findByNameWhere(symbols []*parser.Symbol, name string, ok func(*parser.Symbol) bool) *parser.Symbol {
	for _, sym := range symbols {
		if sym.Name == name && ok(sym) {
			return sym
		}
	}
	return nil
}
