package research

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/forge"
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
	writeTraceSteps(t, root, "ABCDEFGHIJ")
	return root
}

func writeTraceSteps(t *testing.T, root, letters string) {
	t.Helper()
	var hub strings.Builder
	hub.WriteString("package lang\n")
	for _, c := range letters {
		hub.WriteString("\nfunc step" + string(c) + "() { trace(\"\") }\n")
	}
	mustWriteFile(t, filepath.Join(root, "lang", "steps.go"), hub.String())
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
	// Resolving only the relevant calls of the first parse must lose nothing
	// against the full syntactic graph, and must state its limits.
	static := input
	static.StaticCalls = true
	if local := runReuse(t, static, nil); !reflect.DeepEqual(got, local.Reuse) || !slices.Equal(local.Warnings, []string{reuseStaticCallsWarning}) {
		t.Errorf("static calls differ from the full graph:\n%+v\n%+v\nwarnings %v", got, local.Reuse, local.Warnings)
	}
	// At the minimum share (two matching callers out of ten), keep the
	// helper and show a third example outside the matching handlers.
	writeTraceSteps(t, root, "ABCDEFGH")
	atLimit := runReuse(t, input, buildFixtureGraph).Reuse
	i := slices.IndexFunc(atLimit, func(c ReuseCandidate) bool { return c.Name == "trace" })
	if i < 0 || i <= slices.IndexFunc(atLimit, func(c ReuseCandidate) bool { return c.Name == "fromIdentifier" }) || atLimit[i].CallerCount != 10 || len(atLimit[i].Callers) != 3 || atLimit[i].Callers[2].File != "lang/steps.go" {
		t.Fatalf("missing caller sample at share threshold: %+v", atLimit)
	}
}

func TestRunFindReuseNegativeControls(t *testing.T) {
	t.Parallel()
	root := reuseFixture(t)

	neverBuild := func(context.Context, string) (*callgraph.CallGraph, error) {
		t.Fatal("empty results must skip the call graph")
		return nil, nil
	}
	for _, query := range []string{"kubernetes pod eviction scheduler", "swift payment invoice refund", "where are the"} {
		if got := runReuse(t, Input{Root: root, Query: query}, neverBuild).Reuse; len(got) != 0 {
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
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "consumer.go"), "package app\nfunc Serve() { closeQueue() }\n")
	mustWriteFile(t, filepath.Join(root, "queue.go"), "package app\nfunc closeQueue() {}\ntype worker struct{}\nfunc (worker) closeQueue() {}\n")
	hits := runReuse(t, Input{Root: root, Query: "closeQueue"}, buildFixtureGraph).Reuse
	if len(hits) != 2 {
		t.Fatalf("want function and method, got %+v", hits)
	}
	for _, h := range hits {
		if h.Receiver == "" && (len(h.Callers) != 1 || h.Callers[0].Name != "Serve") || h.Receiver != "" && len(h.Callers) > 0 {
			t.Fatalf("bare call resolved incorrectly: %+v", hits)
		}
	}
	caller := &parser.Symbol{Name: "Run", Kind: parser.KindMethod, Receiver: "A", File: "/r/p/a.go", Language: "go"}
	closeA := &parser.Symbol{Name: "Close", Kind: parser.KindMethod, Receiver: "A", File: "/r/p/a.go", Language: "go"}
	closeB := &parser.Symbol{Name: "Close", Kind: parser.KindMethod, Receiver: "B", File: "/r/p/b.go", Language: "go"}
	only := &parser.Symbol{Name: "Flush", Kind: parser.KindMethod, Receiver: "B", File: "/r/p/b.go", Language: "go"}
	free := &parser.Symbol{Name: "Close", Kind: parser.KindFunction, File: "/r/p/util.go", Language: "go"}
	symbols := []*parser.Symbol{caller, closeA, closeB, only, free}
	names := newNameCounts(symbols)
	cg := &callgraph.CallGraph{Symbols: symbols, Edges: []callgraph.CallEdge{
		{Caller: caller, Callee: closeB, Receiver: "x"},
		{Caller: caller, Callee: free},
	}}
	index := make(map[reuseKey]*reuseEntry)
	for _, sym := range symbols {
		index[keyForSymbol(sym.File, sym)] = &reuseEntry{sym: sym}
	}
	if calls := scopedReuseCalls(&analyze.ResearchData{}, index, cg); len(calls) != 1 || calls[0].callee.sym != free {
		t.Fatalf("unexpected evidence for ambiguous call: %v", calls)
	}
	if got := names.byDir[scopedName{"/r/p", "Close"}]; got != 3 {
		t.Fatalf("want all three Close declarations, got %d", got)
	}

	for _, tc := range []struct {
		name string
		edge callgraph.CallEdge
		want bool
	}{
		{"a bare name cannot call a Go method", callgraph.CallEdge{Caller: caller, Callee: closeA}, false},
		{"bare package function", callgraph.CallEdge{Caller: caller, Callee: free}, true},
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
	entry := &reuseEntry{sym: &parser.Symbol{Name: "Run", DocComment: "Run retries abandoned jobs.", Signature: "func Run(batch QueueBatch)"}}
	matchReuseSymbol(entry, parseReuseQuery("retry abandoned job batch"), nil)
	if !entry.inDoc || entry.hits != 4 {
		t.Fatalf("missing doc evidence: %+v", entry)
	}
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "task.go"), "package task\nfunc retryJob() {}\nfunc runJob() {}\n")
	hits := runReuse(t, Input{Root: root, Query: "retried jobs"}, nil).Reuse
	if len(hits) != 1 || hits[0].Name != "retryJob" {
		t.Fatalf("inflected query matched %+v", hits)
	}
	for want, group := range map[string][]string{
		"convert": {"convert", "converts", "converted", "converting"},
		"retry":   {"retry", "retries", "retried"},
		"pars":    {"parse", "parses", "parsed", "parsing"},
		"cach":    {"cache", "caches", "cached", "caching"},
		"map":     {"map", "maps", "mapped", "mapping"},
	} {
		for _, w := range group {
			if got := stemWord(w); got != want {
				t.Errorf("stemWord(%q)=%q, want %q", w, got, want)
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
	all := runReuse(t, Input{Root: root, Query: "MapCapture"}, nil).Reuse
	if len(all) != maxReuseCandidates {
		t.Fatalf("empty reserved slots should be filled, got %d", len(all))
	}
	mustWriteFile(t, filepath.Join(root, "lang", "only.go"), "package lang\nfunc findReuse() {}\nfunc findHelper() {}\n")
	in.Query = "findReuse"
	if only := runReuse(t, in, nil).Reuse; len(only) != 1 || only[0].Name != "findReuse" {
		t.Fatalf("lost exact identifier: %+v", only)
	}
	in.Query = "check whether client accepts stream transport"
	got = runReuse(t, in, nil).Reuse
	if len(got) != 1 || got[0].Name != "acceptsStream" {
		t.Fatalf("missing terse match: %+v", got)
	}
}

// A unique method name within this package does not make the result of
// another API a receiver of that method.
func TestRunFindReuseRejectsGuessedGoReceivers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mustWriteFile(t, filepath.Join(root, "reader.go"), `package reader
import "database/sql"
type Buffer struct{}
func (b *Buffer) Close() {}
func (b *Buffer) Reset() { b.Close() }
func Finish(b *Buffer) { b.Close() }
func Read(db *sql.DB) {
    rows, _ := db.Query("select 1")
    defer rows.Close()
}
func Stop(db *sql.DB) { db.Close() }
`)
	got := runReuse(t, Input{Root: root, Query: "buffer close", Language: "go", StaticCalls: true}, nil)
	for _, hit := range got.Reuse {
		if hit.Name != "Close" {
			continue
		}
		var names []string
		for _, site := range hit.Callers {
			names = append(names, site.Name)
		}
		slices.Sort(names)
		if hit.CallerCount != 2 || !slices.Equal(names, []string{"Finish", "Reset"}) {
			t.Fatalf("unexpected Buffer.Close references: %d %v", hit.CallerCount, names)
		}
		return
	}
	t.Fatal("Buffer.Close not found")
}

type sampleGitHub struct {
	mu      sync.Mutex // independent searches and lookups run at the same time
	queries []string
	seen    []string
}

func (s *sampleGitHub) record(q string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
}

func (s *sampleGitHub) SearchRepos(_ context.Context, q, _ string) (forge.RepoSearchPage, error) {
	s.record(q)
	if strings.Contains(q, "windows") {
		return forge.RepoSearchPage{Incomplete: true, Results: []forge.RepoSearchResult{{FullName: "demo/noise"}, {FullName: "demo/old", Archived: true}}}, nil
	}
	return forge.RepoSearchPage{Results: []forge.RepoSearchResult{{FullName: "Demo/Noise"}, {FullName: "demo/source"}}}, nil
}

func (s *sampleGitHub) FetchRepoMeta(_ context.Context, repo string) (*forge.RepoMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, repo)
	return &forge.RepoMeta{FullName: repo, Private: repo == "demo/noise"}, nil
}

func (*sampleGitHub) SourceTree(_ context.Context, repo, _ string) (forge.SourceTree, error) {
	if repo != "demo/source" {
		panic("private or archived repository opened")
	}
	return forge.SourceTree{Commit: strings.Repeat("a", 40), Files: []forge.SourceFile{
		{Path: "src/main/java/app/build/Window.java", Size: 100, Type: "blob", Mode: "100644"},
		{Path: "src/test/java/app/build/WindowTest.java", Size: 100, Type: "blob", Mode: "100644"},
		{Path: "node_modules/blob/Private.java", Size: 100, Type: "blob", Mode: "100644"},
		{Path: "src/main/java/app/build/Failed.java", Size: 100, Type: "blob", Mode: "100644"},
	}}, nil
}

func (*sampleGitHub) FileAtCommit(_ context.Context, _, commit, file string) (string, error) {
	if commit != strings.Repeat("a", 40) {
		panic("unpinned fetch")
	}
	switch filepath.Base(file) {
	case "Window.java":
		return "class Window {\n int mergeWindows(int a,int b){return a+b;}\n int next(){return mergeWindows(1,2);}\n}", nil
	case "WindowTest.java":
		return "class WindowTest { @Test void checks(){new Window().mergeWindows(3,4);} }", nil
	case "Failed.java":
		return "", context.DeadlineExceeded
	}
	panic("ignored source fetched")
}

func TestGitHubReuseDiscoverySamplesPublicSource(t *testing.T) {
	t.Parallel()
	s := new(sampleGitHub)
	in := GitHubQuery{Query: "merge sorted windows", Language: "java", Symbol: "mergeWindows", Limit: 1}
	result, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff", Language: "go"}, in, s)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(result.Warnings, "GitHub reported incomplete repository search results") {
		t.Fatalf("missing incomplete discovery warning: %v", result.Warnings)
	}
	slices.Sort(s.seen)
	if len(s.queries) != 2 || !strings.Contains(s.queries[1], "merge sorted is:public") ||
		strings.Contains(strings.Join(s.queries, " "), "WithBackoff") ||
		!slices.Equal(s.seen, []string{"demo/noise", "demo/source"}) {
		t.Fatalf("wrong sources: %+v", s)
	}
	if len(result.Local) == 0 || !strings.Contains(result.Local[0].Test, "TestWithBackoff") || len(result.Examples) != 1 || len(result.Projects) != 2 ||
		result.Projects[0].Issue == "" || result.Projects[1].Failed != 1 || result.Projects[1].Files != 2 {
		t.Fatalf("lost local or partial evidence: %+v", result)
	}
	x := result.Examples[0]
	if x.Action != "port_test_case" || !strings.Contains(x.NextCheck, "TestWithBackoff") || !slices.Contains(x.Limitations, "license_unknown") || !strings.HasSuffix(x.Implementation.Symbol, "mergeWindows") || x.Test == nil || x.Caller == nil || !strings.Contains(x.Implementation.URL, "/src/main/java/app/build/Window.java#L2") {
		t.Fatalf("missing Java package evidence: %+v", x)
	}
}

