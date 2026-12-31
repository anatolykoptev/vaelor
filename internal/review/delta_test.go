package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

// TestBuildTestedSet_FrontendConventions verifies that .test./.spec. file infixes
// in svelte/astro/ts/js symbol paths cause the stem to be marked as tested.
func TestBuildTestedSet_FrontendConventions(t *testing.T) {
	t.Parallel()
	type tc struct {
		name     string
		language string
		file     string
		symName  string
		wantStem string // non-empty → must be in tested set
		wantMiss string // non-empty → must NOT be in tested set
	}
	cases := []tc{
		{
			name:     "typescript test file marks stem",
			language: "typescript",
			file:     "/repo/src/components/Button.test.ts",
			symName:  "describe",
			wantStem: "Button",
		},
		{
			name:     "svelte spec file marks stem",
			language: "svelte",
			file:     "/repo/src/components/Modal.spec.svelte",
			symName:  "it",
			wantStem: "Modal",
		},
		{
			name:     "astro test file marks stem",
			language: "astro",
			file:     "/repo/src/pages/Layout.test.astro",
			symName:  "test",
			wantStem: "Layout",
		},
		{
			name:     "javascript spec file marks stem",
			language: "javascript",
			file:     "/repo/src/utils/script.spec.js",
			symName:  "it",
			wantStem: "script",
		},
		{
			name:     "tsx test file marks stem",
			language: "typescript",
			file:     "/repo/src/components/Button.test.tsx",
			symName:  "describe",
			wantStem: "Button",
		},
		{
			name:     "plain ts file does not mark any stem",
			language: "typescript",
			file:     "/repo/src/components/random.ts",
			symName:  "random",
			wantMiss: "random",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			syms := []*parser.Symbol{
				{Name: c.symName, Language: c.language, File: c.file},
			}
			got := buildTestedSet(syms)
			if c.wantStem != "" && !got[c.wantStem] {
				t.Errorf("stem %q not in tested set; got %v", c.wantStem, got)
			}
			if c.wantMiss != "" && got[c.wantMiss] {
				t.Errorf("stem %q should not be in tested set", c.wantMiss)
			}
		})
	}
}

// TestBuildTestedSet_Swift_TestPrefix verifies that a Swift function whose name
// starts with "test" (XCTest convention) is detected as a test function and its
// name is marked in the tested set.
// Relies on the Swift case in buildTestedSet (internal/review/delta.go).
func TestBuildTestedSet_Swift_TestPrefix(t *testing.T) {
	t.Parallel()
	syms := []*parser.Symbol{
		// production symbol
		{Name: "fetchOrder", Language: "swift", File: "OrderService.swift", Kind: parser.KindFunction},
		// XCTest function: func testFetchOrder() — name starts with "test"
		{Name: "testFetchOrder", Language: "swift", File: "OrderServiceTests.swift", Kind: parser.KindMethod},
	}
	tested := buildTestedSet(syms)
	// XCTest names the test function directly; the tested set records the test function name.
	if !tested["testFetchOrder"] {
		t.Error("expected testFetchOrder to be in tested set (Swift XCTest name-prefix convention)")
	}
}

// TestBuildTestedSet_Swift_NoTestPrefix verifies that a Swift function whose name
// does NOT start with "test" is not detected as an XCTest function.
// Relies on the Swift case in buildTestedSet (internal/review/delta.go).
func TestBuildTestedSet_Swift_NoTestPrefix(t *testing.T) {
	t.Parallel()
	syms := []*parser.Symbol{
		// helper function in a test file — not a test itself
		{Name: "makeOrder", Language: "swift", File: "OrderServiceTests.swift", Kind: parser.KindFunction},
	}
	tested := buildTestedSet(syms)
	if tested["makeOrder"] {
		t.Error("makeOrder should not be in tested set — no 'test' prefix (Swift XCTest convention)")
	}
}

// TestBuildTestedSet_Kotlin_AtTest verifies that a Kotlin function whose
// Attributes slice contains "@Test" (JUnit 4/5 annotation) is detected as a
// test function and its name marked in the tested set.
// Relies on the "@Test" branch in buildTestedSet (internal/review/delta.go).
func TestBuildTestedSet_Kotlin_AtTest(t *testing.T) {
	t.Parallel()
	syms := []*parser.Symbol{
		// production symbol
		{Name: "processPayment", Language: "kotlin", File: "Payment.kt", Kind: parser.KindFunction},
		// test function with @Test annotation
		{Name: "processPayment", Language: "kotlin", File: "PaymentTest.kt", Kind: parser.KindFunction,
			Attributes: []string{"@Test"}},
	}
	tested := buildTestedSet(syms)
	if !tested["processPayment"] {
		t.Error("expected processPayment to be in tested set when @Test attribute present")
	}
}

