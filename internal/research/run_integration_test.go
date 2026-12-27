package research

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// fixtureRoot returns the absolute path to the committed testdata/minirepo.
func fixtureRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("testdata/minirepo")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRunEndToEndKeyword(t *testing.T) {
	t.Parallel()
	root := fixtureRoot(t)
	res, err := Run(context.Background(), Input{
		Root:       root,
		Query:      "exponential backoff retry",
		MaxTokens:  4000,
		ExpandHops: 2,
	}, Deps{AnalyzeDeps: analyze.Deps{}})
	if err != nil {
		t.Fatal(err)
	}

	if len(res.Seeds) == 0 {
		t.Fatal("expected at least one seed")
	}

	hasRetry := false
	for _, s := range res.Seeds {
		if strings.Contains(s.File, "retry/retry.go") {
			hasRetry = true
		}
	}
	if !hasRetry {
		t.Errorf("retry/retry.go must appear in seeds, got %+v", res.Seeds)
	}

	if !strings.Contains(res.Map, "WithBackoff") {
		t.Errorf("rendered map must mention WithBackoff, got:\n%s", res.Map)
	}
}

func TestRunEndToEndIncludeTests(t *testing.T) {
	t.Parallel()
	root := fixtureRoot(t)
	res, err := Run(context.Background(), Input{
		Root:         root,
		Query:        "WithBackoff",
		MaxTokens:    4000,
		ExpandHops:   1,
		IncludeTests: true,
	}, Deps{AnalyzeDeps: analyze.Deps{}})
	if err != nil {
		t.Fatal(err)
	}

	hasTest := false
	for _, lf := range res.Graph {
		if strings.HasSuffix(lf.RelPath, "_test.go") {
			hasTest = true
		}
	}
	// Test file may show up in Seeds or Graph — accept either.
	if !hasTest {
		for _, s := range res.Seeds {
			if strings.HasSuffix(s.File, "_test.go") {
				hasTest = true
			}
		}
	}
	if !hasTest {
		t.Errorf("expected retry_test.go in Seeds or Graph when IncludeTests=true; seeds=%+v graph=%+v", res.Seeds, res.Graph)
	}
}

func TestRunEndToEndFileGlob(t *testing.T) {
	t.Parallel()
	root := fixtureRoot(t)
	res, err := Run(context.Background(), Input{
		Root:      root,
		Query:     "WithBackoff",
		FileGlob:  "retry/**",
		MaxTokens: 4000,
	}, Deps{AnalyzeDeps: analyze.Deps{}})
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range res.Seeds {
		if !strings.HasPrefix(s.File, "retry/") {
			t.Errorf("FileGlob 'retry/**' must restrict to retry/, got %s", s.File)
		}
	}
}

const reuseQueryText = "where are Kotlin and Swift declarations converted into symbols"

// reuseFixture writes a small Go repo in which two handlers match the query and
// delegate to a helper whose name, receiver and doc share no word with it.
func reuseFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(rel, body string) { mustWriteFile(t, filepath.Join(root, rel), body) }
	// pickX has one caller, so it is a private detail and not a shared helper.
	handler := func(lang string) string {
		return "package lang\n\ntype " + strings.ToLower(lang) + "Handler struct{ parserBase }\n\n" +
			"// MapCapture converts a capture to a Symbol for " + lang + ".\n" +
			"func (h *" + strings.ToLower(lang) + "Handler) MapCapture(name string) *Symbol {\n" +
			"\ttrace(name)\n" +
			"\treturn h.fromIdentifier(pick" + lang + "(name))\n}\n\n" +
			"func pick" + lang + "(name string) string { return name }\n"
	}
	write("go.mod", "module example.com/reuse\n\ngo 1.24\n")
	write("lang/base.go", `package lang

type Symbol struct{ Name string }

type parserBase struct{}

// fromIdentifier copies the name and span.
func (p *parserBase) fromIdentifier(name string) *Symbol { return &Symbol{Name: name} }

func trace(string) {}
`)
	write("lang/kotlin.go", handler("Kotlin"))
	write("lang/swift.go", handler("Swift"))
	write("lang/swift.pb.go", "package lang\n\n// ConvertSwiftSymbol converts Swift declarations to symbols.\nfunc ConvertSwiftSymbol() {}\n")
	write("lang/swift_test.go", "package lang\n\nfunc convertSwiftSymbol(h *swiftHandler) { h.fromIdentifier(\"x\") }\n")

	// trace is a hub: 2 of its 12 callers are relevant.
	var hub strings.Builder
	hub.WriteString("package lang\n")
	for _, c := range "ABCDEFGHIJ" {
		hub.WriteString("\nfunc step" + string(c) + "() { trace(\"\") }\n")
	}
	write("lang/steps.go", hub.String())
	return root
}

// buildFixtureGraph runs the production parse and name resolution, without go/types.
func buildFixtureGraph(ctx context.Context, root string) (*callgraph.CallGraph, error) {
	res, err := callgraph.BuildAndEnrich(ctx, callgraph.PipelineOpts{Root: root, MaxFileBytes: 1 << 20})
	if err != nil {
		return nil, err
	}
	return res.CG, nil
}

