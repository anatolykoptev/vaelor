package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// The counts and compact renderings carry no hidden_dropped field, so the note
// is how a caller learns that text matches were left out.
func TestImpact_HiddenDroppedNote(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "foo.go")
	if err := os.WriteFile(file, []byte("package a\n\n// Foo does it.\nfunc Foo() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer setupImpactBuildSeam(t, &callgraph.CallGraph{Symbols: []*parser.Symbol{
		{Name: "Foo", Kind: parser.KindFunction, Language: "go", File: file, StartLine: 4, EndLine: 4},
	}, Tier: "basic"})()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{Truncated: true, Matches: []oxcodes.SearchMatch{
			{File: "foo.go", Line: 3, Text: "// Foo does it."},
			{File: "gone.go", Line: 1, Text: "Foo()"},
		}})
	}))
	defer srv.Close()
	deps := impactLadderDeps()
	deps.OxCodes = oxcodes.NewClient(srv.URL)

	const want = "hidden_callers lists 1 of 1 unconfirmed candidates (unparsed 1), not confirmed callers and not counted in total_affected, blast_radius or risk_score; " +
		"1 text matches left out of hidden_callers (comment 1); only part of the text matches was examined"
	for _, compact := range []bool{false, true} {
		res, err := handleImpact(context.Background(), ImpactInput{Repo: root, Symbol: "Foo", Compact: compact}, deps, nil, "")
		if err != nil {
			t.Fatalf("handleImpact: %v", err)
		}
		if text := impactResultText(t, res); !strings.Contains(text, want) {
			t.Errorf("compact=%v: no note %q in %s", compact, want, text)
		}
	}
}
