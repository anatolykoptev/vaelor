package compare

import (
	"context"
	"slices"
	"testing"

	"github.com/smacker/gum"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestComputeASTDiff_Modified(t *testing.T) {
	bodyA := `func Add(a int) int {
	return a
}`
	bodyB := `func Add(a int, b int) int {
	return a + b
}`

	diff := ComputeASTDiff(bodyA, bodyB, "go")
	if diff == nil {
		t.Fatal("expected non-nil DiffSummary for modified Go function")
	}
	if diff.TotalChanges == 0 {
		t.Error("expected TotalChanges > 0")
	}
	if len(diff.Changes) == 0 {
		t.Error("expected non-empty Changes")
	}

	t.Logf("diff: total=%d inserts=%d deletes=%d updates=%d moves=%d",
		diff.TotalChanges, diff.Inserts, diff.Deletes, diff.Updates, diff.Moves)
	for i, c := range diff.Changes {
		t.Logf("  change[%d]: %s", i, c)
	}
}

func TestComputeASTDiff_Identical(t *testing.T) {
	body := `func Add(a, b int) int {
	return a + b
}`

	diff := ComputeASTDiff(body, body, "go")
	if diff == nil {
		t.Fatal("expected non-nil DiffSummary for identical bodies")
	}
	if diff.TotalChanges != 0 {
		t.Errorf("expected TotalChanges=0 for identical bodies, got %d", diff.TotalChanges)
	}
}

func TestComputeASTDiff_UnsupportedLanguage(t *testing.T) {
	diff := ComputeASTDiff("func foo() {}", "func bar() {}", "brainfuck")
	if diff != nil {
		t.Error("expected nil for unsupported language")
	}
}

func TestComputeASTDiff_EmptyBody(t *testing.T) {
	diff := ComputeASTDiff("", "func foo() {}", "go")
	if diff != nil {
		t.Error("expected nil for empty bodyA")
	}

	diff = ComputeASTDiff("func foo() {}", "", "go")
	if diff != nil {
		t.Error("expected nil for empty bodyB")
	}
}

func TestComputeASTDiff_Python(t *testing.T) {
	bodyA := `def greet(name):
    return "Hello, " + name
`
	bodyB := `def greet(name, greeting="Hi"):
    return greeting + ", " + name
`

	diff := ComputeASTDiff(bodyA, bodyB, "python")
	if diff == nil {
		t.Fatal("expected non-nil DiffSummary for modified Python function")
	}
	if diff.TotalChanges == 0 {
		t.Error("expected TotalChanges > 0 for modified Python function")
	}

	t.Logf("python diff: total=%d inserts=%d deletes=%d updates=%d moves=%d",
		diff.TotalChanges, diff.Inserts, diff.Deletes, diff.Updates, diff.Moves)
	for i, c := range diff.Changes {
		t.Logf("  change[%d]: %s", i, c)
	}
}

// TestLookupLanguage_Swift verifies that lookupLanguage returns a non-nil
// tree-sitter language for "swift" (internal/compare/astdiff.go).
func TestLookupLanguage_Swift(t *testing.T) {
	lang := lookupLanguage("swift")
	if lang == nil {
		t.Fatal("lookupLanguage(\"swift\") returned nil — Swift tree-sitter grammar not registered")
	}
}

// TestLookupLanguage_HTML verifies that lookupLanguage returns nil for "html".
// HTML has no tree-sitter grammar — handler_html bypasses fallbackParse via
// direct Parse() override (preproc-based), so astdiff cannot operate on HTML.
func TestLookupLanguage_HTML(t *testing.T) {
	lang := lookupLanguage("html")
	if lang != nil {
		t.Fatalf("lookupLanguage(\"html\") = %v, want nil — HTML has no tree-sitter grammar", lang)
	}
}

// TestLookupLanguage_Kotlin verifies that lookupLanguage returns a non-nil
// tree-sitter language for "kotlin" (internal/compare/astdiff.go).
func TestLookupLanguage_Kotlin(t *testing.T) {
	lang := lookupLanguage("kotlin")
	if lang == nil {
		t.Fatal("lookupLanguage(\"kotlin\") returned nil — Kotlin tree-sitter grammar not registered")
	}
}

func TestSummarizeActions_Empty(t *testing.T) {
	result := summarizeActions(nil, "go")
	if result != nil {
		t.Errorf("expected nil for empty actions, got %v", result)
	}

	result = summarizeActions([]*gum.Action{}, "go")
	if result != nil {
		t.Errorf("expected nil for zero-length actions, got %v", result)
	}
}

// JSX is legal in JavaScript; under the TypeScript grammar the apostrophe opens a
// string that swallows the call, so the renamed callee is never seen (#1183).
func TestComputeASTDiff_JavaScriptJSX(t *testing.T) {
	bodyA := "function A() {\n  return <p>Don't stop {helper()} now</p>;\n}"
	bodyB := "function A() {\n  return <p>Don't stop {renamed()} now</p>;\n}"

	diff := ComputeASTDiff(bodyA, bodyB, "javascript")
	if diff == nil {
		t.Fatal("expected non-nil DiffSummary")
	}
	if want := "update identifier(helper) to renamed"; !slices.Contains(diff.Changes, want) {
		t.Errorf("Changes = %q, want %q", diff.Changes, want)
	}
}

// Flow bodies are read with the Flow grammar. TSX reads this annotation as an
// ERROR node, so the diff would report that instead of the parameter change.
func TestComputeASTDiff_Flow(t *testing.T) {
	bodyA := "function f(cb: Input => Value): void {\n  cb(1);\n}"
	bodyB := "function f(cb: Input => Other): void {\n  cb(1);\n}"

	diff := ComputeASTDiff(bodyA, bodyB, "javascript")
	if diff == nil {
		t.Fatal("expected a diff")
	}
	want := []string{"update type_identifier to Other"}
	if diff.TotalChanges != 1 || len(diff.Changes) != 1 {
		t.Fatalf("changes = %d %q, want %q", diff.TotalChanges, diff.Changes, want)
	}
}

// A .tsx symbol's language is "typescript", whose grammar cannot read JSX.
func TestAnnotateASTDiffs_TSX(t *testing.T) {
	symbol := func(text string) *parser.Symbol {
		return &parser.Symbol{
			Language: "typescript",
			File:     "a.tsx",
			Body:     "function A() {\n  return <p>Don't stop {" + text + "} now</p>;\n}",
		}
	}
	matches := []SymbolMatch{{MatchType: MatchModified, SymbolA: symbol("one"), SymbolB: symbol("two")}}

	annotateASTDiffs(context.Background(), matches)

	diff := matches[0].Diff
	if diff == nil {
		t.Fatal("expected a diff")
	}
	want := []string{"update identifier to two"}
	if !slices.Equal(diff.Changes, want) {
		t.Fatalf("changes = %q, want %q", diff.Changes, want)
	}
}
