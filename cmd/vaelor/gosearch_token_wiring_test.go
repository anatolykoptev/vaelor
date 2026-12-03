package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestGoSearchToken_EnvToRequest drives the production path env -> loadConfig ->
// buildWebSearchClient -> request, so it is RED if GO_SEARCH_TOKEN is not read in
// config.go or WithToken is dropped in register.go.
func TestGoSearchToken_EnvToRequest(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"result":{}}`))
	}))
	defer srv.Close()
	t.Setenv("GO_SEARCH_URL", srv.URL)
	t.Setenv("GO_SEARCH_TOKEN", "k-123")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	client := buildWebSearchClient(cfg)
	if client == nil {
		t.Fatal("client nil with GO_SEARCH_URL set")
	}
	_, _ = client.Search(context.Background(), "q")
	if auth != "Bearer k-123" {
		t.Errorf("Authorization = %q, want %q", auth, "Bearer k-123")
	}
}

// A go-search tool error must be logged by the caller, not swallowed into "no hits".
func TestWebSearchMultiQuery_LogsToolError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"result":{"isError":true,"content":[{"type":"text","text":"tool not permitted: research"}]}}`))
	}))
	defer srv.Close()
	t.Setenv("GO_SEARCH_URL", srv.URL)
	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	if hits := webSearchMultiQuery(context.Background(), "some query", buildWebSearchClient(cfg)); len(hits) != 0 {
		t.Fatalf("hits = %v, want none", hits)
	}
	if !strings.Contains(buf.String(), "tool not permitted: research") {
		t.Errorf("tool error not logged; log = %q", buf.String())
	}
}
