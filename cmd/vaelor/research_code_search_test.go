package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/research"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const notSearched = "private repositories were not searched"

func (f *fakeGitHub) codeSearches() []string {
	var queries []string
	for _, req := range f.requests {
		if req.URL.Path == "/search/code" {
			queries = append(queries, req.URL.Query().Get("q"))
		}
	}
	return queries
}

func (f *fakeGitHub) requested(part string) bool {
	return slices.ContainsFunc(f.requests, func(req *http.Request) bool { return strings.Contains(req.URL.Path, part) })
}

func privateExample(r research.GitHubReport, repo string) string {
	for _, e := range r.PrivateExamples {
		if e.Repo == repo {
			return e.Implementation.URL
		}
	}
	return ""
}

// Neither the name nor the description of mine/deep matches, and its matching
// file has the weakest path in the tree.
func TestResearchCodeSearchFindsAPrivateFile(t *testing.T) {
	f := &fakeGitHub{code: []fakeCodeHit{{repo: "mine/deep", path: "zz.go"}}}
	r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken})
	if url := privateExample(r, "mine/deep"); !strings.Contains(url, "/blob/"+sampleSHA+"/zz.go") {
		t.Fatalf("no matching file in private_examples: %s", out)
	}
	if !projectByName(r, "mine/deep").Private || privateExample(r, "mine/secret") == "" {
		t.Fatalf("private results: %s", out)
	}
	// The budget is the same: six sources of the eight eligible.
	if got := projectByName(r, "mine/deep").Files; got != 6 {
		t.Errorf("files read = %d", got)
	}
	if got := f.codeSearches(); !slices.Equal(got, []string{"event relay user:mine"}) || !slices.Contains(r.Queries, got[0]) {
		t.Fatalf("code searches %q, queries %q", got, r.Queries)
	}
	for _, req := range f.requests {
		if req.URL.Path == "/search/code" && (req.URL.Host != "api.github.com" || req.Header.Get("Authorization") != "Bearer "+ownerToken) {
			t.Errorf("code search sent to %s with %q", req.URL.Host, req.Header.Get("Authorization"))
		}
	}
}

func TestResearchCodeSearchPathsPassTheTreeChecks(t *testing.T) {
	var hits []fakeCodeHit
	for _, path := range []string{"big.go", "vendor/v.go", "link.go", "../../etc/passwd", "absent.go", "zz.go"} {
		hits = append(hits, fakeCodeHit{repo: "mine/deep", path: path})
	}
	f := &fakeGitHub{code: hits}
	r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken})
	for _, part := range []string{"big.go", "vendor/", "link.go", "passwd", "absent.go"} {
		if f.requested(part) {
			t.Errorf("read an ineligible path %q", part)
		}
	}
	if privateExample(r, "mine/deep") == "" {
		t.Fatalf("eligible hit lost: %s", out)
	}
}

