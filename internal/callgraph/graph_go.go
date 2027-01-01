package callgraph

import (
	"go/ast"
	goparser "go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/fsutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	langGo = "go"

	// goHeaderLimit bounds how much of a Go file is read to find its package
	// clause and import block, which always sit at the top.
	goHeaderLimit = 64 << 10

	goTestPkgSuffix = "_test"
	goDotImport     = "."
	goBlankImport   = "_"
)

// goImport is one import spec of a file. alias is "" when the spec has none.
type goImport struct {
	alias string
	path  string
}

// goFileScope is what a Go file's header says about the names it can use.
type goFileScope struct {
	pkg     string // declared package clause name
	imports []goImport
}

// goResolver resolves Go call sites under Go's scoping rules. The generic
// resolver binds a site to a same-named symbol with no regard for what the
// syntax can denote, which for the heuristic argument-position / struct-literal
// captures (@call.argref, @call.argref_method) meant a LOCAL VARIABLE `f`
// passed as an argument bound to the repo's only method called `f`, and a field
// read `Run: p.Run` bound to the repo's only function called `Run`. Typed
// resolution does not cover those positions, and MergeCallGraphs appends every
// tree-sitter edge the typed pass did not produce, so the enhanced tier carried
// them too.
//
// The rules are language-spec facts, read from each file's own header (package
// clause + import specs, parsed with go/parser) rather than guessed from
// directory names:
//
//   - a bare identifier names a function of its OWN package (same directory AND
//     same package clause: `package x_test` is a different package from `x`,
//     which it reaches through an ordinary import of the same directory),
//     or an exported function of a dot-imported package; never a method;
//   - a qualified `x.Name` whose Name is a function must have x name an
//     imported package: the import's alias, else the imported package's
//     declared name (which differs from the directory base for `foo-go` or
//     `vx/v2`). A function of the caller's own package is never reachable
//     through a qualifier, so `p.Run` with p a value is not a call of Run;
//   - a method is reached through any value qualifier.
//
// When a file's header cannot be read (synthetic symbols, a refused file), the
// resolver falls back to directory-name matching. A missing edge beats a wrong
// edge (issue #793).
type goResolver struct {
	byFile, byDir, byName map[string][]*parser.Symbol
	scopes                map[string]*goFileScope     // nil value = unreadable
	types                 map[string][]*parser.Symbol // Go type symbols by name, built lazily
	asts                  map[string]*goParsedFile    // full parses for typed-field resolution; nil value = unreadable
	// sources holds the bytes the parse step already read, by file path. A file
	// found here is not opened again; any other file is read from disk through
	// readRepoFilePrefix (confined, regular files only), as before. Reusing the
	// parse step's bytes adds no read of a repo-controlled path and keeps the
	// header consistent with the symbols parsed from the same bytes.
	sources map[string][]byte
}

// readRepoFilePrefix is the disk read the resolver falls back to (fsutil's
// confined, regular-file-only read). It is a seam so a test can prove the
// parse step's bytes are used instead of reopening each file.
var readRepoFilePrefix atomic.Pointer[func(root, rel string, limit int64) ([]byte, error)]

func init() {
	fn := fsutil.ReadRepoFilePrefix
	readRepoFilePrefix.Store(&fn)
}

// sourcePrefix returns the first limit bytes of file: from the parse step's
// bytes when it has them, else from disk. ok is false when the file cannot be
// read.
func (g *goResolver) sourcePrefix(file string, limit int64) (src []byte, ok bool) {
	if raw, found := g.sources[file]; found {
		if int64(len(raw)) > limit {
			raw = raw[:limit]
		}
		return raw, true
	}
	src, err := (*readRepoFilePrefix.Load())(filepath.Dir(file), filepath.Base(file), limit)
	return src, err == nil
}

func newGoResolver(byFile, byDir, byName map[string][]*parser.Symbol, sources map[string][]byte) *goResolver {
	return &goResolver{
		byFile: byFile, byDir: byDir, byName: byName,
		scopes: map[string]*goFileScope{}, asts: map[string]*goParsedFile{},
		sources: sources,
	}
}

// scope returns the header scope of file, or nil when it cannot be read.
func (g *goResolver) scope(file string) *goFileScope {
	if sc, ok := g.scopes[file]; ok {
		return sc
	}
	sc := g.readScope(file)
	g.scopes[file] = sc
	return sc
}

func (g *goResolver) readScope(file string) *goFileScope {
	src, ok := g.sourcePrefix(file, goHeaderLimit)
	if !ok {
		return nil
	}
	if sc := parseGoScope(src); sc != nil {
		return sc
	}
	// The prefix may end before the package clause (a leading comment longer
	// than the header limit). Retry the header parse bounded by the source-size
	// limit; files that still fail stay unreadable.
	src, ok = g.sourcePrefix(file, maxFileBytes)
	if !ok {
		return nil
	}
	return parseGoScope(src)
}

