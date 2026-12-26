package compound_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/compound"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestPrepareChange_Basic(t *testing.T) {
	t.Parallel()
	target := makeFunc("ProcessOrder", "order.go", 10, 40)
	caller1 := makeFunc("HandleRequest", "handler.go", 5, 30)
	caller2 := makeFunc("RunBatch", "batch.go", 15, 50)

	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, caller1, caller2},
		Edges: []callgraph.CallEdge{
			{Caller: caller1, Callee: target, CalleeName: "ProcessOrder", Line: 20},
			{Caller: caller2, Callee: target, CalleeName: "ProcessOrder", Line: 35},
		},
		Tier: "basic",
	}

	result := compound.PrepareChange(context.Background(), cg, "ProcessOrder", compound.PrepareChangeOpts{})

	if !result.Found {
		t.Fatal("expected found=true for existing symbol")
	}
	if result.Symbol.Name != "ProcessOrder" {
		t.Errorf("expected symbol name ProcessOrder, got %s", result.Symbol.Name)
	}
	if result.Impact == nil {
		t.Fatal("expected impact result to be populated")
	}
	if result.Impact.TotalAffected == 0 {
		t.Error("expected at least one affected caller")
	}
	if result.IsDead {
		t.Error("expected is_dead=false for symbol with callers")
	}
	if result.Tier != "basic" {
		t.Errorf("expected tier basic, got %s", result.Tier)
	}
}