// TestBuildTestedSet_Kotlin_NoAnnotation verifies that a Kotlin function WITHOUT
// a @Test annotation is NOT automatically treated as a test by name prefix alone
// (prefix-based detection is Go/Python convention, not Kotlin/JUnit).
func TestBuildTestedSet_Kotlin_NoAnnotation(t *testing.T) {
	t.Parallel()
	syms := []*parser.Symbol{
		// name starts with "test" — valid in Go, not in Kotlin without annotation
		{Name: "testSomething", Language: "kotlin", File: "Foo.kt", Kind: parser.KindFunction},
	}
	tested := buildTestedSet(syms)
	// Kotlin without @Test annotation should NOT be in tested set via name-prefix
	if tested["Something"] {
		t.Error("Kotlin name-prefix 'test' should not mark 'Something' as tested (use @Test annotation)")
	}
}

// TestBuildTestedSet_Go_UnexportedTarget verifies that a Go test named after an
// unexported symbol marks that unexported symbol (lower-first) as tested. Go
// capitalizes the target's first letter in the test name (TestResolveHandler
// covers resolveHandler), so a naive prefix-strip that only records the
// capitalized form would miss the real target and flag it as untested.
func TestBuildTestedSet_Go_UnexportedTarget(t *testing.T) {
	t.Parallel()
	syms := []*parser.Symbol{
		{Name: "resolveHandler", Language: "go", File: "/repo/http_resolve.go", Kind: parser.KindFunction},
		{Name: "TestResolveHandler_200", Language: "go", File: "/repo/http_resolve_test.go", Kind: parser.KindFunction},
	}
	tested := buildTestedSet(syms)
	if !tested["resolveHandler"] {
		t.Errorf("expected unexported target 'resolveHandler' to be marked tested; got %v", tested)
	}
}

// TestBuildTestedSet_Go_ProductionTestPrefixIgnored verifies that a PRODUCTION
// symbol (not in a *_test.go file) whose name starts with a test prefix does not
// pollute the tested set.
func TestBuildTestedSet_Go_ProductionTestPrefixIgnored(t *testing.T) {
	t.Parallel()
	syms := []*parser.Symbol{
		// Production type named ExampleConfig — not a Go example function.
		{Name: "ExampleConfig", Language: "go", File: "/repo/config.go", Kind: parser.KindStruct},
	}
	tested := buildTestedSet(syms)
	if tested["Config"] {
		t.Error("production 'ExampleConfig' in a non-test file must not mark 'Config' as tested")
	}
}

// TestComputeUntestedSymbols verifies that the untested set (a) excludes symbols
// defined in test files (a test function is not untested production code) and
// (b) does not list a production symbol that has a matching test.
func TestComputeUntestedSymbols(t *testing.T) {
	t.Parallel()
	changed := []ChangedSymbol{
		{Symbol: &parser.Symbol{Name: "resolveHandler", File: "/repo/http_resolve.go", Language: "go"}},
		{Symbol: &parser.Symbol{Name: "TestResolveHandler_200", File: "/repo/http_resolve_test.go", Language: "go"}},
		{Symbol: &parser.Symbol{Name: "newTestFixture", File: "/repo/helpers_test.go", Language: "go"}},
		{Symbol: &parser.Symbol{Name: "orphanFunc", File: "/repo/orphan.go", Language: "go"}},
		{Symbol: &parser.Symbol{Name: "parse_feed", File: "/repo/feed.py", Language: "python"}},
		{Symbol: &parser.Symbol{Name: "feed_fixture", File: "/repo/test_feed.py", Language: "python"}},
	}
	testedSet := buildTestedSet([]*parser.Symbol{
		{Name: "TestResolveHandler_200", Language: "go", File: "/repo/http_resolve_test.go", Kind: parser.KindFunction},
	})

	got, _ := computeUntestedSymbols(changed, testedSet, nil)

	has := func(name string) bool {
		for _, n := range got {
			if n == name {
				return true
			}
		}
		return false
	}
	if has("TestResolveHandler_200") || has("newTestFixture") {
		t.Errorf("test-file symbols must be excluded from untested; got %v", got)
	}
	if has("resolveHandler") {
		t.Errorf("'resolveHandler' has a matching test and must not be untested; got %v", got)
	}
	if !has("orphanFunc") {
		t.Errorf("genuinely-untested production symbol 'orphanFunc' must be reported; got %v", got)
	}
	if !has("parse_feed") || has("feed_fixture") {
		t.Errorf("expected Python production code only in the untested set, got %v", got)
	}
}

func TestDeltaReview(t *testing.T) {
	t.Parallel()
	dir := setupGitRepoWithSymbols(t)
	result, err := DeltaReview(context.Background(), DeltaInput{
		Root:  dir,
		Base:  "HEAD~1",
		Depth: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.ChangedFiles) == 0 {
		t.Error("expected changed files")
	}
	if result.Risk.RiskLevel == "" {
		t.Error("expected risk level")
	}
}

func setupGitRepoWithSymbols(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@test.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@test.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %s", args, err, out)
		}
	}
	run("init")
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "test")

	src := "package main\n\nfunc ProcessOrder(id int) error {\n\treturn nil\n}\n\nfunc Helper() string {\n\treturn \"help\"\n}\n"
	os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644)
	run("add", ".")
	run("commit", "-m", "initial")

	src2 := "package main\n\nimport \"fmt\"\n\nfunc ProcessOrder(id int) error {\n\tif id <= 0 {\n\t\treturn fmt.Errorf(\"invalid id\")\n\t}\n\treturn nil\n}\n\nfunc Helper() string {\n\treturn \"help\"\n}\n"
	os.WriteFile(filepath.Join(dir, "main.go"), []byte(src2), 0o644)
	run("add", ".")
	run("commit", "-m", "validate id")

	return dir
}

