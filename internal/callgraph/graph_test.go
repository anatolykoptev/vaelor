package callgraph

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestBuildCallGraph_SameFile(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 10},
		{Name: "helper", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 12, EndLine: 20},
	}
	calls := []parser.CallSite{
		{Name: "helper", File: "/src/main.go", Line: 5},
	}

	g := BuildCallGraph(symbols, calls)

	if len(g.Edges) != 1 {
		t.Fatalf("expected 1 edge, got %d", len(g.Edges))
	}
	e := g.Edges[0]
	if e.Caller == nil || e.Caller.Name != "main" {
		t.Errorf("caller should be main, got %v", e.Caller)
	}
	if e.Callee == nil || e.Callee.Name != "helper" {
		t.Errorf("callee should be helper, got %v", e.Callee)
	}
	if e.CalleeName != "helper" {
		t.Errorf("calleeName should be helper, got %s", e.CalleeName)
	}
}

func TestBuildCallGraph_CrossPackage(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/project/cmd/main.go", StartLine: 1, EndLine: 10},
		{Name: "Serve", Kind: parser.KindFunction, File: "/project/internal/server/server.go", StartLine: 1, EndLine: 30},
	}
	calls := []parser.CallSite{
		// Go reaches another package only through a qualifier (or a dot import,
		// which these header-less synthetic files cannot declare): server.Serve().
		{Name: "Serve", Receiver: "server", File: "/project/cmd/main.go", Line: 5},
	}

	g := BuildCallGraph(symbols, calls)

	// A qualified call binds to a package function only with import evidence;
	// header-less synthetic files carry none, so the edge must not be guessed.
	if len(g.Edges) != 1 {
		t.Fatalf("expected the unresolved edge, got %d", len(g.Edges))
	}
	if g.Edges[0].Callee != nil {
		t.Errorf("callee should be nil without import evidence, got %s", g.Edges[0].Callee.Name)
	}
}

func TestBuildCallGraph_Unresolved(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 10},
	}
	calls := []parser.CallSite{
		{Name: "Println", Receiver: "fmt", File: "/src/main.go", Line: 5},
	}

	g := BuildCallGraph(symbols, calls)

	if len(g.Edges) != 1 {
		t.Fatalf("expected 1 edge, got %d", len(g.Edges))
	}
	e := g.Edges[0]
	if e.Callee != nil {
		t.Errorf("callee should be nil for unresolved call, got %v", e.Callee)
	}
	if e.CalleeName != "Println" {
		t.Errorf("calleeName should be Println, got %s", e.CalleeName)
	}
	if e.Receiver != "fmt" {
		t.Errorf("receiver should be fmt, got %s", e.Receiver)
	}
}

func TestInjectHookEdges(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/plugin.php", StartLine: 1, EndLine: 20},
		{Name: "my_callback", Kind: parser.KindFunction, File: "/src/plugin.php", StartLine: 22, EndLine: 30},
		{Name: "another_cb", Kind: parser.KindFunction, File: "/src/helpers.php", StartLine: 1, EndLine: 10},
	}
	cg := &CallGraph{Symbols: symbols}

	hookRoutes := []HookRoute{
		{Method: "ACTION", Path: "init", Handler: "my_callback", Side: "server"},
		{Method: "ACTION", Path: "init", Handler: "another_cb", Side: "server"},
		{Method: "ACTION", Path: "init", Side: "client", Line: 5},
	}

	InjectHookEdges(cg, hookRoutes)

	// Should create 2 edges: init -> my_callback, init -> another_cb.
	if len(cg.Edges) != 2 {
		t.Fatalf("expected 2 edges, got %d", len(cg.Edges))
	}

	names := map[string]bool{}
	for _, e := range cg.Edges {
		if e.Callee == nil {
			t.Error("expected resolved callee, got nil")
			continue
		}
		names[e.Callee.Name] = true
	}
	if !names["my_callback"] {
		t.Error("missing edge to my_callback")
	}
	if !names["another_cb"] {
		t.Error("missing edge to another_cb")
	}
}

func TestInjectHookEdges_Unresolved(t *testing.T) {
	cg := &CallGraph{Symbols: []*parser.Symbol{}}

	hookRoutes := []HookRoute{
		{Method: "ACTION", Path: "init", Handler: "missing_func", Side: "server"},
		{Method: "ACTION", Path: "init", Side: "client", Line: 10},
	}

	InjectHookEdges(cg, hookRoutes)

	// Should still create an edge with nil Callee.
	if len(cg.Edges) != 1 {
		t.Fatalf("expected 1 unresolved edge, got %d", len(cg.Edges))
	}
	if cg.Edges[0].Callee != nil {
		t.Error("expected nil callee for unresolved hook callback")
	}
	if cg.Edges[0].CalleeName != "missing_func" {
		t.Errorf("CalleeName = %q, want missing_func", cg.Edges[0].CalleeName)
	}
}

