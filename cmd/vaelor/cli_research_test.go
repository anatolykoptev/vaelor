package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/research"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCLIResearchPinnedSample(t *testing.T) {
	root := mkLaggingRepo(t)
	if err := os.WriteFile(filepath.Join(root, "local.go"), []byte("package local\nfunc PrivateWindow() int {return 3}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sha, tree := strings.Repeat("a", 40), strings.Repeat("b", 40)
	files := map[string]string{
		"example.go":      "package sample\nfunc MergeWindows(a,b int)int {s:=[]int{a,b};_=len(s);_=cap(s);_=min(a,b);return max(a,b)}\nfunc Run()int{return MergeWindows(2,3)}",
		"example_test.go": "package sample\nimport \"testing\"\nfunc TestWindows(t *testing.T){if MergeWindows(2,3)!=3{t.Fatal()}}",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/example/lib", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"full_name":"example/lib","license":{"spdx_id":"MIT"}}`)
	})
	mux.HandleFunc("GET /repos/example/lib/commits", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sha") != sha {
			t.Errorf("unpinned request: %s", r.URL)
		}
		_, _ = io.WriteString(w, `[{"sha":"`+sha+`","commit":{"tree":{"sha":"`+tree+`"}}}]`)
	})
	mux.HandleFunc("GET /repos/example/lib/git/trees/"+tree, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("recursive") != "1" {
			t.Error("nonrecursive tree")
		}
		_, _ = io.WriteString(w, `{"sha":"`+tree+`","truncated":true,"tree":[
			{"path":"example.go","type":"blob","mode":"100644","size":143},
			{"path":"example_test.go","type":"blob","mode":"100644","size":160},
			{"path":"link.go","type":"blob","mode":"120000","size":100},
			{"path":"build/output.go","type":"blob","mode":"100644","size":100},
			{"path":"large.go","type":"blob","mode":"100644","size":9999999}]}`)
	})
	mux.HandleFunc("GET /repos/example/lib/contents/{path...}", func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.PathValue("path")]
		if !ok || r.URL.Query().Get("ref") != sha {
			t.Errorf("unexpected file request: %s", r.URL)
		}
		_, _ = io.WriteString(w, data)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String(), "Private") || strings.Contains(r.URL.String(), root) || r.Header.Get("Authorization") != "" || r.Method != http.MethodGet {
			t.Error("local data, credentials or write request on public source route")
		}
		if _, pattern := mux.Handler(r); pattern == "" {
			t.Errorf("unexpected public API request %s", r.URL.Path)
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()
	f := forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(srv.URL))
	in := CodeResearchInput{Repo: root, Query: "PrivateWindow", Language: "go", GitHubQuery: "merge sorted windows", GitHubRepos: []string{"example/lib@" + sha}, GitHubSymbol: "MergeWindows", GitHubPath: "example.go"}
	var output bytes.Buffer
	if err := runResearch(t.Context(), &output, in, f); err != nil {
		t.Fatal(err)
	}
	var report research.GitHubReport
	if err := json.Unmarshal(output.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Local) != 1 || report.Local[0].Symbol != "PrivateWindow" || len(report.Projects) != 1 || !report.Projects[0].Truncated || report.Projects[0].Files != 2 || report.Projects[0].License != "MIT" || len(report.Examples) != 1 {
		t.Fatalf("incomplete report: %s", output.String())
	}
	x := report.Examples[0]
	want := "https://github.com/example/lib/blob/" + sha + "/"
	if x.Implementation.URL != want+"example.go#L2" || x.Caller == nil || x.Caller.URL != want+"example.go#L3" || x.Test == nil || x.Test.URL != want+"example_test.go#L3" || !strings.Contains(x.CompareWith, "PrivateWindow") {
		t.Fatalf("missing pinned implementation, caller or test: %+v", output.String())
	}
	// The client receives a single JSON document even when this checkout is behind.
	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })
	server := newTestServer(t)
	addTool(server, &mcp.Tool{Name: codeResearchTool}, func(ctx context.Context, _ *mcp.CallToolRequest, input CodeResearchInput) (*mcp.CallToolResult, error) {
		return githubResearchResult(ctx, input, analyze.Deps{}, f), nil
	})
	res := callSearchTool(t, server, codeResearchTool, in)
	var remote research.GitHubReport
	if err := json.Unmarshal([]byte(textContentOf(t, res)), &remote); err != nil || len(remote.Examples) != 1 || res.Meta["provenance"] == nil {
		t.Fatalf("lost JSON or checkout metadata: %v, meta %v", err, res.Meta)
	}
	t.Run("registered public search without a checkout", func(t *testing.T) {
		// Use the real registration. Stopwords alone need no network request.
		registered := newTestServer(t)
		registerCodeResearch(registered, Config{}, analyze.Deps{}, nil)
		result := callSearchTool(t, registered, codeResearchTool, map[string]any{"github_query": "how do I"})
		var reply research.GitHubReport
		if err := json.Unmarshal([]byte(textContentOf(t, result)), &reply); err != nil ||
			reply.Mode != research.GitHubReuseMode || len(reply.Queries) != 0 || len(reply.Local) != 0 ||
			!strings.Contains(strings.Join(reply.Warnings, " "), "no searchable public terms") {
			t.Fatalf("public MCP dispatch lost the empty topic explanation: %+v (%v)", reply, err)
		}
	})
	t.Run("public description with an optional checkout", func(t *testing.T) {
		public := CodeResearchInput{GitHubQuery: in.GitHubQuery, GitHubRepos: in.GitHubRepos, GitHubLanguage: "go"}
		var text bytes.Buffer
		if err := runResearch(t.Context(), &text, public, f); err != nil {
			t.Fatalf("a public description requires local flags: %v", err)
		}
		msg := callSearchTool(t, server, codeResearchTool, map[string]any{
			"github_query": public.GitHubQuery, "github_repos": public.GitHubRepos, "github_language": "go",
		})
		for _, body := range []string{text.String(), textContentOf(t, msg)} {
			var result research.GitHubReport
			if err := json.Unmarshal([]byte(body), &result); err != nil || len(result.Local) != 0 || len(result.Examples) != 1 ||
				result.Examples[0].Implementation.Symbol != "MergeWindows" || result.Examples[0].CompareWith != "" {
				t.Fatalf("wrong standalone evidence: %s (%v)", body, err)
			}
		}
		public.Repo = t.TempDir()
		local := []byte("package local\nfunc MergeSortedWindows(){}\n")
		if err := os.WriteFile(filepath.Join(public.Repo, "windows.go"), local, 0o600); err != nil {
			t.Fatal(err)
		}
		body, err := researchJSON(t.Context(), public, f)
		var match research.GitHubReport
		if err != nil || json.Unmarshal(body, &match) != nil || len(match.Local) != 1 ||
			match.Local[0].Symbol != "MergeSortedWindows" || len(match.Examples) != 1 ||
			match.Examples[0].CompareWith != "windows.go:2 MergeSortedWindows" {
			t.Fatalf("public description did not select the local comparison: %s (%v)", body, err)
		}
	})
	in.GitHubPath = "missing.go"
	missing := callSearchTool(t, server, codeResearchTool, in)
	var empty research.GitHubReport
	if err := json.Unmarshal([]byte(textContentOf(t, missing)), &empty); err != nil ||
		len(empty.Examples) != 0 || len(empty.Projects) != 1 || empty.Projects[0].Issue == "" || empty.Projects[0].Files != 0 {
		t.Fatalf("a missing path must not fall back to a different file: %+v (%v)", empty, err)
	}
}