func TestGitHubReuseRejectsInvalidPublicInput(t *testing.T) {
	t.Parallel()
	for _, in := range []GitHubQuery{
		{}, {Query: "x", Repos: []string{"org/.."}}, {Query: "x", Repos: []string{"private/path@main"}},
		{Query: "x", Repos: []string{"org/name", "ORG/NAME"}}, {Query: "x", Limit: 4}, {Query: "x", Language: "../invalid"},
	} {
		if _, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, in, nil); err == nil {
			t.Errorf("did not reject %+v", in)
		}
	}
}

func TestGitHubReuseNoInventedMatch(t *testing.T) {
	t.Parallel()
	q := GitHubQuery{Query: "merge sorted windows", Symbol: "NotPresent", Repos: []string{"demo/source"}}
	s := new(sampleGitHub)
	r, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, s)
	if err != nil || len(s.queries) > 0 || len(r.Examples) != 0 || len(r.Local) == 0 || len(r.Warnings) == 0 {
		t.Fatalf("missing explicit no-match or unexpected discovery: %+v (%v)", r, err)
	}
}

// Exercise the parser and sample selection together. A test for an
// identically named wrapper must not count for the underlying implementation.
type sourceFixture struct {
	sampleGitHub
	files map[string]string
}

func (s *sourceFixture) SourceTree(context.Context, string, string) (forge.SourceTree, error) {
	tree := forge.SourceTree{Commit: strings.Repeat("b", 40)}
	for name, body := range s.files {
		tree.Files = append(tree.Files, forge.SourceFile{Path: name, Size: len(body), Mode: "100644", Type: "blob"})
	}
	return tree, nil
}

func (s *sourceFixture) FileAtCommit(_ context.Context, _, _, file string) (string, error) {
	return s.files[file], nil
}

func TestGitHubReuseWrapperAndHomonyms(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"index.go":          "package cache\ntype Cache struct{inner store.LRU}\nfunc (c *Cache) RemoveOldest(){ c.inner.RemoveOldest() }\nfunc Drop(c *Cache){c.RemoveOldest()}",
		"index_test.go":     "package cache\nfunc helper(){c.RemoveOldest()}\nfunc TestCache(t *testing.T){ c.RemoveOldest() }",
		"store/lru.go":      "package store\ntype LRU struct{items []int}\nfunc (l *LRU) RemoveOldest(){l.items=l.items[1:]}",
		"store/lru_test.go": "package store\nfunc TestStore(t *testing.T){l.RemoveOldest()}",
		"other.go":          "package cache\nfunc Evict(){var c Cache; c.RemoveOldest()}",
	}}
	q := GitHubQuery{Query: "remove oldest", Symbol: "RemoveOldest", Repos: []string{"demo/source"}}
	r, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, client)
	if err != nil || len(r.Examples) != 2 {
		t.Fatalf("expected both declarations: %+v %v", r, err)
	}
	// Do not require a name-only call to establish delegation or ranking.
	want := map[string]string{"Cache.RemoveOldest": "TestCache", "LRU.RemoveOldest": "TestStore"}
	for _, x := range r.Examples {
		expect, ok := want[x.Implementation.Symbol]
		if !ok || x.Test == nil || x.Test.Symbol != expect || x.Caller != nil {
			t.Fatalf("mixed references: %+v, test=%+v", x, x.Test)
		}
	}
}

func TestGitHubReuseViaCallerAndAmbiguousLines(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"core.go":      "package core\nfunc selectRange(){run()}\nfunc Apply(){selectRange()}",
		"core_test.go": "package core\nfunc helper(){selectRange()}\nfunc TestApply(t *testing.T){Apply()}\nfunc TestSelectRange(t *testing.T){Apply()}",
		"main.go":      "package core\nfunc first(){selectRange()}; func second(){selectRange()}",
	}}
	q := GitHubQuery{Query: "select range", Symbol: "selectRange", Repos: []string{"demo/source"}}
	root := t.TempDir()
	for name, body := range map[string]string{
		"storage.go":      "package store\nfunc evictEntry(){notify()}\nfunc Add(){evictEntry()}",
		"metrics_test.go": "package store\nfunc TestStore(t *testing.T){Add()}",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "evictEntry"}, q, client)
	if err != nil || len(r.Examples) != 1 {
		t.Fatalf("missing declaration: %+v %v", r, err)
	}
	if len(r.Local) == 0 || r.Local[0].TestLink != "via_caller_by_name" || !strings.Contains(r.Local[0].Test, "TestStore") || !strings.Contains(r.Local[0].Caller, "Add") {
		t.Fatalf("lost indirect local test: %+v", r.Local)
	}
	x := r.Examples[0]
	if x.Caller == nil || x.Caller.Symbol != "Apply" || x.Test == nil || x.Test.Symbol != "TestSelectRange" || x.Test.Evidence != "via_caller_by_name" {
		t.Fatalf("expected both hops, got %+v and %+v", x.Caller, x.Test)
	}

	for _, tc := range []struct {
		name, caller, tests, wantLink, wantCaller string
	}{
		{"callback only", "register(evictEntry)", "func TestStore(t *testing.T){register(evictEntry); Add()}", "", ""},
		{"helpers only", "evictEntry()", "func Testimony(t *testing.T){evictEntry()}\nfunc TestValue() int {Add(); return 1}", "", "store.go:4 Add"},
		{"callback before call", "register(evictEntry)", "func TestStore(t *testing.T){register(evictEntry)\nevictEntry()}", callByName, ""},
		{"callback before indirect call", "register(evictEntry)\nevictEntry()", "func TestStore(t *testing.T){Add()}", ViaCallerByName, "store.go:5 Add"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"store.go":      "package store\nfunc evictEntry(){}\nfunc register(fn func()){}\nfunc Add(){" + tc.caller + "}",
				"store_test.go": "package store\nimport \"testing\"\n" + tc.tests,
			}
			dir := t.TempDir()
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			public := GitHubQuery{Query: "evict entry", Symbol: "evictEntry", Repos: q.Repos}
			got, err := GitHubReuse(t.Context(), Input{Root: dir, Query: "evictEntry"}, public, &sourceFixture{files: files})
			if err != nil || len(got.Local) == 0 || len(got.Examples) != 1 {
				t.Fatalf("missing match: %+v %v", got, err)
			}
			local, example := got.Local[0], got.Examples[0]
			if local.TestLink != tc.wantLink || (local.Test == "") != (tc.wantLink == "") {
				t.Errorf("local test evidence: %+v", local)
			}
			if (example.Test == nil) != (tc.wantLink == "") || example.Test != nil && example.Test.Evidence != tc.wantLink {
				t.Errorf("sample test evidence: %+v", example.Test)
			}
			if local.Caller != tc.wantCaller || (example.Caller == nil) != (tc.wantCaller == "") {
				t.Errorf("caller evidence: %q %+v", local.Caller, example.Caller)
			}
			if tc.wantLink == callByName && local.Test != "store_test.go:4 TestStore" {
				t.Errorf("expected the call after registration, got %q", local.Test)
			}
		})
	}
}

func TestGitHubReuseCopiesAndLocalSource(t *testing.T) {
	t.Parallel()
	const file = "package metrics\nfunc formatSpan() string { return \"a  b\" }"
	client := &sourceFixture{files: map[string]string{
		"first/span.go": file,
		"copy/span.go":  file,
		"other/span.go": strings.Replace(file, "a  b", "a b", 1),
	}}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	q := GitHubQuery{Query: "format span", Symbol: "formatSpan", Repos: []string{"demo/source"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "formatSpan"}, q, client)
	if err != nil || len(r.Examples) != 2 {
		t.Fatalf("expected only exact copies to collapse: %+v, %v", r, err)
	}
	actions := []string{r.Examples[0].Action, r.Examples[1].Action}
	if !slices.Contains(actions, "check_existing_copy") || !slices.Contains(actions, "compare_behavior") {
		t.Fatalf("local source match incorrect: %v", actions)
	}
	q.Symbol, q.Limit = "", 1
	client.files["ahead/span.go"] = client.files["other/span.go"]
	r, err = GitHubReuse(t.Context(), Input{Root: root, Query: "format span"}, q, client)
	if err != nil || len(r.Examples) != 1 || r.Examples[0].Action != "check_existing_copy" {
		t.Fatalf("a similar function displaced the existing copy: %+v, %v", r, err)
	}
}

func TestGitHubReuseSourceFallbackRequiresIndependentEvidence(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"catalog.go": "package catalog\nfunc Read(tenant, region string) string {return bucket.Lookup(tenant,region)}\nfunc Other(tenant, region string) string {return tenant+region}",
	}}
	q := GitHubQuery{Query: "tenant region bucket", Repos: []string{"demo/source"}}
	r, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, client)
	if err != nil || len(r.Examples) != 1 || r.Examples[0].Implementation.Symbol != "Read" || !slices.Contains(r.Examples[0].Limitations, "source_term_overlap_only") {
		t.Fatalf("expected one qualified source lead: %+v, %v", r, err)
	}
}

func TestGitHubReuseAnchorsAndTestLeads(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"ledger.go":      "package store\nfunc MergeRanges() { apply() }",
		"ledger_test.go": "package store\nfunc TestMergeRangesValue() int { return 1 }\nfunc TestMergeRangesBoundary(t *testing.T){PublicAPI()}\nfunc TestOther(t *testing.T){PublicAPI()}",
	}}
	q := GitHubQuery{Query: "merge ranges", Repos: []string{"demo/source"}}
	r, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, client)
	if err != nil || len(r.Examples) != 1 {
		t.Fatalf("missing lead: %+v %v", r, err)
	}
	x := r.Examples[0]
	if x.Test != nil || x.RelatedTest == nil || x.RelatedTest.Symbol != "TestMergeRangesBoundary" || x.LinkBasis != "named_local_target" {
		t.Fatalf("confused a title match with call evidence or moved explicit target: %+v", x)
	}
	r.Local = []LocalMatch{{Symbol: "ReadBytes", File: "a.go"}, {Symbol: "TryMergeRanges", File: "b.go"}}
	x.compare(r)
	if x.LinkBasis != "shared_name_terms" || !strings.Contains(x.CompareWith, "TryMergeRanges") {
		t.Fatalf("link ignored the more specific local function: %+v", x)
	}
}