// Production path: an extension registered with an outside module is live for
// both prepare_change and the dead_code list, while a same-named type in another
// package that nothing hands over stays dead.
//
// Mutation that must turn it RED: drop the cg.ExternalMethods loop in
// deadcode.Analyze.
func TestPrepareChange_ExternalInterfaceCallback(t *testing.T) {
	dir := t.TempDir()
	const extension = "type Ext struct{}\n\nfunc (*Ext) Extend() {}\n"
	for name, src := range map[string]string{
		"ext/go.mod":         "module example.com/ext\n\ngo 1.22\n",
		"ext/ext.go":         "package ext\n\ntype Extender interface{ Extend() }\n\nfunc Register(...Extender) {}\n",
		"repo/go.mod":        "module example.com/repo\n\ngo 1.22\n\nrequire example.com/ext v0.0.0\n\nreplace example.com/ext => ../ext\n",
		"repo/used/used.go":  "package used\n\nimport \"example.com/ext\"\n\n" + extension + "\nfunc Install() { ext.Register(&Ext{}) }\n",
		"repo/idle/other.go": "package idle\n\n" + extension,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cg, err := callgraph.BuildFromRepo(context.Background(), callgraph.TraceRepoInput{Root: filepath.Join(dir, "repo")})
	if err != nil {
		t.Fatalf("BuildFromRepo: %v", err)
	}
	if cg.Backend != callgraph.BackendGoTypes {
		t.Fatalf("backend = %q, want the typed graph (warm=%q)", cg.Backend, cg.Warm)
	}

	checked := 0
	for _, sym := range cg.Symbols {
		if sym.Name != "Extend" {
			continue
		}
		checked++
		wantDead := filepath.Base(sym.File) == "other.go"
		res := compound.PrepareChange(context.Background(), cg, "Extend", compound.PrepareChangeOpts{Target: sym})
		if mentioned := strings.Contains(strings.Join(res.Warnings, " "), "external Go interface"); mentioned == wantDead {
			t.Errorf("%s: unexpected interface evidence: %v", sym.File, res.Warnings)
		}
		if wantDead {
			pending := *cg
			pending.Warm = callgraph.WarmPending
			cold := compound.PrepareChange(context.Background(), &pending, "Extend", compound.PrepareChangeOpts{Target: sym})
			if cold.IsDead || !strings.Contains(strings.Join(cold.Warnings, " "), "incomplete") {
				t.Errorf("pending analysis must keep the method undecided: %+v", cold)
			}
		}
		if res.IsDead != wantDead {
			t.Errorf("%s: is_dead = %v, want %v", sym.File, res.IsDead, wantDead)
		}
		listed := false
		for _, d := range res.DeadCode.DeadSymbols {
			listed = listed || d.Name == sym.Name && d.File == sym.File
		}
		if listed != wantDead {
			t.Errorf("%s: listed dead = %v, want %v", sym.File, listed, wantDead)
		}
	}
	if checked != 2 {
		t.Fatalf("checked %d Extend methods, want 2", checked)
	}
}

// coverageGraph has A.Run (lines 5-8) and the target B.Run (lines 10-12) in
// nested/x.go, module example.com/nested. TestB calls B.Run; TestA only A.Run.
func coverageGraph(t *testing.T) (string, *callgraph.CallGraph, *parser.Symbol) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, module := range map[string]string{"go.mod": "example.com/repo", "nested/go.mod": "example.com/nested"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("module "+module+" // comment\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	symbol := func(kind parser.NodeKind, receiver, name, file string, start, end uint32) *parser.Symbol {
		return &parser.Symbol{
			Name: name, Receiver: receiver, Kind: kind, Language: "go", File: filepath.Join(root, "nested", file),
			StartLine: start, EndLine: end, Signature: "func " + name + "(t *testing.T)",
		}
	}
	runA := symbol(parser.KindMethod, "A", "Run", "x.go", 5, 8)
	target := symbol(parser.KindMethod, "B", "Run", "x.go", 10, 12)
	testA := symbol(parser.KindFunction, "", "TestA", "x_test.go", 5, 7)
	testB := symbol(parser.KindFunction, "", "TestB", "x_test.go", 9, 11)
	return root, &callgraph.CallGraph{
		Tier:    "basic",
		Symbols: []*parser.Symbol{runA, target, testA, testB},
		Edges: []callgraph.CallEdge{
			{Caller: testA, Callee: runA, CalleeName: "Run", Line: 6},
			{Caller: testB, Callee: target, CalleeName: "Run", Line: 10},
		},
	}, target
}

func TestPrepareChange_CoverageProfileDecidesExecution(t *testing.T) {
	t.Parallel()
	root, cg, target := coverageGraph(t)
	const file = "example.com/nested/x.go"
	for name, tc := range map[string]struct{ profile, want string }{
		"module path hit":       {"mode: set\n" + file + ":10.20,12.2 1 1\n", compound.ExecutionReached},
		"repo-relative hit":     {"mode: count\r\nnested/x.go:10.20,12.2 1 7\r\n", compound.ExecutionReached},
		"one of two blocks hit": {"mode: atomic\n" + file + ":10.20,11.9 1 3\n" + file + ":11.9,12.2 1 0\n", compound.ExecutionReached},
		"zero hits":             {"mode: set\n" + file + ":10.20,12.2 1 0\n", compound.ExecutionNotReached},
		"only the namesake hit": {"mode: set\n" + file + ":5.20,8.2 1 1\n" + file + ":10.20,12.2 1 0\n", compound.ExecutionNotReached},
		"no target record":      {"mode: set\n" + file + ":5.20,8.2 1 1\n", compound.ExecutionUnknown},
		"empty":                 {"", compound.ExecutionUnknown},
		"no mode line":          {file + ":10.20,12.2 1 1\n", compound.ExecutionUnknown},
		"garbage after a hit":   {"mode: set\n" + file + ":10.20,12.2 1 1\nPASS\n", compound.ExecutionUnknown},
		"negative count":        {"mode: set\n" + file + ":10.20,12.2 1 -1\n", compound.ExecutionUnknown},
		"reversed range":        {"mode: set\n" + file + ":12.2,10.20 1 1\n", compound.ExecutionUnknown},
		"basename":              {"mode: set\nx.go:10.20,12.2 1 1\n", compound.ExecutionUnknown},
		"path suffix":           {"mode: set\nother/nested/x.go:10.20,12.2 1 1\n", compound.ExecutionUnknown},
		"outer module path":     {"mode: set\nexample.com/repo/nested/x.go:10.20,12.2 1 1\n", compound.ExecutionUnknown},
		"absolute path":         {"mode: set\n" + filepath.Join(root, "nested/x.go") + ":10.20,12.2 1 1\n", compound.ExecutionUnknown},
		"shifted lines":         {"mode: set\n" + file + ":9.20,11.2 1 1\n", compound.ExecutionUnknown},
		"oversized":             {"mode: set\n" + strings.Repeat(file+":10.20,12.2 1 1\n", 10_000), compound.ExecutionUnknown},
	} {
		sel := compound.PrepareChange(context.Background(), cg, "B.Run", compound.PrepareChangeOpts{
			Root: root, Target: target,
			TestCoverage: []compound.TestCoverage{{Test: "TestB", File: "nested/x_test.go", Profile: tc.profile}},
		}).TestSelection
		if sel == nil || len(sel.Tests) != 1 || sel.Tests[0].Test != "TestB" || sel.Tests[0].Distance != 1 {
			t.Fatalf("%s: want only TestB at distance 1, got %+v", name, sel)
		}
		if got := sel.Tests[0].Execution; got != tc.want {
			t.Errorf("%s: execution = %s, want %s (%v)", name, got, tc.want, sel.EvidenceIssues)
		}
		if unknown := tc.want == compound.ExecutionUnknown; unknown != (len(sel.EvidenceIssues) == 1) || unknown != (sel.Tests[0].Evidence == "") {
			t.Errorf("%s: unsettled evidence must be explained and only settled evidence labelled: %+v", name, sel)
		}
	}
}

// A target sharing a line with another function cannot be told apart by line.
func TestPrepareChange_CoverageOnSharedLineStaysUnknown(t *testing.T) {
	t.Parallel()
	root, cg, target := coverageGraph(t)
	cg.Symbols[0].EndLine = target.StartLine
	sel := compound.PrepareChange(context.Background(), cg, "B.Run", compound.PrepareChangeOpts{
		Root: root, Target: target,
		TestCoverage: []compound.TestCoverage{{Test: "TestB", File: "nested/x_test.go", Profile: "mode: set\nnested/x.go:10.20,12.2 1 1\n"}},
	}).TestSelection
	if sel.Reached != 0 || sel.Unknown != 1 || len(sel.EvidenceIssues) != 1 {
		t.Errorf("want unknown with a reason, got %+v", sel)
	}
}

func TestPrepareChange_NoTestSelectionOutsideGoProduction(t *testing.T) {
	t.Parallel()
	py := pyGraph(0)
	if sel := compound.PrepareChange(context.Background(), py, py.Symbols[0].Name, compound.PrepareChangeOpts{}).TestSelection; sel != nil {
		t.Errorf("python target: %+v", sel)
	}
	_, cg, _ := coverageGraph(t)
	if sel := compound.PrepareChange(context.Background(), cg, "TestA", compound.PrepareChangeOpts{}).TestSelection; sel != nil {
		t.Errorf("test target: %+v", sel)
	}
}

func TestPrepareChange_NotFound(t *testing.T) {
	t.Parallel()
	sym := makeFunc("existingFunc", "file.go", 1, 10)

	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{sym},
		Edges:   nil,
		Tier:    "basic",
	}

	result := compound.PrepareChange(context.Background(), cg, "missingSymbol", compound.PrepareChangeOpts{})

	if result.Found {
		t.Error("expected found=false for missing symbol")
	}
	if result.DeadCode != nil {
		t.Error("expected dead_code to be nil when symbol not found")
	}
	if result.Symbol.Name != "" {
		t.Error("expected empty symbol when not found")
	}
}

