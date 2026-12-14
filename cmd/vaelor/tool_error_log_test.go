package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	mcpserver "github.com/anatolykoptev/go-mcpserver"
	"github.com/anatolykoptev/vaelor/internal/argnorm"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type errorLogIn struct{}

func TestProductionMiddlewareChain_LogsToolErrorClass(t *testing.T) {
	old := slog.Default()
	th := &testHandler{}
	slog.SetDefault(slog.New(th))
	t.Cleanup(func() { slog.SetDefault(old) })

	srv := mcpserver.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, mcpserver.Config{SchemaCache: mcp.NewSchemaCache()})
	reg := kitmetrics.NewPrometheusRegistry("errorlogtest")
	srv.AddReceivingMiddleware(receivingMiddleware(reg, mcpserver.MCPHooks{})...)
	addTool(srv, &mcp.Tool{Name: "errorlogprobe"}, func(context.Context, *mcp.CallToolRequest, errorLogIn) (*mcp.CallToolResult, error) {
		return errResult(`symbol "missing" not found in repository`), nil
	})

	got := callTool(t, srv, "errorlogprobe")
	if count := reg.Snapshot()[kitmetrics.Label("tool_caller_errors_total", "tool", "errorlogprobe")]; count != 1 {
		t.Errorf("caller errors = %d, want 1", count)
	}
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

// A registered tool reached under an alias name must be logged under its
// canonical name: argnorm.Middleware rewrites params.Name in place before
// dispatch, and toolErrorLogMiddleware reads it only AFTER next returns, so
// the record carries the canonical target, not the alias (issue #1131).
// The alias pair is derived from argnorm.ResolveToolName rather than
// hard-coded, so a change to the alias table fails the test loudly instead
// of silently passing against a stale pair.
//
// Mutation: read params.Name in toolErrorLogMiddleware BEFORE calling next
// -> RED by assertion (the record carries the alias, not the canonical name),
// not by a compile error.
func TestToolErrorLogMiddleware_LogsCanonicalNameForAliasedTool(t *testing.T) {
	alias := "github_repo_search"
	canonical, aliased := argnorm.ResolveToolName(alias)
	if !aliased || canonical == alias {
		t.Fatalf("%q is not an alias in the argnorm table; the test premise is broken", alias)
	}

	old := slog.Default()
	th := &testHandler{}
	slog.SetDefault(slog.New(th))
	t.Cleanup(func() { slog.SetDefault(old) })

	srv := mcpserver.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, mcpserver.Config{SchemaCache: mcp.NewSchemaCache()})
	srv.AddReceivingMiddleware(receivingMiddleware(kitmetrics.NewPrometheusRegistry("errorlogtest"), mcpserver.MCPHooks{})...)
	addTool(srv, &mcp.Tool{Name: canonical}, func(context.Context, *mcp.CallToolRequest, errorLogIn) (*mcp.CallToolResult, error) {
		return errResult(`symbol "missing" not found in repository`), nil
	})

	got := callTool(t, srv, alias)
	if !strings.Contains(got, "missing") {
		t.Fatalf("tool error did not reach the client: %q", got)
	}

	var attrs map[string]slog.Value
	toolErrorCount := 0
	for _, record := range th.records {
		if record.Message != "tool_error" {
			continue
		}
		toolErrorCount++
		attrs = map[string]slog.Value{}
		record.Attrs(func(attr slog.Attr) bool {
			attrs[attr.Key] = attr.Value
			return true
		})
	}
	if toolErrorCount != 1 {
		t.Fatalf("want exactly 1 tool_error record, got %d; records: %+v", toolErrorCount, th.records)
	}
	if got := attrs["tool"].String(); got != canonical {
		t.Errorf("tool = %q, want the canonical name %q (not the alias %q, not %q)", got, canonical, alias, unknownToolName)
	}
}

// Unknown tool names are arbitrary client input: the tool_error log must
// carry the fixed "unknown" label, never the raw name. A registered failing
// tool keeps its real name. toolErrorLogMiddleware sits outside
// argnorm.Middleware so it also observes the unregistered-tool rejections
// argnorm answers before calling next (issue #1091 item 3).
//
// Mutation: move toolErrorLogMiddleware() back below argnorm.Middleware in
// receivingMiddleware -> the unregistered call is answered by argnorm before
// the logger runs, so RED hits by assertion (no "unknown" record), not by a
// compile error. The test also pins that a registered failing tool logs its
// own real name and that a raw client-supplied name never appears in any
// record: removing the mask assignment (toolName = unknownToolName) -> RED
// on the raw-name leak checks.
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
	big := strings.Repeat("x", 500)
	callTool(t, srv, big)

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
	unknownCount := 0
	for i := range logs {
		switch logs[i].tool {
		case "errorlogprobe":
			registered = &logs[i]
		case unknownToolName:
			unknown = &logs[i]
			unknownCount++
		}
	}
	if registered == nil {
		t.Errorf("registered failing tool did not log its own name; logs: %+v", logs)
	} else if registered.class != "bad_request" {
		t.Errorf("registered tool error_class = %q, want bad_request", registered.class)
	}
	if unknownCount != 1 {
		t.Fatalf("want exactly 1 tool_error record for the unregistered call, got %d; logs: %+v", unknownCount, logs)
	}
	if unknown.class != "bad_request" {
		t.Errorf("unknown tool error_class = %q, want bad_request", unknown.class)
	}
	for _, record := range th.records {
		record.Attrs(func(attr slog.Attr) bool {
			if strings.Contains(attr.Key, big) || strings.Contains(attr.Value.String(), big) {
				t.Errorf("raw 500-char client-supplied name appears in record attr %q", attr.Key)
			}
			return true
		})
		if strings.Contains(record.Message, big) {
			t.Errorf("raw 500-char client-supplied name appears in record message")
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
		{"ambiguous-classified", "ambiguous_search"},
		{"timeout-classified", "timeout_" + strings.Repeat("x", 500)},
		{"index-not-ready-classified", "status-building-" + strings.Repeat("x", 500)},
		{"unknown-tool-classified", strings.Repeat("x", 500)},
	}
	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			th := &testHandler{}
			slog.SetDefault(slog.New(th))

			reg := kitmetrics.NewPrometheusRegistry("unknownprobe")
			handler := toolErrorLogMiddleware(reg)(func(context.Context, string, mcp.Request) (mcp.Result, error) {
				return nil, fmt.Errorf("unknown tool %q", tt.name)
			})
			if _, err := handler(context.Background(), "tools/call", &mcp.CallToolRequest{Params: &mcp.CallToolParamsRaw{Name: tt.name}}); err == nil {
				t.Fatal("expected the unknown-tool error to propagate")
			}

			if count := reg.Snapshot()[kitmetrics.Label("tool_caller_errors_total", "tool", unknownToolName)]; count != 0 {
				t.Errorf("unknown tool counted as caller error: %v", count)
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