// parseGoScope returns the file's header scope, or nil when the package clause
// is not reached (a truncated prefix or a genuinely unreadable header).
func parseGoScope(src []byte) *goFileScope {
	f, err := goparser.ParseFile(token.NewFileSet(), "", src, goparser.ImportsOnly)
	if f == nil || f.Name == nil || f.Name.Name == "" {
		_ = err
		return nil
	}
	sc := &goFileScope{pkg: f.Name.Name}
	for _, spec := range f.Imports {
		imp := goImport{path: unquoteImport(spec)}
		if spec.Name != nil {
			imp.alias = spec.Name.Name
		}
		sc.imports = append(sc.imports, imp)
	}
	return sc
}

func unquoteImport(spec *ast.ImportSpec) string {
	p, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return strings.Trim(spec.Path.Value, "\"`")
	}
	return p
}

// pkgName is the declared package name of file, "" when unknown.
func (g *goResolver) pkgName(file string) string {
	if sc := g.scope(file); sc != nil {
		return sc.pkg
	}
	return ""
}

// samePackage reports whether sym lives in the call site's own package: same
// directory and, when both headers are readable, the same package clause.
func (g *goResolver) samePackage(cs *parser.CallSite, sym *parser.Symbol) bool {
	if filepath.Dir(sym.File) != filepath.Dir(cs.File) {
		return false
	}
	a, b := g.pkgName(cs.File), g.pkgName(sym.File)
	return a == "" || b == "" || a == b
}

// samePackageFamily is samePackage widened to a package and its external test
// package (`x` / `x_test`, same directory). Used for METHODS reached through a
// value qualifier: without types the receiver's package is unknown, and a
// test of x calling `reg.Register(...)` on a value built from x targets x's
// method, not some other package's namesake.
func (g *goResolver) samePackageFamily(cs *parser.CallSite, sym *parser.Symbol) bool {
	if g.samePackage(cs, sym) {
		return true
	}
	if filepath.Dir(sym.File) != filepath.Dir(cs.File) {
		return false
	}
	a, b := g.pkgName(cs.File), g.pkgName(sym.File)
	return a == b+goTestPkgSuffix || b == a+goTestPkgSuffix
}

// methodCandidates counts the repo methods called name.
func (g *goResolver) methodCandidates(name string) int {
	n := 0
	for _, sym := range g.byName[name] {
		if sym.Kind == parser.KindMethod {
			n++
		}
	}
	return n
}

func (g *goResolver) resolve(cs *parser.CallSite) callResolution {
	callDir := filepath.Dir(cs.File)
	bare := cs.Receiver == ""

	// `h.field.Method()` with several same-named methods (a production type and
	// its test doubles): the field's declared type names the target, which the
	// name-only rules below cannot see (issue #835).
	if !bare && g.methodCandidates(cs.Name) > 1 {
		if sym := g.resolveFieldMethod(cs); sym != nil {
			return callResolution{sym: sym}
		}
	}

	// Same package: a bare identifier names a function, a qualified one a
	// method (its qualifier is a value).
	wantKind := parser.KindMethod
	if bare {
		wantKind = parser.KindFunction
	}
	inPackage := func(sym *parser.Symbol) bool {
		if sym.Kind != wantKind {
			return false
		}
		if bare {
			return g.samePackage(cs, sym)
		}
		return g.samePackageFamily(cs, sym)
	}
	if found := findByNameWhere(g.byFile[cs.File], cs.Name, inPackage); found != nil {
		return callResolution{sym: found, heuristic: !bare && cs.Receiver != found.Receiver}
	}
	if found := findByNameWhere(g.byDir[callDir], cs.Name, inPackage); found != nil {
		return callResolution{sym: found, heuristic: !bare && cs.Receiver != found.Receiver}
	}

	scope := g.scope(cs.File)
	if bare {
		return callResolution{sym: g.resolveDotImported(cs, scope)}
	}
	return g.resolveQualified(cs, scope)
}

// resolveDotImported resolves a bare identifier through `import . "pkg"`: the
// exported functions of the imported packages are in file scope. Within each
// dot-imported package the candidate with the longest import-path suffix wins;
// the name resolves only when exactly one package yields a non-ambiguous best.
func (g *goResolver) resolveDotImported(cs *parser.CallSite, scope *goFileScope) *parser.Symbol {
	if scope == nil || !isExported(cs.Name) {
		return nil
	}
	var hit *parser.Symbol
	for _, imp := range scope.imports {
		if imp.alias != goDotImport {
			continue
		}
		best := 0
		ambiguous := false
		var impHit *parser.Symbol
		for _, sym := range g.byName[cs.Name] {
			if sym.Kind != parser.KindFunction {
				continue
			}
			score := dirImportSuffixLen(filepath.Dir(sym.File), imp.path)
			if score == 0 {
				continue
			}
			switch {
			case score > best:
				best = score
				impHit = sym
				ambiguous = false
			case score == best && impHit != sym:
				ambiguous = true
			}
		}
		if ambiguous {
			return nil
		}
		if impHit == nil {
			continue
		}
		if hit != nil && hit != impHit {
			return nil
		}
		hit = impHit
	}
	return hit
}

