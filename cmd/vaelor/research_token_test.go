package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/research"
	"github.com/stretchr/testify/require"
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
	stale    bool   // the public search still calls a private repository public
	mcp      bool   // research through the MCP tool, not the CLI command
	language string // github_language of an MCP call
	skip     bool   // github_skip_private of an MCP call
	// A code search answers with the hits whose phrase its query contains.
	code       []fakeCodeHit
	codeStatus int // any other status than 200 fails code search
	incomplete bool
	phrases    string // the model's answer, when RESEARCH_LLM_BASE is set
	// hold, when set, may block a request before it is answered. What it
	// returns runs after the answer is made.
	hold       func(*http.Request) func()
	repoStatus int // a status other than 200 fails repository search
}

type fakeCodeHit struct {
	phrase, repo, path string
	public             bool // the search says the repository is public
}

// deepRepos have many files with telling names and one, zz.go, that only code
// search points at. Their names say nothing about the question.
var deepRepos = map[string]bool{"mine/deep": true, "mine/model": true, "open/deep": true}

var fakeRepos = map[string]bool{ // name to private
	"open/lib": false, "open/deep": false, "mine/secret": true, "team/secret": true, "other/secret": true,
	"mine/deep": true, "mine/model": true, "mine/opened": false,
}

func (f *fakeGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	if f.hold != nil {
		defer f.hold(req)() // runs after the unlock
	}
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
	if req.URL.Host == "model.invalid" {
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": f.phrases}, "finish_reason": "stop"}}})
		res, err := reply(http.StatusOK, string(b))
		res.Header.Set("Content-Type", "application/json")
		return res, err
	}
	if path == "/search/code" {
		if f.codeStatus != 0 {
			res, err := reply(f.codeStatus, `{"message":"API rate limit exceeded"}`)
			res.Header.Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(2*time.Second).Unix(), 10))
			return res, err
		}
		var items []any
		for _, h := range f.code {
			if strings.Contains(req.URL.Query().Get("q"), h.phrase) {
				items = append(items, map[string]any{"path": h.path, "repository": map[string]any{"full_name": h.repo, "private": !h.public}})
			}
		}
		b, _ := json.Marshal(map[string]any{"incomplete_results": f.incomplete, "items": items})
		return reply(http.StatusOK, string(b))
	}
	// As GitHub does, "@owner/repo" reads as "repo:owner/repo".
	q := strings.ReplaceAll(req.URL.Query().Get("q"), "@", "repo:")
	if _, qualified, ok := strings.Cut(q, "repo:"); ok {
		// 422 for a repository the caller cannot see.
		name, _, _ := strings.Cut(qualified, " ")
		private, known := fakeRepos[name]
		if !known || private && req.Header.Get("Authorization") == "" {
			return reply(http.StatusUnprocessableEntity, `{"message":"Validation Failed"}`)
		}
		return reply(http.StatusOK, `{"items":[]}`)
	}
	if path == "/search/repositories" {
		if f.repoStatus != 0 {
			return reply(f.repoStatus, `{"message":"API rate limit exceeded"}`)
		}
		if f.stale {
			return reply(http.StatusOK, `{"items":[{"full_name":"other/secret","private":false,"visibility":"public"}]}`)
		}
		// Even a public search answers with a private repository.
		return reply(http.StatusOK, `{"items":[`+meta("open/lib")+`,`+meta("mine/secret")+`,`+meta("team/secret")+`,`+meta("other/secret")+`]}`)
	}
	if req.URL.Host == "raw.githubusercontent.com" {
		segments := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 3)
		file := strings.Join(segments[:2], "/")
		if fakeRepos[file] {
			return reply(http.StatusNotFound, "404: Not Found")
		}
		if deepRepos[file] && !strings.HasSuffix(path, "/zz.go") {
			return reply(http.StatusOK, "package lib\nfunc Unrelated() {}\n")
		}
		return reply(http.StatusOK, source(file))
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
	case strings.HasPrefix(rest, "git/trees/") && deepRepos[name]:
		var tree []string
		for i := range 7 {
			tree = append(tree, fmt.Sprintf(`{"path":"event/relay%d.go","type":"blob","mode":"100644","size":80}`, i))
		}
		tree = append(tree, `{"path":"zz.go","type":"blob","mode":"100644","size":80}`,
			`{"path":"big.go","type":"blob","mode":"100644","size":300000}`,
			`{"path":"vendor/v.go","type":"blob","mode":"100644","size":80}`,
			`{"path":"link.go","type":"blob","mode":"120000","size":80}`)
		return reply(http.StatusOK, `{"sha":"`+sampleTree+`","tree":[`+strings.Join(tree, ",")+`]}`)
	case strings.HasPrefix(rest, "contents/") && deepRepos[name]:
		if rest != "contents/zz.go" {
			return reply(http.StatusOK, "package lib\nfunc Unrelated() {}\n")
		}
		return reply(http.StatusOK, source(name))
	case strings.HasPrefix(rest, "git/trees/"):
		return reply(http.StatusOK, `{"sha":"`+sampleTree+`","tree":[{"path":"relay.go","type":"blob","mode":"100644","size":80}]}`)
	default:
		return reply(http.StatusOK, source(name))
	}
}

