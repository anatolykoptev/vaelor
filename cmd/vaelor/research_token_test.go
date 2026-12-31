package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/research"
)

const (
	sharedToken = "shared-secret-token"
	ownerToken  = "owner-secret-token"
	deadToken   = "dead-secret-token"
	sampleSHA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sampleTree  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// fakeGitHub stands in for every host, below the research transport. Its
// tokens can see each repository, so only the research rules keep one out.
type fakeGitHub struct {
	mu       sync.Mutex
	requests []*http.Request
	redirect bool
}

var fakeRepos = map[string]bool{ // name to private
	"open/lib": false, "mine/secret": true, "team/secret": true, "other/secret": true,
}

func (f *fakeGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req.Clone(req.Context()))
	reply := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: make(http.Header), Request: req, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
	if f.redirect {
		res, err := reply(http.StatusFound, "")
		res.Header.Set("Location", "https://elsewhere.example/steal")
		return res, err
	}
	if req.Header.Get("Authorization") == "Bearer "+deadToken {
		return reply(http.StatusUnauthorized, `{"message":"Bad credentials"}`)
	}
	meta := func(name string) string {
		visibility := "public"
		if fakeRepos[name] {
			visibility = "private"
		}
		b, _ := json.Marshal(map[string]any{"full_name": name, "private": fakeRepos[name], "visibility": visibility})
		return string(b)
	}
	// A distinct body for each repository: exact copies are reported once.
	source := func(name string) string {
		return "package lib\nfunc EventRelay() { _ = \"" + name + "\" }\n"
	}
	path := req.URL.Path
	if path == "/search/repositories" {
		// Even a public search answers with a private repository.
		return reply(http.StatusOK, `{"items":[`+meta("open/lib")+`,`+meta("mine/secret")+`,`+meta("team/secret")+`,`+meta("other/secret")+`]}`)
	}
	if req.URL.Host == "raw.githubusercontent.com" {
		segments := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 3)
		return reply(http.StatusOK, source(strings.Join(segments[:2], "/")))
	}
	parts := strings.SplitN(strings.TrimPrefix(path, "/repos/"), "/", 3)
	name := strings.Join(parts[:min(2, len(parts))], "/")
	if _, ok := fakeRepos[name]; !ok {
		return reply(http.StatusNotFound, `{"message":"Not Found"}`)
	}
	rest := ""
	if len(parts) == 3 {
		rest = parts[2]
	}
	switch {
	case rest == "":
		return reply(http.StatusOK, meta(name))
	case rest == "commits":
		return reply(http.StatusOK, `[{"sha":"`+sampleSHA+`","commit":{"tree":{"sha":"`+sampleTree+`"}}}]`)
	case strings.HasPrefix(rest, "git/trees/"):
		return reply(http.StatusOK, `{"sha":"`+sampleTree+`","tree":[{"path":"relay.go","type":"blob","mode":"100644","size":80}]}`)
	default:
		return reply(http.StatusOK, source(name))
	}
}

// research runs the CLI command with the given settings against the fake.
func (f *fakeGitHub) research(t *testing.T, env map[string]string, args ...string) (research.GitHubReport, string) {
	t.Helper()
	for _, key := range []string{"GITHUB_TOKEN", "GH_TOKEN", "RESEARCH_GITHUB_TOKEN", "RESEARCH_GITHUB_PRIVATE_OWNERS", "RESEARCH_LLM_BASE"} {
		t.Setenv(key, env[key])
	}
	savedTransport, savedLog := http.DefaultTransport, slog.Default()
	var logs, out bytes.Buffer
	http.DefaultTransport = f
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer func() { http.DefaultTransport = savedTransport; slog.SetDefault(savedLog) }()
	f.requests = nil
	cmd := newResearchCommand()
	cmd.SetOut(&out)
	cmd.SetArgs(append([]string{"--github-query", "event relay"}, args...))
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{sharedToken, ownerToken, deadToken} {
		if strings.Contains(out.String()+logs.String(), token) {
			t.Fatalf("a token reached output or logs: %s %s", out.String(), logs.String())
		}
	}
	var report research.GitHubReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	return report, out.String()
}

func (f *fakeGitHub) authorization(t *testing.T, want func(*http.Request) string) {
	t.Helper()
	if len(f.requests) == 0 {
		t.Fatal("no request was sent")
	}
	for _, req := range f.requests {
		expected := want(req)
		if expected != "" {
			expected = "Bearer " + expected
		}
		if got := req.Header.Get("Authorization"); got != expected {
			t.Errorf("%s: authorization %q, want %q", req.URL, got, expected)
		}
	}
}

func projectByName(r research.GitHubReport, name string) research.ProjectScan {
	for _, p := range r.Projects {
		if p.Repo == name {
			return p
		}
	}
	return research.ProjectScan{}
}

