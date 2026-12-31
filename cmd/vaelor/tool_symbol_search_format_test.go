package main

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestFormatSymbolSearchXML_DropsEmptyBodyAndRelpath asserts:
//   - empty <body></body> tag is omitted (Body is *xmlCDATA, nil + omitempty)
//   - sym.File is rewritten to a path relative to root (no /tmp/... leak)
//
// Pre-fix output had <body></body> on every entry without IncludeBody=true,
// and absolute paths like /tmp/go-code-workspace/<slug>/cmd/main.go which
// the consuming agent could not use.
func TestFormatSymbolSearchXML_DropsEmptyBodyAndRelpath(t *testing.T) {
	root := "/tmp/workspace/anatolykoptev_demo"
	syms := []*parser.Symbol{
		{
			Kind:      "function",
			Name:      "Login",
			File:      root + "/internal/auth/login.go",
			StartLine: 10,
			EndLine:   25,
			Signature: "func Login(ctx context.Context) error",
		},
	}

	out := formatSymbolSearchXML("Login", syms, root)

	if strings.Contains(out, "<body></body>") || strings.Contains(out, "<body/>") {
		t.Fatalf("empty <body> tag must be omitted:\n%s", out)
	}
	if strings.Contains(out, root) {
		t.Fatalf("absolute workspace path must be rewritten to relpath:\n%s", out)
	}
	if !strings.Contains(out, `file="internal/auth/login.go"`) {
		t.Fatalf("expected relative path attribute, got:\n%s", out)
	}
	if !strings.Contains(out, "func Login(ctx context.Context) error") {
		t.Fatalf("function signature must be present:\n%s", out)
	}
}

// searchSymbolsOverWire calls symbol_search as registered in production and
// requires one complete XML document within the default budget.
func searchSymbolsOverWire(t *testing.T, outputDir string, args map[string]any) xmlSymbolResults {
	t.Helper()
	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })
	server := newTestServer(t)
	registerSymbolSearch(server, Config{OutputDir: outputDir}, analyze.Deps{}, nil)

	ctx := t.Context()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() { _, _ = server.Connect(ctx, serverTransport, nil) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "symbol_search", Arguments: args})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	text := textContentOf(t, res)
	if len(text) > mcpmeta.DefaultBudget {
		t.Fatalf("response is %d bytes, budget %d", len(text), mcpmeta.DefaultBudget)
	}
	var doc xmlSymbolSearchResponse
	if err := xml.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("response is not complete XML: %v\n%s", err, truncForLog(text, 600))
	}
	return doc.Symbols
}

func TestSymbolSearch_Wire_QualifiedAndMultiword(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "client.go"),
		"package p\n\ntype Client struct{}\n\nfunc (c *Client) SearchScoped() {}\n\nfunc SearchScopedAll() {}\n")

	got := searchSymbolsOverWire(t, "", map[string]any{"repo": root, "symbol": "Client.SearchScoped"})
	if got.Count != 1 || got.NextOffset != 0 || got.Items[0].Name != "SearchScoped" || got.Items[0].Receiver != "Client" {
		t.Errorf("qualified lookup = %+v", got)
	}
	got = searchSymbolsOverWire(t, "", map[string]any{"repo": root, "query": "search scoped"})
	if got.Count != 2 || got.Items[0].Name != "SearchScoped" || got.Items[1].Name != "SearchScopedAll" {
		t.Errorf("multiword lookup = %+v", got)
	}
}

// TestSymbolSearch_Wire_PagesWithinBudget follows next_offset through a result
// far over the budget. One body is larger than a page: it is dropped whole and
// named in omitted. Nothing may be written to the output directory.
func TestSymbolSearch_Wire_PagesWithinBudget(t *testing.T) {
	const total = 60
	const giant = "Handle07"
	root, outputDir := t.TempDir(), t.TempDir()
	var src strings.Builder
	src.WriteString("package p\n")
	for i := range total {
		name := fmt.Sprintf("Handle%02d", i)
		lines := 40
		if name == giant {
			lines = 1000
		}
		fmt.Fprintf(&src, "\nfunc %s() {\n%s}\n", name, strings.Repeat("\tprintln(\"a < b\")\n", lines))
	}
	writeFile(t, filepath.Join(root, "p.go"), src.String())

	seen := make(map[string]bool)
	for offset, more := 0, true; more; {
		got := searchSymbolsOverWire(t, outputDir, map[string]any{
			"repo": root, "query": "Handle*", "include_body": true, "offset": offset,
		})
		if got.Count == 0 || got.Count != len(got.Items) {
			t.Fatalf("offset %d: count=%d items=%d", offset, got.Count, len(got.Items))
		}
		for _, item := range got.Items {
			if seen[item.Name] {
				t.Errorf("%s returned twice", item.Name)
			}
			seen[item.Name] = true
			if wantOmitted := item.Name == giant; (item.Omitted == "body") != wantOmitted || (item.Body == nil) != wantOmitted {
				t.Errorf("%s: omitted=%q, has body=%v", item.Name, item.Omitted, item.Body != nil)
			}
		}
		more = got.NextOffset != 0
		if more && (got.NextOffset != offset+got.Count || got.Total != total) {
			t.Fatalf("offset %d: next_offset=%d count=%d total=%d", offset, got.NextOffset, got.Count, got.Total)
		}
		offset = got.NextOffset
	}
	if len(seen) != total {
		t.Errorf("pages returned %d symbols, want %d", len(seen), total)
	}
	if spilled, err := os.ReadDir(outputDir); err != nil || len(spilled) != 0 {
		t.Errorf("name search wrote %d files (err %v)", len(spilled), err)
	}
}

// TestSymbolSearch_ZeroResult_IncludesIgnoredPathsHint asserts that the
// zero-result message (built from indexedPathsHint) includes the "excluded"
// keyword and mentions known ignored directories.
func TestSymbolSearch_ZeroResult_IncludesIgnoredPathsHint(t *testing.T) {
	hint := indexedPathsHint()
	msg := fmt.Sprintf("No symbols found matching %q.\n\n%s", "MyMissingSym", hint)
	for _, want := range []string{"excluded", ".claude", "vendor", "testdata"} {
		if !strings.Contains(msg, want) {
			t.Errorf("zero-result message missing %q; got:\n%s", want, msg)
		}
	}
}

// TestFormatSymbolSearchXML_KeepsBodyWhenPresent asserts the <body> tag is
// emitted when IncludeBody filled in sym.Body.
func TestFormatSymbolSearchXML_KeepsBodyWhenPresent(t *testing.T) {
	root := "/repo"
	syms := []*parser.Symbol{
		{
			Kind: "function", Name: "X",
			File: root + "/x.go", StartLine: 1, EndLine: 3,
			Signature: "func X()",
			Body:      "func X() { println(1) }",
		},
	}
	out := formatSymbolSearchXML("X", syms, root)
	if !strings.Contains(out, "println(1)") {
		t.Fatalf("body content must be present when sym.Body is set:\n%s", out)
	}
}