func TestPrepareChange_IsDead(t *testing.T) {
	t.Parallel()
	// unexported symbol with no callers → should appear in dead code
	orphan := &parser.Symbol{
		Name:      "orphanHelper",
		Kind:      parser.KindFunction,
		File:      "internal.go",
		StartLine: 5,
		EndLine:   15,
	}
	other := makeFunc("MainEntry", "main.go", 1, 5)

	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{orphan, other},
		Edges:   nil,
		Tier:    "basic",
	}

	result := compound.PrepareChange(context.Background(), cg, "orphanHelper", compound.PrepareChangeOpts{})

	if !result.Found {
		t.Fatal("expected found=true for existing symbol")
	}
	if !result.IsDead {
		t.Error("expected is_dead=true for unexported symbol with no callers")
	}
	if len(result.Warnings) == 0 || strings.Contains(result.Warnings[0], "consider removing") {
		t.Errorf("without a reference checker, report a static candidate only: %v", result.Warnings)
	}
}

// shelfGraph builds a Go repo where Shelf.Deliver is unused and the namesake
// Crate.Deliver is called (live).
func shelfGraph() (*callgraph.CallGraph, *parser.Symbol, *parser.Symbol) {
	shelfDeliver := &parser.Symbol{
		Name: "Deliver", Kind: parser.KindMethod, Receiver: "Shelf", Language: "go",
		File: "shelf.go", StartLine: 10, EndLine: 20,
	}
	crateDeliver := &parser.Symbol{
		Name: "Deliver", Kind: parser.KindMethod, Receiver: "Crate", Language: "go",
		File: "crate.go", StartLine: 30, EndLine: 40,
	}
	caller := &parser.Symbol{
		Name: "Run", Kind: parser.KindFunction, Language: "go",
		File: "run.go", StartLine: 1, EndLine: 9,
	}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{shelfDeliver, crateDeliver, caller},
		Edges:   []callgraph.CallEdge{{Caller: caller, Callee: crateDeliver, CalleeName: "Deliver", Line: 5}},
		Tier:    "basic",
	}
	return cg, shelfDeliver, crateDeliver
}

