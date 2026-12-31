package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/research"
)

// The CLI and the MCP tool must both pick up the RESEARCH_LLM_* settings.
func TestResearchPhrasesAreConfiguredByTheirOwnSettings(t *testing.T) {
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer research-key" {
			t.Errorf("unexpected credentials: %q", r.Header.Get("Authorization"))
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"[\"message broker\"]"}}]}`)
	}))
	defer llmServer.Close()
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"items":[]}`)
	}))
	defer github.Close()
	client := forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(github.URL))
	queries := func() []string {
		body, err := researchJSON(t.Context(), CodeResearchInput{GitHubQuery: "event relay"}, client)
		var report research.GitHubReport
		if err == nil {
			err = json.Unmarshal(body, &report)
		}
		if err != nil {
			t.Fatal(err)
		}
		return report.ModelQueries
	}
	// The general LLM settings alone must not receive any search text.
	for key, value := range map[string]string{
		"LLM_API_BASE": llmServer.URL, "LLM_MODEL": "general", "LLM_API_KEY": "research-key",
		"RESEARCH_LLM_BASE": "", "RESEARCH_LLM_MODEL": "", "RESEARCH_LLM_API_KEY": "",
	} {
		t.Setenv(key, value)
	}
	if got := queries(); len(got) != 0 {
		t.Fatalf("model used without research settings: %v", got)
	}
	t.Setenv("RESEARCH_LLM_BASE", llmServer.URL)
	t.Setenv("RESEARCH_LLM_MODEL", "small")
	t.Setenv("RESEARCH_LLM_API_KEY", "research-key")
	if got := queries(); len(got) != 1 {
		t.Fatalf("model phrases = %v", got)
	}
	res := githubResearchResult(t.Context(), CodeResearchInput{GitHubQuery: "event relay"}, analyze.Deps{}, client)
	var report research.GitHubReport
	if err := json.Unmarshal([]byte(textContentOf(t, res)), &report); err != nil || len(report.ModelQueries) != 1 {
		t.Fatalf("MCP path lost the model phrases: %v %+v", err, report)
	}
}

func TestResearchBudgetDropsModelQueriesWithQueries(t *testing.T) {
	long := strings.Repeat("phrase ", 100)
	body, err := fitGitHubReport(&research.GitHubReport{Queries: []string{long}, ModelQueries: []string{long}}, 200)
	if err != nil || strings.Contains(string(body), "phrase") {
		t.Fatalf("%s %v", body, err)
	}
}