func TestGitHubReuseDirectTestOutranksIndirect(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"queue.go":      "package queue\nfunc popItem() { internal() }\nfunc Push(){popItem()}\nfunc PopItem() { external() }",
		"queue_test.go": "package queue\nfunc TestQueue(t *testing.T){Push();PopItem()}",
	}}
	q := GitHubQuery{Query: "pop item", Repos: []string{"demo/source"}}
	r, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, client)
	if err != nil || len(r.Examples) != 2 || r.Examples[0].Implementation.Symbol != "PopItem" || r.Examples[0].Test == nil || r.Examples[0].Test.Evidence != "call_by_name" || r.Examples[1].Test == nil || r.Examples[1].Test.Evidence != "via_caller_by_name" {
		t.Fatalf("direct and indirect evidence misranked: %+v %v", r, err)
	}
}

func TestGitHubReuseTestSubject(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"load.go": "package store\nfunc parsePolicy(){ apply() }\nfunc Load(){parsePolicy()}",
		"load_test.go": "package store\n" +
			"func TestParseOther(t *testing.T){ Load(); t.Log(\"policy\") }\n" +
			"func TestDefault(t *testing.T){ Load(); if cfg.Policy == nil { t.Error(\"missing\") } }",
	}}
	q := GitHubQuery{Query: "parse policy", Repos: []string{"demo/store"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) == 0 {
		t.Fatalf("missing result: %+v (%v)", r, err)
	}
	if probe := r.Examples[0].Test; probe == nil || probe.Symbol != "TestDefault" || probe.Evidence != ViaCallerByName {
		t.Fatalf("expected a reference inspecting the policy through Load, got %+v", probe)
	}
	// With otherwise equal implementations, prefer the one with a
	// concrete test lead. A word in a log message is insufficient.
	client.files["load.go"] = "package store\nfunc ParsePolicyAlpha(){ apply() }\nfunc ParsePolicyBeta(){ apply() }"
	client.files["load_test.go"] = "package store\n" +
		"func TestAlpha(t *testing.T){ ParsePolicyAlpha(); t.Log(\"policy\") }\n" +
		"func TestBeta(t *testing.T){ ParsePolicyBeta(); if cfg.Policy == nil { t.Error(\"missing\") } }"
	r, err = GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 2 || r.Examples[0].Implementation.Symbol != "ParsePolicyBeta" {
		t.Fatalf("expected test evidence to break the tie: %+v (%v)", r, err)
	}
}

func TestGitHubReuseAmbiguousLocalMethod(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, body := range map[string]string{
		"one.go": "package quota\ntype KeyLimiter struct{}\nfunc (x KeyLimiter) Wait(){x.Queue()}",
		"two.go": "package quota\ntype Limiter struct{}\nfunc (x Limiter) Wait(){x.Delay()}",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	client := &sourceFixture{files: map[string]string{
		"quota.go": "package quota\nfunc WaitUntil(){process()}",
	}}
	q := GitHubQuery{Query: "wait until", Symbol: "WaitUntil", Repos: []string{"demo/source"}}
	for _, tc := range []struct{ query, glob, want string }{
		{"Wait", "", ""},
		{"Limiter.Wait", "", "Limiter.Wait"},
		{"Wait", "one.go", "KeyLimiter.Wait"},
	} {
		r, err := GitHubReuse(t.Context(), Input{Root: root, Query: tc.query, FileGlob: tc.glob}, q, client)
		if err != nil || len(r.Examples) != 1 || len(r.Local) == 0 {
			t.Fatalf("missing candidates for %+v: %+v %v", tc, r, err)
		}
		ex := r.Examples[0]
		if tc.want == "" {
			if len(r.Local) != 2 || ex.CompareWith != "" || ex.LinkBasis != "ambiguous_local_target" || ex.Action != "disambiguate_local_target" || len(ex.SharedTerms) != 0 {
				t.Errorf("ambiguous method presented as a resolved target: %+v with %+v", ex, r.Local)
			}
		} else if r.Local[0].Symbol != tc.want || ex.CompareWith != r.Local[0].Location() || ex.LinkBasis != "named_local_target" {
			t.Errorf("scoped method %q was not selected: %+v with %+v", tc.want, ex, r.Local)
		}
	}
}

func TestGitHubReuseSourceLeads(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "gate.go"), []byte("package gate\nfunc LocalLimit(){common();reserve()}"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"gate.go": "package gate\ntype Gate struct{}\nfunc (g *Gate) Forward(){common();register(callback);g.wait()}\nfunc (g *Gate) wait(){clock.Deadline()}",
	}
	q := GitHubQuery{Query: "context deadline", Symbol: "Forward", Repos: []string{"demo/source"}}
	run := func() *GitHubReport {
		t.Helper()
		got, err := GitHubReuse(t.Context(), Input{Root: root, Query: "LocalLimit"}, q, &sourceFixture{files: files})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	result := run()
	if len(result.Examples) != 1 {
		t.Fatalf("expected the public entry point, got %+v", result)
	}
	b, err := json.Marshal(result.Examples[0])
	var ex struct {
		Inspect []Citation `json:"calls_to_inspect"`
	}
	if err != nil || json.Unmarshal(b, &ex) != nil || strings.Contains(string(b), `"delegate":`) {
		t.Fatalf("name-only call must be an inspection lead, not a resolved delegation: %s", b)
	}
	if len(ex.Inspect) != 2 || ex.Inspect[0].Symbol != "register" || ex.Inspect[1].Symbol != "wait" ||
		!strings.HasSuffix(ex.Inspect[1].URL, "/gate.go#L3") || ex.Inspect[0].Evidence != "external_call_name_only" {
		t.Fatalf("expected only direct call names absent from the local body: %+v", ex)
	}
	for _, mutation := range []string{
		files["gate.go"] + "\ntype Other struct{}\nfunc (g Other) wait(){clock.Deadline()}",
		strings.Replace(files["gate.go"], "g.wait()", "other.wait()", 1),
		strings.Replace(files["gate.go"], "g.wait()", "register(g.wait)", 1),
		strings.Replace(files["gate.go"], "clock.Deadline()", "noop()", 1),
	} {
		files["gate.go"] = mutation
		got := run()
		if len(got.Examples) != 1 {
			t.Fatalf("lost the facade: %+v", got)
		}
		raw, err := json.Marshal(got.Examples[0])
		if err != nil || strings.Contains(string(raw), `"delegate":`) {
			t.Fatalf("unsubstantiated helper: %s", raw)
		}
	}
}

// A recursive call and an unrelated method with the same name do not
// establish that one declaration delegates to the other.
func TestGitHubReuseNoUnresolvedDelegationPenalty(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"branch.go": "package walk\ntype Branch struct{}\nfunc (b *Branch) CountNodes(depth int) int {\n if depth <= 0 { return 1 }\n return 1 + b.CountNodes(depth - 1)\n}\ntype Metrics struct{}\nfunc (m *Metrics) CountNodes() int { return 0 }\n",
	}}
	r, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "count nodes", Symbol: "CountNodes", Repos: []string{"demo/work"}}, client)
	if err != nil || len(r.Examples) != 2 {
		t.Fatalf("expected both declarations: %+v (%v)", r, err)
	}
	seen := false
	for _, e := range r.Examples {
		if e.Implementation.Symbol == "Branch.CountNodes" {
			seen = true
			if !slices.Contains(e.Calls, "CountNodes") || strings.Contains(e.Why, "calls another site") {
				t.Fatalf("recursive call incorrectly attributed to another declaration: %+v", e)
			}
		}
		raw, err := json.Marshal(e)
		if err != nil || strings.Contains(string(raw), `"delegate":`) {
			t.Fatalf("unresolved delegation in public evidence: %s", raw)
		}
	}
	if !seen {
		t.Fatal("recursive implementation missing")
	}
}

func TestGitHubReusePinnedPath(t *testing.T) {
	t.Parallel()
	files := map[string]string{"deep/source.go": "package gate\nfunc RankScore(){score()}"}
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		files[n+"/rank.go"] = "package gate\nfunc Other(){noop()}"
	}
	q := GitHubQuery{Query: "rank score", Symbol: "RankScore", Repos: []string{"demo/source"}}
	q.Path = "deep/source.go"
	run := func(q GitHubQuery) (*GitHubReport, error) {
		return GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, &sourceFixture{files: files})
	}
	r, err := run(q)
	if err != nil || len(r.Examples) != 1 || r.Projects[0].Files != 1 || !strings.Contains(r.Examples[0].Implementation.URL, "/deep/source.go#L2") {
		t.Fatalf("path did not select the requested source: %+v, %v", r, err)
	}
	for _, bad := range []string{"/abs.go", "../abs.go", "deep\\abs.go", "gate_test.go", "."} {
		q.Path = bad
		if _, err := run(q); err == nil {
			t.Errorf("accepted invalid source path %q", bad)
		}
	}
	q.Path = "deep/source.go"
	q.Repos = append(q.Repos, "demo/other")
	if _, err := run(q); err == nil {
		t.Fatal("a single path cannot select multiple repositories")
	}
}

func TestGitHubReuseKeepsLiteralHitsAndPathDiversity(t *testing.T) {
	t.Parallel()
	paths := []sourcePath{
		{"a/lookup.go", 12}, {"b/lookup.go", 12}, {"c/lookup.go", 12}, {"d/lookup.go", 12},
		{"e/lookup.go", 12}, {"f/lookup.go", 12}, {"src/lookup_index.go", 8},
	}
	got := sourceSelection(paths, GitHubQuery{Query: "lookup index"})
	if len(got) != sourceSample || !slices.Equal(got[:sourceSample-1], paths[:sourceSample-1]) || got[sourceSample-1].name != "src/lookup_index.go" {
		t.Fatalf("literal hit or complementary path lost: %+v", got)
	}
	if strict := sourceSelection(paths, GitHubQuery{Query: "lookup index", Symbol: "Lookup"}); !slices.Equal(strict, paths[:sourceSample]) {
		t.Fatalf("explicit symbol changed path order: %+v", strict)
	}
}

func TestGitHubReuseSourceLeadsPrioritizeQuery(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte("package gate\nfunc LocalLimit(){prepare();reserve()}"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"entry.go": "package external\nfunc Forward(){prepare();a();b();c();d();reserve()\nclock.Deadline()\n}",
	}
	q := GitHubQuery{Query: "context deadline", Symbol: "Forward", Repos: []string{"demo/source"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "LocalLimit"}, q, &sourceFixture{files: files})
	if err != nil || len(r.Examples) != 1 {
		t.Fatalf("expected one example: %+v %v", r, err)
	}
	x := r.Examples[0]
	if len(x.Calls) > maxExampleCalls || len(x.CallsToInspect) != maxCallsToInspect || x.CallsToInspect[0].Symbol != "Deadline" || !strings.HasSuffix(x.CallsToInspect[0].URL, "/entry.go#L3") {
		t.Fatalf("a relevant call beyond the compact display was lost: %+v", x.CallsToInspect)
	}
}

// The useful project is below the first three candidates and is surfaced
// only by a phrase about the task, not the opening of the question.
type taskSearchSource struct {
	sourceFixture
}

func (s *taskSearchSource) SearchRepos(_ context.Context, q, _ string) (forge.RepoSearchPage, error) {
	s.record(q)
	names := []forge.RepoSearchResult{
		{FullName: "demo/awesome-lists", Description: "An awesome list of libraries", Stars: 50000},
		{FullName: "demo/example-app", Description: "Example application"},
		{FullName: "demo/misc"},
	}
	if strings.HasPrefix(strings.ToLower(q), "bloom filter is:public") {
		names = append(names,
			forge.RepoSearchResult{FullName: "../invalid", Description: "Bloom filter", Stars: 500000},
			forge.RepoSearchResult{FullName: "demo/old", Description: "Bloom filter", Archived: true},
			forge.RepoSearchResult{FullName: "demo/bitset", Description: "Bloom filter for observations", Topics: []string{"bloom-filter"}},
			forge.RepoSearchResult{FullName: "DEMO/Bitset", Description: "duplicate"})
	}
	return forge.RepoSearchPage{Results: names}, nil
}