func TestResearchPreservesPinnedEvidenceWithinBudget(t *testing.T) {
	t.Parallel()
	url := "https://github.com/example/lib/blob/" + strings.Repeat("b", 40) + "/" + strings.Repeat("source/", 9) + "store.go#L60-L100"
	example := research.Example{Repo: "example/lib", Implementation: research.Citation{Symbol: "Store", URL: url}, Why: "matches store",
		Signature: strings.Repeat("x", 180), NextCheck: "check", Caller: &research.Citation{URL: url, Symbol: "Save"}, Test: &research.Citation{URL: url, Symbol: "TestSave", Evidence: "via_caller_by_name"}}
	report := &research.GitHubReport{Mode: "github_reuse", Local: []research.LocalMatch{{File: "local.go", Line: 12, Symbol: "Save"}}, Projects: []research.ProjectScan{{Repo: "example/lib", Commit: strings.Repeat("b", 40)}}, Examples: []research.Example{example, example}}
	const budget = 1024
	b, err := fitGitHubReport(report, budget)
	var got research.GitHubReport
	if err != nil || len(b) > budget || json.Unmarshal(b, &got) != nil || !got.Truncated || len(got.Examples) != 1 {
		t.Fatalf("lost evidence at budget: %v %s", err, b)
	}
	x := got.Examples[0]
	if x.Implementation.URL != url || (x.Test != nil && x.Caller == nil) {
		t.Fatalf("broken citation chain: %s", b)
	}
}

