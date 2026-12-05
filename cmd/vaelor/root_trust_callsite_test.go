package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// TestInstallRootTrust_CalledFromRegisterTools gates the installRootTrust(cfg)
// CALL SITE in registerTools. TestInstallRootTrust_WiresGoEnv calls
// installRootTrust directly, so deleting `installRootTrust(cfg)` from
// registerTools keeps every test in this package green while trusted repos
// silently lose cgo and private-module credentials at runtime. Wiring tests of
// that kind cannot cover the call site by construction — this go/parser check
// is the gate: it fails unless the registerTools FuncDecl in register.go
// contains a CallExpr to installRootTrust.
//
// Mutation that must turn it RED: delete the `installRootTrust(cfg)` line in
// registerTools (register.go).
func TestInstallRootTrust_CalledFromRegisterTools(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "register.go", nil, 0)
	if err != nil {
		t.Fatalf("parse register.go: %v", err)
	}

	var fn *ast.FuncDecl
	for _, decl := range f.Decls {
		if d, ok := decl.(*ast.FuncDecl); ok && d.Name.Name == "registerTools" {
			fn = d
			break
		}
	}
	if fn == nil {
		t.Fatal("registerTools FuncDecl not found in register.go")
	}

	found := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "installRootTrust" {
			found = true
		}
		return true
	})
	if !found {
		t.Error("registerTools does not call installRootTrust: trusted repos lose cgo and credentials (fails closed at runtime as trust_unset)")
	}
}
