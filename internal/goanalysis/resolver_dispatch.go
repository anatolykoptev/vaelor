package goanalysis

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// resolveFuncOrAlias returns the *types.Func denoted by obj — either
// directly (obj is already a *types.Func) or through the func-value-alias
// shape-class (obj is a *types.Var with a recorded single-static-initializer
// alias in aliases). The second return reports whether the alias path was
// used, so callers bump the burn-in counter only on that path, not on every
// direct-func resolution.
func resolveFuncOrAlias(obj types.Object, aliases funcValueAliases) (fn *types.Func, viaAlias bool) {
	if fn, ok := obj.(*types.Func); ok {
		return fn, false
	}
	v, ok := obj.(*types.Var)
	if !ok {
		return nil, false
	}
	fn, ok = aliases[v]
	if !ok {
		return nil, false
	}
	return fn, true
}

func resolveIdent(info *types.Info, fset *token.FileSet, id *ast.Ident, callerName, callerFile string, callerLine, callLine uint32, aliases funcValueAliases) []TypedEdge {
	obj, ok := info.Uses[id]
	if !ok {
		return nil
	}
	fn, viaAlias := resolveFuncOrAlias(obj, aliases)
	if fn == nil {
		return nil
	}
	if viaAlias {
		funcValueAliasEdgesTotal.Inc()
	}
	calleeFile := posFile(fset, fn.Pos())
	return []TypedEdge{{
		CallerName: callerName,
		CallerFile: callerFile,
		CallerLine: callerLine,
		CalleeName: fn.Name(),
		CalleeFile: calleeFile,
		CalleeLine: posLine(fset, fn.Pos()),
		CalleePkg:  fn.Pkg().Path(),
		Line:       callLine,
	}}
}

func resolveSelector(info *types.Info, fset *token.FileSet, pkg *packages.Package, sel *ast.SelectorExpr, callerName, callerFile string, callerLine, callLine uint32, concrete concreteTypes, aliases funcValueAliases) []TypedEdge {
	// Try method call via Selections.
	if selection, ok := info.Selections[sel]; ok {
		return resolveMethodSelection(info, fset, pkg, sel, selection, callerName, callerFile, callerLine, callLine, concrete)
	}

	// Qualified name (pkg.Func) via Uses, or pkg.varFuncAlias() via the same
	// func-value-alias shape-class resolveIdent uses for the bare-ident case.
	obj, ok := info.Uses[sel.Sel]
	if !ok {
		return nil
	}
	fn, viaAlias := resolveFuncOrAlias(obj, aliases)
	if fn == nil {
		return nil
	}
	if viaAlias {
		funcValueAliasEdgesTotal.Inc()
	}
	calleeFile := posFile(fset, fn.Pos())
	pkgPath := ""
	if fn.Pkg() != nil {
		pkgPath = fn.Pkg().Path()
	}
	return []TypedEdge{{
		CallerName: callerName,
		CallerFile: callerFile,
		CallerLine: callerLine,
		CalleeName: fn.Name(),
		CalleeFile: calleeFile,
		CalleeLine: posLine(fset, fn.Pos()),
		CalleePkg:  pkgPath,
		Line:       callLine,
	}}
}

func resolveMethodSelection(info *types.Info, fset *token.FileSet, pkg *packages.Package, sel *ast.SelectorExpr, selection *types.Selection, callerName, callerFile string, callerLine, callLine uint32, concrete concreteTypes) []TypedEdge {
	recv := selection.Recv()
	recvType := typeName(recv)
	fn, ok := selection.Obj().(*types.Func)
	if !ok {
		return nil // field access (Var), not a method call
	}
	calleeFile := posFile(fset, fn.Pos())
	pkgPath := ""
	if fn.Pkg() != nil {
		pkgPath = fn.Pkg().Path()
	}

	// Check if receiver is an interface — dispatch to concrete types.
	underlying := recv
	if ptr, ok := underlying.(*types.Pointer); ok {
		underlying = ptr.Elem()
	}
	if iface, ok := underlying.Underlying().(*types.Interface); ok {
		return resolveInterfaceDispatch(info, fset, pkg, sel, iface, fn.Name(), callerName, callerFile, callerLine, callLine, recvType, concrete)
	}

	// A method promoted from an embedded interface field (`type S struct{ Store }`,
	// `s.Save()`): the receiver is the struct, the callee an abstract interface
	// method, and the dynamic value behind the field is one of the interface's
	// implementers. Dispatch over the embedded field's own interface; with no
	// implementer with a concrete body in the set (the embedding struct itself
	// satisfies the interface through promotion, but is no callee) the baseline
	// edge below stands.
	if iface := embeddedInterface(selection); iface != nil {
		if edges := dispatchInterface(fset, iface, fn.Name(), callerName, callerFile, callerLine, callLine, recvType, concrete, true); len(edges) > 0 {
			return edges
		}
	}

	return []TypedEdge{{
		CallerName:   callerName,
		CallerFile:   callerFile,
		CallerLine:   callerLine,
		CalleeName:   fn.Name(),
		CalleeFile:   calleeFile,
		CalleeLine:   posLine(fset, fn.Pos()),
		CalleePkg:    pkgPath,
		ReceiverType: recvType,
		Line:         callLine,
	}}
}