func (s *taskSearchSource) SourceTree(ctx context.Context, repo, pin string) (forge.SourceTree, error) {
	if repo == "demo/bitset" {
		return s.sourceFixture.SourceTree(ctx, repo, pin)
	}
	return forge.SourceTree{Commit: strings.Repeat("c", 40)}, nil
}

func TestGitHubReuseTaskDiscovery(t *testing.T) {
	t.Parallel()
	src := new(taskSearchSource)
	src.files = map[string]string{"bits.go": "package bits\nfunc BloomFilterObservations() bool { return true }"}
	query := GitHubQuery{Query: "How can I filter noisy observations with a Bloom filter?", Language: "go"}
	result, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, query, src)
	if err != nil {
		t.Fatal(err)
	}
	if len(src.queries) == 0 || len(src.queries) > 2 || !slices.Contains(src.queries, "bloom filter is:public archived:false fork:false language:go") {
		t.Fatalf("lost the domain of a public question: %v", src.queries)
	}
	for _, q := range src.queries {
		if strings.Contains(q, "WithBackoff") || strings.HasPrefix(strings.ToLower(q), "how can") ||
			!strings.HasSuffix(q, " is:public archived:false fork:false language:go") {
			t.Fatalf("unsafe or empty discovery query %q", q)
		}
	}
	if len(src.seen) == 0 || len(src.seen) > 3 || result.Projects[0].Repo != "demo/bitset" || slices.Contains(src.seen, "DEMO/Bitset") ||
		slices.Contains(src.seen, "demo/old") || slices.Contains(src.seen, "../invalid") || len(result.Examples) != 1 ||
		result.Examples[0].Implementation.Symbol != "BloomFilterObservations" {
		t.Fatalf("lost evidence behind popular unrelated projects: %v, %+v", src.seen, result)
	}
}

func TestGitHubReuseTaskEvidence(t *testing.T) {
	t.Parallel()
	s := &sourceFixture{files: map[string]string{"process.go": `package service
type WorkerQueue struct{}
func (q WorkerQueue) Status() string { return "signal cancellation" }
func (q WorkerQueue) Mode() int { return 1 }
func (q WorkerQueue) Close() { signalCancellation(); shutdown() }
func (q WorkerQueue) Capacity() int { return 2 }
`}}
	q := GitHubQuery{Query: "worker queue signal cancellation", Repos: []string{"demo/queue"}}
	r, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, s)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Examples) == 0 || r.Examples[0].Implementation.Symbol != "WorkerQueue.Close" {
		t.Fatalf("lost the behavior behind a shared receiver: %+v", r.Examples)
	}
	if !strings.Contains(r.Examples[0].Why, "signalCancellation") {
		t.Fatalf("missing evidence for the behavior: %+v", r.Examples[0])
	}
	q.Symbol = "WorkerQueue.Status"
	exact, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, q, s)
	if err != nil || len(exact.Examples) != 1 || exact.Examples[0].Implementation.Symbol != q.Symbol || len(s.queries) != 0 {
		t.Fatalf("explicit declaration changed: %+v %v", exact, err)
	}
}

func TestGitHubReuseTaskPublicOnly(t *testing.T) {
	t.Parallel()
	src := new(sampleGitHub)
	q := GitHubQuery{Query: "merge sorted windows", Language: "java"}
	r, err := GitHubReuse(t.Context(), Input{}, q, src)
	if err != nil || len(r.Examples) == 0 || len(r.Local) != 0 || r.Examples[0].CompareWith != "" || r.Examples[0].Action != "inspect_implementation" ||
		r.Examples[0].Test == nil || !strings.Contains(r.Examples[0].NextCheck, r.Examples[0].Test.Symbol) {
		t.Fatalf("public task unexpectedly requires a checkout: %+v %v", r, err)
	}
	if _, err := GitHubReuse(t.Context(), Input{Query: "private"}, q, nil); err == nil {
		t.Error("accepted a local query without its checkout")
	}
}

// Repository size alone must not make a partial match stronger.
type taskRankingSource struct{ sourceFixture }

func (s *taskRankingSource) FileAtCommit(_ context.Context, repo, _, _ string) (string, error) {
	if repo == "demo/compact" {
		return "package events\nfunc DispatchEvents(){ applyPriorityQueue() }", nil
	}
	return "package stats\nfunc PriorityQueue() int { return 0 }\n" +
		"func Estimate(){}\nfunc Count(){}\nfunc Total(){}\nfunc Format(){}\nfunc Capacity(){}", nil
}

func TestGitHubReuseTaskComparableScores(t *testing.T) {
	t.Parallel()
	client := new(taskRankingSource)
	client.files = map[string]string{"main.go": "source"}
	q := GitHubQuery{Query: "dispatch events priority queue", Repos: []string{"demo/large", "demo/compact"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 2 || r.Examples[0].Implementation.Symbol != "DispatchEvents" {
		t.Fatalf("unrelated declarations changed the best project: %+v %v", r, err)
	}
	x := r.Examples[0]
	if len(x.CallsToInspect) != 1 || x.CallsToInspect[0].Symbol != "applyPriorityQueue" ||
		!strings.HasSuffix(x.CallsToInspect[0].URL, "/main.go#L2") {
		t.Fatalf("missing public call site: %+v", x)
	}
}

type pageSource struct {
	sourceFixture
	pages [][]forge.RepoSearchResult
}

func (s *pageSource) SearchRepos(_ context.Context, q, _ string) (forge.RepoSearchPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
	if len(s.queries) > len(s.pages) {
		return forge.RepoSearchPage{}, nil
	}
	return forge.RepoSearchPage{Results: s.pages[len(s.queries)-1]}, nil
}

func TestGitHubReuseTaskTopicRanks(t *testing.T) {
	t.Parallel()
	hit := forge.RepoSearchResult{FullName: "demo/relay", Description: "Relay service"}
	extra := forge.RepoSearchResult{FullName: "demo/dashboard", Topics: []string{"event", "relay"}}
	// A high-star unrelated result leads the first page. The tagged
	// project appears twice there, but only its first position counts.
	pages := [][]forge.RepoSearchResult{
		{{FullName: "demo/catalog", Stars: 100000}, {FullName: "demo/event-relay"}, {FullName: "demo/transport"}, extra, extra},
		{hit, {FullName: "demo/catalog"}, {FullName: "demo/sample"}, extra},
	}
	s := &pageSource{pages: pages}
	r, err := GitHubReuse(t.Context(), Input{Root: fixtureRoot(t), Query: "WithBackoff"}, GitHubQuery{Query: "event relay source"}, s)
	if err != nil || len(s.queries) != 2 || len(r.Projects) != 3 || r.Projects[0].Repo != "demo/event-relay" ||
		r.Projects[1].Repo != extra.FullName || r.Projects[2].Repo != hit.FullName {
		t.Fatalf("expected the named project, a related tag match and the partial name: %+v %v", r, err)
	}
}

func TestGitHubReuseCompoundNamesAndTopics(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query string
		first forge.RepoSearchResult
		want  forge.RepoSearchResult
	}{
		{"Read a frame queue", forge.RepoSearchResult{FullName: "demo/frame", Stars: 1000}, forge.RepoSearchResult{FullName: "demo/framequeue"}},
		{"Decode UTF-16 blocks", forge.RepoSearchResult{FullName: "demo/utf", Topics: []string{"utf-8"}}, forge.RepoSearchResult{FullName: "demo/codec", Topics: []string{"utf-16", "utf-16"}}},
	} {
		client := &pageSource{pages: [][]forge.RepoSearchResult{{tc.first, tc.want}}}
		got, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: tc.query}, client)
		if err != nil || len(got.Projects) != 2 || got.Projects[0].Repo != tc.want.FullName {
			t.Errorf("%q: expected %s first, got %+v (%v)", tc.query, tc.want.FullName, got.Projects, err)
		}
	}
	// Repeating the format misses what the user is decoding it from.
	// An exact topic plus the input type can be far down the first page.
	var page []forge.RepoSearchResult
	for _, slug := range []string{"codec", "tools", "validator", "viewer", "convert", "format", "reader", "writer"} {
		page = append(page, forge.RepoSearchResult{FullName: "demo/" + slug, Topics: []string{"utf-16"}, Stars: 1000})
	}
	page = append(page, forge.RepoSearchResult{FullName: "demo/frames", Description: "Extract text from packets", Topics: []string{"utf-16"}})
	s := &pageSource{pages: [][]forge.RepoSearchResult{page}}
	r, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "Decode UTF-16 from packets"}, s)
	if err != nil || len(r.Projects) != 3 || r.Projects[0].Repo != "demo/codec" ||
		r.Projects[1].Repo != "demo/tools" || r.Projects[2].Repo != "demo/frames" {
		t.Fatalf("lost project covering the input type: %+v %v", r, err)
	}
}

func TestGitHubReuseTaskFollowupQuery(t *testing.T) {
	t.Parallel()
	names := []forge.RepoSearchResult{
		{FullName: "one/relay"}, {FullName: "two/relay"}, {FullName: "demo/relay-driver"},
		{FullName: "other/service", Topics: []string{"schema-json", "not-in-the-question"}},
	}
	for _, tc := range []struct{ question, want string }{
		{"How do I synchronize a relay channel?", "relay"},
		{"How to validate a schema.json file?", "topic:schema-json"},
		{"Which handler can decode an event stream?", "event stream handler decode in:readme"},
	} {
		s := &pageSource{pages: [][]forge.RepoSearchResult{names}}
		_, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: tc.question}, s)
		if err != nil || len(s.queries) != 2 || s.queries[1] != tc.want+" is:public archived:false fork:false" {
			t.Errorf("unexpected second search for %q: %v %v", tc.question, s.queries, err)
		}
	}
}

func TestGitHubReuseTaskPhrases(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ question, want string }{
		{"Check if a manifest.json field permits a CLI", "manifest.json"},
		{"Keep client logs while processing a multipart file upload request", "multipart file upload request"},
		{"How to extract the raw table cells from PDF files", "extract raw table cells in:readme"},
		{"Read a Rust syntax tree and convert it to XML", "syntax tree"},
		{"Decode custom packet headers from UDP", "custom packet"},
		{"Parse session cookies from response headers", "response headers"},
		{"Extract UTF-16 text segments into strings", "utf-16"},
		{"Validate postal addresses in small batches", "postal addresses"},
		{"Как отсеивать записи через Bloom filter?", "Bloom filter"},
		{"\"fast parser\" in:readme topic:yaml", "\"fast parser\" in:readme topic:yaml"},
	} {
		src := new(taskSearchSource)
		_, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: tc.question}, src)
		if err != nil || len(src.queries) > 2 || !slices.Contains(src.queries, tc.want+" is:public archived:false fork:false") {
			t.Errorf("lost search phrase %q for %q: %v %v", tc.want, tc.question, src.queries, err)
		}
	}
}