// research runs the CLI command with the given settings against the fake.
func (f *fakeGitHub) research(t *testing.T, env map[string]string, args ...string) (research.GitHubReport, string) {
	t.Helper()
	for _, key := range []string{"GITHUB_TOKEN", "GH_TOKEN", "RESEARCH_GITHUB_TOKEN", "RESEARCH_GITHUB_PRIVATE_OWNERS", "RESEARCH_GITHUB_HELPER", "RESEARCH_LLM_BASE", "RESEARCH_LLM_MODEL", "RESEARCH_LLM_API_KEY"} {
		value, set := env[key]
		t.Setenv(key, value)
		if !set { // a present but empty credential would keep the helper off
			require.NoError(t, os.Unsetenv(key))
		}
	}
	savedTransport, savedLog := http.DefaultTransport, slog.Default()
	var logs, out bytes.Buffer
	http.DefaultTransport = f
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer func() { http.DefaultTransport = savedTransport; slog.SetDefault(savedLog) }()
	f.requests = nil
	if f.mcp {
		res, err := handleCodeResearch(t.Context(), CodeResearchInput{GitHubQuery: "event relay", GitHubLanguage: f.language, GitHubSkipPrivate: f.skip}, analyze.Deps{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		out.WriteString(textContentOf(t, res))
		if res.IsError {
			return research.GitHubReport{}, out.String()
		}
	} else {
		cmd := newResearchCommand()
		cmd.SetOut(&out)
		if !slices.Contains(args, "--github-query") {
			args = append([]string{"--github-query", "event relay"}, args...)
		}
		cmd.SetArgs(args)
		if err := cmd.ExecuteContext(t.Context()); err != nil {
			t.Fatal(err)
		}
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
	if !reflect.DeepEqual(private, missing) || private.Issue == "" || len(r.Examples) != 0 {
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
	const warning = "private search is off for owners without a token: use owner=token or a shared research token"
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

// A qualifier in the public text must not tell whether an unlisted private
// repository exists.
func TestResearchQualifierDoesNotRevealARepository(t *testing.T) {
	f := &fakeGitHub{}
	env := map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken, "RESEARCH_GITHUB_PRIVATE_OWNERS": "mine"}
	for _, query := range []string{"repo:other/secret", `"go" @other/secret`, "@other/secret event relay"} {
		_, private := f.research(t, env, "--github-query", query)
		// No search carries a token. A public repository it found may be read with one.
		f.authorization(t, func(req *http.Request) string {
			if strings.HasPrefix(req.URL.Path, "/search/") {
				return ""
			}
			return strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		})
		_, missing := f.research(t, env, "--github-query", strings.ReplaceAll(query, "secret", "absent"))
		if got := strings.ReplaceAll(private, "secret", "absent"); got != missing {
			t.Errorf("%s: reports differ:\n%s\n%s", query, private, missing)
		}
	}
	// The language joins the query too. It is refused before any request.
	f.mcp, f.language = true, "go @other/secret"
	_, out := f.research(t, env)
	if len(f.requests) != 0 || !strings.Contains(out, "unsupported github_language") {
		t.Errorf("language: %d requests, %s", len(f.requests), out)
	}
}

func TestResearchPlainQuestionKeepsTheToken(t *testing.T) {
	f := &fakeGitHub{}
	env := map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken, "RESEARCH_GITHUB_PRIVATE_OWNERS": "mine"}
	_, out := f.research(t, env, "--github-query", "how do I retry a request?")
	f.authorization(t, func(req *http.Request) string {
		if req.URL.Host == "api.github.com" {
			return sharedToken
		}
		return ""
	})
	if !strings.Contains(out, "user:mine") {
		t.Errorf("no private search: %s", out)
	}
}

func TestResearchTokenDoesNotTrustSearchVisibility(t *testing.T) {
	f := &fakeGitHub{stale: true}
	r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken})
	if projectByName(r, "other/secret").Issue != "GitHub source unavailable" || len(r.Examples) != 0 {
		t.Fatalf("read on stale search data: %s", out)
	}
	for _, req := range f.requests {
		if path := req.URL.Path; strings.Contains(path, "other/secret") && path != "/repos/other/secret" {
			t.Errorf("read past the lookup: %s", path)
		}
	}
}

func TestResearchPrivateOwnersReachTheMCPTool(t *testing.T) {
	f := &fakeGitHub{mcp: true}
	r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken, "RESEARCH_GITHUB_PRIVATE_OWNERS": "mine"})
	if len(r.PrivateExamples) != 1 || r.PrivateExamples[0].Repo != "mine/secret" {
		t.Fatalf("MCP report: %s", out)
	}
}

