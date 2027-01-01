package callgraph

import (
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func issue970Round2ResolvedEdges(cg *CallGraph, calleeName string) []CallEdge {
	var out []CallEdge
	for _, edge := range cg.Edges {
		if edge.Callee != nil && edge.Callee.Name == calleeName {
			out = append(out, edge)
		}
	}
	return out
}

func requireNoIssue970Round2Resolved(t *testing.T, cg *CallGraph, calleeName string) {
	t.Helper()
	if edges := issue970Round2ResolvedEdges(cg, calleeName); len(edges) != 0 {
		t.Fatalf("resolved edges to %s, want none: %+v", calleeName, edges)
	}
}

func requireIssue970Round2Edge(t *testing.T, cg *CallGraph, callerName, calleeName string, isRef bool) CallEdge {
	t.Helper()
	for _, edge := range cg.Edges {
		if edge.Callee == nil || edge.Callee.Name != calleeName || edge.Caller == nil || edge.Caller.Name != callerName || edge.IsArgRef != isRef {
			continue
		}
		return edge
	}
	t.Fatalf("missing edge %s -> %s reference=%v; edges: %+v", callerName, calleeName, isRef, cg.Edges)
	return CallEdge{}
}

func TestBuildCallGraphIssue970Round2TypeScriptLocalsNeverResolveToNamesakes(t *testing.T) {
	cases := []struct {
		name string
		src  string
		ext  string
		ref  string
	}{
		{"arrow shorthand", "export function run(xs) { return xs.map(item => ({ item })) }\n", ".ts", "item"},
		{"arrow array", "export function run(xs) { return xs.map(item => [item]) }\n", ".ts", "item"},
		{"for of", "export function run(xs) { let last; for (const item of xs) { last = item } return last }\n", ".ts", "item"},
		{"for in", "export function run(xs) { let last; for (const item in xs) { last = item } return last }\n", ".ts", "item"},
		{"module var", "var item = 1\nexport function run() { let y; y = item; return y }\n", ".js", "item"},
		{"catch parameter", "export function run() { try {} catch (err) { use(err) }\nfunction use(a) {}\n", ".ts", "err"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cg := buildRound2RepoGraph(t, map[string]string{
				"a" + tc.ext: tc.src,
				"b" + tc.ext: "function " + tc.ref + "() {}\n",
			})
			requireNoIssue970Round2Resolved(t, cg, tc.ref)
		})
	}
}

func TestBuildCallGraphIssue970Round2TypeScriptDefaultParameterKeepsReference(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"a.ts": "function handler() {}\nfunction use(a) {}\nexport function run(cb = handler) { use(handler) }\n",
	})
	edge := requireIssue970Round2Edge(t, cg, "run", "handler", true)
	if edge.Callee == nil || edge.Callee.File == "" {
		t.Fatalf("run -> handler reference did not resolve: %+v", edge)
	}
}

func TestBuildCallGraphIssue970Round2TypeScriptImportedNonFunctionDoesNotResolve(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"values.ts": "export const item = 1\n",
		"a.ts":      "import { item } from './values'\nfunction use(a) {}\nexport function run() { use(item) }\n",
		"b.ts":      "export function item() {}\n",
	})
	requireNoIssue970Round2Resolved(t, cg, "item")
}

func TestBuildCallGraphIssue970Round2TypeScriptImportedNonFunctionFromIndexDoesNotResolve(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"values/index.ts": "export const item = 1\n",
		"a.ts":            "import { item } from './values'\nfunction use(a) {}\nexport function run() { use(item) }\n",
		"b.ts":            "export function item() {}\n",
	})
	requireNoIssue970Round2Resolved(t, cg, "item")
}

func TestBuildCallGraphIssue970Round2RustLocalBindingsAndWrongQualifiers(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"a.rs": `struct Foo;
impl Foo {
    fn new(x: i32) -> Foo { Foo }
    fn default() -> Foo { Foo }
    fn max() {}
}
fn item() {}
fn cur() {}
fn fld() {}
fn use_it<T>(x: T) {}
struct P { fld: i32 }
fn run(o: Option<i32>, mut it: std::vec::IntoIter<i32>, p: P, v: Vec<i32>) {
    if let Some(item) = o { use_it(item); }
    while let Some(cur) = it.next() { use_it(cur); }
    let P { fld } = p; use_it(fld);
    use_it(u32::max);
    v.into_iter().map(String::new);
    use_it(Vec::<i32>::default);
}
`,
	})
	for _, name := range []string{"item", "cur", "fld", "max", "new", "default"} {
		requireNoIssue970Round2Resolved(t, cg, name)
	}
}

