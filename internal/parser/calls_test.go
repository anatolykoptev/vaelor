package parser

import (
	"reflect"
	"testing"
)

func TestExtractCalls_Go(t *testing.T) {
	t.Parallel()
	source := []byte(`package main

import "fmt"

func helper() int {
	return 42
}

func main() {
	x := helper()
	fmt.Println(x)
	s := &Server{}
	s.Start()
}
`)
	calls, err := ExtractCalls("main.go", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	if len(calls) < 3 {
		t.Fatalf("got %d calls, want >= 3", len(calls))
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	for _, want := range []string{"helper", "Println", "Start"} {
		if !found[want] {
			t.Errorf("missing call to %q in extracted calls", want)
		}
	}

	// Verify receiver extraction
	for _, c := range calls {
		switch c.Name {
		case "Println":
			if c.Receiver != "fmt" {
				t.Errorf("Println receiver = %q, want %q", c.Receiver, "fmt")
			}
		case "Start":
			if c.Receiver != "s" {
				t.Errorf("Start receiver = %q, want %q", c.Receiver, "s")
			}
		case "helper":
			if c.Receiver != "" {
				t.Errorf("helper receiver = %q, want empty", c.Receiver)
			}
		}
		if c.File != "main.go" {
			t.Errorf("call %s file = %q, want %q", c.Name, c.File, "main.go")
		}
		if c.Line == 0 {
			t.Errorf("call %s has line 0", c.Name)
		}
	}
}

func TestExtractCalls_Python(t *testing.T) {
	t.Parallel()
	source := []byte(`
def helper():
    return 42

def main():
    x = helper()
    print(x)
    obj.process()
`)
	calls, err := ExtractCalls("main.py", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	for _, want := range []string{"helper", "print", "process"} {
		if !found[want] {
			t.Errorf("missing call to %q", want)
		}
	}

	for _, c := range calls {
		switch c.Name {
		case "process":
			if c.Receiver != "obj" {
				t.Errorf("process receiver = %q, want %q", c.Receiver, "obj")
			}
		case "helper", "print":
			if c.Receiver != "" {
				t.Errorf("%s receiver = %q, want empty", c.Name, c.Receiver)
			}
		}
	}
}

func TestExtractCalls_GoFuncRef(t *testing.T) {
	t.Parallel()
	source := []byte(`package main

import "sync"

func initStealth() {}
func renderHeading() {}

var once sync.Once

func setup() {
	Register("heading", renderHeading)
	once.Do(initStealth)
	short := shortDecl
	field := cfg.shortField
}
`)
	calls, err := ExtractCalls("main.go", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	for _, want := range []string{"renderHeading", "initStealth", "shortDecl"} {
		if !found[want] {
			t.Errorf("missing function reference %q in extracted calls", want)
		}
	}
	if found["shortField"] {
		t.Error("field read in a short declaration recorded as a function reference")
	}
}

func TestExtractCalls_PHP(t *testing.T) {
	t.Parallel()
	source := []byte(`<?php
function helper($x) { return $x + 1; }

class Controller {
    public function index() {
        helper($this);
        $this->validate();
        User::all();
    }
    private function validate() {}
}
`)
	calls, err := ExtractCalls("app.php", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	for _, want := range []string{"helper", "validate", "all"} {
		if !found[want] {
			t.Errorf("missing call to %q", want)
		}
	}

	// Also verify symbol extraction works for PHP
	result, err := ParseFile("app.php", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}

	symFound := map[string]bool{}
	for _, sym := range result.Symbols {
		symFound[sym.Name] = true
	}

	for _, want := range []string{"helper", "Controller", "index", "validate"} {
		if !symFound[want] {
			t.Errorf("missing symbol %q", want)
		}
	}
}

func TestExtractCalls_PHPNewExpression(t *testing.T) {
	t.Parallel()
	source := []byte(`<?php
class Settings {
    public function __construct() {}
    public function register() {}
}

class Plugin {
    public function init() {
        $settings = new Settings();
        $settings->register();
        $license = new \GigienaTeksta\License();
    }
}
`)
	calls, err := ExtractCalls("plugin.php", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	if !found["register"] {
		t.Error("missing call to 'register'")
	}
	if !found["Settings"] {
		t.Error("missing call to 'Settings' from new expression")
	}
	if !found["License"] {
		t.Error("missing call to 'License' from qualified new expression")
	}
}

func TestExtractCalls_JSXAttributeRef(t *testing.T) {
	t.Parallel()
	source := []byte(`
import { useState } from 'react';

const handleReplace = (word) => {
    console.log(word);
};

const handleCheck = () => {
    checkText();
};

const Component = () => {
    return (
        <div>
            <Button onClick={handleCheck} />
            <Button onClick={() => handleReplace('word')} />
        </div>
    );
};

export default Component;
`)
	calls, err := ExtractCalls("component.tsx", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	// handleCheck — JSX attribute reference (not a call expression)
	if !found["handleCheck"] {
		t.Error("missing JSX reference to 'handleCheck'")
	}

	// handleReplace — called inside arrow function in JSX attribute
	if !found["handleReplace"] {
		t.Error("missing call to 'handleReplace'")
	}

	// checkText — regular call inside handleCheck function
	if !found["checkText"] {
		t.Error("missing call to 'checkText'")
	}
}

func TestExtractCalls_GoStructLiteralFuncRef(t *testing.T) {
	t.Parallel()
	source := []byte(`package main

type CrossDeps struct {
	FetchViewsFn      func()
	FetchPlacePostsFn func()
}

func exportFetchViews()      {}
func exportFetchPlacePosts() {}

func setup() {
	Register(CrossDeps{
		FetchViewsFn:      exportFetchViews,
		FetchPlacePostsFn: exportFetchPlacePosts,
	})
}
`)
	calls, err := ExtractCalls("main.go", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	for _, want := range []string{"exportFetchViews", "exportFetchPlacePosts"} {
		if !found[want] {
			t.Errorf("missing struct literal function reference %q in extracted calls", want)
		}
	}
}

func TestExtractCalls_GoStructLiteralQualifiedRef(t *testing.T) {
	t.Parallel()
	source := []byte(`package main

type Deps struct {
	Handler func()
}

func setup() {
	d := Deps{Handler: pkg.MyHandler}
	_ = d
}
`)
	calls, err := ExtractCalls("main.go", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	found := map[string]bool{}
	for _, c := range calls {
		found[c.Name] = true
	}

	if !found["MyHandler"] {
		t.Error("missing qualified struct literal reference 'MyHandler'")
	}
}

// TestExtractCalls_GoArgRefTagging asserts that identifier arguments and
// member-access selectors inside a call (e.g. `opts.Slug`, `ctx`) are emitted
// as CallSite entries tagged IsArgRef=true, while the actual call target
// (`helper`) is tagged IsArgRef=false. The call graph uses this to drop
// unresolved argref entries (vars / member access) from callee lists.
func TestExtractCalls_GoArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`package x

type Opts struct{ Slug string }

func helper(int) int { return 0 }

func f(opts Opts, ctx int) int {
	if opts.Slug == "" { // selector_expression outside a call or reference-value position
	}
	return helper(ctx) + helper(opts.Slug)
}
`)
	calls, err := ExtractCalls("x.go", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}

	var helperPrimary, ctxArgRef, slugArgRef int
	for _, c := range calls {
		switch c.Name {
		case "helper":
			if !c.IsArgRef {
				helperPrimary++
			}
		case "ctx":
			if c.IsArgRef {
				ctxArgRef++
			}
		case "Slug":
			if c.IsArgRef {
				slugArgRef++
			}
		}
		// `Slug` from the condition MUST NOT appear at all — it is a
		// selector_expression outside any call or reference-value position.
		if c.Name == "Slug" && c.Line == 8 {
			t.Errorf("bare member access leaked as CallSite: %+v", c)
		}
	}
	if helperPrimary < 2 {
		t.Errorf("expected helper as primary (non-argref) call >=2, got %d", helperPrimary)
	}
	if ctxArgRef == 0 {
		t.Errorf("expected ctx captured as argref, got 0")
	}
	if slugArgRef == 0 {
		t.Errorf("expected opts.Slug captured as argref, got 0")
	}
}

// TestExtractCalls_PythonArgRefTagging mirrors the Go test for Python.
func TestExtractCalls_PythonArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
def helper(x):
    return x

def f(opts, ctx):
    return helper(ctx)
`)
	calls, err := ExtractCalls("x.py", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, ctxArgRef int
	for _, c := range calls {
		if c.Name == "helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "ctx" && c.IsArgRef {
			ctxArgRef++
		}
	}
	if helperPrimary == 0 {
		t.Errorf("helper missing as primary call")
	}
	if ctxArgRef == 0 {
		t.Errorf("ctx missing as argref")
	}
}

// TestExtractCalls_TypeScriptArgRefTagging covers TS argument-position refs.
func TestExtractCalls_TypeScriptArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
function helper(x: number): number { return x; }
function f(ctx: number) { return helper(ctx); }
`)
	calls, err := ExtractCalls("x.ts", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, ctxArgRef int
	for _, c := range calls {
		if c.Name == "helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "ctx" && c.IsArgRef {
			ctxArgRef++
		}
	}
	if helperPrimary == 0 {
		t.Errorf("helper missing as primary call")
	}
	if ctxArgRef == 0 {
		t.Errorf("ctx missing as argref")
	}
}

// TestExtractCalls_JavaArgRefTagging covers Java method_invocation argrefs.
func TestExtractCalls_JavaArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
class X {
    int helper(int x) { return x; }
    int f(int ctx) { return helper(ctx); }
}
`)
	calls, err := ExtractCalls("X.java", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, ctxArgRef int
	for _, c := range calls {
		if c.Name == "helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "ctx" && c.IsArgRef {
			ctxArgRef++
		}
	}
	if helperPrimary == 0 {
		t.Errorf("helper missing as primary call")
	}
	if ctxArgRef == 0 {
		t.Errorf("ctx missing as argref")
	}
}

// TestExtractCalls_RustArgRefTagging — bare and scoped identifier arguments
// are heuristic function-value references. Plain values such as ctx are
// captured too; the call graph drops them when they do not resolve to a
// function symbol.
func TestExtractCalls_GoLocalValuesAreNotFunctionReferences(t *testing.T) {
	t.Parallel()
	source := []byte(`package main

func worker() {}

var assigned any

func outer(cb func()) {
	worker := 1
	fn := func() {}
	assigned = worker
	assigned = cb
	assigned = fn
}
`)
	calls, err := ExtractCalls("main.go", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	type wantRef struct {
		name  string
		line  uint32
		local bool
	}
	for _, w := range []wantRef{
		{"worker", 10, true},
		{"cb", 11, true},
		{"fn", 12, true},
	} {
		found := false
		for _, call := range calls {
			if call.Name == w.name && call.Line == w.line && call.IsArgRef && call.IsLocalRef == w.local {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing Go reference %s line %d local=%v; calls: %+v", w.name, w.line, w.local, calls)
		}
	}
}

func TestExtractCalls_RustArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
fn helper(x: i32) -> i32 { x }
fn f(ctx: i32) -> i32 { helper(ctx) }
`)
	calls, err := ExtractCalls("x.rs", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	ctxArgRef := false
	for _, c := range calls {
		if c.Name == "ctx" && c.IsArgRef {
			ctxArgRef = true
		}
	}
	if !ctxArgRef {
		t.Errorf("ctx missing as Rust argref: %+v", calls)
	}
}

// TestExtractCalls_CArgRefTagging verifies that the C call query correctly tags
// the callee (helper) as IsArgRef=false and the argument (arg) as IsArgRef=true.
func TestExtractCalls_RustLocalValuesAreNotFunctionReferences(t *testing.T) {
	t.Parallel()
	source := []byte(`fn callback() {}

fn outer(cb: fn()) {
    let worker = 1;
    let f = callback;
    use_it(worker);
    use_it(cb);
    use_it(f);
    use_it(callback);
}
`)
	calls, err := ExtractCalls("main.rs", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	type wantRef struct {
		name  string
		line  uint32
		local bool
	}
	for _, w := range []wantRef{
		{"worker", 6, true},
		{"cb", 7, true},
		{"f", 8, true},
		{"callback", 9, false},
	} {
		found := false
		for _, call := range calls {
			if call.Name == w.name && call.Line == w.line && call.IsArgRef && call.IsLocalRef == w.local {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing Rust reference %s line %d local=%v; calls: %+v", w.name, w.line, w.local, calls)
		}
	}
}

func TestExtractCalls_CArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
void helper(int x) {}

void f(int arg) {
	helper(arg);
}
`)
	calls, err := ExtractCalls("x.c", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, argArgRef int
	for _, c := range calls {
		if c.Name == "helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "arg" && c.IsArgRef {
			argArgRef++
		}
	}
	if helperPrimary != 1 {
		t.Errorf("C: expected helper as primary (non-argref) call exactly once, got %d", helperPrimary)
	}
	if argArgRef != 1 {
		t.Errorf("C: expected arg as argref exactly once, got %d", argArgRef)
	}
}

// TestExtractCalls_CppArgRefTagging verifies that the C++ call query correctly
// tags the callee (helper) as IsArgRef=false and the argument (arg) as IsArgRef=true.
func TestExtractCalls_CppArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
int helper(int x) { return x; }

int f(int arg) {
	return helper(arg);
}
`)
	calls, err := ExtractCalls("x.cpp", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, argArgRef int
	for _, c := range calls {
		if c.Name == "helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "arg" && c.IsArgRef {
			argArgRef++
		}
	}
	if helperPrimary != 1 {
		t.Errorf("C++: expected helper as primary (non-argref) call exactly once, got %d", helperPrimary)
	}
	if argArgRef != 1 {
		t.Errorf("C++: expected arg as argref exactly once, got %d", argArgRef)
	}
}

// TestExtractCalls_RubyArgRefTagging verifies that the Ruby call query tags
// the callee (helper) as IsArgRef=false and the argument (arg) as IsArgRef=true.
// In Ruby, a bare method call like helper(arg) is a `call` node; tree-sitter
// maps it to call.method (not call.function), so helper appears with IsArgRef=false
// via the @call.method capture.
func TestExtractCalls_RubyArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
def helper(x)
  x
end

def f(arg)
  helper(arg)
end
`)
	calls, err := ExtractCalls("x.rb", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, argArgRef int
	for _, c := range calls {
		if c.Name == "helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "arg" && c.IsArgRef {
			argArgRef++
		}
	}
	if helperPrimary != 1 {
		t.Errorf("Ruby: expected helper as primary (non-argref) call exactly once, got %d", helperPrimary)
	}
	if argArgRef != 1 {
		t.Errorf("Ruby: expected arg as argref exactly once, got %d", argArgRef)
	}
}

// TestExtractCalls_PHPArgRefTagging verifies that the PHP call query tags the
// callee (helper) as IsArgRef=false and a bare function-name argument (callback)
// as IsArgRef=true. PHP argref captures (name) nodes (bare identifiers, i.e.
// function references) in argument position — not $variables, which are
// variable_name nodes and thus not captured as argrefs.
func TestExtractCalls_PHPArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`<?php
function helper($fn) { $fn(); }
function callback() {}

function f() {
	helper(callback);
}
`)
	calls, err := ExtractCalls("x.php", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, callbackArgRef int
	for _, c := range calls {
		if c.Name == "helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "callback" && c.IsArgRef {
			callbackArgRef++
		}
	}
	if helperPrimary != 1 {
		t.Errorf("PHP: expected helper as primary (non-argref) call exactly once, got %d", helperPrimary)
	}
	if callbackArgRef != 1 {
		t.Errorf("PHP: expected callback as argref exactly once, got %d", callbackArgRef)
	}
}

// TestExtractCalls_CSharpArgRefTagging verifies that the C# call query tags
// the callee (helper) as IsArgRef=false and the argument (arg) as IsArgRef=true.
func TestExtractCalls_CSharpArgRefTagging(t *testing.T) {
	t.Parallel()
	source := []byte(`
class X {
    int Helper(int x) { return x; }

    int F(int arg) {
        return Helper(arg);
    }
}
`)
	calls, err := ExtractCalls("x.cs", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	var helperPrimary, argArgRef int
	for _, c := range calls {
		if c.Name == "Helper" && !c.IsArgRef {
			helperPrimary++
		}
		if c.Name == "arg" && c.IsArgRef {
			argArgRef++
		}
	}
	if helperPrimary != 1 {
		t.Errorf("C#: expected Helper as primary (non-argref) call exactly once, got %d", helperPrimary)
	}
	if argArgRef != 1 {
		t.Errorf("C#: expected arg as argref exactly once, got %d", argArgRef)
	}
}

func TestExtractCalls_Unsupported(t *testing.T) {
	t.Parallel()
	calls, err := ExtractCalls("readme.txt", []byte("hello"), ParseOpts{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("got %d calls for unsupported file, want 0", len(calls))
	}
}

func TestExtractCalls_PythonImportEvidence(t *testing.T) {
	t.Parallel()
	source := []byte(`import json
import numpy as np
from sub import arrays
from utils import util_fn
from wild import *

def main():
    json.dumps({})
    np.array([])
    arrays.array([])
    util_fn()
    wild_fn()

def local_import():
    import utils
    utils.util_fn()
`)
	calls, err := ExtractCalls("main.py", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	find := func(name, receiver string) *CallSite {
		for i := range calls {
			if calls[i].Name == name && calls[i].Receiver == receiver && !calls[i].IsArgRef {
				return &calls[i]
			}
		}
		return nil
	}
	for _, tc := range []struct {
		name     string
		receiver string
		module   string
	}{
		{"dumps", "json", "json"},
		{"array", "np", "numpy"},
		{"array", "arrays", "sub.arrays"},
		{"util_fn", "utils", "utils"},
	} {
		call := find(tc.name, tc.receiver)
		if call == nil {
			t.Fatalf("missing call %s.%s", tc.receiver, tc.name)
		}
		if call.ReceiverModule != tc.module {
			t.Errorf("%s.%s ReceiverModule = %q, want %q", tc.receiver, tc.name, call.ReceiverModule, tc.module)
		}
	}
	util := find("util_fn", "")
	if util == nil {
		t.Fatal("missing bare util_fn call")
	}
	importsField := reflect.ValueOf(*util).FieldByName("ImportNames")
	if !importsField.IsValid() {
		t.Fatal("CallSite.ImportNames missing")
	}
	imports, ok := importsField.Interface().(map[string]string)
	if !ok {
		t.Fatalf("CallSite.ImportNames has type %T, want map[string]string", importsField.Interface())
	}
	if imports["util_fn"] != "utils" {
		t.Errorf("util_fn import evidence = %q, want utils", imports["util_fn"])
	}
	if imports["*"] != "wild" {
		t.Errorf("wildcard import evidence = %q, want wild", imports["*"])
	}
}

func TestExtractCalls_PythonLocalBindings(t *testing.T) {
	t.Parallel()
	source := []byte(`
def f(a: int, b=2, *args, c: str = "x", **kwargs):
    x = 1
    y: int = 2
    m, n = pair()
    for z in xs:
        pass
    with open("x") as w:
        pass
    if (v := 1):
        pass
    helper(a, b, args, c, kwargs, x, y, m, n, z, w, v, outer)

def g():
    global globref
    globref = 1
    helper(globref)
`)
	calls, err := ExtractCalls("x.py", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	want := map[string]bool{
		"a": true, "b": true, "args": true, "c": true, "kwargs": true,
		"x": true, "y": true, "m": true, "n": true, "z": true, "w": true, "v": true,
		"outer": false, "globref": false,
	}
	seen := make(map[string]bool)
	for _, call := range calls {
		if !call.IsArgRef {
			continue
		}
		expect, ok := want[call.Name]
		if !ok {
			continue
		}
		seen[call.Name] = true
		localField := reflect.ValueOf(call).FieldByName("IsLocalRef")
		if !localField.IsValid() {
			t.Fatal("CallSite.IsLocalRef missing")
		}
		if localField.Bool() != expect {
			t.Errorf("%s IsLocalRef = %v, want %v", call.Name, localField.Bool(), expect)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("missing argument reference %s", name)
		}
	}
}

func TestExtractCalls_PythonFunctionReferencePositions(t *testing.T) {
	t.Parallel()
	source := []byte(`import threading
import mod

def _prep_raw():
    pass

def _prep_ext():
    pass

def _serve():
    pass

class Engine:
    pass

class Service:
    def start(self):
        threading.Thread(target=self._worker)

    def _worker(self):
        pass

def run():
    call(mod.compute, a, b)
    use_list([_prep_raw])
    use_tuple((_prep_raw,))
    use_set({_prep_raw})

def default_user(fn=_prep_raw):
    return fn

def make_reference():
    return _prep_raw

assigned = _serve
_PREP = {"raw": _prep_raw, "ext": _prep_ext}
Engine.serve = _serve
`)
	calls, err := ExtractCalls("app.py", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	type wantRef struct {
		name     string
		receiver string
		line     uint32
	}
	want := []wantRef{
		{"_worker", "self", 18}, // keyword argument
		{"compute", "mod", 24},  // positional argument
		{"_prep_raw", "", 25},   // list value
		{"_prep_raw", "", 26},   // tuple value
		{"_prep_raw", "", 27},   // set value
		{"_prep_raw", "", 29},   // default parameter value
		{"_prep_raw", "", 33},   // return value
		{"_serve", "", 35},      // assignment value
		{"_prep_raw", "", 36},   // dict value
		{"_prep_ext", "", 36},   // dict value
		{"_serve", "", 37},      // attribute assignment value
	}
	for _, w := range want {
		found := false
		for _, call := range calls {
			if call.Name == w.name && call.IsArgRef && call.Receiver == w.receiver && call.Line == w.line {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing function reference %s receiver %q line %d; calls: %+v", w.name, w.receiver, w.line, calls)
		}
	}
}

func TestExtractCalls_TypeScriptFunctionReferenceForms(t *testing.T) {
	t.Parallel()
	source := []byte(`export function compute() {}
function prepRaw() {}
function prepExt() {}
function serve() {}
const util = { prepExt };
function run() {
  call(mod.compute, a, b);
}
const handlers = { raw: prepRaw, ext: util.prepExt };
const list = [prepRaw];
Foo.prototype.x = serve;
`)
	calls, err := ExtractCalls("app.ts", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	type wantRef struct {
		name     string
		receiver string
		line     uint32
	}
	for _, w := range []wantRef{
		{"compute", "mod", 7},
		{"prepRaw", "", 9},
		{"prepExt", "util", 9},
		{"prepRaw", "", 10},
		{"serve", "", 11},
	} {
		found := false
		for _, call := range calls {
			if call.Name == w.name && call.Receiver == w.receiver && call.Line == w.line && call.IsArgRef {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing TS reference %s receiver %q line %d; calls: %+v", w.name, w.receiver, w.line, calls)
		}
	}
}

func TestExtractCalls_TypeScriptLocalValuesAreNotFunctionReferences(t *testing.T) {
	t.Parallel()
	source := []byte(`function size() {}
function outer(cb, {size}) {
  const error = new Error('x')
  const fn = () => 1
  const obj = { size, error, fn, cb }
  variants.map((size) => ({ size }))
}
`)
	calls, err := ExtractCalls("app.ts", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	type wantRef struct {
		name  string
		line  uint32
		local bool
	}
	for _, w := range []wantRef{
		{"size", 5, true},
		{"error", 5, true},
		{"fn", 5, false},
		{"cb", 5, true},
		{"size", 6, true},
	} {
		found := false
		for _, call := range calls {
			if call.Name == w.name && call.Line == w.line && call.IsArgRef && call.IsLocalRef == w.local {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing TS reference %s line %d local=%v; calls: %+v", w.name, w.line, w.local, calls)
		}
	}
}

func TestExtractCalls_ReferenceMethodReceiverModuleEvidence(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		file   string
		source string
		module string
	}{
		{"python", "app.py", `import mod
call(mod.compute, a, b)
`, "mod"},
		{"typescript", "app.ts", `import * as mod from './mod';
call(mod.compute, a, b);
`, "./mod"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, err := ExtractCalls(tc.file, []byte(tc.source), ParseOpts{})
			if err != nil {
				t.Fatalf("ExtractCalls: %v", err)
			}
			for _, call := range calls {
				if call.Name == "compute" && call.IsArgRef {
					if call.ReceiverModule != tc.module {
						t.Fatalf("compute ReceiverModule = %q, want %q", call.ReceiverModule, tc.module)
					}
					return
				}
			}
			t.Fatalf("missing compute reference; calls: %+v", calls)
		})
	}
}

func TestExtractCalls_GoFunctionReferenceAssignment(t *testing.T) {
	t.Parallel()
	source := []byte(`package main

func worker() {}
func serve() {}

var assigned = serve
var handlers = map[string]func(){"x": worker}

func run() {
	assigned = worker
}
`)
	calls, err := ExtractCalls("main.go", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	for _, w := range []struct {
		name string
		line uint32
	}{
		{"serve", 6},
		{"worker", 7},
		{"worker", 10},
	} {
		found := false
		for _, call := range calls {
			if call.Name == w.name && call.Line == w.line && call.IsArgRef {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing Go assignment reference %s line %d; calls: %+v", w.name, w.line, calls)
		}
	}
}

func TestExtractCalls_RustFunctionPathArguments(t *testing.T) {
	t.Parallel()
	source := []byte(`fn callback() {}

mod worker {
    pub fn compute() {}
}

fn run() {
    register(callback);
    register(worker::compute);
}
`)
	calls, err := ExtractCalls("main.rs", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	for _, w := range []struct {
		name string
		line uint32
	}{
		{"callback", 8},
		{"compute", 9},
	} {
		found := false
		for _, call := range calls {
			if call.Name == w.name && call.Line == w.line && call.IsArgRef {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing Rust argument reference %s line %d; calls: %+v", w.name, w.line, calls)
		}
	}
}

func TestExtractCalls_JavaScriptFunctionReferenceForms(t *testing.T) {
	t.Parallel()
	source := []byte(`function callback() {}
function run() {
  register(callback);
}
const handlers = { callback };
Foo.prototype.x = callback;
`)
	calls, err := ExtractCalls("app.js", source, ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	for _, line := range []uint32{3, 5, 6} {
		found := false
		for _, call := range calls {
			if call.Name == "callback" && call.Line == line && call.IsArgRef {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing JS callback reference line %d; calls: %+v", line, calls)
		}
	}
}
