package main

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// listedTools returns tools/list as a client sees it, from the production
// registration surface with every config- and store-gated tool enabled.
func listedTools(t *testing.T) map[string]*mcp.Tool {
	t.Helper()
	cfg := Config{
		PrometheusURL:         "http://127.0.0.1:1",
		JaegerURL:             "http://127.0.0.1:1",
		OxBrowserURL:          "http://127.0.0.1:1",
		SourcemapAllowedHosts: []string{"example.com"},
		OutputDir:             t.TempDir(),
	}
	deps := analyze.Deps{}
	semDeps, graphStore := stubStoreSemanticDeps(deps)
	registeredToolInputs = nil
	t.Cleanup(func() { registeredToolInputs = nil })
	server := newTestServer(t)
	registerToolSet(server, cfg, deps, &semDeps, graphStore, DesignDeps{})

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() { _, _ = server.Connect(t.Context(), serverTransport, nil) }()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(t.Context(), clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	tools := make(map[string]*mcp.Tool, len(res.Tools))
	for _, tool := range res.Tools {
		tools[tool.Name] = tool
	}
	return tools
}

// TestToolAnnotationsMatchTable fails when a tool is registered without a
// decision in toolEffects, when the table names a tool that no longer exists,
// and when what tools/list serves differs from the table. Reverting the
// annotation step in addTool makes every tool come back unannotated.
func TestToolAnnotationsMatchTable(t *testing.T) {
	tools := listedTools(t)
	if len(tools) == 0 {
		t.Fatal("no tools registered")
	}

	var undecided, stale, wrong []string
	for name, tool := range tools {
		effect, ok := toolEffects[name]
		if !ok {
			undecided = append(undecided, name)
			continue
		}
		a := tool.Annotations
		if a == nil {
			wrong = append(wrong, name+": no annotations on the wire")
			continue
		}
		if a.ReadOnlyHint != effect.ReadOnly {
			wrong = append(wrong, name+": readOnlyHint does not match toolEffects")
		}
		if effect.ReadOnly {
			continue
		}
		if a.DestructiveHint == nil || *a.DestructiveHint != effect.Destructive {
			wrong = append(wrong, name+": destructiveHint does not match toolEffects")
		}
		if a.IdempotentHint != effect.Idempotent {
			wrong = append(wrong, name+": idempotentHint does not match toolEffects")
		}
	}
	for name := range toolEffects {
		if _, ok := tools[name]; !ok {
			stale = append(stale, name)
		}
	}
	for _, s := range [][]string{undecided, stale, wrong} {
		sort.Strings(s)
	}
	if len(undecided) > 0 {
		t.Errorf("tools registered without an entry in toolEffects (decide read-only vs writer in tool_annotations.go):\n  %s",
			strings.Join(undecided, "\n  "))
	}
	if len(stale) > 0 {
		t.Errorf("toolEffects entries for tools that are not registered:\n  %s", strings.Join(stale, "\n  "))
	}
	if len(wrong) > 0 {
		t.Errorf("annotations served by tools/list differ from toolEffects:\n  %s", strings.Join(wrong, "\n  "))
	}
}

// TestToolEffectsAreDecided keeps the table honest on its own: every entry
// states why, and a writer is never also marked read-only through the helper.
func TestToolEffectsAreDecided(t *testing.T) {
	for name, e := range toolEffects {
		if e.Why == "" {
			t.Errorf("%s: toolEffects entry has no Why", name)
		}
		if e.ReadOnly && (e.Destructive || e.Idempotent) {
			t.Errorf("%s: Destructive/Idempotent set on a read-only tool; they only apply to writers", name)
		}
		a, ok := annotationsFor(name)
		if !ok || a == nil {
			t.Errorf("%s: annotationsFor returned nothing", name)
			continue
		}
		if a.ReadOnlyHint != e.ReadOnly {
			t.Errorf("%s: annotationsFor disagrees with the table", name)
		}
	}
	if !reflect.DeepEqual(func() *mcp.ToolAnnotations { a, _ := annotationsFor("nonexistent_tool"); return a }(), (*mcp.ToolAnnotations)(nil)) {
		t.Error("annotationsFor must return nil for an unknown tool")
	}
}
