package impact

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// Text matches never change the verdict. Lines that only repeat a known call
// are dropped; callbacks, strings and unknown call sites stay as evidence.
func TestAnalyze_HiddenCallersAreUnconfirmed(t *testing.T) {
	t.Parallel()
	target := &parser.Symbol{Name: "render", Kind: parser.KindFunction, File: "/repo/render.go", StartLine: 1, EndLine: 3}
	caller := &parser.Symbol{Name: "page", Kind: parser.KindFunction, File: "/repo/page.go", StartLine: 1, EndLine: 20}
	edge := func(line uint32) callgraph.CallEdge {
		return callgraph.CallEdge{Caller: caller, Callee: target, CalleeName: "render", Line: line}
	}
	calls := []callgraph.CallEdge{edge(2), edge(3), edge(4), edge(5), {Callee: target, CalleeName: "render", Line: 9}}
	matches := []oxcodes.SearchMatch{
		{File: "page.go", Line: 2, Text: "\treturn render(render(x))"},
		{File: "/repo/page.go", Line: 3, Text: "\trender x"},
		{File: "page.go", Line: 4, Text: "\tregister(render, render(x))"},
		{File: "page.go", Line: 5, Text: "\tdispatch(\"render\", render(x))"},
		{File: "page.go", Line: 6, Text: "\thook = render"},
		{File: "page.go", Line: 9, Text: "\trender(y)"},
		{File: "routes.go", Line: 2, Text: "\treturn lookup(\"render\")"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{Matches: matches, TotalMatches: len(matches)})
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name  string
		edges []callgraph.CallEdge
		total int
		blast string
		want  []int // indexes into matches
	}{
		{"called", calls, 1, "low", []int{2, 3, 4, 5, 6}},
		{"text only", nil, 0, "none", []int{1, 0, 2, 3, 4, 5, 6}}, // ordered by file, then line
	} {
		t.Run(tc.name, func(t *testing.T) {
			cg := &callgraph.CallGraph{Symbols: []*parser.Symbol{target, caller}, Edges: tc.edges}
			opts := Options{MaxDepth: 1, Target: target}
			plain := Analyze(context.Background(), cg, "render", opts)
			opts.OxCodes, opts.Root, opts.Language = oxcodes.NewClient(srv.URL), "/repo", "go"
			got := Analyze(context.Background(), cg, "render", opts)

			if got.TotalAffected != tc.total || got.BlastRadius != tc.blast || got.RiskScore != plain.RiskScore {
				t.Errorf("total=%d blast=%s risk=%v, want %d %s %v", got.TotalAffected, got.BlastRadius, got.RiskScore, tc.total, tc.blast, plain.RiskScore)
			}
			var texts, want []string
			for _, h := range got.HiddenCallers {
				texts = append(texts, h.Text)
			}
			for _, i := range tc.want {
				want = append(want, matches[i].Text)
			}
			if !slices.Equal(texts, want) {
				t.Errorf("hidden = %q, want %q", texts, want)
			}
		})
	}
}