// embeddedInterface returns the interface type of the embedded field that a
// promoted method call goes through: the type reached by following the
// selection's field path up to (not including) its last step, the method.
// It returns nil for a method declared on a non-interface type, for a direct
// (unpromoted) selection, and for anything the walk cannot follow exactly (a
// type parameter, a non-struct step) — the caller then keeps its baseline.
func embeddedInterface(selection *types.Selection) *types.Interface {
	path := selection.Index()
	if len(path) < 2 {
		return nil // not promoted
	}
	t := selection.Recv()
	for _, i := range path[:len(path)-1] {
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		st, ok := t.Underlying().(*types.Struct)
		if !ok || i >= st.NumFields() {
			return nil
		}
		t = st.Field(i).Type()
	}
	if _, ok := t.(*types.TypeParam); ok {
		return nil
	}
	iface, _ := t.Underlying().(*types.Interface)
	return iface
}

func resolveInterfaceDispatch(_ *types.Info, fset *token.FileSet, _ *packages.Package, _ *ast.SelectorExpr, iface *types.Interface, methodName, callerName, callerFile string, callerLine, callLine uint32, recvType string, concrete concreteTypes) []TypedEdge {
	return dispatchInterface(fset, iface, methodName, callerName, callerFile, callerLine, callLine, recvType, concrete, false)
}

// dispatchInterface emits one edge per implementer of iface. With concreteOnly,
// an implementer whose method is missing or only an interface declaration
// (a wrapper embedding the interface) is skipped and nothing is returned when
// no concrete implementer remains, so the caller keeps its own baseline.
func dispatchInterface(fset *token.FileSet, iface *types.Interface, methodName, callerName, callerFile string, callerLine, callLine uint32, recvType string, concrete concreteTypes, concreteOnly bool) []TypedEdge {
	impls := concrete.implementers(iface)
	if concreteOnly {
		impls = slices.DeleteFunc(slices.Clone(impls), func(impl *types.Named) bool {
			m := concrete.method(impl, methodName)
			return m == nil || isInterfaceMethod(m)
		})
	}
	if len(impls) == 0 && concreteOnly {
		return nil
	}
	if len(impls) == 0 {
		return []TypedEdge{{
			CallerName:   callerName,
			CallerFile:   callerFile,
			CallerLine:   callerLine,
			CalleeName:   methodName,
			ReceiverType: recvType,
			Line:         callLine,
			IsInterface:  true,
		}}
	}

	edges := make([]TypedEdge, 0, len(impls))
	// Implementers that share one promoted method (several types embedding the
	// same base) resolve to the same declaration: one edge, not one per type.
	type decl struct {
		file string
		line uint32
	}
	seen := make(map[decl]struct{}, len(impls))
	for _, impl := range impls {
		calleeFile := ""
		var calleeLine uint32
		pkgPath := ""
		// Promoted methods included: the declaration may be on an embedded type.
		if m := concrete.method(impl, methodName); m != nil {
			calleeFile = posFile(fset, m.Pos())
			calleeLine = posLine(fset, m.Pos())
			if m.Pkg() != nil {
				pkgPath = m.Pkg().Path()
			}
		}
		if calleeFile != "" {
			d := decl{calleeFile, calleeLine}
			if _, dup := seen[d]; dup {
				continue
			}
			seen[d] = struct{}{}
		}
		edges = append(edges, TypedEdge{
			CallerName:   callerName,
			CallerFile:   callerFile,
			CallerLine:   callerLine,
			CalleeName:   methodName,
			CalleeFile:   calleeFile,
			CalleeLine:   calleeLine,
			CalleePkg:    pkgPath,
			ReceiverType: typeName(impl),
			Line:         callLine,
			IsInterface:  true,
		})
	}
	return edges
}

// isInterfaceMethod reports whether m is declared on an interface (abstract),
// not on a concrete type.
func isInterfaceMethod(m *types.Func) bool {
	sig, ok := m.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	return isInterfaceReceiver(sig.Recv().Type())
}

// typeName returns a human-readable type name, stripping pointer indirection.
func typeName(t types.Type) string {
	switch v := t.(type) {
	case *types.Pointer:
		return typeName(v.Elem())
	case *types.Named:
		return v.Obj().Name()
	default:
		s := t.String()
		if idx := strings.LastIndex(s, "."); idx >= 0 {
			return s[idx+1:]
		}
		return s
	}
}

// posFile returns the absolute filename for a token position.
func posFile(fset *token.FileSet, pos token.Pos) string {
	if !pos.IsValid() {
		return ""
	}
	return fset.Position(pos).Filename
}

// posLine returns the 1-based line of a token position, 0 when invalid.
func posLine(fset *token.FileSet, pos token.Pos) uint32 {
	if !pos.IsValid() {
		return 0
	}
	return uint32(fset.Position(pos).Line) //nolint:gosec // line numbers are always positive
}
