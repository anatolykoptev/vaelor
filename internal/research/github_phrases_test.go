package research

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/forge"
)

// phraseGitHub answers each search by the first matching phrase and serves
// one Go source file from any repository.
type phraseGitHub struct {
	mu      sync.Mutex
	hits    map[string][]forge.RepoSearchResult
	queries []string
}

func (s *phraseGitHub) SearchRepos(_ context.Context, q, _ string) (forge.RepoSearchPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queries = append(s.queries, q)
	phrase, _, _ := strings.Cut(q, " is:public")
	return forge.RepoSearchPage{Results: s.hits[phrase]}, nil
}

func (*phraseGitHub) FetchRepoMeta(_ context.Context, repo string) (*forge.RepoMeta, error) {
	return &forge.RepoMeta{FullName: repo}, nil
}

func (*phraseGitHub) SourceTree(context.Context, string, string) (forge.SourceTree, error) {
	return forge.SourceTree{Commit: strings.Repeat("c", 40), Files: []forge.SourceFile{
		{Path: "compress.go", Size: 100, Mode: "100644", Type: "blob"},
	}}, nil
}

func (*phraseGitHub) FileAtCommit(context.Context, string, string, string) (string, error) {
	return "package squeeze\n\nfunc ImageCompression(image []byte) []byte { return image }\n", nil
}

func answer(raw string) PhraseSource {
	return func(context.Context, string) (string, error) { return raw, nil }
}

func projectNames(r *GitHubReport) []string {
	var names []string
	for _, p := range r.Projects {
		names = append(names, p.Repo)
	}
	return names
}

func TestModelPhrasesReceiveOnlyThePublicPhrase(t *testing.T) {
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body.Store(r.URL.Path + " " + string(data))
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"[\"window merge\"]"}}]}`)
	}))
	defer srv.Close()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "secretfile.go"), []byte("package p\nfunc PrivateWindow() int { return 3 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &phraseGitHub{}
	public := GitHubQuery{Query: "merge sorted windows", Language: "go", Symbol: "HiddenSymbol", Phrases: NewPhraseSource(srv.URL+"/v1", "", "small")}
	r, err := GitHubReuse(t.Context(), Input{Root: root, Query: "PrivateWindow", Language: "go"}, public, s)
	if err != nil {
		t.Fatal(err)
	}
	sent, _ := body.Load().(string)
	if !strings.HasPrefix(sent, "/v1/chat/completions ") || !strings.Contains(sent, "Task: merge sorted windows") {
		t.Fatalf("public phrase did not reach the model: %q", sent)
	}
	for _, private := range []string{"PrivateWindow", "HiddenSymbol", "secretfile", root} {
		if strings.Contains(sent, private) {
			t.Errorf("%q reached the model", private)
		}
	}
	if !slices.Equal(r.ModelQueries, []string{"window merge is:public archived:false fork:false language:go"}) {
		t.Fatalf("model phrase not searched: %v", r.Queries)
	}
}

func TestModelPhrasesFollowTheExistingOnes(t *testing.T) {
	t.Parallel()
	public := GitHubQuery{Query: "merge sorted windows"}
	without := &phraseGitHub{}
	before, err := GitHubReuse(t.Context(), Input{}, public, without)
	if err != nil {
		t.Fatal(err)
	}
	with := &phraseGitHub{}
	public.Phrases = answer(`["Merge Sorted", "interval tree", "k-way merge", "heap merge"]`)
	r, err := GitHubReuse(t.Context(), Input{}, public, with)
	if err != nil {
		t.Fatal(err)
	}
	// "Merge Sorted" repeats an existing phrase. Only two more are added.
	want := append(slices.Clone(before.Queries),
		"interval tree is:public archived:false fork:false", "k-way merge is:public archived:false fork:false")
	// The model phrases are sent together, so their requests have no order.
	sent := with.queries
	if len(sent) == len(want) {
		slices.Sort(sent[2:])
	}
	if len(before.Queries) != 2 || !slices.Equal(sent, want) || !slices.Equal(r.Queries, want) ||
		!slices.Equal(r.ModelQueries, want[2:]) {
		t.Fatalf("queries = %v, model = %v", with.queries, r.ModelQueries)
	}
}

func TestNamedRepositoriesNeverAskTheModel(t *testing.T) {
	t.Parallel()
	public := GitHubQuery{Query: "merge sorted windows", Repos: []string{"demo/lib"}, Phrases: func(context.Context, string) (string, error) {
		t.Error("model asked for named repositories")
		return "", nil
	}}
	if _, err := GitHubReuse(t.Context(), Input{}, public, &phraseGitHub{}); err != nil {
		t.Fatal(err)
	}
}

func TestModelPhraseFailureKeepsTheSearchAndWarnsOnce(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		source  PhraseSource
		warning string
	}{
		"timeout": {func(context.Context, string) (string, error) { return "", context.DeadlineExceeded }, "model search phrases skipped: the model timed out"},
		"error":   {func(context.Context, string) (string, error) { return "", errors.New("http://10.0.0.1 refused") }, "model search phrases skipped: the model is unavailable"},
		"prose":   {answer("Sure! Try an image library."), "model search phrases skipped: the answer was unusable"},
		"filters": {answer(`["language:rust", "\"quoted\""]`), "model search phrases skipped: the answer was unusable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &phraseGitHub{}
			r, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "merge sorted windows", Phrases: c.source}, s)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"no public repositories matched the search", c.warning}
			if len(s.queries) != 2 || len(r.ModelQueries) != 0 || !slices.Equal(r.Warnings, want) {
				t.Fatalf("queries = %v, warnings = %v", s.queries, r.Warnings)
			}
		})
	}
}

func TestPhraseSourceAsksOnce(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	if _, err := NewPhraseSource(srv.URL, "", "small")(t.Context(), "public"); err == nil || calls.Load() != 1 {
		t.Fatalf("err = %v after %d calls", err, calls.Load())
	}
	if NewPhraseSource("", "key", "small") != nil || NewPhraseSource(srv.URL, "key", "") != nil {
		t.Fatal("model phrases are on without a base URL and a model")
	}
}

// A description in another script shares no word with a project or its
// source. The model phrase has to carry both rankings.
func TestModelPhraseRanksProjectsAndExamples(t *testing.T) {
	t.Parallel()
	noise := []forge.RepoSearchResult{{FullName: "demo/one"}, {FullName: "demo/two"}, {FullName: "demo/three"}}
	s := &phraseGitHub{hits: map[string][]forge.RepoSearchResult{
		"сжимать картинки":  noise,
		"image compression": {{FullName: "demo/noise"}, {FullName: "demo/squeeze", Description: "Compression for any image"}},
	}}
	r, err := GitHubReuse(t.Context(), Input{}, GitHubQuery{Query: "сжимать картинки", Phrases: answer(`["image compression"]`)}, s)
	if err != nil {
		t.Fatal(err)
	}
	if names := projectNames(r); !slices.Contains(names, "demo/squeeze") {
		t.Fatalf("project found by the model phrase was not inspected: %v", names)
	}
	if len(r.Examples) == 0 || !strings.HasSuffix(r.Examples[0].Implementation.Symbol, "ImageCompression") {
		t.Fatalf("no example ranked by the model phrase: %+v", r.Examples)
	}
}

func TestParsePhrasesAcceptsOnlyPlainPhrases(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string][]string{
		"```json\n[\"Rate Limiting\", \"rate limiting\", \"c++ parser\", \"c#\", \".net-core\"]\n```":                              {"rate limiting", "c++ parser", "c#", ".net-core"},
		`["is:private", "a user:someone", "\"exact\"", "x NOT", "-exclude me", "one two three four five", "", "42", "a/b", "(x)"]`: {"x not"},
		`["` + strings.Repeat("a", 41) + `", null, "ok"]`:                                                                          {"ok"},
		`["ok", 3]`:                nil,
		`{"phrases": ["ok"]}`:      nil,
		`[["ok"]]`:                 nil,
		`I cannot help with that.`: nil,
	} {
		if got := parsePhrases(raw); !slices.Equal(got, want) {
			t.Errorf("parsePhrases(%q) = %q, want %q", raw, got, want)
		}
	}
}