func runReuse(t *testing.T, input Input, build func(context.Context, string) (*callgraph.CallGraph, error)) *Result {
	t.Helper()
	input.FindReuse = true
	input.IncludeCallGraph = build != nil
	res, err := Run(context.Background(), input, Deps{BuildCallGraph: build})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestRunFindReuseSurfacesSharedHelper(t *testing.T) {
	t.Parallel()
	root := reuseFixture(t)
	input := Input{Root: root, Query: reuseQueryText, Language: "go"}
	got := runReuse(t, input, buildFixtureGraph).Reuse

	if len(got) != 3 {
		t.Fatalf("want both handlers and the shared helper only, got %+v", got)
	}
	for i, file := range []string{"lang/kotlin.go", "lang/swift.go"} {
		if c := got[i]; c.File != file || c.Name != "MapCapture" || c.Relation != ReuseDirect || c.Line != 6 {
			t.Errorf("candidate %d: want direct MapCapture at %s:6, got %+v", i, file, c)
		}
	}
	helper := got[2]
	if helper.File != "lang/base.go" || helper.Name != "fromIdentifier" || helper.Receiver != "parserBase" ||
		helper.Relation != ReuseShared || helper.Line != 8 || helper.CallerCount != 2 {
		t.Errorf("want shared parserBase.fromIdentifier with 2 non-test callers, got %+v", helper)
	}
	wantRefs := []ReuseRef{
		{File: "lang/kotlin.go", Name: "MapCapture", Receiver: "kotlinHandler", Line: 8},
		{File: "lang/swift.go", Name: "MapCapture", Receiver: "swiftHandler", Line: 8},
	}
	if !slices.Equal(helper.Callers, wantRefs) {
		t.Errorf("caller sites: want %+v, got %+v", wantRefs, helper.Callers)
	}

	if again := runReuse(t, input, buildFixtureGraph).Reuse; !reflect.DeepEqual(got, again) {
		t.Errorf("ranking is not stable:\n%+v\n%+v", got, again)
	}
}

func TestRunFindReuseNegativeControls(t *testing.T) {
	t.Parallel()
	root := reuseFixture(t)

	for _, query := range []string{"kubernetes pod eviction scheduler", "swift payment invoice refund", "where are the"} {
		if got := runReuse(t, Input{Root: root, Query: query}, buildFixtureGraph).Reuse; len(got) != 0 {
			t.Errorf("query %q: want no candidates, got %+v", query, got)
		}
	}

	scoped := runReuse(t, Input{Root: root, Query: reuseQueryText, FileGlob: "lang/kotlin.go"}, buildFixtureGraph).Reuse
	if len(scoped) != 1 || scoped[0].File != "lang/kotlin.go" {
		t.Errorf("file glob must bound candidates, got %+v", scoped)
	}

	// Interface dispatch lists possible targets, which is not evidence of a call.
	dispatch := func(ctx context.Context, root string) (*callgraph.CallGraph, error) {
		cg, err := buildFixtureGraph(ctx, root)
		if err != nil {
			return nil, err
		}
		for i := range cg.Edges {
			cg.Edges[i].IsInterface = true
		}
		return cg, nil
	}
	noGraph := runReuse(t, Input{Root: root, Query: reuseQueryText}, nil)
	if !slices.Contains(noGraph.Warnings, reuseNoGraphWarning) {
		t.Errorf("a missing graph must be reported, got %v", noGraph.Warnings)
	}
	for name, got := range map[string][]ReuseCandidate{
		"interface dispatch": runReuse(t, Input{Root: root, Query: reuseQueryText}, dispatch).Reuse,
		"no graph":           noGraph.Reuse,
	} {
		if len(got) != 2 {
			t.Errorf("%s: want the two direct matches, got %+v", name, got)
		}
		for _, c := range got {
			if c.Relation != ReuseDirect || len(c.Callers) != 0 {
				t.Errorf("%s: unsupported call evidence in %+v", name, c)
			}
		}
	}

	off, err := Run(context.Background(), Input{Root: root, Query: reuseQueryText}, Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if off.Reuse != nil || len(off.Warnings) != 0 {
		t.Errorf("normal mode must not change, got reuse=%+v warnings=%v", off.Reuse, off.Warnings)
	}
}

func TestReuseEdgeSupportRejectsAmbiguousNames(t *testing.T) {
	t.Parallel()
	caller := &parser.Symbol{Name: "Run", Kind: parser.KindMethod, Receiver: "A", File: "/r/p/a.go", Language: "go"}
	closeA := &parser.Symbol{Name: "Close", Kind: parser.KindMethod, Receiver: "A", File: "/r/p/a.go", Language: "go"}
	closeB := &parser.Symbol{Name: "Close", Kind: parser.KindMethod, Receiver: "B", File: "/r/p/b.go", Language: "go"}
	only := &parser.Symbol{Name: "Flush", Kind: parser.KindMethod, Receiver: "B", File: "/r/p/b.go", Language: "go"}
	names := newNameCounts([]*parser.Symbol{caller, closeA, closeB, only})

	for _, tc := range []struct {
		name string
		edge callgraph.CallEdge
		want bool
	}{
		{"unique name", callgraph.CallEdge{Caller: caller, Callee: only, Receiver: "x"}, true},
		{"variable does not settle the type", callgraph.CallEdge{Caller: caller, Callee: closeA, Receiver: "x"}, false},
		{"resolved receiver type", callgraph.CallEdge{Caller: caller, Callee: closeB, Receiver: "*p.B"}, true},
		{"self call", callgraph.CallEdge{Caller: caller, Callee: closeA, Receiver: "self"}, true},
		{"self call to another type", callgraph.CallEdge{Caller: caller, Callee: closeB, Receiver: "self"}, false},
	} {
		if got := names.supports(&tc.edge); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestStemWordFoldsInflections(t *testing.T) {
	t.Parallel()
	for _, group := range [][]string{
		{"convert", "converts", "converted", "converting"},
		{"retry", "retries", "retried"},
		{"parse", "parses", "parsed", "parsing"},
		{"cache", "caches", "cached", "caching"},
		{"map", "maps", "mapped", "mapping"},
	} {
		for _, w := range group[1:] {
			if stemWord(w) != stemWord(group[0]) {
				t.Errorf("%s and %s must share a stem: %s, %s", group[0], w, stemWord(group[0]), stemWord(w))
			}
		}
	}
}

func TestRunEndToEndCallGraphOptIn(t *testing.T) {
	t.Parallel()
	root := fixtureRoot(t)

	// Build a stub call graph hook that returns a hand-built CallGraph
	// linking util.SafeCall → retry.WithBackoff. Verify util.go appears
	// in the expanded graph when querying for WithBackoff with
	// IncludeCallGraph=true.
	stub := func(ctx context.Context, _ string) (*callgraph.CallGraph, error) {
		safeCall := &parser.Symbol{Name: "SafeCall", File: "util/util.go", Kind: parser.KindFunction}
		withBackoff := &parser.Symbol{Name: "WithBackoff", File: "retry/retry.go", Kind: parser.KindFunction}
		return &callgraph.CallGraph{
			Edges: []callgraph.CallEdge{
				{Caller: safeCall, Callee: withBackoff, CalleeName: "WithBackoff"},
			},
		}, nil
	}

	res, err := Run(context.Background(), Input{
		Root:             root,
		Query:            "WithBackoff",
		MaxTokens:        4000,
		ExpandHops:       1,
		IncludeCallGraph: true,
	}, Deps{
		AnalyzeDeps:    analyze.Deps{},
		BuildCallGraph: stub,
	})
	if err != nil {
		t.Fatal(err)
	}

	// util/util.go should appear in the result — either via call-graph expansion
	// ("called by WithBackoff") or as a keyword seed (if the fixture already
	// references WithBackoff in util.go). Either way confirms the call-graph BFS
	// ran without error and the file is reachable.
	foundUtil := false
	for _, lf := range res.Graph {
		if lf.RelPath == "util/util.go" {
			foundUtil = true
		}
	}
	if !foundUtil {
		for _, s := range res.Seeds {
			if s.File == "util/util.go" {
				foundUtil = true
			}
		}
	}
	if !foundUtil {
		t.Errorf("expected util/util.go in Seeds or Graph when IncludeCallGraph=true; seeds=%+v graph=%+v", res.Seeds, res.Graph)
	}
}

func TestRunFindReuseQualifiedNames(t *testing.T) {
	t.Parallel()
	root := reuseFixture(t)
	// Homonyms score highly on the exact identifier but do not match the
	// requested receivers. They must not crowd the shared helper out.
	for _, name := range []string{"ada", "basic", "cpp", "dart", "elixir", "java", "ruby", "rust"} {
		code := "package lang\ntype " + name + "Handler struct{}\nfunc (h *" + name + "Handler) MapCapture() {}\n"
		mustWriteFile(t, filepath.Join(root, "lang", name+".go"), code)
	}
	in := Input{Root: root, Query: "Kotlin Swift MapCapture", Language: "go"}
	got := runReuse(t, in, buildFixtureGraph).Reuse
	if len(got) != 3 || got[2].Name != "fromIdentifier" || got[2].Relation != ReuseShared {
		t.Fatalf("unqualified homonyms displaced helper: %+v", got)
	}

	// A question word should not demand another match from a terse declaration.
	mustWriteFile(t, filepath.Join(root, "lang", "routing.go"), "package lang\nfunc acceptsStream() bool { return true }\n")
	in.Query = "check whether client accepts stream transport"
	got = runReuse(t, in, nil).Reuse
	if len(got) != 1 || got[0].Name != "acceptsStream" {
		t.Fatalf("missing terse match: %+v", got)
	}
}