func TestInjectHookEdges_NoClients(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "my_cb", Kind: parser.KindFunction, File: "/src/p.php", StartLine: 1, EndLine: 5},
	}
	cg := &CallGraph{Symbols: symbols}

	// Only server-side registrations, no client-side invocations.
	// This simulates WP core hooks (admin_notices, init, etc.) where
	// do_action() lives in WordPress core, not in the plugin code.
	hookRoutes := []HookRoute{
		{Method: "ACTION", Path: "init", Handler: "my_cb", Side: "server"},
	}

	InjectHookEdges(cg, hookRoutes)

	// Server-only hooks still get edges — add_action registration proves
	// the callback is alive (WordPress core will invoke it).
	if len(cg.Edges) != 1 {
		t.Fatalf("expected 1 edge (server-only hook), got %d", len(cg.Edges))
	}
	if cg.Edges[0].Callee == nil || cg.Edges[0].Callee.Name != "my_cb" {
		t.Errorf("expected edge to my_cb, got %v", cg.Edges[0].Callee)
	}
}

// TestBuildCallGraph_DropUnresolvedArgRef covers the noise filter:
// IsArgRef CallSites that don't resolve to a function symbol must be
// dropped (vars, member access). Resolved argrefs (real function refs
// passed by name) must be kept.
func TestBuildCallGraph_DropUnresolvedArgRef(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 10},
		{Name: "renderHeading", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 12, EndLine: 14},
	}
	calls := []parser.CallSite{
		// Primary call — always kept.
		{Name: "Register", File: "/src/main.go", Line: 5},
		// Argref that resolves to a real symbol — kept.
		{Name: "renderHeading", File: "/src/main.go", Line: 5, IsArgRef: true},
		// Argref that does NOT resolve — dropped (this is `ctx`, `opts.Slug` etc.).
		{Name: "ctx", File: "/src/main.go", Line: 5, IsArgRef: true},
		{Name: "Slug", Receiver: "opts", File: "/src/main.go", Line: 5, IsArgRef: true},
	}

	g := BuildCallGraph(symbols, calls)

	if len(g.Edges) != 2 {
		t.Fatalf("expected 2 edges (Register + renderHeading), got %d: %+v", len(g.Edges), g.Edges)
	}
	names := map[string]bool{}
	for _, e := range g.Edges {
		names[e.CalleeName] = true
	}
	if !names["Register"] {
		t.Error("primary call Register dropped")
	}
	if !names["renderHeading"] {
		t.Error("resolved argref renderHeading dropped")
	}
	if names["ctx"] || names["Slug"] {
		t.Errorf("unresolved argref leaked: %+v", g.Edges)
	}
}

// TestBuildCallGraph_KeepUnresolvedArgRef_LegacyOptIn covers the
// IncludeFieldAccess opt-in: with field_access=true, unresolved argrefs
// are kept (legacy permissive behaviour).
func TestBuildCallGraph_KeepUnresolvedArgRef_LegacyOptIn(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 10},
	}
	calls := []parser.CallSite{
		{Name: "Register", File: "/src/main.go", Line: 5},
		{Name: "ctx", File: "/src/main.go", Line: 5, IsArgRef: true},
	}

	g := BuildCallGraphWithOpts(symbols, calls, BuildOpts{IncludeFieldAccess: true})

	if len(g.Edges) != 2 {
		t.Fatalf("expected 2 edges with IncludeFieldAccess=true, got %d", len(g.Edges))
	}
}

func TestBuildCallGraph_FieldAccessKeepsLocalArgRef(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/main.py", StartLine: 1, EndLine: 10, Language: "python"},
	}
	calls := []parser.CallSite{
		{Name: "helper", File: "/src/main.py", Line: 5, IsArgRef: true, IsLocalRef: true},
	}

	legacy := BuildCallGraphWithOpts(symbols, calls, BuildOpts{IncludeFieldAccess: true})
	if len(legacy.Edges) != 1 || legacy.Edges[0].CalleeName != "helper" || legacy.Edges[0].Callee != nil {
		t.Fatalf("field_access must keep the unresolved local reference, got %+v", legacy.Edges)
	}

	strict := BuildCallGraphWithOpts(symbols, calls, BuildOpts{})
	if len(strict.Edges) != 0 {
		t.Fatalf("local reference without field_access must stay dropped, got %+v", strict.Edges)
	}
}

