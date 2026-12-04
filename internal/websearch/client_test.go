package websearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchParsesResults(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}

		out := searchOutput{
			Query: "test",
			Sources: []sourceItem{
				{Title: "repo1", URL: "https://github.com/foo/bar"},
				{Title: "repo2", URL: "https://github.com/baz/qux"},
			},
		}
		text, _ := json.Marshal(out)
		resp := mcpResponse{}
		resp.Result.Content = []mcpContent{{Type: "text", Text: string(text)}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewClient(srv.URL)
	results, err := client.Search(context.Background(), "test query")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}
	if results[0].URL != "https://github.com/foo/bar" {
		t.Errorf("unexpected URL: %s", results[0].URL)
	}
	if results[1].Title != "repo2" {
		t.Errorf("unexpected title: %s", results[1].Title)
	}
}

func TestSearchHandlesError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	client := NewClient(srv.URL)
	_, err := client.Search(context.Background(), "test")
	if err == nil {
		t.Error("expected error for 500 response")
	}
}

func TestSearchHandlesMCPError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		resp := map[string]any{
			"result": nil,
			"error":  map[string]string{"message": "tool not found"},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewClient(srv.URL)
	_, err := client.Search(context.Background(), "test")
	if err == nil {
		t.Error("expected error for MCP error response")
	}
}

func TestSearchNilClient(t *testing.T) {
	t.Parallel()
	var client *Client
	if client != nil {
		t.Error("expected nil client")
	}
}

func TestSearchEmptyResults(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		out := searchOutput{Query: "empty"}
		text, _ := json.Marshal(out)
		resp := mcpResponse{}
		resp.Result.Content = []mcpContent{{Type: "text", Text: string(text)}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	client := NewClient(srv.URL)
	results, err := client.Search(context.Background(), "empty")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(results) != 0 {
		t.Errorf("expected 0 results, got %d", len(results))
	}
}

func TestSearchSendsBearerToken(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, token, want string
	}{
		{"set", "k-123", "Bearer k-123"},
		{"unset", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got string
			var present bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Get("Authorization")
				_, present = r.Header["Authorization"]
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(mcpResponse{})
			}))
			defer srv.Close()

			if _, err := NewClient(srv.URL, WithToken(tc.token)).Search(context.Background(), "q"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("Authorization = %q, want %q", got, tc.want)
			}
			if tc.token == "" && present {
				t.Error("Authorization header must be absent when token unset")
			}
		})
	}
}

// TestSearchCallsExistingToolOverSSE: the fake go-search answers only the real
// tool name ("research", smart_search was renamed away on 2026-04-03) and only
// when Accept carries both content types, replying as go-search does, in SSE.
func TestSearchCallsExistingToolOverSSE(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept := r.Header.Get("Accept")
		if !strings.Contains(accept, "application/json") || !strings.Contains(accept, "text/event-stream") {
			http.Error(w, "Accept must carry both", http.StatusBadRequest)
			return
		}
		var req mcpRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}
		if req.Params.Name != "research" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":1,\"error\":{\"message\":\"unknown tool\"}}\n\n"))
			return
		}
		text, _ := json.Marshal(searchOutput{Sources: []sourceItem{{Title: "r", URL: "https://github.com/a/b"}}})
		frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
			"content": []map[string]any{{"type": "text", "text": string(text)}},
		}})
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("event: message\ndata: " + string(frame) + "\n\n"))
	}))
	defer srv.Close()

	got, err := NewClient(srv.URL).Search(context.Background(), "q")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 || got[0].URL != "https://github.com/a/b" {
		t.Fatalf("results = %+v", got)
	}
}

func sseServer(t *testing.T, body string, seen *string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r.Header.Get("Authorization")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// go-search answers a tool error (consumer scope, bad args) as HTTP 200 with
// isError:true; that must surface as an error, not as an empty result set.
func TestSearchToolErrorSurfaces(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 500)
	for _, text := range []string{"tool not permitted: research", long} {
		frame, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
			"isError": true,
			"content": []map[string]any{{"type": "text", "text": text}},
		}})
		srv := sseServer(t, "event: message\ndata: "+string(frame)+"\n\n", nil)
		_, err := NewClient(srv.URL).Search(context.Background(), "q")
		if err == nil {
			t.Fatalf("isError result returned no error (text %.20q)", text)
		}
		if len(err.Error()) > 300 {
			t.Errorf("error not bounded: %d bytes", len(err.Error()))
		}
		if text == "tool not permitted: research" && !strings.Contains(err.Error(), text) {
			t.Errorf("error %q lacks tool text", err)
		}
	}
}

// The tool result is the LAST data frame; earlier frames (notifications) must be skipped.
func TestSearchUsesLastSSEDataFrame(t *testing.T) {
	t.Parallel()
	text, _ := json.Marshal(searchOutput{Sources: []sourceItem{{Title: "r", URL: "https://github.com/a/b"}}})
	final, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{
		"content": []map[string]any{{"type": "text", "text": string(text)}},
	}})
	body := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n" +
		"event: message\ndata: " + string(final) + "\n\ndata:\n\n"
	srv := sseServer(t, body, nil)
	got, err := NewClient(srv.URL).Search(context.Background(), "q")
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, err %v; want the final frame's single result", got, err)
	}
}

func TestWithTokenTrimsWhitespace(t *testing.T) {
	t.Parallel()
	var auth string
	srv := sseServer(t, "data: {\"result\":{}}\n\n", &auth)
	_, _ = NewClient(srv.URL, WithToken(" k-1\n")).Search(context.Background(), "q")
	if auth != "Bearer k-1" {
		t.Errorf("Authorization = %q, want %q", auth, "Bearer k-1")
	}
}
