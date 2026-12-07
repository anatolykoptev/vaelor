package main

import (
	"context"
	"fmt"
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

// Unknown tool names are arbitrary client input: the tool_error log must
// carry the fixed "unknown" label, never the raw name. A registered failing
// tool keeps its real name.
func TestToolErrorLogMiddleware_MasksUnknownToolName(t *testing.T) {
	old := slog.Default()
	th := &testHandler{}
	slog.SetDefault(slog.New(th))
	t.Cleanup(func() { slog.SetDefault(old) })

	srv := mcpserver.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, mcpserver.Config{SchemaCache: mcp.NewSchemaCache()})
	srv.AddReceivingMiddleware(receivingMiddleware(kitmetrics.NewPrometheusRegistry("errorlogtest"), mcpserver.MCPHooks{})...)
	addTool(srv, &mcp.Tool{Name: "errorlogprobe"}, func(context.Context, *mcp.CallToolRequest, errorLogIn) (*mcp.CallToolResult, error) {
		return errResult(`symbol "missing" not found in repository`), nil
	})

	callTool(t, srv, "errorlogprobe")
	callTool(t, srv, strings.Repeat("x", 500))

	// In the production chain, argnorm.Middleware short-circuits unregistered
	// names before next (issue #1091 item 3), so toolErrorLogMiddleware never
	// observes them end-to-end. Exercise it directly with the SDK's unknown-tool
	// diagnostic and an unbounded-length client-supplied name.
	big := strings.Repeat("x", 500)
	handler := toolErrorLogMiddleware()(func(context.Context, string, mcp.Request) (mcp.Result, error) {
		return nil, fmt.Errorf("unknown tool %q", big)
	})
	if _, err := handler(context.Background(), "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: big}}); err == nil {
		t.Fatal("expected the unknown-tool error to propagate")
	}

	type toolErrorLog struct{ tool, class string }
	var logs []toolErrorLog
	for _, record := range th.records {
		if record.Message != "tool_error" {
			continue
		}
		var le toolErrorLog
		record.Attrs(func(attr slog.Attr) bool {
			switch attr.Key {
			case "tool":
				le.tool = attr.Value.String()
			case "error_class":
				le.class = attr.Value.String()
			}
			return true
		})
		logs = append(logs, le)
	}

	var registered, unknown *toolErrorLog
	for i := range logs {
		switch logs[i].tool {
		case "errorlogprobe":
			registered = &logs[i]
		case "unknown":
			unknown = &logs[i]
		}
	}
	if registered == nil {
		t.Errorf("registered failing tool did not log its own name; logs: %+v", logs)
	} else if registered.class != "bad_request" {
		t.Errorf("registered tool error_class = %q, want bad_request", registered.class)
	}
	if unknown == nil {
		t.Errorf("unknown tool not logged under %q; logs: %+v", unknownToolName, logs)
		return
	}
	if unknown.class != "bad_request" {
		t.Errorf("unknown tool error_class = %q, want bad_request", unknown.class)
	}
	for _, log := range logs {
		if strings.Contains(log.tool, strings.Repeat("x", 16)) {
			t.Errorf("tool_error carries raw client-supplied name: %q", log.tool)
		}
	}
}

// Mutation: restoring `message == unknownToolMessage` in the middleware -> RED on the timeout and status-building rows.
func TestToolErrorLogMiddleware_MasksUnknownToolNameWhateverItClassifiesAs(t *testing.T) {
	old := slog.Default()
	t.Cleanup(func() { slog.SetDefault(old) })

	tests := []struct {
		label string
		name  string
	}{
		{"timeout-classified", "timeout_" + strings.Repeat("x", 500)},
		{"index-not-ready-classified", "status-building-" + strings.Repeat("x", 500)},
		{"unknown-tool-classified", strings.Repeat("x", 500)},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			th := &testHandler{}
			slog.SetDefault(slog.New(th))

			handler := toolErrorLogMiddleware()(func(context.Context, string, mcp.Request) (mcp.Result, error) {
				return nil, fmt.Errorf("unknown tool %q", tt.name)
			})
			if _, err := handler(context.Background(), "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: tt.name}}); err == nil {
				t.Fatal("expected the unknown-tool error to propagate")
			}

			var toolErrors []map[string]string
			for _, record := range th.records {
				if record.Message != "tool_error" {
					continue
				}
				attrs := map[string]string{}
				record.Attrs(func(attr slog.Attr) bool {
					attrs[attr.Key] = attr.Value.String()
					return true
				})
				toolErrors = append(toolErrors, attrs)
			}
			if len(toolErrors) != 1 {
				t.Fatalf("want exactly 1 tool_error record, got %d: %+v", len(toolErrors), th.records)
			}
			attrs := toolErrors[0]
			if got := attrs["tool"]; got != unknownToolName {
				t.Errorf("tool attr = %q, want %q", got, unknownToolName)
			}
			for key, value := range attrs {
				if strings.Contains(key, tt.name) || strings.Contains(value, tt.name) {
					t.Errorf("raw client-supplied tool name appears in attr %q=%q", key, value)
				}
			}
		})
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
