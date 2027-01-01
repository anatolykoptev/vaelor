package callgraph

import (
	"reflect"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func callEdgeIsArgRef970(edge CallEdge) (bool, bool) {
	field := reflect.ValueOf(edge).FieldByName("IsArgRef")
	if !field.IsValid() {
		return false, false
	}
	return field.Bool(), true
}

func issue970RequireCallSite(t *testing.T, calls []parser.CallSite, name string, local bool) {
	t.Helper()
	for _, call := range calls {
		if call.Name == name && call.IsArgRef {
			if call.IsLocalRef != local {
				t.Fatalf("call site %s IsLocalRef = %v, want %v", name, call.IsLocalRef, local)
			}
			return
		}
	}
	t.Fatalf("missing reference call site %s; calls: %+v", name, calls)
}

func TestBuildCallGraph_PythonFunctionReferenceForms(t *testing.T) {
	source := []byte(`import threading
import mod


def _prep_raw():
    pass


def _prep_ext():
    pass


def _serve():
    pass


class Engine:
    def start(self):
        threading.Thread(target=self._worker)

    def _worker(self):
        pass


def call(fn, a, b):
    return fn(a, b)


def use():
    call(mod.compute, 1, 2)


_PREP = {"raw": _prep_raw, "ext": _prep_ext}
Engine.serve = _serve
`)
	parsed, err := parser.ParseFile("/r/app.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/app.py", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	symbols := append(parsed.Symbols,
		&parser.Symbol{Name: "compute", Kind: parser.KindFunction, File: "/r/mod.py", StartLine: 1, EndLine: 3, Language: "python"},
	)
	cg := BuildCallGraph(symbols, calls)

	assertReference := func(calleeName, callerName string) {
		t.Helper()
		for _, edge := range cg.Edges {
			if edge.Callee == nil || edge.Callee.Name != calleeName || edge.Caller == nil || edge.Caller.Name != callerName {
				continue
			}
			isRef, present := callEdgeIsArgRef970(edge)
			if !present {
				t.Fatal("CallEdge.IsArgRef missing")
			}
			if !isRef {
				t.Errorf("%s -> %s is not marked as a reference", callerName, calleeName)
			}
			return
		}
		t.Errorf("missing reference edge %s -> %s; edges: %+v", callerName, calleeName, cg.Edges)
	}

	assertReference("_worker", "start")
	assertReference("compute", "use")
	assertReference("_prep_raw", "<module>")
	assertReference("_prep_ext", "<module>")
	assertReference("_serve", "<module>")

	moduleSymbols := 0
	for _, sym := range cg.Symbols {
		if sym.Name == "<module>" && sym.Kind == parser.KindModule && sym.File == "/r/app.py" {
			moduleSymbols++
		}
	}
	if moduleSymbols != 1 {
		t.Errorf("synthetic module symbols for app.py = %d, want 1", moduleSymbols)
	}

	for _, edge := range cg.Edges {
		if edge.CalleeName != "call" || edge.Caller == nil || edge.Caller.Name != "use" {
			continue
		}
		isRef, present := callEdgeIsArgRef970(edge)
		if !present {
			t.Fatal("CallEdge.IsArgRef missing")
		}
		if isRef {
			t.Error("true invocation use -> call is marked as a reference")
		}
		return
	}
	t.Error("missing true invocation edge use -> call")
}

func issue970RequireReference(t *testing.T, cg *CallGraph, calleeName, callerName string) {
	t.Helper()
	for _, edge := range cg.Edges {
		if edge.Callee == nil || edge.Callee.Name != calleeName || edge.Caller == nil || edge.Caller.Name != callerName {
			continue
		}
		isRef, present := callEdgeIsArgRef970(edge)
		if !present {
			t.Fatal("CallEdge.IsArgRef missing")
		}
		if !isRef {
			t.Errorf("%s -> %s is not marked as a reference", callerName, calleeName)
		}
		return
	}
	t.Errorf("missing resolved reference edge %s -> %s; edges: %+v", callerName, calleeName, cg.Edges)
}

func TestBuildCallGraph_TypeScriptReferenceFormsResolve(t *testing.T) {
	source := []byte(`import * as mod from './mod';
import * as util from './util';

function prepRaw() {}
function serve() {}
function run() {
  call(mod.compute, a, b);
}
const handlers = { raw: prepRaw, ext: util.prepExt };
const list = [prepRaw];
Foo.prototype.x = serve;
`)
	parsed, err := parser.ParseFile("/r/app.ts", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/app.ts", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	symbols := append(parsed.Symbols,
		&parser.Symbol{Name: "compute", Kind: parser.KindFunction, File: "/r/mod.ts", StartLine: 1, EndLine: 3, Language: "typescript"},
		&parser.Symbol{Name: "prepExt", Kind: parser.KindFunction, File: "/r/util.ts", StartLine: 1, EndLine: 3, Language: "typescript"},
	)
	cg := BuildCallGraphWithOpts(symbols, calls, BuildOpts{Files: []string{"/r/app.ts", "/r/mod.ts", "/r/util.ts"}})
	issue970RequireReference(t, cg, "compute", "run")
	issue970RequireReference(t, cg, "prepRaw", "<module>")
	issue970RequireReference(t, cg, "prepExt", "<module>")
	issue970RequireReference(t, cg, "serve", "<module>")
}

func TestBuildCallGraph_TypeScriptLocalValueDoesNotResolveAsFunction(t *testing.T) {
	source := []byte(`function worker() {}

function run() {
  const worker = 1
  const fn = () => 1
  const handlers = { worker, fn }
}
`)
	parsed, err := parser.ParseFile("/r/app.ts", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/app.ts", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	issue970RequireCallSite(t, calls, "worker", true)
	cg := BuildCallGraphWithOpts(parsed.Symbols, calls, BuildOpts{Files: []string{"/r/app.ts"}})
	for _, edge := range cg.Edges {
		if edge.Callee != nil && edge.Callee.Name == "worker" && edge.Callee.Kind == parser.KindFunction {
			t.Errorf("local numeric worker produced reference edge: %+v", edge)
		}
	}
	issue970RequireReference(t, cg, "fn", "run")
}

func TestBuildCallGraph_TypeScriptObjectPropertyDoesNotResolveToModuleFunction(t *testing.T) {
	source := []byte(`function password() {}

function run(devUser) {
  call(devUser.password);
}
`)
	parsed, err := parser.ParseFile("/r/app.ts", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/app.ts", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	issue970RequireCallSite(t, calls, "password", false)
	cg := BuildCallGraphWithOpts(parsed.Symbols, calls, BuildOpts{Files: []string{"/r/app.ts"}})
	for _, edge := range cg.Edges {
		if edge.Callee != nil && edge.Callee.Name == "password" {
			t.Errorf("object property read resolved to module function: %+v", edge)
		}
	}
}

func TestBuildCallGraph_GoReferenceAssignmentsResolve(t *testing.T) {
	source := []byte(`package main

func worker() {}
func serve() {}

var assigned = serve
var handlers = map[string]func(){"x": worker}

func run() {
	assigned = worker
}
`)
	parsed, err := parser.ParseFile("/r/main.go", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/main.go", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	cg := BuildCallGraph(parsed.Symbols, calls)
	issue970RequireReference(t, cg, "serve", "<module>")
	issue970RequireReference(t, cg, "worker", "<module>")
	issue970RequireReference(t, cg, "worker", "run")
}

func TestBuildCallGraph_GoLocalValueDoesNotResolveAsFunction(t *testing.T) {
	source := []byte(`package main

func worker() {}

var assigned any

func run() {
	worker := 1
	assigned = worker
}
`)
	parsed, err := parser.ParseFile("/r/main.go", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/main.go", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	issue970RequireCallSite(t, calls, "worker", true)
	cg := BuildCallGraph(parsed.Symbols, calls)
	for _, edge := range cg.Edges {
		if edge.Callee != nil && edge.Callee.Name == "worker" {
			t.Errorf("local numeric worker produced reference edge: %+v", edge)
		}
	}
}

func TestBuildCallGraph_RustFunctionPathArgumentsResolve(t *testing.T) {
	source := []byte(`fn callback() {}

mod worker {
    pub fn compute() {}
}

fn run() {
    register(callback);
    register(worker::compute);
}
`)
	parsed, err := parser.ParseFile("/r/main.rs", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/main.rs", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	cg := BuildCallGraph(parsed.Symbols, calls)
	issue970RequireReference(t, cg, "callback", "run")
	issue970RequireReference(t, cg, "compute", "run")
}

func TestBuildCallGraph_RustLocalValueDoesNotResolveAsFunction(t *testing.T) {
	source := []byte(`fn callback() {}

fn run() {
    let callback = 1;
    register(callback);
}
`)
	parsed, err := parser.ParseFile("/r/main.rs", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	calls, err := parser.ExtractCalls("/r/main.rs", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ExtractCalls: %v", err)
	}
	issue970RequireCallSite(t, calls, "callback", true)
	cg := BuildCallGraph(parsed.Symbols, calls)
	for _, edge := range cg.Edges {
		if edge.Callee != nil && edge.Callee.Name == "callback" {
			t.Errorf("local numeric callback produced reference edge: %+v", edge)
		}
	}
}
