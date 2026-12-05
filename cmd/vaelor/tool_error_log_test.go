package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	mcpserver "github.com/anatolykoptev/go-mcpserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type errorLogIn struct{}

func TestProductionMiddlewareChain_LogsToolErrorClass(t *testing.T) {
	old := slog.Default()
	th := &testHandler{}
	slog.SetDefault(slog.New(th))
	t.Cleanup(func() { slog.SetDefault(old) })

	srv := mcpserver.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, mcpserver.Config{SchemaCache: mcp.NewSchemaCache()})
	srv.AddReceivingMiddleware(receivingMiddleware(kitmetrics.NewPrometheusRegistry("errorlogtest"), mcpserver.MCPHooks{})...)
	addTool(srv, &mcp.Tool{Name: "errorlogprobe"}, func(context.Context, *mcp.CallToolRequest, errorLogIn) (*mcp.CallToolResult, error) {
		return errResult(`symbol "missing" not found in repository`), nil
	})

	got := callTool(t, srv, "errorlogprobe")
	if !strings.Contains(got, "missing") {
		t.Fatalf("tool error did not reach the client: %q", got)
	}

	var attrs map[string]slog.Value
	for _, record := range th.records {
		if record.Message != "tool_error" {
			continue
		}
		attrs = map[string]slog.Value{}
		record.Attrs(func(attr slog.Attr) bool {
			attrs[attr.Key] = attr.Value
			return true
		})
	}
	if attrs == nil {
		t.Fatalf("tool_error log not emitted; records: %+v", th.records)
	}
	if got := attrs["error_class"].String(); got != "bad_request" {
		t.Errorf("error_class = %q, want bad_request", got)
	}
	if got := attrs["error_message"].String(); got != "symbol not found" {
		t.Errorf("error_message = %q, want symbol not found", got)
	}
	if strings.Contains(attrs["error_message"].String(), "missing") {
		t.Errorf("error_message carries caller input: %q", attrs["error_message"].String())
	}
}

func TestClassifyToolError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		diagnostic string
		class      string
		message    string
	}{
		{`{"status":"building","message":"retry later"}`, "bad_request", "index not ready"},
		{`symbol "x" not found in repository`, "bad_request", "symbol not found"},
		{`repo is required`, "bad_request", "invalid or missing input"},
		{`resolve repo: no such repository`, "bad_request", "repository resolution failed"},
		{`context deadline exceeded`, "timeout", "operation timed out"},
		{`semantic search not configured`, "dependency_unavailable", "dependency unavailable"},
		{`build call graph: parser failed`, "internal_error", "tool execution failed"},
	}
	for _, tt := range tests {
		class, message := classifyToolError(tt.diagnostic)
		if class != tt.class || message != tt.message {
			t.Errorf("classifyToolError(%q) = (%q, %q), want (%q, %q)", tt.diagnostic, class, message, tt.class, tt.message)
		}
	}
}
