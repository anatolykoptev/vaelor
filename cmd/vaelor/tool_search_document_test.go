package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func callSearchTool(t *testing.T, server *mcp.Server, name string, arguments any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	a, b := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil || res == nil || res.IsError {
		t.Fatalf("tool returned error: %v, %+v", err, res)
	}
	return res
}

func TestSearchDocumentUnknownTotalAndOversizeRow(t *testing.T) {
	t.Parallel()
	page := forge.CodeSearchResult{Query: "needle", Incomplete: true, Results: []forge.CodeResult{{Repo: "demo/app", Path: "main.go", Engine: "gitlab", Content: "needle"}}}
	res := codeSearchJSON(t.Context(), page)
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(resultText(res)), &out); err != nil || string(out["total"]) != "1" || string(out["total_known"]) != "false" || string(out["count"]) != "1" || string(out["incomplete_results"]) != "true" {
		t.Fatalf("unknown total must remain a numeric lower bound: %v, %s", err, resultText(res))
	}
	page.Results[0].Content = strings.Repeat("x", mcpmeta.DefaultBudget)
	if result := codeSearchJSON(t.Context(), page); !result.IsError {
		t.Fatal("oversized first record should give an explicit budget error")
	}
}

// Clients of v1.85 can keep decoding total into an integer. The new
// companion bit distinguishes a provider total from a lower bound.
func TestGitHubCodeSearchTotalBackwardCompatible(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		total      int
		unknown    bool
		incomplete bool
		rows       int
		wantTotal  int
		wantKnown  bool
	}{
		{"provider total", 12, false, false, 2, 12, true},
		{"unknown total", 0, true, false, 2, 2, false},
		{"fallback has more hits", 1, false, false, 2, 2, false},
		{"unknown empty page", 0, true, false, 0, 0, false},
		{"incomplete provider", 12, false, true, 2, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := forge.CodeSearchResult{Query: "term", Total: tc.total, TotalKnown: !tc.unknown, Incomplete: tc.incomplete}
			for i := 0; i < tc.rows; i++ {
				result.Results = append(result.Results, forge.CodeResult{Repo: "demo/work", Path: "main.go", Engine: "github"})
			}
			response := codeSearchJSON(t.Context(), result)
			if response.IsError {
				t.Fatalf("invalid result: %s", resultText(response))
			}
			var legacy struct {
				Total int `json:"total"`
				Count int `json:"count"`
			}
			var current githubCodeSearchOutput
			raw := []byte(resultText(response))
			if err := json.Unmarshal(raw, &legacy); err != nil {
				t.Fatalf("legacy integer decoder failed: %v", err)
			}
			if err := json.Unmarshal(raw, &current); err != nil || legacy.Total != tc.wantTotal || legacy.Count != tc.rows || current.TotalKnown != tc.wantKnown || ((!tc.wantKnown || tc.wantTotal > tc.rows) && !current.IncompleteResults) {
				t.Fatalf("bad numeric total contract: %s (%v)", raw, err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil || fields["total"] == nil || fields["total_known"] == nil {
				t.Fatalf("required total metadata missing: %s", raw)
			}
		})
	}
}
