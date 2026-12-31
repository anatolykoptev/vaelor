package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// TestMetricOpts_AllSetSharedNamespace walks every non-test Go file and
// requires each prometheus *Opts literal to take its namespace from
// metricsns.Namespace with a bare Name. Gather cannot see a *Vec that has no
// series yet, so this closes that gap from the real source. The same walk
// also flags prometheus.NewDesc calls whose first argument is a bare string
// literal instead of prometheus.BuildFQName(metricsns.Namespace, ...) —
// NewDesc takes a fully-qualified name string, so it bypasses the Opts
// fields entirely (oxcodes_metrics.go).
func TestMetricOpts_AllSetSharedNamespace(t *testing.T) {
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	checked := 0
	descChecked := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".git", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok &&
					sel.Sel.Name == "NewDesc" && isIdent(sel.X, "prometheus") && len(call.Args) > 0 {
					descChecked++
					fq, ok := call.Args[0].(*ast.CallExpr)
					if !ok {
						t.Errorf("%s: prometheus.NewDesc first argument is not a prometheus.BuildFQName(metricsns.Namespace, ...) call", fset.Position(call.Pos()))
						return true
					}
					fqsel, ok := fq.Fun.(*ast.SelectorExpr)
					if !ok || fqsel.Sel.Name != "BuildFQName" || !isIdent(fqsel.X, "prometheus") {
						t.Errorf("%s: prometheus.NewDesc first argument is not a prometheus.BuildFQName(metricsns.Namespace, ...) call", fset.Position(call.Pos()))
						return true
					}
					if len(fq.Args) == 0 {
						t.Errorf("%s: prometheus.BuildFQName call has no arguments; first must be metricsns.Namespace", fset.Position(call.Pos()))
						return true
					}
					nssel, ok := fq.Args[0].(*ast.SelectorExpr)
					if !ok || nssel.Sel.Name != "Namespace" || !isIdent(nssel.X, "metricsns") {
						t.Errorf("%s: prometheus.BuildFQName first argument is not metricsns.Namespace", fset.Position(call.Pos()))
					}
				}
				return true
			}
			cl, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			sel, ok := cl.Type.(*ast.SelectorExpr)
			if !ok || !strings.HasSuffix(sel.Sel.Name, "Opts") {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "prometheus" {
				return true
			}
			var hasName, hasNS bool
			for _, el := range cl.Elts {
				kv, ok := el.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, _ := kv.Key.(*ast.Ident)
				if key == nil {
					continue
				}
				switch key.Name {
				case "Name":
					hasName = true
					if lit, ok := kv.Value.(*ast.BasicLit); ok &&
						(strings.Contains(lit.Value, "gocode_") || strings.Contains(lit.Value, "vaelor_")) {
						t.Errorf("%s: Name %s spells the namespace; use metricsns.Namespace + a bare name", fset.Position(kv.Pos()), lit.Value)
					}
				case "Namespace":
					if s, ok := kv.Value.(*ast.SelectorExpr); ok && s.Sel.Name == "Namespace" && isIdent(s.X, "metricsns") {
						hasNS = true
					}
				}
			}
			if hasName {
				checked++
				if !hasNS {
					t.Errorf("%s: prometheus.%s without Namespace: metricsns.Namespace", fset.Position(cl.Pos()), sel.Sel.Name)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 50 {
		t.Fatalf("only %d metric opts found; walk is broken or the test is vacuous", checked)
	}
	if descChecked < 7 {
		t.Fatalf("only %d prometheus.NewDesc calls found; walk is broken or the test is vacuous", descChecked)
	}
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}
