package callgraph

import (
	"path/filepath"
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
type tsResolver struct{}

func newTSResolver() *tsResolver { return &tsResolver{} }

// resolveImport resolves a call whose binding comes from an ES import before
// the proximity tiers run. done is true whenever such evidence exists, even
// when no repository symbol matches: the import still excludes a same-directory
// namesake, so the typeless answer is no edge rather than a wrong edge.
func (t *tsResolver) resolveImport(cs *parser.CallSite, byName map[string][]*parser.Symbol) (resolution callResolution, done bool) {
	module := ""
	if cs.ReceiverModule != "" {
		module = cs.ReceiverModule
	} else if cs.Receiver == "" {
		var ok bool
		module, ok = cs.ImportNames[cs.Name]
		if !ok {
			return callResolution{}, false
		}
	} else {
		return callResolution{}, false
	}
	for _, sym := range byName[cs.Name] {
		if sym.Kind == parser.KindFunction && ecmaImportTargetsFile(cs.File, module, sym.File) {
			return callResolution{sym: sym}, true
		}
	}
	return callResolution{}, true
}

func isECMAScriptLanguage(lang string) bool {
	return lang == langTypeScript || lang == langJavaScript
}

func (t *tsResolver) admit(cs *parser.CallSite, sym *parser.Symbol, byName map[string][]*parser.Symbol) (bool, bool) {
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