func TestGitHubReuseTaskOperationName(t *testing.T) {
	t.Parallel()
	s := &sourceFixture{files: map[string]string{
		"collection.go":      "package rows\nfunc SkippedRows() int {return 0}\nfunc CollectRows(){ collect() }",
		"collection_test.go": "package rows\nfunc TestSkipped(t *testing.T){ SkippedRows() }",
	}}
	q := GitHubQuery{Query: "row collection", Repos: []string{"demo/rows"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, s)
	if err != nil || len(r.Examples) != 2 || r.Examples[0].Implementation.Symbol != "CollectRows" {
		t.Fatalf("a filename outranked the requested operation: %+v %v", r, err)
	}

	// Generic payload and queue terms occur on both sides of the protocol.
	// The reader has a short signature but states the operation precisely.
	client := &sourceFixture{files: map[string]string{
		"frames.go": "package frames\ntype FrameQueue struct{}\n" +
			"func (q *FrameQueue) ReadFrame() { q.next() }\n" +
			"func (q *FrameQueue) WriteFrame(payload []byte) { send(payload) }\n" +
			"func (q *FrameQueue) Read() {}\n",
		"queue.go": "package frames\nfunc ReadFrame() {}\n",
	}}
	q = GitHubQuery{Query: "Read incoming frame payload bytes from the queue until the connection closes", Repos: []string{"demo/frames"}}
	r, err = GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) == 0 || r.Examples[0].Implementation.Symbol != "FrameQueue.ReadFrame" {
		t.Fatalf("lost the requested direction in a long query: %+v %v", r, err)
	}
	for _, ex := range r.Examples {
		if name := ex.Implementation.Symbol; name == "ReadFrame" || name == "FrameQueue.Read" {
			t.Errorf("admitted a path-only subject or a bare verb: %s", name)
		}
	}
	root := t.TempDir()
	// The helper is shared by the local function and the opposite direction.
	client.files["frames.go"] = strings.Replace(client.files["frames.go"], "send(payload)", "publishFramePayload(payload)", 1)
	src := "package local\nfunc QueueFramePayload() { publishFramePayload() }\n"
	if err := os.WriteFile(filepath.Join(root, "frame.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	q.Limit = 1
	r, err = GitHubReuse(t.Context(), Input{Root: root, Query: "frame queue payload"}, q, client)
	if err != nil || len(r.Examples) != 1 || r.Examples[0].Implementation.Symbol != "FrameQueue.ReadFrame" {
		t.Fatalf("a local payload match reversed the requested operation: %+v %v", r, err)
	}
}

func TestGitHubReuseTaskLinkedFile(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"jobs/job.go":            "package jobs\ntype Job struct{ owner string; leaseExpiry int }",
		"jobs/lease.go":          "package jobs\nfunc CheckJobOwner(){ inspect() }",
		"jobs/mock_job_owner.go": "package jobs\nfunc CheckJobOwnerMock(){}",
	}
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		files["jobs/"+n+".go"] = "package jobs\nfunc Other(){}"
	}
	q := GitHubQuery{Query: "job owner", Repos: []string{"demo/queue"}}
	run := func() *GitHubReport {
		r, err := GitHubReuse(t.Context(), Input{}, q, &sourceFixture{files: files})
		if err != nil || len(r.Projects) != 1 || r.Projects[0].Files != sourceSample {
			t.Fatalf("unexpected public sample: %+v %v", r, err)
		}
		return r
	}
	if r := run(); len(r.Examples) != 1 || r.Examples[0].Implementation.Symbol != "CheckJobOwner" {
		t.Fatalf("missed a source file named by a matching type: %+v", r.Examples)
	}
	files["jobs/job.go"] = "package jobs\n// leaseExpiry belongs to a different version.\ntype Job struct{ owner string }"
	if r := run(); len(r.Examples) != 0 {
		t.Fatalf("a comment or mock displaced application code: %+v", r.Examples)
	}
	q.Symbol = "CheckJobOwnerMock"
	if r := run(); len(r.Examples) != 1 || r.Examples[0].Implementation.Symbol != q.Symbol {
		t.Fatalf("lost explicit mock request: %+v", r.Examples)
	}
}

func TestGitHubReuseTaskCallsOverDescription(t *testing.T) {
	t.Parallel()
	const body = "package events\n" +
		"// Report counts records, including expired session tokens for a tenant.\n" +
		"func Report(){ count() }\n" +
		"func Run(tenant, session, token string){ readToken(); verifyToken() }\n" +
		"func Label(tenant, session, token string){ readToken(); readToken() }"
	s := &sourceFixture{files: map[string]string{"service.go": body}}
	q := GitHubQuery{Query: "tenant session token expired records", Repos: []string{"demo/auth"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, s)
	if err != nil || len(r.Examples) == 0 || r.Examples[0].Implementation.Symbol != "Run" {
		t.Fatalf("documentation displaced corroborating calls: %+v %v", r, err)
	}
	if !strings.Contains(r.Examples[0].Why, "verifyToken") || !strings.Contains(r.Examples[0].Why, "readToken") {
		t.Fatalf("missing call evidence: %+v", r.Examples[0])
	}
	for _, entry := range r.Examples {
		if entry.Implementation.Symbol == "Label" {
			t.Fatalf("repeated call counted as independent evidence: %+v", entry)
		}
	}
}

func TestGitHubReuseTaskGoSignature(t *testing.T) {
	t.Parallel()
	decls := map[string]string{
		"Run":   "func (w Worker) Run(fn func() (interface{}, error)) (interface{}, error)",
		"Group": "func Group(v struct{ Value string }) map[string]struct{}",
	}
	s := &sourceFixture{files: map[string]string{
		"work.go": "package work\ntype Worker struct{}\n" + decls["Run"] + " { return fn() }\n" + decls["Group"] + " { return nil }",
	}}
	for symbol, want := range decls {
		q := GitHubQuery{Query: "work", Symbol: symbol, Repos: []string{"demo/lib"}}
		r, err := GitHubReuse(t.Context(), Input{}, q, s)
		if err != nil || len(r.Examples) != 1 || r.Examples[0].Signature != want {
			t.Errorf("incomplete public signature for %s: %+v %v", symbol, r, err)
		}
	}
}

func TestGitHubReuseCallBackedOrder(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"info.go":      "package work\nfunc RefreshCacheBatchLabel(){ register(fetchCacheBatch) }\n",
		"info_test.go": "package work\nfunc TestLabel(t *testing.T){ RefreshCacheBatchLabel() }\n",
		"worker.go":    "package work\nfunc RefreshCacheBatch(){ a(); b(); c(); d(); e()\nfetchCacheBatch() }\n",
	}}
	q := GitHubQuery{Query: "refresh cache batch", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 2 {
		t.Fatalf("expected both implementations: %v, %v", r, err)
	}
	x := r.Examples[0]
	if x.Implementation.Symbol != "RefreshCacheBatch" || !strings.Contains(x.Why, "fetchCacheBatch") ||
		len(x.CallsToInspect) != 1 || !strings.HasSuffix(x.CallsToInspect[0].URL, "/worker.go#L3") {
		t.Fatalf("a callback or a test title beat the call in the implementation: %s (%s)", x.Implementation.Symbol, x.Why)
	}
}

func TestGitHubReuseComplementaryCalls(t *testing.T) {
	t.Parallel()
	// Each callee adds one new term at most. Together the second handler's
	// calls cover both missing terms, even though neither does so alone.
	client := &sourceFixture{files: map[string]string{
		"worker.go": "package work\nfunc BeginPartitionLease(){ RotatePartitionLease() }\n" +
			"func EndPartitionLease(){ RotateKey(); CheckQuota() }",
	}}
	q := GitHubQuery{Query: "partition lease rotate quota", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 2 {
		t.Fatalf("expected two eligible lease handlers: %v, %v", r, err)
	}
	got := r.Examples[0]
	if got.Implementation.Symbol != "EndPartitionLease" || !strings.Contains(got.Why, "RotateKey") || !strings.Contains(got.Why, "CheckQuota") {
		t.Fatalf("expected both complementary calls first, got %s (%s)", got.Implementation.Symbol, got.Why)
	}
}

func TestGitHubReuseGoConversionEvidence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		line       uint32
	}{
		{"result type", "(n int) units.ByteQuota { return units.ByteQuota(n) }", 0},
		{"parameter type", "(v ByteQuota) int { return int(ByteQuota(v)) }", 0},
		{"different qualifier", "(n int) units.ByteQuota {\n v := units.ByteQuota(n)\n return codec.ByteQuota(v) }", 4},
		{"function parameter", "(ByteQuota func(int) int) int { return ByteQuota(1) }", 2},
		{"parameter shadows result type", "(ByteQuota func(int) ByteQuota) ByteQuota { return ByteQuota(1) }", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			local := "package local\nfunc LoadByteQuota" + tc.body
			if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(local), 0o600); err != nil {
				t.Fatal(err)
			}
			client := &sourceFixture{files: map[string]string{
				"worker.go": "package work\nfunc ReadByteQuota" + tc.body,
			}}
			q := GitHubQuery{Query: "byte quota", Repos: []string{"demo/work"}}
			r, err := GitHubReuse(t.Context(), Input{Root: root, Query: q.Query}, q, client)
			if err != nil || len(r.Examples) != 1 || len(r.Local) != 1 {
				t.Fatalf("missing quota implementations: %v, %v", r, err)
			}
			x := r.Examples[0]
			calls := reportedCalls(t, x)
			if tc.line == 0 {
				if len(calls) != 0 || slices.Contains(x.Calls, "ByteQuota") ||
					strings.Contains(x.Why+r.Local[0].Why, "calls ") {
					t.Fatalf("type conversion counted as a call: %q %q %v %v", x.Why, r.Local[0].Why, x.Calls, calls)
				}
			} else if !slices.Equal(calls, []reportedCall{{Name: "ByteQuota", PublicLine: tc.line, LocalLine: tc.line}}) {
				t.Fatalf("lost the actual call on line %d: %v", tc.line, calls)
			}
		})
	}
}

func TestGitHubReuseLocalCallEvidence(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"worker.go": "package work\nfunc RefreshPartitionLease(){ a(); b(); c(); d(); e()\nRenewPartitionLease() }\n",
	}}
	q := GitHubQuery{Query: "refresh partition lease", Repos: []string{"demo/work"}}
	for _, tc := range []struct {
		name, body, want, basis string
	}{
		{"specific", "func ShowPartitionLease(){ register(RenewPartitionLease) }\n" +
			"func StorePartitionLease(){ RenewPartitionLease() }", "StorePartitionLease", "shared_call_names"},
		{"tied", "func KeepPartitionLease(){ RenewPartitionLease() }\n" +
			"func UpdatePartitionLease(){ RenewPartitionLease() }", "", "ambiguous_local_target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "local.go"), []byte("package local\n"+tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "partition lease"}, q, client)
			if err != nil || len(r.Examples) != 1 || len(r.Local) != 2 {
				t.Fatalf("expected two local suggestions: %v, %v", r, err)
			}
			x := r.Examples[0]
			if x.LinkBasis != tc.basis || (tc.want == "") != (x.CompareWith == "") || !strings.HasSuffix(x.CompareWith, tc.want) {
				t.Fatalf("wrong call-based association %q (%s)", x.CompareWith, x.LinkBasis)
			}
		})
	}
}

