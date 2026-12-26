package goanalysis

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"
)

// MethodDecl locates a method declaration in the loaded packages.
type MethodDecl struct {
	Name string
	File string // absolute path
	Line uint32
}

type typePair struct{ src, dst types.Type }

// externalMethods collects the loaded methods that satisfy an interface method
// declared outside the loaded packages, for every concrete value the source
// converts to such an interface or registers via wrappedOptions. Code outside the repository can call them, so
// they need no in-repository call site.
type externalMethods struct {
	local map[string]bool // import paths of the loaded packages
	pairs map[typePair]bool
	seen  map[MethodDecl]bool
	decls []MethodDecl
}

// conversionWalker visits one package's files for externalMethods.
type conversionWalker struct {
	*externalMethods
	info *types.Info
	fset *token.FileSet
}

// collectExternalMethods needs types.Info.Types, so it must run before
// releaseUnreadTypeInfo. Its cost follows the conversions written in the source,
// not the number of types times the number of dependency interfaces.
func collectExternalMethods(pkgs []*packages.Package) []MethodDecl {
	em := &externalMethods{
		local: make(map[string]bool, len(pkgs)),
		pairs: make(map[typePair]bool),
		seen:  make(map[MethodDecl]bool),
	}
	for _, pkg := range pkgs {
		if pkg.Types != nil {
			em.local[pkg.Types.Path()] = true
		}
	}
	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil || isSyntheticTestMain(pkg) {
			continue
		}
		w := conversionWalker{externalMethods: em, info: pkg.TypesInfo, fset: pkg.Fset}
		for _, file := range pkg.Syntax {
			// A variant's other files are the base package's, walked there.
			if isTestVariant(pkg) && !strings.HasSuffix(posFile(pkg.Fset, file.Pos()), "_test.go") {
				continue
			}
			ast.Inspect(file, w.visit)
		}
	}
	return em.decls
}

func (w conversionWalker) visit(n ast.Node) bool {
	switch n := n.(type) {
	case *ast.CallExpr:
		w.call(n)
	case *ast.AssignStmt:
		w.assign(n.Rhs, func(i int) types.Type {
			if i >= len(n.Lhs) {
				return nil
			}
			return w.info.TypeOf(n.Lhs[i])
		})
	case *ast.ValueSpec:
		if n.Type != nil {
			w.assign(n.Values, func(int) types.Type { return w.info.TypeOf(n.Type) })
		}
	case *ast.CompositeLit:
		w.composite(n)
	case *ast.SendStmt:
		if t := w.info.TypeOf(n.Chan); t != nil {
			if ch, ok := t.Underlying().(*types.Chan); ok {
				w.convert(w.info.TypeOf(n.Value), ch.Elem())
			}
		}
	case *ast.FuncDecl:
		w.returns(n.Body, w.info.TypeOf(n.Name))
	case *ast.FuncLit:
		w.returns(n.Body, w.info.TypeOf(n))
	}
	return true
}

// call handles T(x) conversions and arguments passed to parameters, builtins
// included (go/types records a call-specific signature for append).
func (w conversionWalker) call(call *ast.CallExpr) {
	fun := w.info.Types[call.Fun]
	if fun.Type == nil {
		return
	}
	if fun.IsType() {
		w.assign(call.Args, func(int) types.Type { return fun.Type })
		return
	}
	sig, ok := fun.Type.Underlying().(*types.Signature)
	if !ok {
		return
	}
	if sig.Variadic() && sig.Params().Len() == 1 {
		w.wrappedOptions(call, sig.Params().At(0).Type())
	}
	param := tupleTypes(sig.Params())
	last := sig.Params().Len() - 1
	w.assign(call.Args, func(i int) types.Type {
		if !sig.Variadic() || i < last || call.Ellipsis.IsValid() {
			return param(i)
		}
		if rest, ok := param(last).Underlying().(*types.Slice); ok {
			return rest.Elem()
		}
		return nil
	})
}

// returns handles the return statements of one function body; nested literals
// have their own signature and are visited separately.
func (w conversionWalker) returns(body *ast.BlockStmt, fn types.Type) {
	sig, ok := fn.(*types.Signature)
	if !ok || body == nil {
		return
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			w.assign(n.Results, tupleTypes(sig.Results()))
		}
		return true
	})
}

func (w conversionWalker) composite(lit *ast.CompositeLit) {
	t := w.info.TypeOf(lit)
	if t == nil {
		return
	}
	if ptr, ok := t.Underlying().(*types.Pointer); ok {
		t = ptr.Elem() // elided &T{} element
	}
	switch t := t.Underlying().(type) {
	case *types.Struct:
		w.structFields(lit.Elts, t)
	case *types.Slice:
		w.elements(lit.Elts, nil, t.Elem())
	case *types.Array:
		w.elements(lit.Elts, nil, t.Elem())
	case *types.Map:
		w.elements(lit.Elts, t.Key(), t.Elem())
	}
}

