package research

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/forge"
)

// barrier holds its callers until the expected number has arrived. The wait is
// bounded only so that a serial run fails instead of hanging.
type barrier struct {
	mu      sync.Mutex
	arrived int
	want    int
	open    chan struct{}
}

func newBarrier(want int) *barrier { return &barrier{want: want, open: make(chan struct{})} }

func (b *barrier) wait(t *testing.T, name string) {
	b.mu.Lock()
	if b.arrived++; b.arrived == b.want {
		close(b.open)
	}
	b.mu.Unlock()
	select {
	case <-b.open:
	case <-time.After(3 * time.Second):
		t.Errorf("%s did not run at the same time", name)
	}
}

// sideSource has public and private candidates. Its hooks may hold a request.
type sideSource struct {
	search, tree, file func(ctx context.Context, name string)
	mu                 sync.Mutex
	inFlight, most     int
}

func (s *sideSource) enter() func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight++
	s.most = max(s.most, s.inFlight)
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.inFlight--
	}
}

func hook(f func(context.Context, string), ctx context.Context, name string) {
	if f != nil {
		f(ctx, name)
	}
}

func repos(private bool, names ...string) (page forge.RepoSearchPage) {
	for _, name := range names {
		page.Results = append(page.Results, forge.RepoSearchResult{FullName: name, Private: private})
	}
	return page
}

func (s *sideSource) SearchRepos(ctx context.Context, query, _ string) (forge.RepoSearchPage, error) {
	defer s.enter()()
	phrase, _, _ := strings.Cut(query, " is:public")
	hook(s.search, ctx, phrase)
	return repos(false, "open/a", "open/b", "open/c"), ctx.Err()
}

func (s *sideSource) SearchPrivateRepos(ctx context.Context, query string, _ int) (forge.RepoSearchPage, error) {
	defer s.enter()()
	hook(s.search, ctx, "private")
	return repos(true, "mine/a", "mine/b", "mine/c"), ctx.Err()
}

func (s *sideSource) FetchRepoMeta(ctx context.Context, repo string) (*forge.RepoMeta, error) {
	defer s.enter()()
	meta := &forge.RepoMeta{FullName: repo, Visibility: "public"}
	if strings.HasPrefix(repo, "mine/") {
		meta.Private, meta.Visibility = true, "private"
	}
	return meta, ctx.Err()
}

func (s *sideSource) SourceTree(ctx context.Context, repo, _ string) (forge.SourceTree, error) {
	defer s.enter()()
	hook(s.tree, ctx, repo)
	tree := forge.SourceTree{Commit: strings.Repeat("a", 40)}
	for _, name := range []string{"relay.go", "event.go", "bus.go"} {
		tree.Files = append(tree.Files, forge.SourceFile{Path: name, Type: "blob", Mode: "100644", Size: 80})
	}
	return tree, ctx.Err()
}

func (s *sideSource) FileAtCommit(ctx context.Context, repo, _, file string) (string, error) {
	defer s.enter()()
	hook(s.file, ctx, repo)
	return "package lib\nfunc EventRelay() { _ = \"" + repo + file + "\" }\n", ctx.Err()
}

func (*sideSource) Authenticated() bool            { return true }
func (*sideSource) MayReadPrivate(string) bool     { return true }
func (*sideSource) PrivateOwnerGroups() [][]string { return [][]string{{"mine"}} }
func (*sideSource) ResearchNotes() []string        { return nil }
func (*sideSource) SharedCodeSearch() (bool, bool) { return false, false }

func (*sideSource) SearchPrivateCode(ctx context.Context, _ string, _ int) ([]forge.CodeHit, bool, error) {
	return nil, false, ctx.Err()
}

func (*sideSource) SearchPublicCode(ctx context.Context, _ string) ([]forge.CodeHit, bool, error) {
	return nil, false, ctx.Err()
}