func TestPrepareChange_QualifiedMethodResolvesSymbolAndDead(t *testing.T) {
	t.Parallel()
	cg, shelf, _ := shelfGraph()

	res := compound.PrepareChange(context.Background(), cg, "Shelf.Deliver", compound.PrepareChangeOpts{})
	if !res.Found {
		t.Fatal("expected found=true for Shelf.Deliver")
	}
	if res.Symbol.Name != "Deliver" || res.Symbol.Receiver != "Shelf" || res.Symbol.File != shelf.File ||
		res.Symbol.StartLine != shelf.StartLine {
		t.Errorf("symbol not populated from the qualified target: %+v", res.Symbol)
	}
	if !res.IsDead {
		t.Error("Shelf.Deliver has no callers: want is_dead=true")
	}

	live := compound.PrepareChange(context.Background(), cg, "Crate.Deliver", compound.PrepareChangeOpts{})
	if live.Symbol.File != "crate.go" {
		t.Errorf("Crate.Deliver symbol file = %q, want crate.go", live.Symbol.File)
	}
	if live.IsDead {
		t.Error("Crate.Deliver is called: want is_dead=false")
	}
}

// TestPrepareChange_UnusedNamesakeDoesNotPoisonLiveMethod: the bare name
// resolves (like impact) to the first match, and dead matching uses that
// target's file and line, so an unused namesake elsewhere never flips it.
func TestPrepareChange_UnusedNamesakeDoesNotPoisonLiveMethod(t *testing.T) {
	t.Parallel()
	cg, _, crate := shelfGraph()
	// Make the live method the first bare-name match.
	cg.Symbols[0], cg.Symbols[1] = cg.Symbols[1], cg.Symbols[0]

	res := compound.PrepareChange(context.Background(), cg, "Deliver", compound.PrepareChangeOpts{})
	if res.Symbol.File != crate.File {
		t.Fatalf("bare Deliver resolved to %q, want %q", res.Symbol.File, crate.File)
	}
	if res.IsDead {
		t.Error("live Deliver flagged dead because of the unused Shelf.Deliver namesake")
	}
	if len(res.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", res.Warnings)
	}
}

func TestPrepareChange_BareNameDeadUsesTargetIdentity(t *testing.T) {
	t.Parallel()
	cg, shelf, _ := shelfGraph() // Shelf.Deliver (dead) is the first bare match
	res := compound.PrepareChange(context.Background(), cg, "Deliver", compound.PrepareChangeOpts{})
	if res.Symbol.File != shelf.File {
		t.Fatalf("bare Deliver resolved to %q, want %q", res.Symbol.File, shelf.File)
	}
	if !res.IsDead {
		t.Error("unused first-match Deliver should be dead")
	}
}

// scopedFake is a fake ox-codes /search/scoped endpoint. It records every
// request body and answers by pattern: names in refs match, status != 0 fails.
type scopedFake struct {
	mu     sync.Mutex
	reqs   []oxcodes.ScopedSearchInput
	refs   map[string]bool
	status int
	srv    *httptest.Server
}

func newScopedFake(t *testing.T, refs ...string) *scopedFake {
	t.Helper()
	f := &scopedFake{refs: make(map[string]bool)}
	for _, r := range refs {
		f.refs[r] = true
	}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in oxcodes.ScopedSearchInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.reqs = append(f.reqs, in)
		status := f.status
		hit := f.refs[strings.Trim(in.Pattern, `\b`)]
		f.mu.Unlock()
		if r.URL.Path != "/search/scoped" || status != 0 {
			if status == 0 {
				status = http.StatusNotFound
			}
			http.Error(w, "boom", status)
			return
		}
		resp := oxcodes.SearchResponse{}
		if hit {
			resp.TotalMatches = 1
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *scopedFake) client() *oxcodes.Client { return oxcodes.NewClient(f.srv.URL) }

func (f *scopedFake) requests() []oxcodes.ScopedSearchInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]oxcodes.ScopedSearchInput(nil), f.reqs...)
}