func (w conversionWalker) structFields(elts []ast.Expr, st *types.Struct) {
	for i, elt := range elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			w.convert(w.info.TypeOf(kv.Value), w.info.TypeOf(kv.Key))
		} else if i < st.NumFields() {
			w.convert(w.info.TypeOf(elt), st.Field(i).Type())
		}
	}
}

func (w conversionWalker) elements(elts []ast.Expr, key, elem types.Type) {
	for _, elt := range elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			w.convert(w.info.TypeOf(kv.Key), key)
			elt = kv.Value
		}
		w.convert(w.info.TypeOf(elt), elem)
	}
}

// assign converts each value to the destination type of its position, spreading
// a single multi-value expression.
func (w conversionWalker) assign(values []ast.Expr, dst func(int) types.Type) {
	if len(values) == 1 {
		if tuple, ok := w.info.TypeOf(values[0]).(*types.Tuple); ok {
			for i := range tuple.Len() {
				w.convert(tuple.At(i).Type(), dst(i))
			}
			return
		}
	}
	for i, v := range values {
		w.convert(w.info.TypeOf(v), dst(i))
	}
}

// convert records src's methods when a concrete src becomes an interface dst.
func (w conversionWalker) convert(src, dst types.Type) {
	if src == nil || dst == nil || types.IsInterface(src) || !types.IsInterface(dst) {
		return
	}
	if _, ok := types.Unalias(dst).(*types.TypeParam); ok {
		return // a constraint, not an interface value
	}
	pair := typePair{src, dst}
	if w.pairs[pair] {
		return
	}
	w.pairs[pair] = true
	iface, ok := dst.Underlying().(*types.Interface)
	if !ok || !types.AssignableTo(src, dst) { // ill-typed source
		return
	}
	for i := range iface.NumMethods() {
		w.record(src, iface.Method(i))
	}
}

// record adds src's implementation of the interface method want, if want is
// declared outside the loaded packages and the implementation inside them.
func (w conversionWalker) record(src types.Type, want *types.Func) {
	if w.isLocal(want) {
		return
	}
	obj, _, _ := types.LookupFieldOrMethod(src, true, want.Pkg(), want.Name())
	fn, ok := obj.(*types.Func)
	if !ok || !w.isLocal(fn) || isInterfaceMethod(fn) {
		return
	}
	decl := MethodDecl{Name: fn.Name(), File: posFile(w.fset, fn.Pos()), Line: posLine(w.fset, fn.Pos())}
	if !w.seen[decl] {
		w.seen[decl] = true
		w.decls = append(w.decls, decl)
	}
}

// isLocal reports whether fn is declared in a loaded package; error.Error has no
// package and is external.
func (em *externalMethods) isLocal(fn *types.Func) bool {
	return fn.Pkg() != nil && em.local[fn.Pkg().Path()]
}

// tupleTypes returns the type at a tuple position, nil past its end.
func tupleTypes(t *types.Tuple) func(int) types.Type {
	return func(i int) types.Type {
		if i >= t.Len() {
			return nil
		}
		return t.At(i).Type()
	}
}

// wrappedOptions recognizes pkg.WithWidgets(box(widget, priority)) where box
// erases the concrete type to any and the receiving package exports Widget.
// Require a typed option struct, the matching interface name and a full method
// set. This suggests a callback, not a proven call edge. Ordinary logging,
// passing an arbitrary any or merely implementing Widget is insufficient.
func (w conversionWalker) wrappedOptions(call *ast.CallExpr, options types.Type) {
	list, ok := options.Underlying().(*types.Slice)
	if !ok {
		return
	}
	if _, ok := list.Elem().Underlying().(*types.Struct); !ok {
		return
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || call.Ellipsis.IsValid() {
		return
	}
	name, ok := strings.CutPrefix(sel.Sel.Name, "With")
	if !ok || !strings.HasSuffix(name, "s") {
		return
	}
	fn, ok := w.info.Uses[sel.Sel].(*types.Func)
	if !ok || w.isLocal(fn) || fn.Pkg() == nil {
		return
	}
	typ, ok := fn.Pkg().Scope().Lookup(strings.TrimSuffix(name, "s")).(*types.TypeName)
	if !ok || !typ.Exported() || !types.IsInterface(typ.Type()) {
		return
	}
	for _, arg := range call.Args {
		if types.Identical(w.info.TypeOf(arg), list.Elem()) {
			w.wrappedOption(arg, typ.Type())
		}
	}
}

func (w conversionWalker) wrappedOption(arg ast.Expr, contract types.Type) {
	box, ok := arg.(*ast.CallExpr)
	if !ok || len(box.Args) == 0 {
		return
	}
	sig, ok := w.info.TypeOf(box.Fun).(*types.Signature)
	if !ok || sig.Params().Len() == 0 || sig.Results().Len() != 1 {
		return
	}
	first, ok := sig.Params().At(0).Type().Underlying().(*types.Interface)
	if !ok || !first.Empty() {
		return
	}
	st, ok := sig.Results().At(0).Type().Underlying().(*types.Struct)
	if !ok {
		return
	}
	for field := range st.Fields() {
		if types.Identical(field.Type(), first) {
			w.convert(w.info.TypeOf(box.Args[0]), contract)
			return
		}
	}
}