func research(t *testing.T, q GitHubQuery, source githubSource) *GitHubReport {
	t.Helper()
	r, err := GitHubReuse(t.Context(), Input{}, q, source)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCandidatesAreInspectedAtTheSameTime(t *testing.T) {
	t.Parallel()
	trees := newBarrier(3)
	source := &sideSource{tree: func(context.Context, string) { trees.wait(t, "the candidates") }}
	r := research(t, GitHubQuery{Query: "event relay", Repos: []string{"open/c", "open/a", "open/b"}}, source)
	if got := projectNames(r); !slices.Equal(got, []string{"open/c", "open/a", "open/b"}) {
		t.Fatalf("projects = %v", got)
	}
}

func TestIndependentSearchesRunAtTheSameTime(t *testing.T) {
	t.Parallel()
	// A description phrase and the private search, then the two model phrases.
	first, model := newBarrier(2), newBarrier(2)
	source := &sideSource{search: func(_ context.Context, phrase string) {
		if phrase == "message bus" || phrase == "pubsub" {
			model.wait(t, "the model phrases")
			return
		}
		first.wait(t, "the description phrase and the private search")
	}}
	research(t, GitHubQuery{Query: "merge sorted windows", Phrases: answer(`["message bus", "pubsub"]`)}, source)
}

func TestPublicCandidatesDoNotWaitForPrivateOnes(t *testing.T) {
	t.Parallel()
	read := make(chan struct{})
	var once sync.Once
	source := &sideSource{
		search: func(_ context.Context, phrase string) {
			if phrase != "private" {
				return
			}
			select {
			case <-read:
			case <-time.After(3 * time.Second):
				t.Error("no public file was read while the private search ran")
			}
		},
		file: func(_ context.Context, repo string) {
			if strings.HasPrefix(repo, "open/") {
				once.Do(func() { close(read) })
			}
		},
	}
	r := research(t, GitHubQuery{Query: "event relay"}, source)
	if len(r.Projects) != 6 || len(r.PrivateExamples) == 0 {
		t.Fatalf("report = %+v", r)
	}
}

// The side that answers last must not change the report.
func TestReportDoesNotDependOnTheOrderOfAnswers(t *testing.T) {
	t.Parallel()
	var reports []string
	for _, last := range []string{"open/", "mine/"} {
		gate := make(chan struct{})
		var mu sync.Mutex
		done := 0
		source := &sideSource{tree: func(_ context.Context, repo string) {
			if strings.HasPrefix(repo, last) {
				select {
				case <-gate:
				case <-time.After(3 * time.Second):
					t.Error("the other side did not finish first")
				}
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if done++; done == 3 {
				close(gate)
			}
		}}
		out, err := json.Marshal(research(t, GitHubQuery{Query: "event relay"}, source))
		if err != nil {
			t.Fatal(err)
		}
		reports = append(reports, string(out))
		if source.most > 2*requestsPerSide {
			t.Errorf("%d requests at once", source.most)
		}
	}
	if reports[0] != reports[1] {
		t.Fatalf("reports differ:\n%s\n%s", reports[0], reports[1])
	}
}

func TestRequestsOfOneSideAreBounded(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	full := newBarrier(requestsPerSide)
	source := &sideSource{tree: func(context.Context, string) {
		full.wait(t, "the slots")
		<-release
	}}
	limited := limit(source)
	var running sync.WaitGroup
	for range 3 * requestsPerSide {
		running.Add(1)
		go func() {
			defer running.Done()
			_, _ = limited.SourceTree(t.Context(), "open/a", "")
		}()
	}
	<-full.open
	// A request that finds no slot gives up with its context.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := limited.SourceTree(ctx, "open/b", ""); err == nil {
		t.Error("a request ran without a slot")
	}
	close(release)
	running.Wait()
	if source.most != requestsPerSide {
		t.Fatalf("%d requests at once, want %d", source.most, requestsPerSide)
	}
}

// A candidate that the budget ends before is listed, never dropped.
func TestCandidatesCutByTheBudgetAreReported(t *testing.T) {
	t.Parallel()
	source := &sideSource{tree: func(ctx context.Context, repo string) {
		if repo != "open/a" {
			<-ctx.Done()
		}
	}}
	q := GitHubQuery{Query: "event relay", Repos: []string{"open/a", "open/b", "open/c"}, timeLimit: 200 * time.Millisecond}
	r := research(t, q, source)
	if got := projectNames(r); !slices.Equal(got, []string{"open/a", "open/b", "open/c"}) {
		t.Fatalf("projects = %v", got)
	}
	const cut = "not inspected: GitHub did not answer within the time budget"
	// The candidates that did answer are still read.
	if r.Projects[1].Issue != cut || r.Projects[2].Issue != cut || r.Projects[0].Files != 3 || len(r.Examples) == 0 {
		t.Fatalf("report = %+v %q", r.Projects, r.Warnings)
	}
}

type partialBatchSource struct {
	sideSource
	calls atomic.Int32
}

func (s *partialBatchSource) FileAtCommit(ctx context.Context, repo, _, file string) (string, error) {
	if s.calls.Add(1) == 1 {
		return "package lib\nfunc EventRelay() { _ = \"first\" }\n", nil
	}
	<-ctx.Done()
	return "", ctx.Err()
}

func TestTimeoutKeepsFilesAlreadyReadInTheBatch(t *testing.T) {
	t.Parallel()
	source := &partialBatchSource{}
	q := GitHubQuery{Query: "event relay", Repos: []string{"open/a"}, timeLimit: 100 * time.Millisecond}
	r := research(t, q, source)
	project := r.Projects[0]
	if project.Files != 1 || len(r.Examples) != 1 || !project.Truncated ||
		!slices.Contains(r.Warnings, "GitHub time budget exhausted") {
		t.Fatalf("an arrived file was dropped with the unfinished batch: %+v %+v", project, r.Examples)
	}
}

// A candidate that the budget ends while it is read says how much was read.
func TestACandidateCutWhileReadSaysSo(t *testing.T) {
	t.Parallel()
	source := &sideSource{file: func(ctx context.Context, _ string) { <-ctx.Done() }}
	q := GitHubQuery{Query: "event relay", Repos: []string{"open/a"}, timeLimit: 100 * time.Millisecond}
	r := research(t, q, source)
	if r.Projects[0].Issue != "time budget ended: not found in 0 of 3 eligible files" || !r.Projects[0].Truncated ||
		!slices.Contains(r.Warnings, "GitHub time budget exhausted") {
		t.Fatalf("report = %+v %q", r.Projects, r.Warnings)
	}
}