func TestGitHubReuseCallOnlyCompletion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const body = "package local\nfunc Reconcile(){ adjustOverdueBalance() }\nfunc Estimate(){ register(adjustOverdueBalance) }"
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	in := Input{Root: root, Query: "reconcile overdue balance"}
	h, err := LocalReuseReport(t.Context(), in)
	if err != nil || len(h.Local) != 0 {
		t.Fatalf("history-only lookup must not infer a declaration from callees: %v, %v", h, err)
	}
	client := &sourceFixture{files: map[string]string{
		"b.go": "package remote\nfunc SettleBalance(){ adjustOverdueBalance() }\n",
	}}
	q := GitHubQuery{Query: "settle overdue balance", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), in, q, client)
	if err != nil || len(r.Local) != 1 || r.Local[0].Symbol != "Reconcile" || len(r.Examples) != 1 ||
		r.Examples[0].CompareWith != r.Local[0].Location() || !strings.Contains(r.Local[0].Why, "adjustOverdueBalance") {
		t.Fatalf("direct call did not complete a terse local declaration: %v, %v", r, err)
	}
}

func TestGitHubReuseUnrelatedLocalCalls(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const body = "package local\nfunc ReadCart(){ mu.Lock(); defer mu.Unlock(); fmt.Errorf(); log.Debug(); len(items) }"
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{
		"c.go": strings.Replace(body, "ReadCart", "RenewSession", 1),
	}}
	q := GitHubQuery{Query: "renew session", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "read cart"}, q, client)
	if err != nil || len(r.Local) != 1 || len(r.Examples) != 1 {
		t.Fatalf("lost independent suggestions: %v, %v", r, err)
	}
	if x := r.Examples[0]; x.CompareWith != "" || x.Action != "locate_local_target" {
		t.Fatalf("rank or boilerplate fabricated a link: %q (%s)", x.CompareWith, x.LinkBasis)
	}
}

func TestGitHubReusePartialOperation(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"config.go":   "package work\nfunc WithBucketEviction(){ register(discardBucket) }\n",
		"eviction.go": "package work\nfunc EvictBucket(){ discardBucket() }\n",
	}}
	q := GitHubQuery{Query: "tenant bucket eviction", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 2 {
		t.Fatalf("missing candidate: %v, %v", r, err)
	}
	if x := r.Examples[0]; x.Implementation.Symbol != "EvictBucket" || !strings.Contains(x.Why, "discardBucket") {
		t.Fatalf("configuration outranked the partial implementation: %s (%s)", x.Implementation.Symbol, x.Why)
	}
}

func TestGitHubReuseLinksBeforeDisplayCap(t *testing.T) {
	t.Parallel()
	const local = "package local\n" +
		"func ShowInvoiceQueue(){ render() }\n" +
		"func OpenInvoiceQueue(){ poll() }\n" +
		"func ViewInvoiceQueue(){ fetch() }\n" +
		"func UpdateInvoiceQueue(){ postInvoiceBatch() }"
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "queue.go"), []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{
		"out.go": "package remote\nfunc ProcessInvoiceQueue(){ prepare()\npostInvoiceBatch() }",
	}}
	q := GitHubQuery{Query: "process invoice queue", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "invoice queue"}, q, client)
	if err != nil || len(r.Examples) != 1 || len(r.Local) != 3 {
		t.Fatalf("lost bounded suggestions: %v, %v", r, err)
	}
	e := r.Examples[0]
	want := []reportedCall{{Name: "postInvoiceBatch", LocalLine: 5, PublicLine: 3}}
	if !slices.Equal(reportedCalls(t, e), want) || e.CompareWith != "queue.go:5 UpdateInvoiceQueue" ||
		!slices.ContainsFunc(r.Local, func(c LocalMatch) bool { return c.Location() == e.CompareWith }) {
		t.Fatalf("lost the supported local anchor: %s %v", e.CompareWith, reportedCalls(t, e))
	}

	// Both public examples describe the same operation. Only one calls
	// the helper in the local checkout, and the caller can afford one row.
	client = &sourceFixture{files: map[string]string{
		"a.go": "package remote\nfunc ProcessInvoiceQueueA(){ archiveInvoiceBatch() }",
		"b.go": "package remote\nfunc ProcessInvoiceQueueB(){ postInvoiceBatch() }",
	}}
	q.Limit = 1
	plain, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(plain.Examples) != 1 || plain.Examples[0].Implementation.Symbol != "ProcessInvoiceQueueA" {
		t.Fatalf("unexpected public control: %+v, %v", plain, err)
	}
	linked, err := GitHubReuse(t.Context(), Input{Root: root, Query: "invoice queue"}, q, client)
	if err != nil || len(linked.Examples) != 1 {
		t.Fatalf("missing bounded comparison: %+v, %v", linked, err)
	}
	got := linked.Examples[0]
	if got.Implementation.Symbol != "ProcessInvoiceQueueB" || got.LinkBasis != "shared_call_names" ||
		got.CompareWith != "queue.go:5 UpdateInvoiceQueue" {
		t.Fatalf("discarded the local call match before ranking: %s %s %s", got.Implementation.Symbol, got.LinkBasis, got.CompareWith)
	}
}

func TestGitHubReuseIndependentOperations(t *testing.T) {
	t.Parallel()
	const code = "package work\nfunc Run(){ decodeReceipt(); checkTax() }\n" +
		"func Repeat(){ decodeReceipt(); decodeReceipt() }\n" +
		"func Ignore(){ register(checkTax); decodeReceipt() }\n" +
		"func Split(){ decodeReceipt() }; func Neighbor(){ checkTax() }\n"
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{
		"work.go": strings.Replace(code, "func Run", "func Execute", 1),
	}}
	q := GitHubQuery{Query: "decode receipt tax", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: q.Query}, q, client)
	if err != nil || len(r.Examples) != 1 || len(r.Local) != 1 {
		t.Fatalf("expected two independent calls in one owner: %v, %v", r, err)
	}
	x := r.Examples[0]
	if x.Implementation.Symbol != "Execute" || x.CompareWith != "local.go:2 Run" || len(reportedCalls(t, x)) != 2 ||
		!strings.Contains(x.Why, "decodeReceipt") || !strings.Contains(x.Why, "checkTax") {
		t.Fatalf("terse functions lost their call evidence: %s %s %s", x.Implementation.Symbol, x.CompareWith, x.Why)
	}
}

func TestGitHubReuseNestedFunctionExampleIdentity(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"worker.js": "export async function sendAll(records) {\n" +
			" const buildAndSend = async (record) => {\n" +
			"  return transmit(record)\n" +
			" }\n" +
			" for (const record of records) {\n" +
			"  await buildAndSend(record)\n" +
			" }\n" +
			"}\n" +
			"function transmit(record) { return record }\n",
	}}
	q := GitHubQuery{Query: "build and send records", Symbol: "buildAndSend", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Examples) == 0 {
		t.Fatalf("the nested function is missing: %+v", r.Projects)
	}
	nested := false
	for _, x := range r.Examples {
		if x.Implementation.Symbol != "buildAndSend" {
			continue
		}
		if strings.Contains(x.Signature, "sendAll") || strings.Contains(x.Implementation.URL, "#L1-") {
			t.Fatalf("nested function name carries the enclosing signature or range: %+v", x)
		}
		nested = nested || strings.Contains(x.Signature, "buildAndSend") && strings.Contains(x.Implementation.URL, "#L2-")
	}
	if !nested {
		t.Fatalf("missing the nested function's own signature and range: %+v", r.Examples)
	}
}

func TestGitHubReuseComplementaryMatchesSurviveTheScoreCutoff(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"multipart/writer.go": "package parts\n" +
			"type MultipartWriter struct{ out io.Writer }\n" +
			"// NewMultipartWriter returns a multipart writer.\n" +
			"func NewMultipartWriter(out io.Writer) *MultipartWriter {\n" +
			" return &MultipartWriter{out: out}\n}\n",
		"multipart/transfer.go": "package parts\n" +
			"type multipartBody struct{ parts []string }\n" +
			"func (m *multipartBody) writeBodyTo(out io.Writer) { copyParts(out, m.parts) }\n" +
			"func copyParts(out io.Writer, parts []string) {}\n",
		"mail/writer.go": "package mailer\n" +
			"type Writer struct{}\n" +
			"type AttachmentHeader struct{}\n" +
			"func prepareAttachment(h AttachmentHeader) {}\n" +
			"// CreateAttachment prepares one attachment part.\n" +
			"func (w *Writer) CreateAttachment(h AttachmentHeader) io.WriteCloser {\n" +
			" prepareAttachment(h)\n return nil\n}\n",
	}}
	q := GitHubQuery{Query: "multipart mixed attachment writer", Repos: []string{"demo/mail"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil {
		t.Fatal(err)
	}
	var symbols []string
	for _, x := range r.Examples {
		symbols = append(symbols, x.Implementation.Symbol)
	}
	if !slices.Contains(symbols, "Writer.CreateAttachment") {
		t.Fatalf("the fitting attachment writer is missing: %v (%+v)", symbols, r.Projects)
	}
	if slices.Contains(symbols, "multipartBody.writeBodyTo") {
		t.Fatalf("a generic multipart helper was offered as the attachment writer: %v", symbols)
	}

	helpers := &sourceFixture{files: map[string]string{
		"multipart/writer.go": client.files["multipart/writer.go"],
		"multipart/helpers.go": "package parts\n" +
			"type multipartBody struct{ parts []string }\n" +
			"func (m *multipartBody) writeBodyTo(out io.Writer) { copyParts(out, m.parts) }\n" +
			"func (m *multipartBody) copyPartsTo(out io.Writer) { copyParts(out, m.parts) }\n" +
			"func (m *multipartBody) flushPartsTo(out io.Writer) { copyParts(out, m.parts) }\n" +
			"func copyParts(out io.Writer, parts []string) {}\n",
	}}
	generic, err := GitHubReuse(t.Context(), Input{}, q, helpers)
	if err != nil {
		t.Fatal(err)
	}
	symbols = symbols[:0]
	for _, x := range generic.Examples {
		symbols = append(symbols, x.Implementation.Symbol)
	}
	if !slices.Contains(symbols, "NewMultipartWriter") {
		t.Fatalf("the strong multipart constructor is missing from the control fixture: %v", symbols)
	}
	for _, weak := range []string{"multipartBody.writeBodyTo", "multipartBody.copyPartsTo", "multipartBody.flushPartsTo"} {
		if slices.Contains(symbols, weak) {
			t.Fatalf("a weak generic multipart helper was offered: %v", symbols)
		}
	}
}

func TestGitHubReuseRanksBeforeCap(t *testing.T) {
	t.Parallel()
	var code strings.Builder
	code.WriteString("package work\n")
	for _, suffix := range []string{"A", "B", "C", "D", "E", "F", "G", "H", "I"} {
		code.WriteString("func RefreshFileIndex" + suffix + "(){ register(updateFileIndex) }\n")
	}
	client := &sourceFixture{files: map[string]string{
		"a.go": code.String(), "z.go": "package work\nfunc RefreshFileIndex(){updateFileIndex()}",
	}}
	q := GitHubQuery{Query: "refresh file index", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) == 0 || r.Examples[0].Implementation.Symbol != "RefreshFileIndex" {
		t.Fatalf("lexical cutoff lost a better call-supported proposal: %v, %v", r, err)
	}
}

func TestGitHubReuseRelativeCutoff(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"worker.go": "package work\nfunc RefreshShardQuotaLease(){}\n" +
			"func RefreshShard(){ CheckQuotaLease() }\nfunc RefreshShardLabel(){ register(CheckQuotaLease) }",
	}}
	q := GitHubQuery{Query: "refresh shard quota lease", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 2 || r.Examples[1].Implementation.Symbol != "RefreshShard" ||
		!strings.Contains(r.Examples[1].Why, "CheckQuotaLease") {
		t.Fatalf("relative cutoff discarded the call-supported match: %v, %v", r, err)
	}
}

