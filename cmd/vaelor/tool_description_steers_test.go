package main

import (
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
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
	server := newTestServer(t)
	deps := analyze.Deps{}
	graphStore := codegraph.NewStore(nil)

	registerCodeGraph(server, Config{}, deps, graphStore)
	registerReviewPR(server, Config{}, deps, nil)
	registerReviewDelta(server, Config{}, deps, nil)
	registerDepGraph(server, Config{}, deps)
	registerCodeHealth(server, Config{}, deps, nil, nil)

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
		if !strings.Contains(description, check.target) {
			t.Errorf("%s description does not steer to %s: %s", check.sibling, check.target, description)
		}
	}
}