// Trimming to the budget keeps what the top private example points at, just
// as for the top public one, and always ends.
func TestResearchTrimmingKeepsThePrivateExample(t *testing.T) {
	row := func(file string) research.LocalMatch { return research.LocalMatch{File: file, Line: 1, Symbol: "F"} }
	example := func(repo, target string) research.Example {
		m := row(target)
		return research.Example{Repo: repo, CompareWith: m.Location()}
	}
	for name, c := range map[string]struct {
		public, private []research.Example
		rows, projects  []string
	}{
		"public and private": {[]research.Example{example("a/pub", "pub.go")}, []research.Example{example("a/priv", "priv.go")},
			[]string{"pub.go", "priv.go"}, []string{"a/pub", "a/priv"}},
		"private only": {nil, []research.Example{example("a/priv", "priv.go")}, []string{"priv.go"}, []string{"a/priv"}},
	} {
		r := &research.GitHubReport{Examples: c.public, PrivateExamples: c.private,
			Local:    []research.LocalMatch{row("pub.go"), row("spare.go"), row("priv.go")},
			Projects: []research.ProjectScan{{Repo: "a/pub"}, {Repo: "a/spare"}, {Repo: "a/priv"}}}
		steps := 0
		for steps < 100 && shrinkResearchReport(r) {
			steps++
		}
		var rows, repos []string
		for _, m := range r.Local {
			rows = append(rows, m.File)
		}
		for _, p := range r.Projects {
			repos = append(repos, p.Repo)
		}
		if steps == 100 || !slices.Equal(rows, c.rows) || !slices.Equal(repos, c.projects) ||
			len(r.PrivateExamples) != 1 || len(c.rows) > 1 && r.PrivateExamples[0].CompareWith == "" {
			t.Errorf("%s: steps %d, rows %v, projects %v, private %+v", name, steps, rows, repos, r.PrivateExamples)
		}
	}
}

// One request can leave the private owners out. The default searches them.
func TestResearchCanLeavePrivateOwnersOut(t *testing.T) {
	env := map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken, "RESEARCH_GITHUB_PRIVATE_OWNERS": "mine"}
	for _, mcp := range []bool{false, true} {
		f := &fakeGitHub{mcp: mcp, skip: true}
		var args []string
		if !mcp {
			args = []string{"--github-skip-private"}
		}
		r, out := f.research(t, env, args...)
		if len(r.Examples) != 1 || len(r.PrivateExamples) != 0 || strings.Contains(out, "user:mine") || strings.Contains(out, "mine/") {
			t.Errorf("mcp %v: %s", mcp, out)
		}
		for _, req := range f.requests {
			if q := req.URL.Query().Get("q"); strings.Contains(q, "is:private") || strings.Contains(q, "user:") || strings.Contains(req.URL.Path, "/repos/mine/") {
				t.Errorf("mcp %v: asked for private data: %s", mcp, req.URL)
			}
		}
		f.skip = false
		if r, out = f.research(t, env); len(r.PrivateExamples) != 1 {
			t.Errorf("mcp %v: default: %s", mcp, out)
		}
	}
	// A private repository named in such a request looks missing.
	f := &fakeGitHub{}
	r, out := f.research(t, env, "--github-repo", "mine/secret", "--github-skip-private")
	if projectByName(r, "mine/secret").Private || len(r.PrivateExamples) != 0 || f.requested("mine/secret/") {
		t.Errorf("named: %s", out)
	}
}

// Skipping private owners must not send their own tokens even for the lookup
// that finds a named repository private.
func TestSkipPrivateDoesNotUseAnOwnerToken(t *testing.T) {
	f := &fakeGitHub{}
	env := map[string]string{"RESEARCH_GITHUB_TOKEN": sharedToken, "RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken}
	r, out := f.research(t, env, "--github-repo", "mine/secret", "--github-skip-private")
	if projectByName(r, "mine/secret").Private || len(r.PrivateExamples) != 0 {
		t.Fatalf("private data kept: %s", out)
	}
	lookedUp := false
	for _, req := range f.requests {
		if req.Header.Get("Authorization") == "Bearer "+ownerToken {
			t.Errorf("owner token sent to %s", req.URL)
		}
		if req.URL.Path == "/repos/mine/secret" {
			lookedUp = true
			if got := req.Header.Get("Authorization"); got != "Bearer "+sharedToken {
				t.Errorf("lookup authorization %q, want the shared token", got)
			}
		}
	}
	if !lookedUp {
		t.Error("the named repository was never looked up")
	}
}