func TestGitHubReuseFourthCallBreaksTie(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const common = "LoadShard(); CheckQuota(); RenewLease(); "
	const local = "package local\nfunc RotateShardLease(){ " + common + "RenewLease() }\n" +
		"func UpdateShardLease(){ " + common + "CommitLease() }"
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{
		"worker.go": "package work\nfunc RefreshShardLease(){ " + common + "CommitLease() }",
	}}
	q := GitHubQuery{Query: "shard quota lease", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: q.Query}, q, client)
	if err != nil || len(r.Local) != 2 || len(r.Examples) != 1 ||
		r.Examples[0].CompareWith != "local.go:3 UpdateShardLease" || len(reportedCalls(t, r.Examples[0])) != 3 {
		t.Fatalf("the citation budget hid the decisive fourth call: %v, %v", r, err)
	}
}

func TestGitHubReuseSharedOperationDoesNotHideSource(t *testing.T) {
	t.Parallel()
	// A shared policy lookup does not distinguish the decision from
	// reporting the delay. Only one body mentions the requested case.
	const code = "package work\n" +
		"func Decide(tenant, account, region string) bool {\n" +
		" readPolicy(tenant)\n return account == \"trial\" && region == \"east\"\n}\n" +
		"func Delay(tenant, region string){ readPolicy(tenant) }\n" +
		"func Setup(){\n// tenant policy region delay trial account east boundary\nsetPolicy(); countAccount()\n}"
	client := &sourceFixture{files: map[string]string{"work.go": code}}
	q := GitHubQuery{Query: "tenant policy region delay trial account east boundary", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 1 || r.Examples[0].Implementation.Symbol != "Decide" ||
		!slices.Contains(r.Examples[0].Limitations, "source_term_overlap_only") {
		t.Fatalf("a shared lookup displaced the specific source lead: %v, %v", r, err)
	}
	client.files["work.go"] = strings.Replace(code, "readPolicy(tenant)", "readPolicy(tenant); evaluateTrial(account)", 1)
	r, err = GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 1 || r.Examples[0].Implementation.Symbol != "Decide" ||
		slices.Contains(r.Examples[0].Limitations, "source_term_overlap_only") || !strings.Contains(r.Examples[0].Why, "evaluateTrial") {
		t.Fatalf("a second independent operation did not promote the source lead: %v, %v", r, err)
	}
}

func TestGitHubReuseQualifiedAction(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const body = "package service\nfunc apply(raw string){ limits.ParseQuota(raw) }\n" +
		"func registerOnly(){ setup(limits.ParseQuota) }"
	if err := os.WriteFile(filepath.Join(root, "service.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{
		"reader.go": strings.Replace(body, "func apply", "func scan", 1),
	}}
	q := GitHubQuery{Query: "parse limits quota flag", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: q.Query}, q, client)
	if err != nil || len(r.Local) != 1 || len(r.Examples) != 1 {
		t.Fatalf("lost a qualified task operation with terse owners: %v, %v", r, err)
	}
	x := r.Examples[0]
	if x.Implementation.Symbol != "scan" || x.CompareWith != "service.go:2 apply" ||
		x.LinkBasis != "shared_call_names" || !strings.Contains(x.Why, "ParseQuota") {
		t.Fatalf("did not cite the call behind both operations: %s %s %s", x.Implementation.Symbol, x.CompareWith, x.Why)
	}
}

func TestGitHubReuseSharedSetup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const local = "package job\nfunc SendNotice(){ ctx,cancel:=context.WithCancel(ctx); notify(ctx); cancel() }"
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(local), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{
		"reader.go": "package remote\nfunc ReadSegment(ctx context.Context){ ctx,cancel:=context.WithCancel(ctx); openSegment(ctx); cancel() }",
	}}
	q := GitHubQuery{Query: "read segment context", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "send notice"}, q, client)
	if err != nil || len(r.Local) != 1 || len(r.Examples) != 1 || r.Examples[0].CompareWith != "" {
		t.Fatalf("an incidental qualifier linked unrelated work: %v, %v", r, err)
	}
}

func TestGitHubReuseFieldsWithoutUtilityCalls(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const body = "package job\nfunc RefreshCache(){ mu.Lock(); defer mu.Unlock () }\n" +
		"func RefreshJob(row Row){ a, b := row.Lock.Value(), row.Unlock.Value(); save(a,b) }"
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{"worker.go": strings.Replace(body, "RefreshJob", "RefreshRow", 1)}}
	q := GitHubQuery{Query: "refresh lock unlock", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: q.Query}, q, client)
	if err != nil || len(r.Local) != 1 || len(r.Examples) != 1 ||
		r.Examples[0].Implementation.Symbol != "RefreshRow" || r.Examples[0].CompareWith != "local.go:3 RefreshJob" {
		t.Fatalf("a utility method was counted as a field: %v, %v", r, err)
	}
}

func TestGitHubReuseIdentifierContext(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const body = "package portal\nfunc Next(row Record){ owner:=row.Owner; if row.Expired { discard(owner) } }\n" +
		"func Other(row Record){\n// call Next to discard expired records for an owner\n enqueue(row) }"
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &sourceFixture{files: map[string]string{
		"worker.go": strings.Replace(body, "func Next", "func Check", 1),
	}}
	q := GitHubQuery{Query: "discard expired records owner", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: q.Query}, q, client)
	if err != nil || len(r.Local) == 0 || len(r.Examples) == 0 || r.Examples[0].Implementation.Symbol != "Check" ||
		r.Examples[0].CompareWith != "local.go:2 Next" {
		t.Fatalf("lost identifiers around the direct operation: %v, %v", r, err)
	}
}

// Read the public result so a source revert fails on the assertion even
// if the preceding implementation has no shared call fields.
type reportedCall struct {
	Name       string `json:"name"`
	PublicLine uint32 `json:"public_line"`
	LocalLine  uint32 `json:"local_line"`
}

func reportedCalls(t *testing.T, e Example) []reportedCall {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var x struct {
		Calls []reportedCall `json:"shared_calls"`
	}
	if err := json.Unmarshal(b, &x); err != nil {
		t.Fatal(err)
	}
	return x.Calls
}

func TestGitHubReuseJoinedAction(t *testing.T) {
	t.Parallel()
	client := &sourceFixture{files: map[string]string{
		"dispatch.go": "package work\nfunc StartShard(){ Register(Handoff) }\nfunc FinishShard(){ Handoff() }\nfunc HandoffLabel(){}",
	}}
	q := GitHubQuery{Query: "shard hand off", Repos: []string{"demo/work"}}
	r, err := GitHubReuse(t.Context(), Input{}, q, client)
	if err != nil || len(r.Examples) != 1 || r.Examples[0].Implementation.Symbol != "FinishShard" ||
		!strings.Contains(r.Examples[0].Why, "Handoff") || len(r.Examples[0].CallsToInspect) != 1 ||
		r.Examples[0].CallsToInspect[0].Symbol != "Handoff" || !strings.HasSuffix(r.Examples[0].CallsToInspect[0].URL, "#L3") {
		t.Fatalf("a joined identifier or callback distorted the operation: %v, %v", r, err)
	}
}

// A question can use a phrase that an implementation spells as a short
// format name, or an action expressed by an input type. No symbol hint.
func TestGitHubReuseImplementationBeforeWrapper(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, file, code, query, want string
	}{
		{
			"delegating API", "packets.go",
			"package packets\n" +
				"// Decode decodes the transport payload and packet headers.\n" +
				"func Decode(b []byte){ decodeBody(b) }\n" +
				"func decodeBody(b []byte){ packet := unpackPacket(b); headers := packet.Headers; verifyPayload(headers) }",
			"decode transport packet headers and payload", "decodeBody",
		},
		{
			"input type", "checkpoint.go",
			"package checkpoint\n" +
				"func DecodeBundlesFromReader(r io.Reader) { parts := next(r); for _, segment := range parts.Segments { addSegment(segment) } }",
			"read binary bundles and merge duplicate segments", "DecodeBundlesFromReader",
		},
		{
			"qualified identifier", "mail.py",
			"def _iter_userid(payload):\n    records = convert(payload)\n    return records\n" +
				"def _iter_userip(payload):\n    records = convert(payload)\n    return records\n",
			"decode user ID payload into records", "_iter_userid",
		},
		{
			"input direction", "frame.go",
			"package media\n" +
				"func WriteFrameHeader(){ frame := out.Frame; header := frame.Header; save(header) }\n" +
				"func HandleFrame(){ frame := loadFrame(); header := frame.Header; check(header) }",
			"extract frame header", "HandleFrame",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &sourceFixture{files: map[string]string{tc.file: tc.code}}
			q := GitHubQuery{Query: tc.query, Repos: []string{"demo/codec"}, Limit: 1}
			got, err := GitHubReuse(t.Context(), Input{}, q, client)
			if err != nil || len(got.Examples) != 1 || got.Examples[0].Implementation.Symbol != tc.want ||
				slices.Contains(got.Examples[0].Limitations, sourceTermLead) {
				t.Fatalf("expected a direct match for %s, got %+v (%v)", tc.want, got, err)
			}
		})
	}
}

func TestGitHubReusePythonExamplesAreNotOperations(t *testing.T) {
	t.Parallel()
	for _, quotes := range []string{"\"\"\"", "'''"} {
		code := "def reserve(row):\n    " + quotes + "An example:\n    tenant.quota = account.credits\n    " + quotes + "\n" +
			"    label = '# ignored' # quota account tenant\n    return row\n"
		client := &sourceFixture{files: map[string]string{"api.py": code}}
		q := GitHubQuery{Query: "reserve tenant account quota credits", Repos: []string{"demo/limits"}}
		got, err := GitHubReuse(t.Context(), Input{}, q, client)
		if err != nil || len(got.Examples) != 0 {
			t.Fatalf("cited a string as code for %s: %+v (%v)", quotes, got, err)
		}
		client.files["api.py"] = strings.Replace(code, "return row", "return row.tenant.account.quota", 1)
		got, err = GitHubReuse(t.Context(), Input{}, q, client)
		if err != nil || len(got.Examples) != 1 || got.Examples[0].Implementation.Symbol != "reserve" {
			t.Fatalf("lost real field access after %s: %+v (%v)", quotes, got, err)
		}
	}
}

func TestGitHubReuseDescriptionPhrase(t *testing.T) {
	t.Parallel()
	client := &pageSource{pages: [][]forge.RepoSearchResult{{
		{FullName: "demo/metrics", Description: "Queue size and pressure on the network"},
		{FullName: "demo/broker", Description: "Apply queue pressure to the sender"},
	}}}
	got, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "queue pressure"}, client)
	if err != nil || len(got.Projects) != 2 || got.Projects[0].Repo != "demo/broker" {
		t.Fatalf("whole phrase lost to unrelated mentions: %+v (%v)", got, err)
	}
}

