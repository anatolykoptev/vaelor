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
	"github.com/anatolykoptev/vaelor/internal/impact"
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

	want := []string{"hidden_callers: 1 of 1 listed; left out: comment 1; search cut short",
		"hidden_callers are unconfirmed candidates (unparsed 1), not counted in total_affected, blast_radius or risk_score"}
	for _, compact := range []bool{false, true} {
		res, err := handleImpact(context.Background(), ImpactInput{Repo: root, Symbol: "Foo", Compact: compact}, deps, nil, "")
		if err != nil {
			t.Fatalf("handleImpact: %v", err)
		}
		text := impactResultText(t, res)
		for _, note := range want {
			if !strings.Contains(text, note) {
				t.Errorf("compact=%v: no note %q in %s", compact, note, text)
			}
		}
	}
}

// The counts rung clips notes and lists no matches, so the total and the drop
// counts must survive it.
func TestImpact_HiddenCountsSurviveClipping(t *testing.T) {
	res := &impact.Result{HiddenFound: 200, HiddenTruncated: true, HiddenCallers: make([]impact.HiddenCaller, 30),
		HiddenTotals:  map[string]int{"code": 150, "import": 30, "string": 10, "unparsed": 10},
		HiddenDropped: map[string]int{"already_listed": 12, "comment": 45, "definition": 1, "string": 90, "substring": 3}}
	notes := hiddenNotes(res)
	body, _ := renderImpactCompact(impactOutput{Result: res, Notes: notes}, false, "", nil, "", 700)
	for _, want := range []string{`"hidden_callers_count":200`, "of 200 listed", "substring 3"} {
		if !strings.Contains(body, want) {
			t.Errorf("no %q in %s", want, body)
		}
	}
}

// Past the list limit the note gives the total even when nothing was dropped.
func TestImpact_HiddenNoteOverLimit(t *testing.T) {
	notes := hiddenNotes(&impact.Result{HiddenFound: 45, HiddenCallers: make([]impact.HiddenCaller, 30),
		HiddenTotals: map[string]int{"code": 45}})
	const want = "hidden_callers: 30 of 45 listed; left out: none"
	if len(notes) != 2 || notes[0] != want {
		t.Errorf("notes = %q, want the first to be %q", notes, want)
	}
}
