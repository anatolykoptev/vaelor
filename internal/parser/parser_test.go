package parser_test

import (
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestParseGoFile_NoLocalVars(t *testing.T) {
	t.Parallel()
	source := []byte(`package example

import "strings"

// Version is a package-level const.
const Version = "1.0"

// DefaultName is a package-level var.
var DefaultName = "example"

func process(input string) string {
	// These should NOT appear in symbols.
	var sb strings.Builder
	const prefix = "test"
	sb.WriteString(prefix + input)
	return sb.String()
}
`)

	result, err := parser.ParseFile("example.go", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}

	for _, sym := range result.Symbols {
		if sym.Name == "sb" || sym.Name == "prefix" {
			t.Errorf("local %s %q should not appear in symbols", sym.Kind, sym.Name)
		}
	}

	// Verify package-level declarations ARE captured.
	byName := make(map[string]*parser.Symbol)
	for _, sym := range result.Symbols {
		byName[sym.Name] = sym
	}
	for _, want := range []parser.Symbol{
		{Name: "Version", Kind: parser.KindConst, StartLine: 6, EndLine: 6, Signature: `Version = "1.0"`},
		{Name: "DefaultName", Kind: parser.KindVar, StartLine: 9, EndLine: 9, Signature: `DefaultName = "example"`},
	} {
		got, ok := byName[want.Name]
		if !ok {
			t.Errorf("package-level %s %s should be captured", want.Kind, want.Name)
			continue
		}
		if got.Kind != want.Kind || got.Language != "go" || got.StartLine != want.StartLine ||
			got.EndLine != want.EndLine || got.Signature != want.Signature {
			t.Errorf("%s = %+v, want kind=%s lines=%d-%d signature=%q",
				want.Name, *got, want.Kind, want.StartLine, want.EndLine, want.Signature)
		}
	}
	if _, ok := byName["process"]; !ok {
		t.Error("function process should be captured")
	}
}

func TestParseGoFile_ConstBlockSignature(t *testing.T) {
	t.Parallel()
	source := []byte(`package example

const (
	Foo = "foo"
	Bar = "bar"
)
`)

	result, err := parser.ParseFile("example.go", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}

	for _, sym := range result.Symbols {
		if sym.Kind == parser.KindConst && strings.HasPrefix(sym.Signature, "const (") {
			t.Errorf("const %q signature should not start with 'const (', got: %q", sym.Name, sym.Signature)
		}
	}
}

// symbolNames returns just the names for error messages.
func symbolNames(syms []*parser.Symbol) []string {
	names := make([]string, len(syms))
	for i, s := range syms {
		names[i] = s.Name
	}
	return names
}

func TestDocCommentExtraction(t *testing.T) {
	t.Parallel()
	source := []byte(`package sample

// Exported is a documented function.
func Exported() {}

// This paragraph documents neither declaration.

func NoDoc() {}

// This separate paragraph is not documentation.

// Adjacent is documented.
func Adjacent() {}

// MultiLine is documented
// with a useful middle section
// with multiple lines.
func MultiLine() {}

var previous = 0 // trailing note
// Next owns this line.
func Next() {}

// DocType is a documented type.
type DocType struct{}
`)

	result, err := parser.ParseFile("doc_test.go", source, parser.ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}

	byName := make(map[string]*parser.Symbol)
	for _, sym := range result.Symbols {
		byName[sym.Name] = sym
	}

	if sym, ok := byName["Exported"]; !ok {
		t.Error("Exported symbol not found")
	} else if sym.DocComment == "" {
		t.Error("Exported should have a doc comment")
	} else if !strings.Contains(sym.DocComment, "documented function") {
		t.Errorf("Exported doc = %q, want to contain 'documented function'", sym.DocComment)
	}

	if sym, ok := byName["NoDoc"]; !ok {
		t.Error("NoDoc symbol not found")
	} else if sym.DocComment != "" {
		t.Errorf("NoDoc should have no doc comment, got %q", sym.DocComment)
	}

	if sym, ok := byName["MultiLine"]; !ok {
		t.Error("MultiLine symbol not found")
	} else if sym.DocComment != "MultiLine is documented\nwith a useful middle section\nwith multiple lines." {
		t.Errorf("incomplete or reordered comment: %q", sym.DocComment)
	}
	for name, want := range map[string]string{
		"Adjacent": "Adjacent is documented.",
		"Next":     "Next owns this line.",
	} {
		if sym := byName[name]; sym == nil || sym.DocComment != want {
			t.Errorf("%s should only include %q, got %+v", name, want, sym)
		}
	}

	if sym, ok := byName["DocType"]; !ok {
		t.Error("DocType symbol not found")
	} else if sym.DocComment == "" {
		t.Error("DocType should have a doc comment")
	}
}

func TestPythonDocumentationSummary(t *testing.T) {
	t.Parallel()
	src := []byte(`class Queue:
    """Priority queue."""
    def reserve(self):
        # Implementation note
        r"""
        Reserve a ticket for one tenant.

        >>> queue.reserve()
        """
        return None

def debit():
    'Charge a credit.'

def late():
    run()
    "this is a value"

def formatted():
    f"computed {value}"

def binary():
    b"payload"
`)
	result, err := parser.ParseFile("queue.py", src, parser.ParseOpts{})
	if err != nil {
		t.Fatal(err)
	}
	docs := make(map[string]string)
	for _, s := range result.Symbols {
		docs[s.Name] = s.DocComment
	}
	for name, want := range map[string]string{
		"Queue": "Priority queue.", "reserve": "Reserve a ticket for one tenant.", "debit": "Charge a credit.",
		"late": "", "formatted": "", "binary": "",
	} {
		if got, found := docs[name]; !found || got != want {
			t.Errorf("doc for %s = %q (found %v), want %q", name, got, found, want)
		}
	}
}