func TestResearchCodeSearchHitsAreChecked(t *testing.T) {
	f := &fakeGitHub{code: []fakeCodeHit{
		{repo: "other/secret", path: "relay.go"},
		{repo: "mine/opened", path: "relay.go"}, // stale: it is public now
		{repo: "mine/public", path: "relay.go", public: true},
	}}
	r, out := f.research(t, map[string]string{"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken})
	if strings.Contains(out, "other/secret") || f.requested("other/secret") {
		t.Errorf("a hit of an unlisted owner was used: %s", out)
	}
	if privateExample(r, "mine/opened") != "" || projectByName(r, "mine/opened").Private {
		t.Errorf("a public repository reported as private: %s", out)
	}
	if !f.requested("/repos/mine/opened") {
		t.Errorf("visibility not looked up: %s", out)
	}
	if f.requested("mine/public") {
		t.Errorf("a public hit was inspected: %s", out)
	}
}

func TestResearchCodeSearchNeedsAListedOwner(t *testing.T) {
	for _, env := range []map[string]string{
		nil,
		{"RESEARCH_GITHUB_TOKEN": sharedToken},
		{"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine"},
	} {
		f := &fakeGitHub{code: []fakeCodeHit{{repo: "mine/deep", path: "zz.go"}}}
		_, out := f.research(t, env)
		if got := f.codeSearches(); len(got) != 0 || strings.Contains(out, "mine/deep") {
			t.Errorf("%v: code searches %q: %s", env, got, out)
		}
		_, out = f.research(t, env, "--github-query", "@other/secret event relay")
		if strings.Contains(out, notSearched) {
			t.Errorf("%v: warning without private owners: %s", env, out)
		}
	}
}

func TestResearchTextThatIsNotPlainIsNotSearchedInPrivate(t *testing.T) {
	f := &fakeGitHub{phrases: `["event bus"]`}
	env := map[string]string{
		"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken,
		"RESEARCH_LLM_BASE":              "http://model.invalid/v1", "RESEARCH_LLM_MODEL": "m",
	}
	r, out := f.research(t, env, "--github-query", "@other/secret event relay")
	if len(f.codeSearches()) != 0 || strings.Contains(out, "user:mine") {
		t.Errorf("searched in private: %s", out)
	}
	if n := strings.Count(out, notSearched); n != 1 {
		t.Errorf("%d warnings: %v", n, r.Warnings)
	}
	if _, out = f.research(t, env); strings.Contains(out, notSearched) {
		t.Errorf("warning for plain text: %s", out)
	}
}

func TestResearchCodeSearchUsesTheFirstModelPhrase(t *testing.T) {
	f := &fakeGitHub{phrases: `["message bus", "pubsub"]`, code: []fakeCodeHit{{phrase: "message bus", repo: "mine/model", path: "zz.go"}}}
	r, out := f.research(t, map[string]string{
		"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken,
		"RESEARCH_LLM_BASE":              "http://model.invalid/v1", "RESEARCH_LLM_MODEL": "m",
	}, "--github-language", "go")
	want := []string{"event relay user:mine language:go", "message bus user:mine language:go"}
	if got := f.codeSearches(); !slices.Equal(got, want) {
		t.Fatalf("code searches %q: %s", got, out)
	}
	if !slices.Contains(r.ModelQueries, want[1]) || slices.Contains(r.ModelQueries, want[0]) {
		t.Errorf("model queries %q", r.ModelQueries)
	}
	if !projectByName(r, "mine/model").Private {
		t.Errorf("model phrase hit not inspected: %s", out)
	}
}

func TestResearchCodeSearchLimitKeepsRepositoryResults(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests, http.StatusUnprocessableEntity, http.StatusServiceUnavailable} {
		f := &fakeGitHub{codeStatus: status, phrases: `["message bus"]`}
		r, out := f.research(t, map[string]string{
			"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken + ",team=" + sharedToken,
			"RESEARCH_LLM_BASE":              "http://model.invalid/v1", "RESEARCH_LLM_MODEL": "m",
		})
		// One request for each token: no retry, no wait, no second phrase.
		if got := f.codeSearches(); len(got) != 2 {
			t.Errorf("%d: code searches %q", status, got)
		}
		var warned []string
		for _, w := range r.Warnings {
			if owner, ok := strings.CutPrefix(w, "private code search for "); ok {
				warned = append(warned, owner[:strings.Index(owner, ":")])
			}
		}
		if !slices.Equal(warned, []string{"mine", "team"}) {
			t.Errorf("%d: warnings %q", status, r.Warnings)
		}
		if privateExample(r, "mine/secret") == "" || privateExample(r, "team/secret") == "" {
			t.Errorf("%d: repository search results lost: %s", status, out)
		}
	}
}

func TestResearchRejectedOwnerTokenWarnsOnce(t *testing.T) {
	f := &fakeGitHub{}
	r, _ := f.research(t, map[string]string{"RESEARCH_GITHUB_PRIVATE_OWNERS": "gone=" + deadToken + ",mine=" + ownerToken})
	var warned []string
	for _, w := range r.Warnings {
		if strings.Contains(w, "for gone") {
			warned = append(warned, w)
		}
	}
	if !slices.Equal(warned, []string{"private search for gone: GitHub rejected the research token"}) {
		t.Errorf("warnings %q", r.Warnings)
	}
	// The other owner is still searched, and the rejected one is not again.
	if got := f.codeSearches(); !slices.Equal(got, []string{"event relay user:mine"}) {
		t.Errorf("code searches %q", got)
	}
}

func TestResearchCodeSearchReportsIncompleteResults(t *testing.T) {
	f := &fakeGitHub{incomplete: true}
	r, _ := f.research(t, map[string]string{"RESEARCH_GITHUB_PRIVATE_OWNERS": "mine=" + ownerToken})
	if !slices.Contains(r.Warnings, "GitHub reported incomplete code search results") {
		t.Fatalf("warnings %q", r.Warnings)
	}
}

// turns holds a group's search until the groups that come before it in order
// have had their answers to the same search. Only groups that run at the same
// time can be answered in an order other than their own.
func turns(t *testing.T, order []string) func(*http.Request) func() {
	t.Helper()
	answered := make(map[string]chan struct{})
	for _, token := range order {
		answered["/search/repositories "+token] = make(chan struct{})
		if token != deadToken {
			answered["/search/code "+token] = make(chan struct{})
		}
	}
	return func(req *http.Request) func() {
		token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		done := answered[req.URL.Path+" "+token]
		if done == nil {
			return func() {}
		}
		for _, earlier := range order[:slices.Index(order, token)] {
			before := answered[req.URL.Path+" "+earlier]
			if before == nil {
				continue
			}
			select {
			case <-before:
			case <-time.After(3 * time.Second): // ends a run that would deadlock
				t.Errorf("%s: the owner groups did not run at the same time", req.URL.Path)
				return func() {}
			}
		}
		return func() { close(done) }
	}
}

func TestResearchOwnerGroupsAreSearchedAtTheSameTime(t *testing.T) {
	env := map[string]string{
		"RESEARCH_GITHUB_PRIVATE_OWNERS": "gone=" + deadToken + ",mine=" + ownerToken + ",team=" + sharedToken,
	}
	var first string
	for _, order := range [][]string{{deadToken, ownerToken, sharedToken}, {sharedToken, ownerToken, deadToken}} {
		f := &fakeGitHub{incomplete: true, code: []fakeCodeHit{
			{repo: "mine/deep", path: "zz.go"}, {repo: "team/secret", path: "relay.go"},
		}}
		f.hold = turns(t, order)
		r, out := f.research(t, env)
		// No token leaves its group.
		f.authorization(t, func(req *http.Request) string {
			q := req.URL.Query().Get("q")
			switch {
			case req.URL.Host != "api.github.com":
				return ""
			case strings.Contains(q, "user:gone"):
				return deadToken
			case strings.Contains(q, "user:mine"), strings.HasPrefix(req.URL.Path, "/repos/mine/"):
				return ownerToken
			case strings.Contains(q, "user:team"), strings.HasPrefix(req.URL.Path, "/repos/team/"):
				return sharedToken
			}
			return ""
		})
		// A repository search comes before the code search of its group, and a
		// rejected token sends nothing more.
		sent := make(map[string][]string)
		for _, req := range f.requests {
			if token := req.Header.Get("Authorization"); token != "" && strings.HasPrefix(req.URL.Path, "/search/") {
				token = strings.TrimPrefix(token, "Bearer ")
				sent[token] = append(sent[token], strings.TrimPrefix(req.URL.Path, "/search/"))
			}
		}
		both := []string{"repositories", "code"}
		assert.Equal(t, map[string][]string{deadToken: {"repositories"}, ownerToken: both, sharedToken: both}, sent)
		var queried []string
		for _, q := range r.Queries {
			if _, owner, ok := strings.Cut(q, "user:"); ok {
				queried = append(queried, owner)
			}
		}
		assert.Equal(t, []string{"gone", "mine", "team", "mine", "team"}, queried)
		require.NotEmpty(t, r.PrivateExamples, out)
		if first == "" {
			first = out
		}
		assert.Equal(t, first, out, "the report depends on the order of the answers")
	}
}