// A name is insufficient to assign runtime evidence. These methods have
// identical names, and only one changed line in one receiver was executed.
func TestDeltaReviewTestExecution(t *testing.T) {
	t.Parallel()
	method := func(path string, start uint32, receiver string) ChangedSymbol {
		return ChangedSymbol{
			Symbol: &parser.Symbol{Name: "Run", File: path, Receiver: receiver, Language: "go",
				Kind: parser.KindMethod, StartLine: start, EndLine: start + 5},
			FileDiff:   FileDiff{Path: path, LineRanges: []LineRange{{int(start) + 1, int(start) + 2}}},
			ChangeType: ChangeModified,
		}
	}
	changed := []ChangedSymbol{method("a.go", 10, "A"), method("a.go", 20, "B"), method("sub/a.go", 10, "A"),
		method("a_test.go", 10, "Test"), method("gone.go", 10, "Old")}
	changed[4].ChangeType = ChangeRemoved
	for _, apply := range []bool{false, true} {
		runs := map[string][]TestExecution{}
		for _, file := range []string{"a.go", "a_test.go", "gone.go"} {
			runs[file] = []TestExecution{{Test: "TestViaHelper", Unit: "client", Lines: []int{9, 11, 13, 20, 23}, Resolve: apply}}
		}
		missing, hits := computeUntestedSymbols(changed, nil, runs)
		want := 3
		if apply {
			want--
		}
		if len(missing) != want || len(hits) != 1 || hits[0].Symbol != "A.Run" || hits[0].File != "a.go" ||
			len(hits[0].Lines) != 1 || hits[0].Lines[0] != 11 || hits[0].Applied != apply {
			t.Fatalf("apply=%t: missing=%v hits=%+v", apply, missing, hits)
		}
	}
}

func TestDeltaReviewAmbiguousLine(t *testing.T) {
	t.Parallel()
	var head []*parser.Symbol
	for _, name := range []string{"One", "Two"} {
		head = append(head, &parser.Symbol{Name: name, File: "a.go", Kind: parser.KindFunction, Language: "go", StartLine: 2, EndLine: 2})
	}
	changed := diffFileSymbols(nil, head, FileDiff{Path: "a.go", LineRanges: []LineRange{{2, 2}}})
	runs := map[string][]TestExecution{"a.go": {{Test: "TestOne", Unit: ".", Lines: []int{2}, Resolve: true}}}
	missing, hits := computeUntestedSymbols(changed, nil, runs)
	if len(hits) != 0 || len(missing) != 2 {
		t.Fatalf("ambiguous line produced links: %+v, %v", hits, missing)
	}
}

func TestDeltaReviewUnchangedNeighbour(t *testing.T) {
	const file = "a.go"
	sym := func(name, body string) *parser.Symbol {
		return &parser.Symbol{Name: name, Body: body, File: file, Kind: parser.KindFunction, Language: "go", StartLine: 2, EndLine: 2}
	}
	other := sym("Two", "func Two(){}")
	changed := diffFileSymbols([]*parser.Symbol{sym("One", "func One(){}"), other}, []*parser.Symbol{sym("One", "func One(){Two()}"), other}, FileDiff{Path: file, LineRanges: []LineRange{{2, 2}}})
	missing, hits := computeUntestedSymbols(changed, nil, map[string][]TestExecution{file: {{Test: "TestOther", Lines: []int{2}, Resolve: true}}})
	if len(changed) != 1 || len(missing) != 1 || missing[0] != "One" || len(hits) != 0 {
		t.Fatalf("changed=%+v missing=%v hits=%v", changed, missing, hits)
	}
}

func TestDeltaReviewStaticLinkKeepsTrustedGap(t *testing.T) {
	cs := ChangedSymbol{Symbol: &parser.Symbol{Name: "One", File: "a.go", Kind: parser.KindFunction, Language: "go", StartLine: 2, EndLine: 4}, ChangeType: ChangeAdded, FileDiff: FileDiff{Path: "a.go", LineRanges: []LineRange{{2, 4}}}}
	for _, trusted := range []bool{false, true} {
		_, hits := computeUntestedSymbols([]ChangedSymbol{cs}, map[string]bool{"One": true}, map[string][]TestExecution{"a.go": {{Test: "TestOne", Lines: []int{3}, Resolve: trusted}}})
		gaps := matchedGaps(hits, map[string][]ExecutionGap{"a.go": {{Line: 3, Kind: "surviving mutant"}}})
		if len(hits) != 1 || hits[0].Applied || !hits[0].Static || (len(gaps) == 1) != trusted {
			t.Fatalf("trusted=%t hits=%v gaps=%v", trusted, hits, gaps)
		}
	}
}