func TestBuildCallGraphIssue970Round2RustCorrectQualifiersResolve(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"a.rs": `struct Foo;
impl Foo {
    fn new(x: i32) -> Foo { Foo }
    fn default() -> Foo { Foo }
    fn max() {}
    fn runner() {
        use_it(Self::max);
        Foo::max();
    }
}
fn use_it<T>(x: T) {}
mod worker {
    pub fn compute() {}
}
fn run() {
    use_it(Foo::max);
    use_it(Foo::default);
    use_it(worker::compute);
    use_it(other::compute);
}
`,
	})
	for _, edge := range []struct {
		caller string
		callee string
		isRef  bool
	}{
		{"run", "max", true},
		{"run", "default", true},
		{"run", "compute", true},
		{"runner", "max", true},
		{"runner", "max", false},
	} {
		got := requireIssue970Round2Edge(t, cg, edge.caller, edge.callee, edge.isRef)
		if got.Heuristic {
			t.Errorf("%s -> %s is heuristic, want exact qualifier evidence", edge.caller, edge.callee)
		}
	}
	for _, edge := range cg.Edges {
		if edge.Caller != nil && edge.Caller.Name == "run" && edge.CalleeName == "compute" && edge.Receiver == "other" && edge.Callee != nil {
			t.Errorf("other::compute resolved to worker::compute: %+v", edge)
		}
	}
}

func TestBuildCallGraphIssue970Round2RustReferenceFallbackIsUniqueAndHeuristic(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"a.rs": `mod worker {
    pub fn compute() {}
}
fn use_it<T>(x: T) {}
fn run() {
    use_it(crate::missing::compute);
    use_it(tokio::compute);
}
`,
	})
	edge := requireIssue970Round2Edge(t, cg, "run", "compute", true)
	if edge.Receiver != "crate::missing" {
		t.Fatalf("fallback edge receiver = %q, want crate::missing", edge.Receiver)
	}
	if !edge.Heuristic {
		t.Error("strict-miss fallback is exact, want repo-unique heuristic")
	}
	for _, got := range cg.Edges {
		if got.Caller != nil && got.Caller.Name == "run" && got.CalleeName == "compute" && got.Receiver == "tokio" && got.Callee != nil {
			t.Errorf("external crate reference resolved: %+v", got)
		}
	}
}

func TestBuildCallGraphIssue970Round2RustForeignTypeQualifierDoesNotFallBack(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"a.rs": `struct Config;
impl Config {
    fn default() -> Config { Config }
}
fn use_it<T>(x: T) {}
fn run() {
    use_it(Default::default);
}
fn own() {
    use_it(Config::default);
}
`,
	})
	requireIssue970Round2Edge(t, cg, "own", "default", true)
	for _, edge := range cg.Edges {
		if edge.Caller != nil && edge.Caller.Name == "run" && edge.CalleeName == "default" && edge.Callee != nil {
			t.Errorf("Default::default bound to a repository method: %+v", edge)
		}
	}
}

func TestBuildCallGraphIssue970Round2RustModuleStoredOnSymbols(t *testing.T) {
	parsed, err := parser.ParseFile("/r/a.rs", []byte("mod worker { pub fn compute() {} }\n"), parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	for _, sym := range parsed.Symbols {
		if sym.Name == "compute" && sym.Kind == parser.KindFunction {
			if sym.Module != "worker" {
				t.Fatalf("compute module = %q, want worker", sym.Module)
			}
			return
		}
	}
	t.Fatalf("compute symbol missing: %+v", parsed.Symbols)
}

func TestBuildCallGraphIssue970Round2RustInstanceMethodCallsStillResolve(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"a.rs": `struct Foo;
impl Foo {
    fn max(&self) {}
    fn runner(&self) {
        self.max();
    }
}
`,
	})
	requireIssue970Round2Edge(t, cg, "runner", "max", false)
}

func TestBuildCallGraphIssue970Round2RustCrateFileModuleResolves(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"worker.rs": "pub fn compute() {}\n",
		"main.rs": `fn use_it<T>(x: T) {}
fn run() {
    use_it(crate::worker::compute);
}
`,
	})
	edge := requireIssue970Round2Edge(t, cg, "run", "compute", true)
	if edge.Heuristic {
		t.Errorf("crate::worker::compute is heuristic, want exact module evidence")
	}
}