// pyGraph is a python repo with manyDead unused helpers plus registered_task,
// listed last so it sits beyond deadcode's 50-name ox-codes cap.
func pyGraph(manyDead int) *callgraph.CallGraph {
	var syms []*parser.Symbol
	for i := range manyDead {
		syms = append(syms, &parser.Symbol{
			Name: fmt.Sprintf("unused_helper_%03d", i), Kind: parser.KindFunction, Language: "python",
			File: "/repo/helpers.py", StartLine: uint32(i*10 + 1), EndLine: uint32(i*10 + 5),
		})
	}
	syms = append(syms,
		&parser.Symbol{
			Name: "registered_task", Kind: parser.KindFunction, Language: "python",
			File: "/repo/tasks.py", StartLine: 3, EndLine: 8,
		},
		&parser.Symbol{
			Name: "dispatch", Kind: parser.KindFunction, Language: "python",
			File: "/repo/tasks.py", StartLine: 10, EndLine: 14,
		})
	return &callgraph.CallGraph{Symbols: syms, Tier: "basic"}
}

func TestPrepareChange_StringReferencedTargetIsNotDead(t *testing.T) {
	t.Parallel()
	fake := newScopedFake(t, "registered_task")
	// 70 dead names: registered_task is far beyond the 50-name cap.
	cg := pyGraph(70)

	// Language is optional at the MCP boundary. Use the resolved symbol's language.
	res := compound.PrepareChange(context.Background(), cg, "registered_task", compound.PrepareChangeOpts{
		OxCodes: fake.client(), Root: "/repo",
	})
	if !res.Found {
		t.Fatal("expected found=true")
	}
	if res.IsDead {
		t.Error("registered_task is referenced via globals()[...]: want is_dead=false")
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "removing") {
			t.Errorf("must not advise removal, got warning %q", w)
		}
	}
	for _, d := range res.DeadCode.DeadSymbols {
		if d.Name == "registered_task" {
			t.Error("dead_code_summary still lists the string-referenced target")
		}
	}
	// Exactly one lookup, for the target only — no repo-wide fan-out.
	reqs := fake.requests()
	if len(reqs) != 1 {
		t.Fatalf("want 1 ox-codes request, got %d", len(reqs))
	}
	if r := reqs[0]; r.Pattern != `\bregistered_task\b` || r.Scope != "function_bodies" ||
		r.Root != "/repo" || r.Language != "python" {
		t.Errorf("unexpected scoped request: %+v", r)
	}
}

func TestPrepareChange_NoStringReferenceStaysDead(t *testing.T) {
	t.Parallel()
	fake := newScopedFake(t) // nothing referenced
	res := compound.PrepareChange(context.Background(), pyGraph(3), "registered_task", compound.PrepareChangeOpts{
		OxCodes: fake.client(), Root: "/repo", Language: "python",
	})
	if !res.IsDead {
		t.Fatal("unreferenced, uncalled target must stay dead")
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "removing") {
		t.Errorf("want the removal warning, got %v", res.Warnings)
	}
	if n := len(fake.requests()); n != 1 {
		t.Errorf("want 1 ox-codes request, got %d", n)
	}
}

func TestPrepareChange_StringReferenceCheckFailureIsNotConfident(t *testing.T) {
	t.Parallel()
	fake := newScopedFake(t)
	fake.status = http.StatusInternalServerError
	res := compound.PrepareChange(context.Background(), pyGraph(3), "registered_task", compound.PrepareChangeOpts{
		OxCodes: fake.client(), Root: "/repo", Language: "python",
	})
	if res.IsDead {
		t.Error("unverified target must not be reported as confirmed dead")
	}
	for _, ds := range res.DeadCode.DeadSymbols {
		if ds.Name == "registered_task" {
			t.Error("unverified target still listed as dead in summary")
		}
	}
	if dc := res.DeadCode; dc.DeadCount != 4 || dc.TotalFunctions != 5 || dc.DeadRatio != 4.0/5 {
		t.Errorf("inconsistent summary after failed verification: %+v", dc)
	}
	if len(res.Warnings) != 1 || strings.Contains(res.Warnings[0], "consider removing") ||
		!strings.Contains(res.Warnings[0], "do not remove") {
		t.Errorf("want a cautionary, non-deletion warning, got %v", res.Warnings)
	}
}

func TestPrepareChange_CalledTargetSkipsStringReferenceLookup(t *testing.T) {
	t.Parallel()
	fake := newScopedFake(t)
	cg, _, _ := shelfGraph()
	res := compound.PrepareChange(context.Background(), cg, "Crate.Deliver", compound.PrepareChangeOpts{
		OxCodes: fake.client(), Root: "/repo",
	})
	if res.IsDead {
		t.Error("called method must not be dead")
	}
	if n := len(fake.requests()); n != 0 {
		t.Errorf("live target must not trigger ox-codes, got %d requests", n)
	}
}