// resolveQualified resolves `q.Name` to a function of an imported package, or
// to a method reached through the value q.
func (g *goResolver) resolveQualified(cs *parser.CallSite, scope *goFileScope) callResolution {
	callDir := filepath.Dir(cs.File)
	cands := g.byName[cs.Name]

	if scope != nil {
		best := 0
		ambiguous := false
		var hit *parser.Symbol
		for _, sym := range cands {
			if sym.Kind != parser.KindFunction || g.samePackage(cs, sym) {
				continue
			}
			score := g.importNameScore(scope, sym, cs.Receiver)
			if score == 0 {
				continue
			}
			switch {
			case score > best:
				best = score
				hit = sym
				ambiguous = false
			case score == best && hit != sym:
				ambiguous = true
			}
		}
		if hit != nil {
			if ambiguous {
				return callResolution{}
			}
			return callResolution{sym: hit}
		}
	}

	// Methods are reached through any value qualifier; without types the only
	// defensible binding is the repo-wide unique one in another package. A
	// package function is never bound without import evidence: the header
	// must name the package under the caller's qualifier.
	if len(cands) != 1 || filepath.Dir(cands[0].File) == callDir {
		return callResolution{}
	}
	sym := cands[0]
	if sym.Kind == parser.KindMethod {
		return callResolution{sym: sym, heuristic: true}
	}
	return callResolution{}
}

// importsSymbolPackage reports whether the calling file's header imports the
// package containing sym. Package functions must be reachable under the call's
// qualifier; methods may be reached through an imported type/value, so any
// non-blank import of their package is boundary evidence (the edge keeps its
// own heuristic flag when the receiver type is unknown).
func (g *goResolver) importsSymbolPackage(cs *parser.CallSite, sym *parser.Symbol) bool {
	scope := g.scope(cs.File)
	if scope == nil {
		return false
	}
	dir := filepath.Dir(sym.File)
	if sym.Kind == parser.KindFunction {
		if cs.Receiver != "" {
			return g.importNameScore(scope, sym, cs.Receiver) > 0
		}
		for _, imp := range scope.imports {
			if imp.alias == goDotImport && dirImportSuffixLen(dir, imp.path) > 0 {
				return true
			}
		}
		return false
	}
	for _, imp := range scope.imports {
		if imp.alias == goBlankImport {
			continue
		}
		if dirImportSuffixLen(dir, imp.path) > 0 {
			return true
		}
	}
	return false
}

// importNameScore returns the longest import-path suffix by which scope
// imports sym's package under the name q: the spec's alias, else the package's
// declared name. Zero means no import names it.
func (g *goResolver) importNameScore(scope *goFileScope, sym *parser.Symbol, q string) int {
	dir := filepath.Dir(sym.File)
	declared := g.pkgName(sym.File)
	if declared == "" {
		declared = filepath.Base(dir)
	}
	best := 0
	for _, imp := range scope.imports {
		if imp.alias == goDotImport || imp.alias == goBlankImport {
			continue
		}
		name := imp.alias
		if name == "" {
			name = declared
		}
		if name != q {
			continue
		}
		if score := dirImportSuffixLen(dir, imp.path); score > best {
			best = score
		}
	}
	return best
}

// dirImportSuffixLen returns how many trailing path elements dir and
// importPath share. The module prefix is not known here, so callers compare
// this length across candidate directories and prefer the longest match — the
// longest shared suffix is treated as identity. That means a coincidental
// suffix can bind the wrong package: with import "github.com/foo/bar/util"
// and in-repo directories bar/util and other/util, bar/util wins even if the
// import actually refers to an external module. Accepted spec-inherent
// limitation of typeless resolution (see issue #1063); tightening it would
// require tying the score to the module path.
func dirImportSuffixLen(dir, importPath string) int {
	d := strings.Split(filepath.ToSlash(dir), "/")
	p := strings.Split(importPath, "/")
	n := 0
	for i, j := len(d)-1, len(p)-1; i >= 0 && j >= 0 && d[i] == p[j]; i, j = i-1, j-1 {
		n++
	}
	return n
}

func isExported(name string) bool {
	r, _ := utf8.DecodeRuneInString(name)
	return unicode.IsUpper(r)
}