func TestBuildCallGraph_FindCaller(t *testing.T) {
	// outer spans lines 1-20, inner spans lines 5-8.
	// A call at line 15 is inside outer but outside inner → caller should be outer.
	symbols := []*parser.Symbol{
		{Name: "outer", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 1, EndLine: 20},
		{Name: "inner", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 5, EndLine: 8},
		{Name: "target", Kind: parser.KindFunction, File: "/src/main.go", StartLine: 22, EndLine: 25},
	}
	calls := []parser.CallSite{
		{Name: "target", File: "/src/main.go", Line: 15},
	}

	g := BuildCallGraph(symbols, calls)

	if len(g.Edges) != 1 {
		t.Fatalf("expected 1 edge, got %d", len(g.Edges))
	}
	e := g.Edges[0]
	if e.Caller == nil || e.Caller.Name != "outer" {
		t.Errorf("caller should be outer, got %v", e.Caller)
	}

	// Also test that a call at line 6 (inside inner) resolves to inner (narrowest).
	calls2 := []parser.CallSite{
		{Name: "target", File: "/src/main.go", Line: 6},
	}
	g2 := BuildCallGraph(symbols, calls2)
	e2 := g2.Edges[0]
	if e2.Caller == nil || e2.Caller.Name != "inner" {
		t.Errorf("caller should be inner (narrowest), got %v", e2.Caller)
	}
}

// Issue #793: an unqualified builtin call (len, append, ...) must NOT bind
// to a repo symbol that happens to share the name — the observed poison
// where every `len(x)` in the repo attached to one method named `len`.
func TestBuildCallGraph_BuiltinNeverResolves(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/cmd/main.go", StartLine: 1, EndLine: 20},
		{Name: "len", Kind: parser.KindMethod, Receiver: "Set", File: "/src/internal/set/set.go", StartLine: 30, EndLine: 40},
	}
	calls := []parser.CallSite{
		{Name: "len", File: "/src/cmd/main.go", Line: 5}, // builtin len(items)
	}

	g := BuildCallGraph(symbols, calls)
	if len(g.Edges) != 1 {
		t.Fatalf("expected 1 edge record, got %d", len(g.Edges))
	}
	if g.Edges[0].Callee != nil {
		t.Fatalf("builtin len() must not resolve to repo symbol %s:%d — this is the #793 poison", g.Edges[0].Callee.File, g.Edges[0].Callee.StartLine)
	}
}

// Same builtin name but receiver-qualified (x.len()) is a real method call —
// the guard only fires on unqualified sites.
func TestBuildCallGraph_ReceiverQualifiedBuiltinStillResolves(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/cmd/main.go", StartLine: 1, EndLine: 20},
		{Name: "len", Kind: parser.KindMethod, Receiver: "Set", File: "/src/internal/set/set.go", StartLine: 30, EndLine: 40},
	}
	calls := []parser.CallSite{
		{Name: "len", Receiver: "s", File: "/src/cmd/main.go", Line: 5},
	}

	g := BuildCallGraph(symbols, calls)
	if g.Edges[0].Callee == nil || g.Edges[0].Callee.Name != "len" {
		t.Fatalf("x.len() must resolve to the unique len method, got %v", g.Edges[0].Callee)
	}
}

// Issue #793: a bare/qualified call matching 2+ same-named repo symbols
// resolves to NONE — the old closest-directory guess merged 8 `Close`
// methods' callers into one answer.
func TestBuildCallGraph_AmbiguousGlobalNameNoEdge(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "handler", Kind: parser.KindFunction, File: "/src/internal/api/handler.go", StartLine: 1, EndLine: 20},
		{Name: "Close", Kind: parser.KindMethod, Receiver: "DB", File: "/src/internal/db/db.go", StartLine: 10, EndLine: 20},
		{Name: "Close", Kind: parser.KindMethod, Receiver: "Cache", File: "/src/internal/cache/cache.go", StartLine: 10, EndLine: 20},
	}
	calls := []parser.CallSite{
		{Name: "Close", Receiver: "x", File: "/src/internal/api/handler.go", Line: 5},
	}

	g := BuildCallGraph(symbols, calls)
	if g.Edges[0].Callee != nil {
		t.Fatalf("ambiguous Close must not guess — got %s:%d", g.Edges[0].Callee.File, g.Edges[0].Callee.StartLine)
	}
}

