package main

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
)

type recordingTransport struct {
	mu       sync.Mutex
	requests []*http.Request
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req.Clone(req.Context()))
	return &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header), Request: req,
		Body: io.NopCloser(strings.NewReader(`{"items":[]}`)),
	}, nil
}

// Both entry points must build the anonymous client themselves. The recorder
// sits below every credential transport, so an attached token is visible here.
func TestResearchEntryPointsStayAnonymous(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "server-token")
	saved := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = saved })

	repo := t.TempDir()
	calls := map[string]func() error{
		"cli": func() error {
			cmd := newResearchCommand()
			cmd.SetOut(io.Discard)
			cmd.SetArgs([]string{"--github-query", "event relay", "--repo", repo, "--query", "privateterm", "--language", "rust"})
			return cmd.ExecuteContext(t.Context())
		},
		"mcp": func() error {
			_, err := handleCodeResearch(t.Context(), CodeResearchInput{
				GitHubQuery: "event relay", Repo: repo, Query: "privateterm", Language: "rust",
			}, analyze.Deps{GithubToken: "server-token"}, nil)
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			rec := &recordingTransport{}
			http.DefaultTransport = rec
			if err := call(); err != nil {
				t.Fatal(err)
			}
			if len(rec.requests) == 0 {
				t.Fatal("no public request reached the transport")
			}
			for _, req := range rec.requests {
				if req.URL.Host != "api.github.com" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
					t.Errorf("not an anonymous GitHub request: %s", req.URL)
				}
				if q := strings.ToLower(req.URL.RawQuery); strings.Contains(q, "privateterm") || strings.Contains(q, "rust") {
					t.Errorf("a local search option left the machine: %s", req.URL)
				}
			}
		})
	}
}