func TestCLIResearchTaskBoundaries(t *testing.T) {
	t.Parallel()
	const phrase = "event relay"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/search/repositories" ||
			r.URL.Query().Get("q") != phrase+" is:public archived:false fork:false" {
			t.Errorf("unexpected outbound search: %s %s", r.Method, r.URL)
		}
		_, _ = io.WriteString(w, `{"items":[]}`)
	}))
	defer srv.Close()
	client := forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(srv.URL))
	body, err := researchJSON(t.Context(), CodeResearchInput{GitHubQuery: phrase}, client)
	var report research.GitHubReport
	if err != nil || json.Unmarshal(body, &report) != nil || len(report.Queries) != 1 || len(report.Local) != 0 ||
		!slices.Contains(report.Warnings, "no public repositories matched the search") {
		t.Fatalf("standalone public description was not accepted: %s %v", body, err)
	}
	for _, in := range []CodeResearchInput{
		{Query: "private", GitHubQuery: "public"},
		{FileGlob: "src/*", GitHubQuery: "public"},
		{Language: "go", GitHubQuery: "public"},
		{GitHubRepos: []string{"demo/lib"}},
		{GitHubQuery: "   "},
	} {
		if _, err := researchJSON(t.Context(), in, client); err == nil {
			t.Fatalf("unscoped or incomplete local input accepted: %+v", in)
		}
	}
}

func TestCLIResearchDiscoveryMetadata(t *testing.T) {
	t.Parallel()
	sha, tree := strings.Repeat("a", 40), strings.Repeat("b", 40)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /search/repositories", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Query().Get("q"), "is:public") || strings.Contains(r.URL.Query().Get("q"), "HiddenQuery") {
			t.Error("missing public scope or private input leaked")
		}
		_, _ = io.WriteString(w, `{"items":[
		 {"full_name":"sample/lib","visibility":"public","private":false,"archived":false,"pushed_at":"2025-01-15T00:00:00Z","license":{"spdx_id":"MIT"}},
		 {"full_name":"sample/unknown"},
		 {"full_name":"sample/restricted","visibility":"private","private":true}
		]}`)
	})
	mux.HandleFunc("GET /repos/sample/lib", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected metadata lookup", http.StatusTooManyRequests)
	})
	mux.HandleFunc("GET /repos/sample/unknown", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"full_name":"sample/unknown","private":true}`)
	})
	mux.HandleFunc("GET /repos/sample/restricted", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"full_name":"sample/restricted","private":true}`)
	})
	mux.HandleFunc("GET /repos/sample/lib/commits", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"sha":"`+sha+`","commit":{"tree":{"sha":"`+tree+`"}}}]`)
	})
	mux.HandleFunc("GET /repos/sample/lib/git/trees/"+tree, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"sha":"`+tree+`","tree":[{"path":"merge.go","type":"blob","mode":"100644","size":62}]}`)
	})
	mux.HandleFunc("GET /repos/sample/lib/contents/merge.go", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("ref") != sha {
			t.Error("unverified revision")
		}
		_, _ = io.WriteString(w, "package sample\nfunc MergePages(a,b int)int{return a+b}")
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern == "" {
			t.Errorf("unexpected source request %s", r.URL.Path)
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()
	client := forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(srv.URL))
	in := CodeResearchInput{Repo: t.TempDir(), Query: "HiddenQuery", GitHubQuery: "merge pages", GitHubLanguage: "go"}
	b, err := researchJSON(t.Context(), in, client)
	if err != nil {
		t.Fatal(err)
	}
	var report research.GitHubReport
	if err := json.Unmarshal(b, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Examples) != 1 || report.Examples[0].Implementation.Symbol != "MergePages" {
		t.Fatalf("lost public match to a redundant metadata request: %+v", report.Projects)
	}
	for _, p := range report.Projects {
		if p.Repo == "sample/lib" {
			if p.Commit != sha || p.License != "MIT" || p.PushedAt != "2025-01-15T00:00:00Z" {
				t.Fatalf("bad public provenance: %+v", p)
			}
		} else if p.Files != 0 || p.Commit != "" || p.Issue == "" {
			t.Fatalf("missing identity check: %+v", p)
		}
	}
}