// Unique global names still do not resolve from a header-less file — a
// qualified call needs import evidence, not a bare name.
func TestBuildCallGraph_UniqueGlobalNameNeedsImportEvidence(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/src/cmd/main.go", StartLine: 1, EndLine: 20},
		{Name: "Serve", Kind: parser.KindFunction, File: "/src/internal/server/server.go", StartLine: 1, EndLine: 30},
	}
	calls := []parser.CallSite{
		// Qualified on purpose: a bare cross-package call is not Go (see above).
		{Name: "Serve", Receiver: "server", File: "/src/cmd/main.go", Line: 5},
	}

	g := BuildCallGraph(symbols, calls)
	for _, e := range g.Edges {
		if e.Callee != nil && e.Callee.Name == "Serve" {
			t.Fatalf("unique global name must not resolve without import evidence, got %v", e.Callee)
		}
	}
}

// A package that genuinely shadows a builtin keeps resolving — same-file and
// same-dir tiers run before the builtin guard.
func TestBuildCallGraph_SameDirShadowsBuiltin(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "process", Kind: parser.KindFunction, File: "/src/internal/names/names.go", StartLine: 1, EndLine: 15},
		{Name: "len", Kind: parser.KindFunction, File: "/src/internal/names/util.go", StartLine: 5, EndLine: 12},
	}
	calls := []parser.CallSite{
		{Name: "len", File: "/src/internal/names/names.go", Line: 3},
	}

	g := BuildCallGraph(symbols, calls)
	if g.Edges[0].Callee == nil || g.Edges[0].Callee.File != "/src/internal/names/util.go" {
		t.Fatalf("same-package func len must win over the builtin guard, got %v", g.Edges[0].Callee)
	}
}

// The builtin guard is language-aware: len() in a Python file is also a
// builtin, and must not bind either.
func TestBuildCallGraph_BuiltinPythonDropped(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "run", Kind: parser.KindFunction, File: "/src/app.py", StartLine: 1, EndLine: 10},
		{Name: "len", Kind: parser.KindFunction, File: "/src/lib/util.py", StartLine: 1, EndLine: 5},
	}
	calls := []parser.CallSite{
		{Name: "len", File: "/src/app.py", Line: 3},
	}

	g := BuildCallGraph(symbols, calls)
	if g.Edges[0].Callee != nil {
		t.Fatalf("python builtin len() must not resolve, got %s", g.Edges[0].Callee.File)
	}
}

