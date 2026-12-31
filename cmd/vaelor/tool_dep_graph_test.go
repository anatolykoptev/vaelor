package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Over the wire, a focused call without depth shows direct imports only, and
// max_depth still works as the alias.
func TestDepGraphToolDepth(t *testing.T) {
	root := t.TempDir()
	for name, src := range map[string]string{
		"go.mod": "module example.com/m\n",
		"a/a.go": "package a\n\nimport _ \"example.com/m/b\"\n",
		"b/b.go": "package b\n\nimport _ \"example.com/m/c\"\n",
		"c/c.go": "package c\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })
	server := newTestServer(t)
	registerDepGraph(server, Config{OutputDir: t.TempDir()}, analyze.Deps{})
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() { _, _ = server.Connect(t.Context(), serverTransport, nil) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	for _, tt := range []struct {
		name  string
		extra map[string]any
		deep  bool
	}{
		{"omitted", nil, false},
		{"depth", map[string]any{"depth": 2}, true},
		{"max_depth alias", map[string]any{"max_depth": 2}, true},
		{"depth wins over alias", map[string]any{"depth": 1, "max_depth": 2}, false},
	} {
		args := map[string]any{"repo": root, "focus": "a", "format": "json"}
		for k, v := range tt.extra {
			args[k] = v
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "dep_graph", Arguments: args})
		if err != nil || res.IsError {
			t.Fatalf("%s: CallTool: %v %+v", tt.name, err, res)
		}
		out := textContentOf(t, res)
		if !strings.Contains(out, `"a":["b"]`) {
			t.Errorf("%s: missing a -> b: %s", tt.name, out)
		}
		if got := strings.Contains(out, `"b":["c"]`); got != tt.deep {
			t.Errorf("%s: b -> c shown = %v, want %v: %s", tt.name, got, tt.deep, out)
		}
	}
}