func TestCLIResearchSearchLimit(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				want := "event relay source"
				if requests.Add(1) == 2 {
					want = "event relay"
				}
				if r.URL.Path != "/search/repositories" || r.URL.Query().Get("q") != want+" is:public archived:false fork:false" {
					t.Errorf("unexpected source request %s", r.URL)
				}
				http.Error(w, "provider details must not be echoed", status)
			}))
			defer srv.Close()
			f := forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(srv.URL))
			body, err := researchJSON(t.Context(), CodeResearchInput{GitHubQuery: "event relay source"}, f)
			var report research.GitHubReport
			if err != nil || json.Unmarshal(body, &report) != nil || len(report.Projects) != 0 || len(report.Examples) != 0 {
				t.Fatalf("provider errors are not matches: %s %v", body, err)
			}
			if status == http.StatusUnprocessableEntity {
				if requests.Load() != 2 || len(report.Queries) != 2 {
					t.Errorf("lost the independent fallback after a rejected phrase: %s", body)
				}
				return
			}
			if requests.Load() != 1 || len(report.Queries) != 1 || len(report.Warnings) != 1 ||
				!strings.Contains(report.Warnings[0], "rate or access limit") || bytes.Contains(body, []byte("provider details")) {
				t.Errorf("repeated a limited search or reported a miss: %s", body)
			}
		})
	}
}

func TestResearchSharedCallBudget(t *testing.T) {
	t.Parallel()
	const input = `{"local":[{"file":"work.go","line":2,"symbol":"Refresh"}],
"examples":[{"implementation":{"symbol":"Load","url":"https://github.com/demo/work/blob/rev/m.go#L6"},
"compare_with":"work.go:2 Refresh","link_basis":"shared_call_names",
"shared_calls":[{"name":"refreshBatch","local_line":4,"public_line":9}]}]}`
	var r research.GitHubReport
	if err := json.Unmarshal([]byte(input), &r); err != nil {
		t.Fatal(err)
	}
	r.Examples[0].Signature = strings.Repeat("x", 140)
	full, err := json.Marshal(&r)
	if err != nil {
		t.Fatal(err)
	}
	b, err := fitGitHubReport(&r, len(full)-1)
	if err != nil || !r.Truncated || !bytes.Contains(b, []byte(`"name":"refreshBatch"`)) ||
		!bytes.Contains(b, []byte(`"local_line":4`)) || !bytes.Contains(b, []byte(`"public_line":9`)) {
		t.Fatalf("lost the only shared call before the long signature: %v %s", err, b)
	}
}

// Exercise the registered MCP entrypoint, not just the internal analyzer.
// Stopwords alone require no public network request.
func TestMCPResearchPreservesLocalReadLimits(t *testing.T) {
	saved := registeredToolInputs
	t.Cleanup(func() { registeredToolInputs = saved })
	root := t.TempDir()
	first := "package sample\nfunc VisibleSmall() {}\n"
	second := "package sample\nfunc CappedNext() {}\n"
	huge := "package sample\n// " + strings.Repeat("x", 300) + "\nfunc OversizedTarget() {}\n"
	for name, data := range map[string]string{"a.go": first, "b.go": second, "c.go": huge} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(deps analyze.Deps, query string) research.GitHubReport {
		t.Helper()
		s := newTestServer(t)
		registerCodeResearch(s, Config{}, deps, nil)
		result := callSearchTool(t, s, codeResearchTool, CodeResearchInput{Repo: root, Query: query, Language: "go", GitHubQuery: "how do I"})
		var report research.GitHubReport
		if err := json.Unmarshal([]byte(textContentOf(t, result)), &report); err != nil {
			t.Fatalf("invalid local evidence: %v", err)
		}
		return report
	}
	for _, tc := range []struct {
		query, warning string
		deps           analyze.Deps
	}{
		{"OversizedTarget", "per-file byte limit", analyze.Deps{MaxFileBytes: 128}},
		{"CappedNext", "total byte limit", analyze.Deps{MaxRepoBytes: int64(len(first) + 1)}},
	} {
		if baseline := run(analyze.Deps{}, tc.query); len(baseline.Local) == 0 {
			t.Fatalf("uncapped fixture did not find %s", tc.query)
		}
		got := run(tc.deps, tc.query)
		if len(got.Local) != 0 || !strings.Contains(strings.Join(got.Warnings, " "), tc.warning) {
			t.Fatalf("configured cap did not omit %s or explain omission: %+v", tc.query, got)
		}
		if retained := run(tc.deps, "VisibleSmall"); len(retained.Local) != 1 || retained.Local[0].Symbol != "VisibleSmall" {
			t.Fatalf("cap incorrectly excluded an eligible file: %+v", retained)
		}
	}
}
