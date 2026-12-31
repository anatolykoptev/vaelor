package main

import (
	"context"
	"log/slog"
	"strings"

	kitmetrics "github.com/anatolykoptev/go-kit/metrics"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolErrorLogMiddleware(reg *kitmetrics.Registry) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			result, err := next(ctx, method, req)
			if method != "tools/call" {
				return result, err
			}
			diagnostic, failed := toolErrorDiagnostic(result, err)
			if !failed {
				return result, err
			}

			toolName := unknownToolName
			if params, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && params != nil {
				toolName = params.Name
			}
			// An unregistered tool name is arbitrary client input: mask it so
			// the tool_error log cannot carry unbounded-cardinality labels.
			unknown := isUnknownToolDiagnostic(strings.ToLower(diagnostic))
			if unknown {
				toolName = unknownToolName
			}
			class, message := classifyToolError(diagnostic)
			// Resolution and index failures can be service faults even when
			// classified as bad requests. Only discount definite caller errors.
			if reg != nil && !unknown && class == classBadRequest && (message == symbolMiss || message == invalidInput || message == ambiguousInput) {
				reg.Incr(kitmetrics.Label("tool_caller_errors_total", "tool", toolName))
			}
			level := slog.LevelError
			if class == classBadRequest || class == "timeout" {
				level = slog.LevelWarn
			}
			slog.Log(ctx, level, "tool_error",
				slog.String("tool", toolName),
				slog.String("error_class", class),
				slog.String("error_message", message),
			)
			return result, err
		}
	}
}

func toolErrorDiagnostic(result mcp.Result, err error) (string, bool) {
	if err != nil {
		return err.Error(), true
	}
	toolResult, ok := result.(*mcp.CallToolResult)
	if !ok || toolResult == nil || !toolResult.IsError {
		return "", false
	}
	var parts []string
	for _, content := range toolResult.Content {
		if text, ok := content.(*mcp.TextContent); ok && text.Text != "" {
			parts = append(parts, text.Text)
		}
	}
	return strings.Join(parts, "\n"), true
}

const (
	ambiguousInput  = "ambiguous input"
	invalidInput    = "invalid or missing input"
	symbolMiss      = "symbol not found"
	unknownToolName = "unknown"
	// unknownToolMessage is the fixed message of the unknown-tool rule in
	// toolErrorRules.
	unknownToolMessage = "unknown tool"
	classBadRequest    = "bad_request"
)

func isUnknownToolDiagnostic(lower string) bool {
	return strings.HasPrefix(lower, "unknown tool ")
}

// toolErrorRule maps a lower-cased diagnostic to a class and a fixed,
// value-free message. Rules are checked in order; the first match wins.
type toolErrorRule struct {
	match   func(lower string) bool
	class   string
	message string
}

var toolErrorRules = []toolErrorRule{
	{func(l string) bool { return strings.Contains(l, "deadline exceeded") || strings.Contains(l, "timeout") }, "timeout", "operation timed out"},
	{func(l string) bool { return strings.Contains(l, "status") && strings.Contains(l, "building") }, classBadRequest, "index not ready"},
	{func(l string) bool { return strings.HasPrefix(l, "symbol ") && strings.Contains(l, "not found") }, classBadRequest, symbolMiss},
	{func(l string) bool { return strings.Contains(l, "ambiguous") }, classBadRequest, ambiguousInput},
	{isUnknownToolDiagnostic, classBadRequest, unknownToolMessage},
	{func(l string) bool {
		return strings.Contains(l, "is required") ||
			strings.HasPrefix(l, "invalid arguments:") ||
			strings.HasPrefix(l, "validating arguments:") ||
			strings.HasPrefix(l, "unmarshal input:")
	}, classBadRequest, invalidInput},
	{func(l string) bool { return strings.Contains(l, "resolve repo") }, classBadRequest, "repository resolution failed"},
	{func(l string) bool { return strings.Contains(l, "not found") }, classBadRequest, "resource not found"},
	{func(l string) bool {
		return strings.Contains(l, "not configured") ||
			strings.Contains(l, "not available") ||
			strings.Contains(l, "connection refused")
	}, "dependency_unavailable", "dependency unavailable"},
}

func classifyToolError(diagnostic string) (class, message string) {
	lower := strings.ToLower(diagnostic)
	for _, rule := range toolErrorRules {
		if rule.match(lower) {
			return rule.class, rule.message
		}
	}
	return "internal_error", "tool execution failed"
}