func TestGitHubReuseFormatPackage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ query, file, code, other string }{
		{"Read manifest.lock dependency versions", "internal/dependency/lock/parser.go",
			"package lock\nfunc ReadVersions(){}", "manifest.go"},
		{"Extract ledger entry balances", "helpers/_ledger.py",
			"def extract_ledger_balances():\n    return {}\n", "ledger_stub.py"},
	} {
		files := map[string]string{tc.file: tc.code}
		for _, d := range []string{"a", "b", "c", "d", "e", "f", "g"} {
			if strings.HasSuffix(tc.other, ".py") {
				files[d+"/"+d+"_"+tc.other] = "# stub\n"
			} else {
				files[d+"/"+d+"_"+tc.other] = "package stub\n"
			}
		}
		source := &sourceFixture{files: files}
		q := GitHubQuery{Query: tc.query, Repos: []string{"demo/package"}}
		r, err := GitHubReuse(t.Context(), Input{}, q, source)
		if err != nil || len(r.Examples) != 1 || !strings.Contains(r.Examples[0].Implementation.URL, "/"+tc.file+"#") ||
			r.Projects[0].Files > sourceSample {
			t.Fatalf("missed %s in bounded sample: %+v (%v)", tc.file, r, err)
		}
	}
}

func TestGitHubReuseDirectedLink(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := "package intake\n" +
		"// ParsePacket opens the packet payload and version.\nfunc ParsePacket(data []byte){ consume(data) }\n" +
		"func CheckVersions(r Record){ payload := r.Payload; checkVersion(payload) }"
	if err := os.WriteFile(filepath.Join(root, "input.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	q := GitHubQuery{Query: "read packet payload versions", Repos: []string{"demo/stream"}}
	local := Input{Root: root, Query: "packet payload versions"}
	client := &sourceFixture{files: map[string]string{
		"input.go": "package stream\nfunc Read(r Reader){ packet := parsePacketFile(r); payload := packet.Payload; version := packet.Version; emit(payload,version) }",
	}}
	got, err := GitHubReuse(t.Context(), local, q, client)
	if err != nil || len(got.Examples) != 1 || got.Examples[0].CompareWith != "input.go:3 ParsePacket" {
		t.Fatalf("lost the matching parser behind a generic entry point: %+v (%v)", got, err)
	}
}

func TestGitHubReuseLocalDirectionIsNotTwoPublicHits(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := "package local\nfunc ParsePacket(packet Packet){ header := packet.Header; check(header) }"
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	q := GitHubQuery{Query: "parse packet header", Repos: []string{"demo/wire"}}
	client := &sourceFixture{files: map[string]string{
		"input.go": "package wire\nfunc ParsePacketKey(){ key() }\n" +
			"func DecodeHeader(){ packet := inbound; header := packet.Header; consume(header) }",
	}}
	for _, local := range []Input{{}, {Root: root, Query: "parse packet"}} {
		r, err := GitHubReuse(t.Context(), local, q, client)
		if err != nil || len(r.Examples) != 2 || r.Examples[0].Implementation.Symbol != "DecodeHeader" {
			t.Fatalf("a local naming preference displaced the implementation for %q: %+v (%v)", local.Query, r, err)
		}
	}
}

func TestGitHubReuseWordOverlapDoesNotDisplaceImplementation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := "package local\nfunc ParseEventLog(body []byte) { event := stream.Event; log := event.Log; json.Unmarshal(body, &log) }"
	if err := os.WriteFile(filepath.Join(root, "source.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	q := GitHubQuery{Query: "parse binary event log json bytes", Repos: []string{"demo/wire"}}
	for _, tc := range []struct{ name, code string }{
		{"receiver", "func (log eventLog) parse(){ event := log.Event; if event.Child != nil { Parse(event.Child) }; log.alignEvent() }\n" +
			"func Parse(body []byte){ var log eventLog; unmarshalJSON(body, &log); log.parse() }"},
		{"different calls", "// Finds a binary JSON resource by key.\nfunc FindEventLog(){ event := records.Event; log := event.Log; parseKey(log) }\n" +
			"func Parse(body []byte){ var log eventLog; unmarshalJSON(body, &log); finish(log) }"},
	} {
		for _, local := range []Input{{}, {Root: root, Query: "event log json bytes"}} {
			client := &sourceFixture{files: map[string]string{"reader.go": "package wire\n" + tc.code}}
			r, err := GitHubReuse(t.Context(), local, q, client)
			if err != nil || len(r.Examples) != 2 || r.Examples[0].Implementation.Symbol != "Parse" {
				t.Fatalf("%s displaced the implementation for %q: %+v (%v)", tc.name, local.Query, r, err)
			}
		}
	}
}

func TestGitHubReuseWeakLinkRespectsDirection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := "package local\nfunc CollectBundle(b Bundle){ rows := b.Rows; save(rows) }"
	if err := os.WriteFile(filepath.Join(root, "input.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	q := GitHubQuery{Query: "read bundle rows", Repos: []string{"demo/wire"}}
	for _, tc := range []struct {
		name, operation, callers string
		want                     bool
	}{
		{"BundleRows", "handle", "func WriteBundle(){ BundleRows() }", false},
		{"BundleRows", "loadRows", "func WriteBundle(){ BundleRows() }", true},
		{"BundleRows", "handle", "func WriteLog(){ BundleRows() }", true},
		{"BundleRows", "handle", "func WriteBundle(){ BundleRows() }\nfunc ReadBundle(){ BundleRows() }", true},
		{"ReadBundleRows", "handle", "func WriteBundle(){ ReadBundleRows() }", true},
		{"WriteBundleRows", "handle", "", false},
	} {
		client := &sourceFixture{files: map[string]string{
			"wire.go": "package wire\nfunc " + tc.name + "(){ " + tc.operation + "() }\n" + tc.callers,
		}}
		r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "collect bundle rows"}, q, client)
		if err != nil || len(r.Local) != 1 {
			t.Fatalf("bad local control: %+v, %v", r, err)
		}
		i := slices.IndexFunc(r.Examples, func(x Example) bool { return x.Implementation.Symbol == tc.name })
		if i < 0 {
			t.Fatalf("missing %s with callers %q", tc.name, tc.callers)
		}
		x := r.Examples[i]
		if (x.CompareWith != "") != tc.want || tc.want && x.LinkBasis != sharedSourceTerms {
			t.Errorf("%s with callers %q: target %q, basis %q", tc.name, tc.callers, x.CompareWith, x.LinkBasis)
		}
	}
}

func TestGitHubReuseOrderedReceiverCalls(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := "package local\n" +
		"func QueueFile(){ readFile(); collectPackets() }\n" +
		"func (q *QueueClient) Next(){\n" +
		"  packet := q.Packet\n" +
		"  q.cursor.Advance()\n" +
		"  consume(packet)\n" +
		"  q.cursor.Status()\n}"
	if err := os.WriteFile(filepath.Join(root, "queue.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	local := Input{Root: root, Query: "queue packet delivery"}
	q := GitHubQuery{Query: "read queue packet", Repos: []string{"demo/stream"}}
	for _, tc := range []struct {
		first, last string
		match       bool
	}{
		{"cursor.Advance()", "cursor.Status()", true},
		{"cursor.Status()", "cursor.Advance()", false},
		{"cursor.Advance()", "other.Status()", false},
		{"cursor.Advance()", "cursor.Advance()", false},
		{"cursor.Advance()", "register(r.cursor.Status)", false},
	} {
		client := &sourceFixture{files: map[string]string{
			"read.go": "package lib\nfunc (r *QueueReader) ReadPacket(){\n r." + tc.first + "\n r." + tc.last + "\n}",
		}}
		got, err := GitHubReuse(t.Context(), local, q, client)
		if err != nil || len(got.Examples) != 1 || len(got.Local) != 2 {
			t.Fatalf("invalid control: %v, %+v", err, got)
		}
		top := got.Examples[0]
		want := "queue.go:2 QueueFile"
		var calls []reportedCall
		if tc.match {
			want = "queue.go:3 QueueClient.Next"
			calls = []reportedCall{{"Advance", 3, 5}, {"Status", 4, 7}}
		}
		if top.CompareWith != want || !slices.Equal(reportedCalls(t, top), calls) || tc.match && got.Local[0].Location() != want {
			t.Errorf("%s then %s: first %s, link %s by %s, calls %v", tc.first, tc.last, got.Local[0].Location(), top.CompareWith, top.LinkBasis, reportedCalls(t, top))
		}
	}
}

func TestGitHubReusePythonQualifiedCall(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	src := "import wire\ndef wire_items(data):\n    \"\"\"Decode wire items in the original sequence.\n    An unrelated example.\n    \"\"\"\n    return wire.unpack(data)\n"
	if err := os.WriteFile(filepath.Join(root, "reader.py"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	q := GitHubQuery{Query: "decode wire packet", Repos: []string{"demo/data"}}
	local := Input{Root: root, Query: "wire items original sequence missing labels"}
	for _, module := range []string{"wire", "other"} {
		client := &sourceFixture{files: map[string]string{
			"api.py": "import " + module + "\ndef decode_wire(packet):\n    return " + module + ".unpack(packet)\n",
		}}
		got, err := GitHubReuse(t.Context(), local, q, client)
		if err != nil || len(got.Examples) != 1 || len(got.Local) != 1 {
			t.Fatalf("missing candidates for %q: %+v (%v)", module, got, err)
		}
		e := got.Examples[0]
		if module == "wire" {
			if e.CompareWith != "reader.py:2 wire_items" || len(e.SharedCalls) != 1 || e.SharedCalls[0].Name != "unpack" {
				t.Errorf("missing qualified call: %+v", e)
			}
		} else if e.CompareWith != "" {
			t.Errorf("treated a method on another module as the same operation: %+v", e)
		}
	}
}

func TestGitHubReuseScopedLocalTie(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "queue"), 0o700); err != nil {
		t.Fatal(err)
	}
	src := "package queue\nfunc MustSend(){ sendEvent() }\nfunc Send(){ sendEvent() }\n"
	if err := os.WriteFile(filepath.Join(root, "queue", "sender.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	q := GitHubQuery{Query: "send event", Repos: []string{"demo/service"}}
	for _, tc := range []struct{ query, want string }{
		{"queue send event", "queue/sender.go:3 Send"},
		{"send event", ""},
	} {
		client := &sourceFixture{files: map[string]string{"workflow.go": "package api\nfunc ProcessEvent(){ sendEvent() }"}}
		got, err := GitHubReuse(t.Context(), Input{Root: root, Query: tc.query}, q, client)
		if err != nil || len(got.Examples) != 1 || got.Examples[0].CompareWith != tc.want {
			t.Fatalf("local scope %q: %+v (%v)", tc.query, got, err)
		}
		if tc.want == "" {
			if got.Examples[0].LinkBasis != ambiguousTarget {
				t.Fatal("expected ambiguity without a local qualifier")
			}
		} else if got.Local[0].Location() != tc.want || got.Examples[0].LinkBasis != "shared_call_names" {
			t.Fatal("the scope must only break ties between independently linked candidates")
		}
	}
}
