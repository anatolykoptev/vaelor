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
	page := forge.CodeSearchResult{Query: "needle", TotalUnknown: true, Incomplete: true, Results: []forge.CodeResult{{Repo: "demo/app", Path: "main.go", Engine: "gitlab", Content: "needle"}}}
	res := codeSearchJSON(t.Context(), page)
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(resultText(res)), &out); err != nil || out["total"] != nil || string(out["count"]) != "1" || string(out["incomplete_results"]) != "true" {
		t.Fatalf("fabricated total or invalid page: %v, %s", err, resultText(res))
	}
	page.Results[0].Content = strings.Repeat("x", mcpmeta.DefaultBudget)
	if result := codeSearchJSON(t.Context(), page); !result.IsError {
		t.Fatal("oversized first record should give an explicit budget error")
	}
}
