package main

import (
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func serverToolDescriptions(t *testing.T, server *mcp.Server) map[string]string {
	t.Helper()
	ctx := t.Context()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() {
		_, _ = server.Connect(ctx, serverTransport, nil)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()
	result, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	descriptions := make(map[string]string, len(result.Tools))
	for _, tool := range result.Tools {
		descriptions[tool.Name] = tool.Description
	}
	return descriptions
}

func TestSiblingDescriptionsSteerToUnderusedTools(t *testing.T) {
	// The production registration surface, so a steer's target must be a tool
	// that is really registered, not only a name in a description.
	deps := analyze.Deps{}
	semDeps, graphStore := stubStoreSemanticDeps(deps)
	cfg := Config{OutputDir: t.TempDir()}
	registeredToolInputs = nil
	server := newTestServer(t)
	registerToolSet(server, cfg, deps, &semDeps, graphStore, DesignDeps{})

	descriptions := serverToolDescriptions(t, server)
	checks := []struct {
		sibling string
		target  string
	}{
		{"code_graph", "list_flows"},
		{"review_pr", "suggest_reviewers"},
		{"review_delta", "suggest_reviewers"},
		{"dep_graph", "federated_cochange"},
		{"code_health", "get_file_health"},
	}
	for _, check := range checks {
		description, ok := descriptions[check.sibling]
		if !ok {
			t.Errorf("%s was not registered", check.sibling)
			continue
		}
		if _, ok := descriptions[check.target]; !ok {
			t.Errorf("%s steers to %s, which is not a registered tool", check.sibling, check.target)
		}
		if !strings.Contains(description, check.target) {
			t.Errorf("%s description does not steer to %s: %s", check.sibling, check.target, description)
		}
	}
}
