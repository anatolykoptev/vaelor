package callgraph

import (
	goast "go/ast"
	goparser "go/parser"
	"go/token"
	"path/filepath"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

// goParsedFile is a fully parsed Go source file (declarations and bodies), read
// on demand for typed-field method resolution. A nil entry in goResolver.asts
// records an unreadable file.
type goParsedFile struct {
	fset *token.FileSet
	file *goast.File
}

func (g *goResolver) parsed(file string) *goParsedFile {
	if pf, ok := g.asts[file]; ok {
		return pf
	}
	var pf *goParsedFile
	if src, ok := g.sourcePrefix(file, maxFileBytes); ok {
		fset := token.NewFileSet()
		// A truncated or syntactically broken file still yields a usable partial
		// tree; only a nil tree is unreadable.
		if f, _ := goparser.ParseFile(fset, "", src, goparser.SkipObjectResolution); f != nil {
			pf = &goParsedFile{fset: fset, file: f}
		}
	}
	g.asts[file] = pf
	return pf
}

// resolveFieldMethod resolves `base.field.Name(...)` where base is the
// receiver or a parameter of the enclosing function, field is a struct field
// of base's declared type, and the field's declared type has a method Name.
// This is the tree-sitter tier's stand-in for go/types field typing: the call
// site's qualifier ("field") alone cannot tell the production method from a
// same-named method of a test double.
//
// It answers only when every step is read straight from declarations; any gap
// (unknown base, shadowed name, embedded or generic type, interface field,
// ambiguous package) returns nil and the caller falls back to name matching.
func (g *goResolver) resolveFieldMethod(cs *parser.CallSite) *parser.Symbol {
	pf := g.parsed(cs.File)
	if pf == nil {
		return nil
	}
	var hit *parser.Symbol
	conflict := false
	for _, m := range fieldCallsOnLine(pf, cs) {
		sym := g.fieldMethodTarget(cs, pf, m)
		if sym == nil || (hit != nil && hit != sym) {
			conflict = true
			continue
		}
		hit = sym
	}
	if conflict {
		return nil
	}
	return hit
}

// fieldCall is one `base.field.name` selector on the call site's line, with the
// function that encloses it.
type fieldCall struct {
	fn   *goast.FuncDecl
	base *goast.Ident
}

// fieldCallsOnLine returns every selector `X.<cs.Receiver>.<cs.Name>` whose
// method name sits on cs.Line and whose X is a plain identifier.
func fieldCallsOnLine(pf *goParsedFile, cs *parser.CallSite) []fieldCall {
	var out []fieldCall
	for _, decl := range pf.file.Decls {
		fn, ok := decl.(*goast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		if pf.fset.Position(fn.Pos()).Line > int(cs.Line) || pf.fset.Position(fn.End()).Line < int(cs.Line) {
			continue
		}
		goast.Inspect(fn.Body, func(n goast.Node) bool {
			sel, ok := n.(*goast.SelectorExpr)
			if !ok || sel.Sel.Name != cs.Name || pf.fset.Position(sel.Sel.Pos()).Line != int(cs.Line) {
				return true
			}
			inner, ok := sel.X.(*goast.SelectorExpr)
			if !ok || inner.Sel.Name != cs.Receiver {
				return true
			}
			if base, ok := inner.X.(*goast.Ident); ok {
				out = append(out, fieldCall{fn: fn, base: base})
			}
			return true
		})
	}
	return out
}

func (g *goResolver) fieldMethodTarget(cs *parser.CallSite, pf *goParsedFile, fc fieldCall) *parser.Symbol {
	baseType := declaredIdentType(fc.fn, fc.base.Name)
	if baseType == nil {
		return nil
	}
	structSym := g.namedStruct(cs.File, baseType)
	if structSym == nil {
		return nil
	}
	fieldType := structFieldType(g.parsed(structSym.File), structSym.Name, cs.Receiver)
	if fieldType == nil {
		return nil
	}
	return g.methodOfNamedType(structSym.File, fieldType, cs.Name)
}

// declaredIdentType returns the type expression the receiver or a parameter
// called name was declared with, or nil when name is not one of them or is
// re-declared anywhere in the function (shadowing makes the type unknowable
// without scope tracking).
func declaredIdentType(fn *goast.FuncDecl, name string) goast.Expr {
	var typ goast.Expr
	collect := func(fl *goast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			for _, n := range f.Names {
				if n.Name == name {
					typ = f.Type
				}
			}
		}
	}
	collect(fn.Recv)
	collect(fn.Type.Params)
	if typ == nil || redeclares(fn.Body, name) {
		return nil
	}
	return typ
}

// redeclares reports whether body binds name anew (`:=`, var, range, closure
// parameter).
func redeclares(body *goast.BlockStmt, name string) bool {
	found := false
	goast.Inspect(body, func(n goast.Node) bool {
		for _, id := range boundIdents(n) {
			if id.Name == name {
				found = true
			}
		}
		return !found
	})
	return found
}

// boundIdents lists the identifiers n declares, if n is a declaring node.
func boundIdents(n goast.Node) []*goast.Ident {
	var exprs []goast.Expr
	switch v := n.(type) {
	case *goast.AssignStmt:
		if v.Tok == token.DEFINE {
			exprs = v.Lhs
		}
	case *goast.RangeStmt:
		if v.Tok == token.DEFINE {
			exprs = []goast.Expr{v.Key, v.Value}
		}
	case *goast.ValueSpec:
		return v.Names
	case *goast.FuncLit:
		var ids []*goast.Ident
		for _, f := range v.Type.Params.List {
			ids = append(ids, f.Names...)
		}
		return ids
	}
	var ids []*goast.Ident
	for _, e := range exprs {
		if id, ok := e.(*goast.Ident); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

// namedType unwraps `*T`, `(T)` and returns the identifier T and the package
// qualifier ("" for a type of the file's own package). Generic instantiations
// and non-named types report ok=false.
func namedType(e goast.Expr) (pkg, name string, ok bool) {
	for {
		switch v := e.(type) {
		case *goast.StarExpr:
			e = v.X
		case *goast.ParenExpr:
			e = v.X
		case *goast.Ident:
			return "", v.Name, true
		case *goast.SelectorExpr:
			if id, isID := v.X.(*goast.Ident); isID {
				return id.Name, v.Sel.Name, true
			}
			return "", "", false
		default:
			return "", "", false
		}
	}
}

// namedStruct finds the repo struct symbol the type expression names, as seen
// from file.
func (g *goResolver) namedStruct(file string, typ goast.Expr) *parser.Symbol {
	pkg, name, ok := namedType(typ)
	if !ok {
		return nil
	}
	if sym := g.uniqueNamedType(file, pkg, name); sym != nil && sym.Kind == parser.KindStruct {
		return sym
	}
	return nil
}

// typeSymbols indexes the repo's Go type declarations by name (byName holds only
// functions and methods). Built once, on first typed-field lookup.
func (g *goResolver) typeSymbols() map[string][]*parser.Symbol {
	if g.types != nil {
		return g.types
	}
	g.types = map[string][]*parser.Symbol{}
	for _, syms := range g.byFile {
		for _, sym := range syms {
			if sym.Language != langGo {
				continue
			}
			switch sym.Kind {
			case parser.KindStruct, parser.KindInterface, parser.KindType:
				g.types[sym.Name] = append(g.types[sym.Name], sym)
			}
		}
	}
	return g.types
}

// uniqueNamedType resolves a (possibly package-qualified) type name used in
// file to the single repo symbol declaring it, nil when none or ambiguous.
func (g *goResolver) uniqueNamedType(file, pkg, name string) *parser.Symbol {
	callSite := &parser.CallSite{File: file}
	var scope *goFileScope
	if pkg != "" {
		if scope = g.scope(file); scope == nil {
			return nil
		}
	}
	best := 0
	ambiguous := false
	var hit *parser.Symbol
	for _, sym := range g.typeSymbols()[name] {
		score := 1
		if pkg == "" {
			if !g.samePackage(callSite, sym) {
				continue
			}
		} else if g.samePackage(callSite, sym) {
			continue
		} else if score = g.importNameScore(scope, sym, pkg); score == 0 {
			continue
		}
		switch {
		case score > best:
			best, hit, ambiguous = score, sym, false
		case score == best && hit != sym:
			ambiguous = true
		}
	}
	if ambiguous {
		return nil
	}
	return hit
}

// structFieldType returns the declared type of the named (non-embedded) field of
// struct typeName in pf, nil when absent.
func structFieldType(pf *goParsedFile, typeName, field string) goast.Expr {
	return fieldTypeOf(structDeclType(pf, typeName), field)
}

func structDeclType(pf *goParsedFile, typeName string) goast.Expr {
	if pf == nil {
		return nil
	}
	for _, decl := range pf.file.Decls {
		gd, ok := decl.(*goast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			if ts, ok := spec.(*goast.TypeSpec); ok && ts.Name.Name == typeName {
				return ts.Type
			}
		}
	}
	return nil
}

func fieldTypeOf(typ goast.Expr, field string) goast.Expr {
	st, ok := typ.(*goast.StructType)
	if !ok {
		return nil
	}
	for _, f := range st.Fields.List {
		for _, n := range f.Names {
			if n.Name == field {
				return f.Type
			}
		}
	}
	return nil
}

// methodOfNamedType returns the repo method called name whose receiver is the
// type fieldType names inside the file that declares the struct.
func (g *goResolver) methodOfNamedType(structFile string, fieldType goast.Expr, name string) *parser.Symbol {
	pkg, typeName, ok := namedType(fieldType)
	if !ok {
		return nil
	}
	owner := g.uniqueNamedType(structFile, pkg, typeName)
	if owner == nil || owner.Kind != parser.KindStruct {
		return nil
	}
	var hit *parser.Symbol
	for _, sym := range g.byName[name] {
		if sym.Kind != parser.KindMethod || sym.Receiver != owner.Name ||
			filepath.Dir(sym.File) != filepath.Dir(owner.File) || g.pkgName(sym.File) != g.pkgName(owner.File) {
			continue
		}
		if hit != nil {
			return nil
		}
		hit = sym
	}
	return hit
}

// supportsMethod checks the receiver at the selector, not just the spelling
// of its final identifier. Values inferred from other calls need go/types.
func (g *goResolver) supportsMethod(cs *parser.CallSite, callee *parser.Symbol) bool {
	pf := g.parsed(cs.File)
	if pf == nil || cs.Receiver == "" {
		return false
	}
	for _, decl := range pf.file.Decls {
		fn, ok := decl.(*goast.FuncDecl)
		if !ok || fn.Body == nil || pf.fset.Position(fn.Pos()).Line > int(cs.Line) ||
			pf.fset.Position(fn.End()).Line < int(cs.Line) {
			continue
		}
		var matched, conflict bool
		goast.Inspect(fn.Body, func(node goast.Node) bool {
			sel, ok := node.(*goast.SelectorExpr)
			if !ok || sel.Sel.Name != cs.Name || pf.fset.Position(sel.Sel.Pos()).Line != int(cs.Line) {
				return true
			}
			switch x := sel.X.(type) {
			case *goast.Ident:
				if x.Name == cs.Receiver {
					matched = true
					typ := declaredIdentType(fn, x.Name)
					conflict = conflict || typ == nil || !g.hasMethod(cs.File, typ, callee)
				}
			case *goast.SelectorExpr:
				if x.Sel.Name == cs.Receiver {
					matched = true
					conflict = conflict || g.resolveFieldMethod(cs) != callee
				}
			}
			return !conflict
		})
		if matched {
			return !conflict
		}
	}
	return false
}

// Also recognize a method promoted from a single directly embedded type.
func (g *goResolver) hasMethod(file string, typ goast.Expr, callee *parser.Symbol) bool {
	if direct := g.methodOfNamedType(file, typ, callee.Name); direct != nil {
		return direct == callee
	}
	owner := g.namedStruct(file, typ)
	if owner == nil {
		return false
	}
	st, ok := structDeclType(g.parsed(owner.File), owner.Name).(*goast.StructType)
	if !ok {
		return false
	}
	var embedded goast.Expr
	for _, field := range st.Fields.List {
		if len(field.Names) != 0 {
			continue
		}
		if embedded != nil {
			return false
		}
		embedded = field.Type
	}
	return embedded != nil && g.methodOfNamedType(owner.File, embedded, callee.Name) == callee
}