// pyResolveFixture parses internal/callgraph/testdata/pyresolve with the real
// Python handler and returns the call graph the basic tier builds from it.
func pyResolveFixture(t *testing.T) *CallGraph {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("testdata", "pyresolve"))
	if err != nil {
		t.Fatal(err)
	}
	var symbols []*parser.Symbol
	var calls []parser.CallSite
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() || filepath.Ext(path) != ".py" {
			return werr
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		res, perr := parser.ParseFile(path, src, parser.ParseOpts{})
		if perr != nil {
			return perr
		}
		symbols = append(symbols, res.Symbols...)
		cs, cerr := parser.ExtractCalls(path, src, parser.ParseOpts{})
		if cerr != nil {
			return cerr
		}
		calls = append(calls, cs...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return BuildCallGraph(symbols, calls)
}

// pyEdge renders "caller -> recv.name => callee" for one fixture edge; the
// callee is "<file>:<name>:<kind>" or "none".
func pyEdge(e CallEdge) string {
	callee := "none"
	if e.Callee != nil {
		callee = filepath.Base(e.Callee.File) + ":" + e.Callee.Name + ":" + string(e.Callee.Kind)
	}
	caller := "?"
	if e.Caller != nil {
		caller = e.Caller.Name
	}
	call := e.CalleeName
	if e.Receiver != "" {
		call = e.Receiver + "." + call
	}
	return caller + " -> " + call + " => " + callee
}

// TestBuildCallGraph_PythonQualifiedCallPrecision pins #971: a qualified Python
// call binds a module-level function only through the function's own module,
// never through a bare same-name match, and a stdlib module receiver binds
// nothing the repo defines.
func TestBuildCallGraph_PythonQualifiedCallPrecision(t *testing.T) {
	g := pyResolveFixture(t)
	got := map[string]bool{}
	for _, e := range g.Edges {
		got[pyEdge(e)] = true
		if e.Receiver == "self" && e.CalleeName == "helper" && e.Callee != nil && e.Callee.Receiver != "Service" {
			t.Errorf("self.helper resolved to %q, want Service", e.Callee.Receiver)
		}
	}

	mustHave := []string{
		"record -> self.append => app.py:append:method",
		// self.m() is a method call: the class method wins over a same-named
		// module-level function that comes first in the file.
		"run -> self.helper => app.py:helper:method",
		// A bare call is a plain function call.
		"run -> helper => app.py:helper:function",
		"main -> helper => app.py:helper:function",
		// module.func() through the function's own module (global unique and
		// same-dir tiers).
		"main -> arrays.array => arrays.py:array:function",
		"main -> utils.util_fn => utils.py:util_fn:function",
		"main -> helpers.util_fn => utils.py:util_fn:function",
	}
	for _, want := range mustHave {
		if !got[want] {
			t.Errorf("missing edge %q\nhave: %v", want, keys(got))
		}
	}

	mustNot := []string{
		"collect -> items.append => app.py:append:method",
		// stdlib json is not the repo's dumps (function or method).
		"dumps -> json.dumps => app.py:dumps:function",
		"dumps -> json.dumps => app.py:dumps:method",
		"main -> json.dumps => app.py:dumps:function",
		"main -> json.dumps => app.py:dumps:method",
		// os.path.join and np.array are not the repo's join/array.
		"main -> path.join => utils.py:join:function",
		"main -> np.array => arrays.py:array:function",
	}
	for _, bad := range mustNot {
		if got[bad] {
			t.Errorf("false edge %q", bad)
		}
	}
	for k := range got {
		if strings.Contains(k, "json.dumps => ") && !strings.HasSuffix(k, "=> none") {
			t.Errorf("json.dumps must stay unresolved, got %q", k)
		}
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestBuildCallGraph_PythonStdlibReceiverGuards pins the conservative edges of
// the #971 rule: a stdlib-looking receiver is the library only when the repo
// does not define a module or symbol of that name, and a bare call is untouched.
func TestBuildCallGraph_PythonStdlibReceiverGuards(t *testing.T) {
	shadowMod := []*parser.Symbol{
		{Name: "dumps", Kind: parser.KindFunction, File: "/r/json.py", StartLine: 1, EndLine: 3},
		{Name: "main", Kind: parser.KindFunction, File: "/r/app.py", StartLine: 1, EndLine: 5},
	}
	sameFileVar := []*parser.Symbol{
		{Name: "json", Kind: parser.KindVar, File: "/r/app.py", StartLine: 1, EndLine: 1},
		{Name: "dumps", Kind: parser.KindMethod, File: "/r/app.py", StartLine: 3, EndLine: 4},
		{Name: "main", Kind: parser.KindFunction, File: "/r/app.py", StartLine: 6, EndLine: 9},
	}
	bare := []*parser.Symbol{
		{Name: "dumps", Kind: parser.KindFunction, File: "/r/app.py", StartLine: 1, EndLine: 2},
		{Name: "main", Kind: parser.KindFunction, File: "/r/app.py", StartLine: 4, EndLine: 6},
	}
	importedJSON := parser.CallSite{Name: "dumps", Receiver: "json", ReceiverModule: "json", File: "/r/app.py", Line: 3}
	setCallImportNames(t, &importedJSON, map[string]string{"json": "json"})
	cases := []struct {
		name    string
		symbols []*parser.Symbol
		call    parser.CallSite
		want    string // callee file:name, "" for none
	}{
		{"repo json.py keeps json.dumps", shadowMod, importedJSON, "/r/json.py:dumps"},
		{"same-file json symbol keeps the method", sameFileVar, parser.CallSite{Name: "dumps", Receiver: "json", File: "/r/app.py", Line: 7}, "/r/app.py:dumps"},
		{"bare call still binds", bare, parser.CallSite{Name: "dumps", File: "/r/app.py", Line: 5}, "/r/app.py:dumps"},
		{"self never binds a module function", bare, parser.CallSite{Name: "dumps", Receiver: "self", File: "/r/app.py", Line: 5}, ""},
		{"unknown receiver never binds a module function", bare, parser.CallSite{Name: "dumps", Receiver: "codec", File: "/r/app.py", Line: 5}, ""},
	}
	for _, tc := range cases {
		g := BuildCallGraph(tc.symbols, []parser.CallSite{tc.call})
		got := ""
		if len(g.Edges) == 1 && g.Edges[0].Callee != nil {
			got = g.Edges[0].Callee.File + ":" + g.Edges[0].Callee.Name
		}
		if got != tc.want {
			t.Errorf("%s: callee = %q, want %q", tc.name, got, tc.want)
		}
	}
}
