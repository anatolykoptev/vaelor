package main

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"testing"
)

// The runMCPServe call site is the production wiring: the trim loop must be
// launched as a goroutine with the server's signal context. The tests in
// gocache_trim_test.go drive startGoCacheTrimLoop directly, so they stay green
// if this call is deleted — a service that never starts the trimmer (the bug
// this wires against: the unbounded 21.6GB GOCACHE) would ship silent.
//
// Mutation that must turn it RED: delete `go startGoCacheTrimLoop(ctx)` in
// runMCPServe (main.go), or drop the `go` keyword (the loop would block the
// server before its first tick and the ServeMux would never come up — but
// that is a different failure shape than never trimming).
func TestRunMCPServe_StartsGoCacheTrimLoop(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var body *ast.BlockStmt
	for _, decl := range f.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "runMCPServe" {
			body = fn.Body
		}
	}
	if body == nil {
		t.Fatal("runMCPServe not found in main.go")
	}

	var launch *ast.GoStmt
	ast.Inspect(body, func(n ast.Node) bool {
		if launch != nil {
			return false
		}
		gs, ok := n.(*ast.GoStmt)
		if !ok {
			return true
		}
		if fn, ok := gs.Call.Fun.(*ast.Ident); ok && fn.Name == "startGoCacheTrimLoop" {
			launch = gs
			return false
		}
		return true
	})
	if launch == nil {
		t.Fatal("runMCPServe must launch startGoCacheTrimLoop as a goroutine")
	}
	if len(launch.Call.Args) != 1 {
		t.Fatalf("startGoCacheTrimLoop launched with %d args; want 1 (the server signal context)", len(launch.Call.Args))
	}
	var b bytes.Buffer
	if err := format.Node(&b, fset, launch.Call.Args[0]); err != nil {
		t.Fatal(err)
	}
	if b.String() != "ctx" {
		t.Errorf("startGoCacheTrimLoop arg = %s; want ctx (the signal context, so SIGTERM stops the loop)", b.String())
	}
}
