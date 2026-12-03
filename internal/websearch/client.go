// Package websearch provides an HTTP client for go-search MCP server.
// Used by repo_search to discover repositories via web search.
package websearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	httpTimeout      = 15 * time.Second
	maxResponseBytes = 2 << 20
	maxErrorText     = 200

	// toolName is the go-search MCP tool used for discovery. go-search renamed
	// smart_search to research on 2026-04-03 (no alias); depth=fast returns the
	// same SmartSearchOutput with a sources[] list. A consumer key for this client
	// must allow exactly this tool.
	toolName = "research"
)

// Client calls go-search MCP server via HTTP.
type Client struct {
	baseURL    string
	httpClient *http.Client
	token      string // bearer consumer key; empty = no Authorization header
}

// Option configures a Client.
type Option func(*Client)

// WithToken sends "Authorization: Bearer <token>" on every request (go-search
// consumer key, GO_SEARCH_TOKEN). An empty token sends no header. The token is
// never logged or included in errors.
func WithToken(token string) Option {
	return func(c *Client) { c.token = strings.TrimSpace(token) }
}

// NewClient creates a go-search client targeting the given MCP base URL.
func NewClient(baseURL string, opts ...Option) *Client {
	c := &Client{
		baseURL:    baseURL,
		httpClient: &http.Client{Timeout: httpTimeout},
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Result is a single web search result.
type Result struct {
	Title   string  `json:"title"`
	URL     string  `json:"url"`
	Content string  `json:"content"`
	Score   float64 `json:"score"`
}

// searchOutput matches go-search's SmartSearchOutput (only fields we need).
type searchOutput struct {
	Query   string       `json:"query"`
	Sources []sourceItem `json:"sources,omitempty"`
}

type sourceItem struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

// mcpRequest is the JSON-RPC request for MCP tool calls.
type mcpRequest struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      int       `json:"id"`
	Method  string    `json:"method"`
	Params  mcpParams `json:"params"`
}

type mcpParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// mcpResponse is the JSON-RPC response from MCP.
type mcpResponse struct {
	Result struct {
		Content []mcpContent `json:"content"`
		IsError bool         `json:"isError"`
	} `json:"result"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Search calls go-search's research tool with depth=fast and returns the
// source list. go-search's MCP endpoint replies as an SSE stream
// ("event: message\ndata: {json}") and requires both content types in Accept,
// so this does not use the JSON-only httputil client.
func (c *Client) Search(ctx context.Context, query string) ([]Result, error) {
	args, err := json.Marshal(map[string]string{
		"query": query,
		"depth": "fast",
	})
	if err != nil {
		return nil, fmt.Errorf("websearch: marshal args: %w", err)
	}

	body, err := json.Marshal(mcpRequest{
		JSONRPC: "2.0",
		ID:      1,
		Method:  "tools/call",
		Params:  mcpParams{Name: toolName, Arguments: args},
	})
	if err != nil {
		return nil, fmt.Errorf("websearch: marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("websearch: build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}

	resp, err := c.httpClient.Do(req) //nolint:gosec // baseURL is operator config (GO_SEARCH_URL)
	if err != nil {
		return nil, fmt.Errorf("websearch: request: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("websearch: go-search returned status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("websearch: read response: %w", err)
	}

	var mcpResp mcpResponse
	if err := json.Unmarshal(sseData(raw), &mcpResp); err != nil {
		return nil, fmt.Errorf("websearch: decode response: %w", err)
	}
	if mcpResp.Error != nil {
		return nil, fmt.Errorf("websearch: mcp error: %s", mcpResp.Error.Message)
	}

	if mcpResp.Result.IsError {
		// go-search reports tool errors (e.g. "tool not permitted: research" from
		// consumer scope) as HTTP 200 with isError:true and a text body.
		return nil, fmt.Errorf("websearch: tool error: %s", boundedText(mcpResp))
	}
	return extractResults(mcpResp)
}

// extractResults parses MCP tool response content into Results.
func extractResults(mcpResp mcpResponse) ([]Result, error) {
	for _, c := range mcpResp.Result.Content {
		if c.Type != "text" || c.Text == "" {
			continue
		}
		var out searchOutput
		if err := json.Unmarshal([]byte(c.Text), &out); err != nil {
			continue
		}
		results := make([]Result, 0, len(out.Sources))
		for _, s := range out.Sources {
			results = append(results, Result{
				Title: s.Title,
				URL:   s.URL,
			})
		}
		return results, nil
	}
	return nil, nil
}

// boundedText returns the first text content of a tool error, cut to
// maxErrorText bytes so a hostile or huge body cannot bloat logs.
func boundedText(r mcpResponse) string {
	for _, c := range r.Result.Content {
		if c.Type == "text" && c.Text != "" {
			if len(c.Text) > maxErrorText {
				return c.Text[:maxErrorText] + "..."
			}
			return c.Text
		}
	}
	return "(no detail)"
}

// sseData returns the JSON payload of the LAST non-empty "data:" line of an SSE
// stream (the final message carries the tool result; mirrors go-engine's
// extractSSEData), or raw unchanged when it is already plain JSON.
func sseData(raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		return trimmed
	}
	var last string
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "data:"); ok {
			if d := strings.TrimSpace(rest); d != "" {
				last = d
			}
		}
	}
	if last == "" {
		return trimmed
	}
	return []byte(last)
}
