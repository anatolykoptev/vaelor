package main

import (
	"context"
	"log/slog"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func toolErrorLogMiddleware() mcp.Middleware {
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

			toolName := "unknown"
			if params, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && params != nil {
				toolName = params.Name
			}
			class, message := classifyToolError(diagnostic)
			level := slog.LevelError
			if class == "bad_request" || class == "timeout" {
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

func classifyToolError(diagnostic string) (class, message string) {
	lower := strings.ToLower(diagnostic)
	switch {
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timeout"):
		return "timeout", "operation timed out"
	case strings.Contains(lower, "status") && strings.Contains(lower, "building"):
		return "bad_request", "index not ready"
	case strings.HasPrefix(lower, "symbol ") && strings.Contains(lower, "not found"):
		return "bad_request", "symbol not found"
	case strings.Contains(lower, "ambiguous"):
		return "bad_request", "ambiguous input"
	case strings.HasPrefix(lower, "unknown tool "):
		return "bad_request", "unknown tool"
	case strings.Contains(lower, "is required") ||
		strings.HasPrefix(lower, "invalid arguments:") ||
		strings.HasPrefix(lower, "validating arguments:") ||
		strings.HasPrefix(lower, "unmarshal input:"):
		return "bad_request", "invalid or missing input"
	case strings.Contains(lower, "resolve repo"):
		return "bad_request", "repository resolution failed"
	case strings.Contains(lower, "not found"):
		return "bad_request", "resource not found"
	case strings.Contains(lower, "not configured") ||
		strings.Contains(lower, "not available") ||
		strings.Contains(lower, "connection refused"):
		return "dependency_unavailable", "dependency unavailable"
	default:
		return "internal_error", "tool execution failed"
	}
}