func TestResearchTokenReadsOnlyPublicRepositories(t *testing.T) {
	f := &fakeGitHub{}
	env := map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken}
	r, out := f.research(t, env)
	f.authorization(t, func(req *http.Request) string {
		if req.URL.Scheme == "https" && req.URL.Host == "api.github.com" {
			return sharedToken
		}
		return ""
	})
	if len(r.Projects) != 1 || r.Projects[0].Repo != "open/lib" || len(r.Examples) != 1 || strings.Contains(out, "secret") {
		t.Fatalf("public research: %s", out)
	}
	r, _ = f.research(t, env, "--github-repo", "other/secret", "--github-repo", "other/absent")
	private, missing := projectByName(r, "other/secret"), projectByName(r, "other/absent")
	private.Repo, missing.Repo = "", ""
	if private != missing || private.Issue == "" || len(r.Examples) != 0 {
		t.Fatalf("private repository differs from a missing one: %+v %+v", private, missing)
	}
	for _, req := range f.requests {
		if strings.Contains(req.URL.Path, "secret/") {
			t.Errorf("read a private repository: %s", req.URL)
		}
	}
}

func TestResearchTokenNeverFollowsARedirect(t *testing.T) {
	f := &fakeGitHub{redirect: true}
	f.research(t, map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken})
	f.research(t, map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken}, "--github-repo", "open/lib")
	for _, req := range f.requests {
		if req.URL.Host != "api.github.com" {
			t.Fatalf("followed a redirect to %s", req.URL)
		}
	}
}

func TestRejectedResearchTokenWarnsWithoutAnonymousFallback(t *testing.T) {
	f := &fakeGitHub{}
	r, _ := f.research(t, map[string]string{"RESEARCH_GITHUB_TOKEN": deadToken})
	f.authorization(t, func(*http.Request) string { return deadToken })
	if len(f.requests) != 1 || !slices.Contains(r.Warnings, "repository search: GitHub rejected the research token") {
		t.Fatalf("requests %d, warnings %v", len(f.requests), r.Warnings)
	}
}

func TestResearchPrivateOwners(t *testing.T) {
	f := &fakeGitHub{}
	r, out := f.research(t, map[string]string{
		"RESEARCH_GITHUB_TOKEN":          sharedToken,
		"RESEARCH_GITHUB_PRIVATE_OWNERS": "MINE,team=" + ownerToken + ",gone=" + deadToken,
	})
	f.authorization(t, func(req *http.Request) string {
		q := req.URL.Query().Get("q")
		switch {
		case req.URL.Host != "api.github.com":
			return ""
		case strings.Contains(q, "user:team"), strings.HasPrefix(req.URL.Path, "/repos/team/"):
			return ownerToken
		case strings.Contains(q, "user:gone"):
			return deadToken
		}
		return sharedToken
	})
	var private []string
	for _, e := range r.PrivateExamples {
		if !e.Private || !projectByName(r, e.Repo).Private {
			t.Errorf("unmarked private result: %+v", e)
		}
		private = append(private, e.Repo)
	}
	slices.Sort(private)
	if !slices.Equal(private, []string{"mine/secret", "team/secret"}) || len(r.Examples) != 1 || r.Examples[0].Private ||
		projectByName(r, "other/secret").Repo != "" || strings.Contains(out, "other/secret") {
		t.Fatalf("private owners: %s", out)
	}
	// The marker is part of the report, so a saved copy keeps it.
	if strings.Count(out, `"private":true`) != 4 || !strings.Contains(out, `"private_examples"`) {
		t.Fatalf("private marker missing: %s", out)
	}
	if !slices.Contains(r.Warnings, "private search for gone: GitHub rejected the research token") {
		t.Fatalf("warnings %v", r.Warnings)
	}
	searches := 0
	for _, q := range r.Queries {
		if strings.Contains(q, "is:private") {
			searches++
		}
	}
	if searches != 3 {
		t.Fatalf("one private search for each token: %v", r.Queries)
	}
	// A listed owner's repository can be named. An unlisted one stays missing.
	r, _ = f.research(t, map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken, "RESEARCH_GITHUB_PRIVATE_OWNERS": "Mine"},
		"--github-repo", "mine/secret", "--github-repo", "other/secret")
	if !projectByName(r, "mine/secret").Private || projectByName(r, "other/secret").Issue != "GitHub source unavailable" || len(r.PrivateExamples) != 1 {
		t.Fatalf("named repositories: %+v", r.Projects)
	}
}

func TestResearchPrivateOwnersWithoutAToken(t *testing.T) {
	f := &fakeGitHub{}
	r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine,team"})
	f.authorization(t, func(*http.Request) string { return "" })
	const warning = "private search is off for owners without a token: set RESEARCH_GITHUB_TOKEN"
	if strings.Count(out, warning) != 1 || projectByName(r, "open/lib").Repo == "" || len(r.PrivateExamples) != 0 {
		t.Fatalf("report: %s", out)
	}
	// An owner with its own token needs no shared one. Public reads stay anonymous.
	f.research(t, map[string]string{"RESEARCH_GITHUB_PRIVATE_OWNERS": "team=" + ownerToken})
	f.authorization(t, func(req *http.Request) string {
		if strings.Contains(req.URL.Query().Get("q"), "user:team") || strings.HasPrefix(req.URL.Path, "/repos/team/") {
			return ownerToken
		}
		return ""
	})
}

func TestResearchPrivateOwnerListIsValidatedAtStartup(t *testing.T) {
	t.Setenv("RESEARCH_GITHUB_PRIVATE_OWNERS", "mine,bad owner="+ownerToken)
	_, err := loadConfig()
	if err == nil || !strings.Contains(err.Error(), "entry 2") || strings.Contains(err.Error(), ownerToken) || strings.Contains(err.Error(), "bad owner") {
		t.Fatalf("err = %v", err)
	}
}