type limitedGitHub struct {
	phraseGitHub
	allowed int
}

func (s *limitedGitHub) SearchRepos(ctx context.Context, q, sort string) (forge.RepoSearchPage, error) {
	s.mu.Lock()
	limited := len(s.queries) >= s.allowed
	if limited {
		s.queries = append(s.queries, q)
	}
	s.mu.Unlock()
	if limited {
		return forge.RepoSearchPage{}, forge.NewGitHubAPIError(http.StatusForbidden, "limit")
	}
	return s.phraseGitHub.SearchRepos(ctx, q, sort)
}

// The model searches come last, so they cannot take the budget of the
// phrases from the description, and a limit keeps what was already found.
func TestSearchLimitKeepsEarlierResultsAndStops(t *testing.T) {
	t.Parallel()
	// The two model phrases are sent together, after the description.
	for allowed, sent := range map[int]int{1: 2, 2: 4} {
		s := &limitedGitHub{allowed: allowed, phraseGitHub: phraseGitHub{hits: map[string][]forge.RepoSearchResult{
			"merge sorted windows": {{FullName: "demo/found"}},
		}}}
		public := GitHubQuery{Query: "merge sorted windows", Phrases: answer(`["interval tree", "heap merge"]`)}
		r, err := GitHubReuse(t.Context(), Input{}, public, s)
		if err != nil {
			t.Fatal(err)
		}
		if len(s.queries) != sent || !slices.Equal(projectNames(r), []string{"demo/found"}) ||
			!slices.Contains(r.Warnings, "repository search: GitHub rate or access limit") {
			t.Fatalf("allowed %d: queries = %v, projects = %v, warnings = %v", allowed, s.queries, projectNames(r), r.Warnings)
		}
	}
}

// A source that ignores its context must not hold discovery or read as an
// unusable answer.
func TestStuckModelIsReportedAsATimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	phrases, warning := askPhrases(ctx, func(context.Context, string) (string, error) {
		<-release
		return "", nil
	}, "public")()
	if phrases != nil || warning != "model search phrases skipped: the model timed out" {
		t.Fatalf("phrases = %v, warning = %q", phrases, warning)
	}
}

// A reasoning model can spend the whole token budget and answer 200 with no
// content. That is an unusable answer, not an unavailable model.
func TestEmptyModelAnswerIsUnusableNotUnavailable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`)
	}))
	defer srv.Close()
	_, warning := askPhrases(t.Context(), NewPhraseSource(srv.URL, "", "small"), "public")()
	if warning != "model search phrases skipped: the answer was unusable (empty, check that model reasoning is off)" {
		t.Fatalf("warning = %q", warning)
	}
}

func TestModelRequestHasAFiveSecondCeiling(t *testing.T) {
	t.Parallel()
	askPhrases(t.Context(), func(ctx context.Context, _ string) (string, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 5*time.Second {
			t.Errorf("model request deadline = %v, set %v", time.Until(deadline), ok)
		}
		return `["ok"]`, nil
	}, "public")()
}
