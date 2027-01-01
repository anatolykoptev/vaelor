package callgraph

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// writeGoFixture materialises files (relative path -> source) under a fresh
// temp dir. withModule adds a go.mod so BuildFromRepo runs the go/types pass
// (enhanced tier); without it the graph stays on the tree-sitter tier.
func writeGoFixture(t *testing.T, withModule bool, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if withModule {
		files["go.mod"] = "module example.com/scoped\n\ngo 1.22\n"
	}
	for rel, src := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// edgesFrom returns "callee@dir" strings for every RESOLVED edge out of caller.
func resolvedCallees(t *testing.T, cg *CallGraph, caller string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, e := range cg.Edges {
		if e.Caller == nil || e.Caller.Name != caller || e.Callee == nil {
			continue
		}
		out[e.Callee.Name+"@"+filepath.Base(filepath.Dir(e.Callee.File))] = true
	}
	return out
}

func assertOneCalleeFile(t *testing.T, cg *CallGraph, caller, calleeName, wantSuffix string) {
	t.Helper()
	var got []string
	for _, e := range cg.Edges {
		if e.Caller == nil || e.Caller.Name != caller || e.CalleeName != calleeName || e.Callee == nil {
			continue
		}
		got = append(got, filepath.ToSlash(e.Callee.File))
	}
	if len(got) != 1 || !strings.HasSuffix(got[0], wantSuffix) {
		t.Errorf("%s %s target = %v, want one file ending %s", caller, calleeName, got, wantSuffix)
	}
}

// TestBuildFromRepo_GoReferenceScoping pins Go's scoping rules for the
// heuristic argument-position / struct-literal-value captures (@call.argref,
// @call.argref_method), which the call graph resolves by bare name:
//
//   - a bare identifier is never a method (Go has no implicit receiver), and
//     never names a symbol outside its own package;
//   - a value selector (`p.Run`) never denotes a package-level function of the
//     SAME package, and a cross-package function is only reached through a
//     qualifier that names that package.
//
// Before the fix a local variable `f` passed as an argument bound to the one
// repo method named `f`, and `Run: p.Run` (a field read) bound to the one repo
// function `Run` — both wrong edges that the enhanced tier kept (MergeCallGraphs
// appends tree-sitter edges the typed pass did not produce).
func TestBuildFromRepo_GoReferenceScoping(t *testing.T) {
	for _, tc := range []struct {
		name       string
		withModule bool
		wantTier   string
	}{
		{"tree-sitter tier", false, "basic"},
		{"enhanced tier keeps unmatched tree-sitter edges", true, "enhanced"},
	} {
		t.Run(tc.name, func(t *testing.T) { checkGoReferenceScoping(t, tc.withModule, tc.wantTier) })
	}
}

func checkGoReferenceScoping(t *testing.T, withModule bool, wantTier string) {
	t.Helper()
	dir := writeGoFixture(t, withModule, map[string]string{
		// Caller: `f` and `p` are locals/params; Register's args are the
		// heuristic captures.
		"app/app.go": `package app

import "example.com/scoped/ext"

type Item struct{ Name string }

type Source struct{ Run func() }

func Process(f *Item, p Source) {
	Consume(f)
	_ = Plan{Run: p.Run}
	Register("hook", handler)
	Register("ext", ext.Handle)
}

type Plan struct{ Run func() }

func handler() {}

func Consume(*Item) {}

func Register(string, func()) {}
`,
		// The ONLY method named f in the repo, in another package.
		"printer/printer.go": `package printer

type Printer struct{}

func (p Printer) f(format string) {}
`,
		// The ONLY function named Run in the repo, in another package.
		"runner/runner.go": `package runner

func Run() {}
`,
		// A genuinely package-qualified function reference.
		"ext/ext.go": `package ext

func Handle() {}
`,
	})

	cg, err := BuildFromRepo(context.Background(), TraceRepoInput{Root: dir, Language: "go"})
	if err != nil {
		t.Fatalf("BuildFromRepo: %v", err)
	}
	if cg.Tier != wantTier {
		t.Fatalf("tier = %q, want %q (fixture does not exercise the intended leg)", cg.Tier, wantTier)
	}
	got := resolvedCallees(t, cg, "Process")

	// Wrong edges: local var `f` -> method f; field read `p.Run` -> func Run.
	if got["f@printer"] {
		t.Errorf("Process -> printer.f: a bare local identifier bound to a method of another package; edges=%v", got)
	}
	if got["Run@runner"] {
		t.Errorf("Process -> runner.Run: a value selector p.Run bound to a function it cannot name; edges=%v", got)
	}

	// Real references must survive, or dead_code would flag live handlers.
	if !got["handler@app"] {
		t.Errorf("Process -> app.handler (same-package function reference) was dropped; edges=%v", got)
	}
	if !got["Handle@ext"] {
		t.Errorf("Process -> ext.Handle (package-qualified function reference) was dropped; edges=%v", got)
	}
	if !got["Consume@app"] {
		t.Errorf("Process -> app.Consume (plain call) was dropped; edges=%v", got)
	}
}

// TestBuildFromRepo_GoBareCallNeverMethod pins the call (not reference) side:
// `f(x)` where f is a local func value must not bind to a method f, even when
// that method sits in the caller's own package — a bare identifier cannot name
// a method.
func TestBuildFromRepo_GoBareCallNeverMethod(t *testing.T) {
	dir := writeGoFixture(t, false, map[string]string{
		"pkg/a.go": `package pkg

type W struct{}

func (w W) f(s string) {}

func Use(f func(string)) {
	f("x")
}
`,
	})
	cg, err := BuildFromRepo(context.Background(), TraceRepoInput{Root: dir, Language: "go"})
	if err != nil {
		t.Fatalf("BuildFromRepo: %v", err)
	}
	if got := resolvedCallees(t, cg, "Use"); got["f@pkg"] {
		t.Errorf("Use -> W.f: bare call of a local func value bound to a method; edges=%v", got)
	}
}

// TestBuildFromRepo_GoValueSelectorNeverSamePackageFunc: `p.Sync` where Sync is
// a package-level function of the caller's own package is a field or method
// selector on the value p — a package never qualifies its own names.
func TestBuildFromRepo_GoValueSelectorNeverSamePackageFunc(t *testing.T) {
	dir := writeGoFixture(t, false, map[string]string{
		"pkg/a.go": `package pkg

type Hooks struct{ Sync func() }

func Sync() {}

func Wire(p Hooks) Hooks {
	return Hooks{Sync: p.Sync}
}
`,
	})
	cg, err := BuildFromRepo(context.Background(), TraceRepoInput{Root: dir, Language: "go"})
	if err != nil {
		t.Fatalf("BuildFromRepo: %v", err)
	}
	if got := resolvedCallees(t, cg, "Wire"); got["Sync@pkg"] {
		t.Errorf("Wire -> pkg.Sync: value selector p.Sync bound to the caller's own package function; edges=%v", got)
	}
}

// tiers runs fn on the tree-sitter tier (no go.mod) and the enhanced tier
// (go.mod present, so the typed pass runs and tree-sitter edges are merged in).
func tiers(t *testing.T, fn func(t *testing.T, withModule bool, wantTier string)) {
	t.Helper()
	for _, tc := range []struct {
		name       string
		withModule bool
		wantTier   string
	}{
		{"tree-sitter tier", false, "basic"},
		{"enhanced tier", true, "enhanced"},
	} {
		t.Run(tc.name, func(t *testing.T) { fn(t, tc.withModule, tc.wantTier) })
	}
}

func buildTier(t *testing.T, dir, wantTier string) *CallGraph {
	t.Helper()
	cg, err := BuildFromRepo(context.Background(), TraceRepoInput{Root: dir, Language: "go"})
	if err != nil {
		t.Fatalf("BuildFromRepo: %v", err)
	}
	if cg.Tier != wantTier {
		t.Fatalf("tier = %q, want %q (fixture does not exercise the intended leg)", cg.Tier, wantTier)
	}
	return cg
}

// A function referenced ONLY as a value (`Register("k", q.Handle)`) must keep
// its edge however the qualifier is spelled: the typed pass emits no
// value-reference edges, so dropping it makes the function look dead. The
// qualifier is whatever the referencing file's import table says -- an alias,
// or the imported package's `package` clause name -- never the directory base
// (`foo-go` declares `package foo`; `vx/v2` declares `package vx`).
func TestBuildFromRepo_GoQualifiedReferenceSpellings(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/app.go": `package app

import (
	"strconv"
	"strings"
	ext2 "example.com/scoped/ext"
	"example.com/scoped/foo-go"
	"example.com/scoped/vx/v2"
)

func Register(string, func()) {}

func RefAlias()   { Register("a", ext2.HandleAlias) }
func RefDirName() { Register("b", foo.HandleFoo) }
func RefV2()      { Register("c", vx.HandleV2) }
`,
			"ext/ext.go":    "package ext\n\nfunc HandleAlias() {}\n",
			"foo-go/foo.go": "package foo\n\nfunc HandleFoo() {}\n",
			"vx/v2/vx.go":   "package vx\n\nfunc HandleV2() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		for caller, want := range map[string]string{
			"RefAlias":   "HandleAlias@ext",
			"RefDirName": "HandleFoo@foo-go",
			"RefV2":      "HandleV2@v2",
		} {
			if got := resolvedCallees(t, cg, caller); !got[want] {
				t.Errorf("%s -> %s: value reference through an import spelling the directory base does not match was dropped; edges=%v", caller, want, got)
			}
		}
	})
}

// With the import table the qualifier picks the package even when the function
// name is not unique repo-wide.
func TestBuildFromRepo_GoQualifiedReferencePicksImportedPackage(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/app.go": `package app

import other "example.com/scoped/b"

func Register(string, func()) {}

func Wire() { Register("a", other.Handle) }
`,
			"a/a.go": "package a\n\nfunc Handle() {}\n",
			"b/b.go": "package b\n\nfunc Handle() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		got := resolvedCallees(t, cg, "Wire")
		if !got["Handle@b"] || got["Handle@a"] {
			t.Errorf("Wire must reference b.Handle only; edges=%v", got)
		}
	})
}

// Two imported packages may share the same last path element. The import path
// must still pick the package whose directory matches the longest suffix:
// `example.com/scoped/a/util` is a/util even though b/util agrees on "util".
func TestBuildFromRepo_GoSameLeafImportPrefersLongestSuffix(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/app.go": `package app

import (
	"example.com/scoped/a/util"
	butil "example.com/scoped/b/util"
)

func Register(string, func()) {}

func RefUtil()  { Register("a", util.Handle) }
func RefBUtil() { Register("b", butil.Handle) }
`,
			"a/util/util.go": "package util\n\nfunc Handle() {}\n",
			"b/util/util.go": "package util\n\nfunc Handle() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		assertOneCalleeFile(t, cg, "RefUtil", "Handle", "/a/util/util.go")
		assertOneCalleeFile(t, cg, "RefBUtil", "Handle", "/b/util/util.go")
	})
}

// Dot imports are file-scoped, so two files may import same-leaf packages
// independently; each must still bind through its own longest suffix match.
func TestBuildFromRepo_GoSameLeafDotImportPrefersLongestSuffix(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/register.go": "package app\n\nfunc Register(string, func()) {}\n",
			"app/ref_a.go": `package app

import . "example.com/scoped/a/util"

func RefDotA() { Register("a", Handle) }
`,
			"app/ref_b.go": `package app

import . "example.com/scoped/b/util"

func RefDotB() { Register("b", Handle) }
`,
			"a/util/util.go": "package util\n\nfunc Handle() {}\n",
			"b/util/util.go": "package util\n\nfunc Handle() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		assertOneCalleeFile(t, cg, "RefDotA", "Handle", "/a/util/util.go")
		assertOneCalleeFile(t, cg, "RefDotB", "Handle", "/b/util/util.go")
	})
}

// An external test package (`package x_test`, same dir) reaches x only through
// `x.Foo`. The target sits in the caller's directory but in another package.
func TestBuildFromRepo_GoExternalTestPackageQualifiedCall(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"ext/ext.go": "package ext\n\nfunc OnlyTested() {}\n",
			"ext/ext_test.go": `package ext_test

import (
	"strconv"
	"strings"
	"testing"

	"example.com/scoped/ext"
)

func TestX(t *testing.T) { ext.OnlyTested() }
`,
			// Same name elsewhere: the repo-wide unique-name tier cannot decide.
			"other/other.go": "package other\n\nfunc OnlyTested() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		got := resolvedCallees(t, cg, "TestX")
		if !got["OnlyTested@ext"] || got["OnlyTested@other"] {
			t.Errorf("TestX -> ext.OnlyTested lost (or bound to the wrong package); edges=%v", got)
		}
	})
}

// `import . "pkg"` puts pkg's exported names in file scope: a bare identifier
// may then name a function of another package.
func TestBuildFromRepo_GoDotImport(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/app.go": `package app

import . "example.com/scoped/dot"

func Register(string, func()) {}

func CallDot() { DotFn() }
func RefDot()  { Register("d", DotFn) }
`,
			"dot/dot.go": "package dot\n\nfunc DotFn() {}\n",
			// A same-named function in a package that is NOT dot-imported.
			"elsewhere/e.go": "package elsewhere\n\nfunc DotFn() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		for _, caller := range []string{"CallDot", "RefDot"} {
			got := resolvedCallees(t, cg, caller)
			if !got["DotFn@dot"] || got["DotFn@elsewhere"] {
				t.Errorf("%s -> dot.DotFn lost (or bound to a non-imported package); edges=%v", caller, got)
			}
		}
	})
}

// Two dot imports exporting the same name is ambiguous: no edge may be made.
// Without the resolver's ambiguity check every candidate is bound, so this
// pins the check on the tree-sitter tier. The go/types-enriched tier is not
// asserted: the typed pass binds the ambiguous identifier to the first
// imported package (one.DotFn) regardless of the check, so no tree-sitter-style
// ambiguity assertion holds there.
func TestBuildFromRepo_GoDotImportAmbiguous(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		if withModule {
			t.Skip("go/types binds the ambiguous ident to the first-imported package (DotFn@one); the ambiguity check only governs the tree-sitter resolver")
		}
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/app.go": `package app

import (
	. "example.com/scoped/one"
	. "example.com/scoped/two"
)

func CallDot() { DotFn() }
`,
			"one/one.go": "package one\n\nfunc DotFn() {}\n",
			"two/two.go": "package two\n\nfunc DotFn() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		got := resolvedCallees(t, cg, "CallDot")
		if got["DotFn@one"] || got["DotFn@two"] {
			t.Errorf("ambiguous dot imports made an edge; edges=%v", got)
		}
	})
}

// Shared L2 entries built by an older resolver must not be read back by this
// binary: the resolver version is part of the key prefix.
func TestCGL2PrefixCarriesResolverVersion(t *testing.T) {
	if ResolverVersion < 12 { // 12: qualified Rust paths and reference-only caller semantics
		t.Errorf("ResolverVersion = %d: edges changed for unchanged source, graphs cached by version 11 must be ignored", ResolverVersion)
	}
	want := "r" + strconv.Itoa(ResolverVersion) + ":"
	if !strings.HasSuffix(cgL2Prefix, want) {
		t.Errorf("cgL2Prefix = %q, want suffix %q", cgL2Prefix, want)
	}
}

// A method called through a value in an external test package targets the
// package under test (same directory), even when other packages declare a
// method with the same name: without types, the pair x / x_test is one family.
func TestBuildFromRepo_GoExternalTestPackageMethodCall(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"ext/ext.go": "package ext\n\ntype Reg struct{}\n\nfunc (r *Reg) Register() {}\n",
			"ext/ext_test.go": `package ext_test

import (
	"testing"

	"example.com/scoped/ext"
)

func TestY(t *testing.T) {
	r := &ext.Reg{}
	r.Register()
}
`,
			"other/other.go": "package other\n\ntype Reg struct{}\n\nfunc (r *Reg) Register() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		got := resolvedCallees(t, cg, "TestY")
		if !got["Register@ext"] || got["Register@other"] {
			t.Errorf("TestY -> ext.Reg.Register lost (or bound to the wrong package); edges=%v", got)
		}
	})
}

// Issue #957 item 1: readGoScope reads only a 64 KiB header prefix; when the
// package clause sits past it (here a leading block comment of ~70 KB), the
// prefix parse fails and the retry bounded by the source-size limit reads the
// header so the edge survives via the import table.
func TestBuildFromRepo_GoLeadingCommentOverHeaderLimit(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/app.go": "/*" + strings.Repeat("x", 70*1024) + "*/\npackage app\n\nimport \"example.com/scoped/dep\"\n\nfunc Run() { dep.Fn() }\n",
			"dep/dep.go": "package dep\n\nfunc Fn() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		if got := resolvedCallees(t, cg, "Run"); !got["Fn@dep"] {
			t.Errorf("Run -> dep.Fn lost: the header retry must still bind the import; edges=%v", got)
		}
	})
}

// Codex gate review of #1007 (MAJOR silent_downgrade): a file whose leading
// comment exceeds the 64 KiB header prefix must not acquire a false edge to
// an unrelated package-level function. hooks.Run() is a function-valued
// field on the receiver — not an imported package — so with the header retry
// the scope is readable and no import names hooks: no edge may be bound.
func TestBuildFromRepo_GoOversizeCommentNoFalsePackageEdge(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"app/app.go":       "/*" + strings.Repeat("x", 70*1024) + "*/\npackage app\n\nimport \"example.com/scoped/dep\"\n\ntype Hooks struct{ Run func() }\n\nfunc Wire(hooks Hooks) {\n\tdep.Fn()\n\thooks.Run()\n}\n",
			"dep/dep.go":       "package dep\n\nfunc Fn() {}\n",
			"runner/runner.go": "package runner\n\nfunc Run() {}\n",
		})
		cg := buildTier(t, dir, wantTier)
		got := resolvedCallees(t, cg, "Wire")
		if got["Run@runner"] {
			t.Errorf("Wire -> runner.Run: a function-valued field call bound to an unrelated package function; edges=%v", got)
		}
		if !got["Fn@dep"] {
			t.Errorf("Wire -> dep.Fn lost: the header retry must still bind the real import; edges=%v", got)
		}
	})
}

// calleeIDs returns "Receiver.Name@dir" for every RESOLVED edge out of caller
// whose call site spells calleeName.
func calleeIDs(cg *CallGraph, caller, calleeName string) []string {
	var out []string
	for _, e := range cg.Edges {
		if e.Caller == nil || e.Caller.Name != caller || e.CalleeName != calleeName || e.Callee == nil {
			continue
		}
		out = append(out, e.Callee.Receiver+"."+e.Callee.Name+"@"+filepath.Base(filepath.Dir(e.Callee.File)))
	}
	return out
}

// Issue #835: `h.store.Save()` calls a method through a typed struct field.
// When a test double declares the same method name, the name alone is
// ambiguous and the tree-sitter tier used to drop the production edge (or bind
// the double that shares the caller's directory). The field's declared type
// names the target, so the edge must land on the production method and on no
// same-named method of an unrelated type.
func TestBuildFromRepo_GoMethodThroughTypedField(t *testing.T) {
	tiers(t, func(t *testing.T, withModule bool, wantTier string) {
		dir := writeGoFixture(t, withModule, map[string]string{
			"store/store.go":    "package store\n\ntype Store struct{}\n\nfunc (s *Store) Save() {}\n",
			"storetest/fake.go": "package storetest\n\ntype Fake struct{}\n\nfunc (f *Fake) Save() {}\n",
			"app/handler.go": `package app

import "example.com/scoped/store"

type Handler struct {
	store *store.Store
	loose Saver
}

// Saver is an interface: a call through it has no single method target.
type Saver interface{ Save() }

func (h *Handler) Handle() { h.store.Save() }

func (h *Handler) ViaInterface() { h.loose.Save() }

func WithParam(h *Handler) { h.store.Save() }

func Unknown(x struct{ store int }) { x.store.Save() }
`,
			"local/local.go": `package local

type Saver struct{}

func (s *Saver) Save() {}

type Worker struct {
	saver *Saver
}

func (w *Worker) Run() { w.saver.Save() }
`,
			"local/local_test.go": `package local

type fakeSaver struct{}

func (f *fakeSaver) Save() {}

func useFake(w *Worker) { w.saver.Save() }
`,
		})
		cg := buildTier(t, dir, wantTier)

		for _, caller := range []string{"Handle", "WithParam"} {
			if got := calleeIDs(cg, caller, "Save"); len(got) != 1 || got[0] != "Store.Save@store" {
				t.Errorf("%s -> Save = %v, want exactly [Store.Save@store]", caller, got)
			}
		}
		for _, caller := range []string{"Run", "useFake"} {
			if got := calleeIDs(cg, caller, "Save"); len(got) != 1 || got[0] != "Saver.Save@local" {
				t.Errorf("%s -> Save = %v, want exactly [Saver.Save@local]", caller, got)
			}
		}
		// No evidence of the target type: no edge, never a guess. (go/types
		// legitimately fans an interface call out to every implementer, so the
		// interface leg is asserted on the tree-sitter tier only.)
		noEdge := []string{"Unknown"}
		if !withModule {
			noEdge = append(noEdge, "ViaInterface")
		}
		for _, caller := range noEdge {
			if got := calleeIDs(cg, caller, "Save"); len(got) != 0 {
				t.Errorf("%s -> Save = %v, want no resolved edge", caller, got)
			}
		}
		// The doubles gain no caller.
		for _, e := range cg.Edges {
			if e.Callee != nil && (e.Callee.Receiver == "Fake" || e.Callee.Receiver == "fakeSaver") &&
				e.Caller != nil && e.Caller.Name != "ViaInterface" {
				t.Errorf("double %s.Save bound to caller %s", e.Callee.Receiver, e.Caller.Name)
			}
		}
	})
}

// #835: a method called through an EMBEDDED interface field (`type Embedder
// struct{ store }`, `e.Upsert(...)`) reaches the concrete type implementing
// the interface in another package. A same-named method with another
// signature is no implementer, whatever its name. The typed pass is the only
// leg that can know this; the tree-sitter tier keeps its baseline.
func TestBuildFromRepo_GoEmbeddedInterfaceFieldDispatch(t *testing.T) {
	dir := writeGoFixture(t, true, map[string]string{
		"db/db.go": `package db

type Postgres struct{}

func (p *Postgres) Upsert(slug, body string) error { return nil }
`,
		"other/other.go": `package other

type Wrong struct{}

func (w *Wrong) Upsert(slug string) error { return nil }
`,
		"emb/emb.go": `package emb

import "example.com/scoped/db"

type store interface{ Upsert(slug, body string) error }

type Embedder struct{ store }

func (e *Embedder) Write() { _ = e.Upsert("a", "b") }

func New(p *db.Postgres) *Embedder { return &Embedder{store: p} }
`,
	})
	cg := buildTier(t, dir, "enhanced")
	got := resolvedCallees(t, cg, "Write")
	if !got["Upsert@db"] {
		t.Errorf("Write must reach db.Postgres.Upsert through the embedded interface; edges=%v", got)
	}
	if got["Upsert@other"] {
		t.Errorf("same-name wrong-signature other.Wrong.Upsert is not an implementer; edges=%v", got)
	}
}

// countDiskReads makes the resolver's disk fallback count its calls (and, when
// fail is set, refuse them) until the test ends.
func countDiskReads(t *testing.T, fail bool) *atomic.Int64 {
	t.Helper()
	var n atomic.Int64
	prev := readRepoFilePrefix.Load()
	fn := func(root, rel string, limit int64) ([]byte, error) {
		n.Add(1)
		if fail {
			return nil, errors.New("disk read refused by test")
		}
		return (*prev)(root, rel, limit)
	}
	readRepoFilePrefix.Store(&fn)
	t.Cleanup(func() { readRepoFilePrefix.Store(prev) })
	return &n
}

func edgeKeys(cg *CallGraph) []string {
	var out []string
	for _, e := range cg.Edges {
		key := e.CalleeName + "@" + strconv.Itoa(int(e.Line))
		if e.Caller != nil {
			key = e.Caller.Name + ">" + key
		}
		if e.Callee != nil {
			key += "->" + filepath.ToSlash(e.Callee.File) + ":" + strconv.Itoa(int(e.Callee.StartLine))
		}
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// The Go resolver reads each file's header (and, for field-typed receivers, its
// declarations) to apply Go's scoping rules. BuildAndEnrich has already read
// every one of those files for the parse step, so it hands the bytes over
// instead of letting the resolver reopen ~1k files one by one on the cold path.
// The fixture's edges all need a readable file: an aliased import (no directory
// name matches `d`), a package clause past the 64 KiB header prefix, and a
// method reached through a typed field next to a same-named test double.
func TestBuildAndEnrich_GoResolverReusesParsedSource(t *testing.T) {
	files := map[string]string{
		"app/app.go":        "package app\n\nimport d \"example.com/scoped/dep\"\n\nfunc Run() { d.Fn() }\n",
		"big/big.go":        "/*" + strings.Repeat("x", 70*1024) + "*/\npackage big\n\nimport \"example.com/scoped/dep\"\n\nfunc Big() { dep.Fn() }\n",
		"dep/dep.go":        "package dep\n\nfunc Fn() {}\n",
		"store/store.go":    "package store\n\ntype Store struct{}\n\nfunc (s *Store) Save() {}\n",
		"storetest/fake.go": "package storetest\n\ntype Fake struct{}\n\nfunc (f *Fake) Save() {}\n",
		"web/handler.go":    "package web\n\nimport \"example.com/scoped/store\"\n\ntype H struct{ store *store.Store }\n\nfunc (h *H) Handle() { h.store.Save() }\n",
	}
	want := map[string]string{"Run": "Fn@dep", "Big": "Fn@dep", "Handle": "Save@store"}
	check := func(t *testing.T, cg *CallGraph) {
		t.Helper()
		for caller, callee := range want {
			if got := resolvedCallees(t, cg, caller); !got[callee] || len(got) != 1 {
				t.Errorf("%s -> %s lost; edges=%v", caller, callee, got)
			}
		}
	}

	t.Run("pipeline hands over the parsed bytes", func(t *testing.T) {
		dir := writeGoFixture(t, false, files)
		reads := countDiskReads(t, true)
		res, err := BuildAndEnrich(context.Background(), PipelineOpts{Root: dir, Language: "go", MaxFileBytes: maxFileBytes})
		if err != nil {
			t.Fatal(err)
		}
		check(t, res.CG)
		if n := reads.Load(); n != 0 {
			t.Errorf("the resolver reopened %d files the parse step had already read", n)
		}
	})

	t.Run("a file without handed-over bytes is read from disk, same edges", func(t *testing.T) {
		dir := writeGoFixture(t, false, files)
		ir, err := ingest.IngestRepo(context.Background(), ingest.IngestOpts{Root: dir, Languages: []string{"go"}, MaxFileBytes: maxFileBytes})
		if err != nil {
			t.Fatal(err)
		}
		var syms []*parser.Symbol
		var calls []parser.CallSite
		pr := ingest.ParseFilesParallel(context.Background(), ir.Files, parser.ParseOpts{IncludeBody: true, IncludeImports: true, IncludeTypeRels: true}, nil)
		results := make([]parseResult, len(pr))
		for i, r := range pr {
			syms, calls = append(syms, r.Result.Symbols...), append(calls, r.Calls...)
			results[i] = parseResult{src: r.Raw}
		}
		reads := countDiskReads(t, false)
		disk := BuildCallGraphWithOpts(syms, calls, BuildOpts{})
		if reads.Load() == 0 {
			t.Fatal("without Sources the resolver must read headers from disk")
		}
		check(t, disk)
		handed := BuildCallGraphWithOpts(syms, calls, BuildOpts{Sources: goSources(ir.Files, results)})
		if a, b := strings.Join(edgeKeys(disk), "\n"), strings.Join(edgeKeys(handed), "\n"); a != b {
			t.Errorf("edges differ between the disk read and the handed-over bytes:\ndisk:\n%s\nhanded:\n%s", a, b)
		}
	})
}
