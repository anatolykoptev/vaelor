package research

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"golang.org/x/sync/errgroup"
)

const (
	// GitHubReuseMode identifies the public research response and its errors.
	GitHubReuseMode = "github_reuse"
	callByName      = "call_by_name"
	// ViaCallerByName requires keeping both references in a compact response.
	ViaCallerByName = "via_caller_by_name"
	githubMaxRepos  = 3
	githubTimeout   = 30 * time.Second
)

// GitHubQuery is the entire outbound search input. The checkout, local
// symbol, task text and local code are never inputs to repository discovery.
// The optional Phrases model receives Query alone.
type GitHubQuery struct {
	Query    string
	Language string
	Repos    []string
	Symbol   string
	Path     string
	Limit    int
	Phrases  PhraseSource
	// SkipPrivate leaves the private owners out of this request.
	SkipPrivate bool
	// Tests shorten codeSearchTimeout and privateSearchTimeout with these.
	codeSearchLimit, privateSearchLimit, timeLimit time.Duration
}

type githubSource interface {
	SearchRepos(context.Context, string, string) (forge.RepoSearchPage, error)
	FetchRepoMeta(context.Context, string) (*forge.RepoMeta, error)
	SourceTree(context.Context, string, string) (forge.SourceTree, error)
	FileAtCommit(context.Context, string, string, string) (string, error)
}

type GitHubReport struct {
	linkQuery reuseQuery
	Mode      string       `json:"mode"`
	Local     []LocalMatch `json:"local"`
	Queries   []string     `json:"queries,omitempty"`
	// ModelQueries lists the entries of Queries that a model suggested.
	ModelQueries []string      `json:"model_queries,omitempty"`
	Projects     []ProjectScan `json:"projects"`
	Examples     []Example     `json:"examples"`
	// PrivateExamples come from private repositories and are ranked apart.
	PrivateExamples []Example `json:"private_examples,omitempty"`
	Warnings        []string  `json:"warnings,omitempty"`
	Truncated       bool      `json:"truncated,omitempty"`
	found           map[string][]Finding
}

// Finding is a phrase whose search returned a project.
type Finding struct {
	Phrase string `json:"phrase"`
	// Model marks a phrase that a model suggested.
	Model bool `json:"model,omitempty"`
	// Code marks a search of the code. Other searches match repositories.
	Code bool `json:"code,omitempty"`
}

func (out *GitHubReport) note(repo string, f Finding) {
	key := strings.ToLower(repo)
	if out.found == nil {
		out.found = make(map[string][]Finding)
	}
	if !slices.Contains(out.found[key], f) {
		out.found[key] = append(out.found[key], f)
	}
}

type LocalMatch struct {
	File      string `json:"file"`
	Line      int    `json:"line"`
	Symbol    string `json:"symbol"`
	Why       string `json:"why"`
	Caller    string `json:"caller,omitempty"`
	Test      string `json:"test_candidate,omitempty"`
	TestLink  string `json:"test_evidence,omitempty"`
	Language  string `json:"language,omitempty"`
	source    sourceIdentity
	named     bool
	scoped    bool
	callNames map[string]parser.CallSite
}

type ProjectScan struct {
	Repo      string `json:"repo"`
	Commit    string `json:"commit,omitempty"`
	License   string `json:"license,omitempty"`
	PushedAt  string `json:"pushed_at,omitempty"`
	Files     int    `json:"files_read"`
	Eligible  int    `json:"eligible"`
	Failed    int    `json:"failed,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Issue     string `json:"issue,omitempty"`
	// Private marks a repository that must not be copied into public work.
	Private bool `json:"private,omitempty"`
	// FoundBy lists the searches that returned the project. It is empty for
	// a named repository that no code search matched.
	FoundBy []Finding `json:"found_by,omitempty"`
}

// Example describes one implementation. References are syntax evidence,
// never a claim that a test passed or exercised that code at runtime.
type Example struct {
	Repo           string   `json:"repo"`
	Private        bool     `json:"private,omitempty"`
	Implementation Citation `json:"implementation"`
	Signature      string   `json:"signature,omitempty"`
	Why            string   `json:"why"`
	Calls          []string `json:"calls,omitempty"`

	CallsToInspect []Citation `json:"calls_to_inspect,omitempty"`
	callSites      []parser.CallSite
	Caller         *Citation   `json:"caller,omitempty"`
	Test           *Citation   `json:"test,omitempty"`
	RelatedTest    *Citation   `json:"related_test,omitempty"`
	CompareWith    string      `json:"compare_with,omitempty"`
	LinkBasis      string      `json:"link_basis,omitempty"`
	SharedTerms    []string    `json:"shared_terms,omitempty"`
	SharedCalls    []CallMatch `json:"shared_calls,omitempty"`
	Action         string      `json:"action"`
	Limitations    []string    `json:"limitations,omitempty"`
	NextCheck      string      `json:"next_check,omitempty"`
	score          float64
	namedAction    bool
	oppositeAction bool
	source         sourceIdentity
}

type Citation struct {
	Symbol   string `json:"symbol"`
	URL      string `json:"url"`
	Evidence string `json:"evidence,omitempty"`
}

type githubTarget struct {
	repo, pin string
	public    *forge.RepoMeta
	matched   []string // files of a private repository that code search matched
}

func (q *GitHubQuery) validate() ([]githubTarget, error) {
	q.Query = strings.TrimSpace(q.Query)
	q.Symbol = strings.TrimSpace(q.Symbol)
	q.Language = strings.ToLower(strings.TrimSpace(q.Language))
	if q.Limit == 0 {
		q.Limit = githubMaxRepos
	}
	switch {
	case q.Query == "" || len(q.Query) > 240 || strings.ContainsAny(q.Query, "\r\n\x00"):
		return nil, errors.New("github_query requires a short, public search phrase")
	case q.Path != "" && !q.validPath():
		return nil, errors.New("github_path needs one public repository and one relative source file")
	case len(q.Symbol) > 120 || strings.ContainsAny(q.Symbol, "\r\n\x00"):
		return nil, errors.New("invalid github_symbol")
	case q.Language != "" && !slices.Contains(parser.SupportedLanguages(), q.Language):
		return nil, errors.New("unsupported github_language")
	case len(q.Repos) > githubMaxRepos || q.Limit < 1 || q.Limit > githubMaxRepos:
		return nil, errors.New("select at most three GitHub repositories and one to three examples")
	}
	return parseTargets(q.Repos)
}

func (q GitHubQuery) validPath() bool {
	const maxPathBytes = 1024
	return len(q.Repos) == 1 && len(q.Path) <= maxPathBytes && fs.ValidPath(q.Path) &&
		q.Path != "." && !strings.ContainsAny(q.Path, "\\\r\n\x00") && !sampleTestFile(q.Path)
}

func parseTargets(repos []string) ([]githubTarget, error) {
	var targets []githubTarget
	for _, raw := range repos {
		name, sha, pinned := strings.Cut(raw, "@")
		slug, err := forge.NormalizeGitHubRepo(name)
		if err != nil || slug != name || !fs.ValidPath(name) || (pinned && !forge.IsCommitSHA(sha)) {
			return nil, errors.New("use owner/repo optionally followed by @ and a full commit SHA")
		}
		for _, t := range targets {
			if strings.EqualFold(t.repo, slug) {
				return nil, errors.New("duplicate GitHub repository")
			}
		}
		targets = append(targets, githubTarget{repo: slug, pin: strings.ToLower(sha)})
	}
	return targets, nil
}

// GitHubReuse compares local candidates with a bounded sample of public
// implementations. External files are parsed from memory and never executed.
func GitHubReuse(ctx context.Context, local Input, public GitHubQuery, client githubSource) (*GitHubReport, error) {
	targets, err := public.validate()
	if err != nil {
		return nil, err
	}
	out := &GitHubReport{Local: []LocalMatch{}, Projects: []ProjectScan{}, Examples: []Example{}}
	if local != (Input{}) {
		local.githubComparison = true
		out, err = LocalReuseReport(ctx, local)
		if err != nil {
			return nil, err
		}
	}
	out.Mode = GitHubReuseMode
	localWarnings := len(out.Warnings)
	if access, ok := client.(researchClient); ok && public.SkipPrivate {
		client = publicOnlySource{client, access}
	}
	external, cancel := context.WithTimeout(ctx, cmp.Or(public.timeLimit, githubTimeout))
	defer cancel()
	if public.SkipPrivate {
		external = forge.WithoutPrivateResearchTokens(external)
	}
	var suggested func() ([]string, string)
	if len(targets) == 0 {
		suggested = askPhrases(external, public.Phrases, public.Query)
		public.Query = taskVocabulary(public.Query)
	}
	public, modelWarning := out.research(external, public, client, targets, suggested)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if external.Err() != nil {
		out.Warnings = append(out.Warnings, "GitHub time budget exhausted")
	}
	// The local description can disambiguate a link only after all public
	// requests have finished. It must never affect a request to the forge.
	out.linkQuery = parseReuseQuery(public.Query + " " + local.Query)
	out.linkQuery.joined = joinedTerms(public.Query, local.Query)
	out.preferLocalScope(local.Query)
	out.selectApart(public, local == (Input{}))
	switch {
	case len(out.Projects) == 0:
		if len(out.Warnings) == localWarnings {
			out.Warnings = append(out.Warnings, "no public repositories matched the search")
		}
	case len(out.Examples)+len(out.PrivateExamples) == 0:
		var read, eligible int
		for _, p := range out.Projects {
			read, eligible = read+p.Files, eligible+p.Eligible
		}
		out.Warnings = append(out.Warnings, "no implementation verified: "+missCount(read, eligible))
	}
	if modelWarning != "" {
		out.Warnings = append(out.Warnings, modelWarning)
	}
	if access, ok := client.(researchClient); ok {
		out.Warnings = append(out.Warnings, access.ResearchNotes()...)
	}
	return out, nil
}

// LocalReuseReport builds the local side of a comparison without
// creating a forge client or sending any search terms off the host.
func LocalReuseReport(ctx context.Context, local Input) (*GitHubReport, error) {
	if local.Root == "" || strings.TrimSpace(local.Query) == "" {
		return nil, errors.New("a local root and query are required")
	}
	local.StaticCalls, local.IncludeTests = true, true
	local.localComparison = true
	limits := local.LocalReadLimits
	result, data, err := runReuseSearch(ctx, local, Deps{AnalyzeDeps: analyze.Deps{
		MaxFileBytes: limits.MaxFileBytes,
		MaxRepoBytes: limits.MaxRepoBytes,
	}})
	if err != nil {
		return nil, err
	}
	out := &GitHubReport{Mode: "local_history", Projects: []ProjectScan{}, Examples: []Example{}, Warnings: result.Warnings}
	out.Local = localMatches(result.Reuse, strings.TrimSpace(local.Query), data)
	if !local.githubComparison {
		out.Local = out.Local[:min(len(out.Local), githubMaxRepos)]
	}
	if len(out.Local) == 0 {
		out.Warnings = append(out.Warnings, "no strong local match in scope")
	}
	return out, nil
}

func literalTarget(query string, s *parser.Symbol) bool {
	if query == s.Name || (s.Receiver != "" && query == qualifiedName(s.Receiver, s.Name)) {
		return true
	}
	if s.Language != "rust" || s.Receiver == "" {
		return false
	}
	// Shorthand can match several impls. Keep every literal candidate so
	// Keep ambiguous local targets visible until the comparison can evaluate them.
	owner, ok := strings.CutSuffix(query, "::"+s.Name)
	return ok && owner != "" && (owner == s.Receiver || owner == parser.RustImplType(s.Receiver))
}

// A short identifier can be a stopword, and test helpers can fill all
// ranked slots. Keep exact declarations from the same parse ahead of the
// cap so an ambiguous name cannot silently become a unique history target.
func preferLiteralTargets(query string, entries, ranked []*reuseEntry) []*reuseEntry {
	var exact []*reuseEntry
	for _, e := range entries {
		if literalTarget(query, e.sym) && callable(e.sym) && !sampleTestFile(e.rel) && !e.sym.HasTestAttribute() {
			exact = append(exact, e)
		}
	}
	if len(exact) == 0 {
		return ranked
	}
	sortReuse(exact, func(e *reuseEntry) float64 { return e.score })
	for _, e := range ranked {
		if !literalTarget(query, e.sym) {
			exact = append(exact, e)
		}
	}
	return exact
}

// Include test files in the same local parse for caller evidence, never
// as implementations to reuse. Do not open another checkout or run a test.
func localMatches(candidates []ReuseCandidate, query string, data *analyze.ResearchData) []LocalMatch {
	matches := []LocalMatch{}
	parsed := parseReuseQuery(query)
	for _, c := range candidates {
		if sampleTestFile(c.File) || !callable(c.Symbol) || c.Symbol.HasTestAttribute() {
			continue
		}
		target := LocalMatch{
			File: c.File, Line: c.Line, Symbol: qualifiedName(c.Receiver, c.Name),
			Why: c.Reason, Language: c.Symbol.Language, source: identity(c.Symbol), named: literalTarget(query, c.Symbol),
		}
		target.callNames = make(map[string]parser.CallSite)
		for _, call := range directSites(data, c.File, c.Symbol) {
			target.callNames[call.Name] = call
		}
		target.linkLocalCalls(c.Callers, data, parsed)
		matches = append(matches, target)
	}
	return matches
}

func qualifiedName(receiver, name string) string {
	if receiver != "" {
		return receiver + "." + name
	}
	return name
}

// discover runs the phrases taken from the description first and unchanged,
// then at most two distinct model phrases. It returns the public candidates,
// the added phrases and a warning when the model could not help.
func (out *GitHubReport) discover(ctx context.Context, q GitHubQuery, client githubSource, suggested func() ([]string, string)) ([]githubTarget, []string, string) {
	var ranked [][]forge.RepoSearchResult
	var searched []string
	limited := false
	// GitHub reads some punctuation as search syntax ("repo:o/n", "@o/n") and
	// answers differently when the token can see the repository. Only plain
	// text is searched with a token or in private.
	plain := plainText(q.Query)
	searchCtx := ctx
	if !plain {
		searchCtx = forge.WithoutResearchToken(ctx)
	}
	// search sends the phrases of one batch at the same time and takes their
	// answers in the order of the phrases.
	search := func(model bool, phrases ...string) {
		queries := make([]string, len(phrases))
		pages := make([]forge.RepoSearchPage, len(phrases))
		errs := make([]error, len(phrases))
		var running errgroup.Group
		for i, phrase := range phrases {
			searched = append(searched, strings.TrimSuffix(phrase, " in:readme"))
			queries[i] = phrase + " is:public archived:false fork:false"
			if q.Language != "" {
				queries[i] += " language:" + q.Language
			}
			out.Queries = append(out.Queries, queries[i])
			if model {
				out.ModelQueries = append(out.ModelQueries, queries[i])
			}
			running.Go(func() error {
				pages[i], errs[i] = client.SearchRepos(searchCtx, queries[i], "")
				return nil
			})
		}
		_ = running.Wait()
		for i, phrase := range phrases {
			if err := errs[i]; err != nil {
				out.warnOnce("repository search: " + sourceIssue(err))
				limited = limited || forge.IsGitHubAccessLimited(err) || rejectedToken(err)
				continue
			}
			if pages[i].Incomplete {
				out.warnOnce("GitHub reported incomplete repository search results")
			}
			// A token can see private repositories. None of them may enter here.
			results := slices.DeleteFunc(slices.Clone(pages[i].Results), func(r forge.RepoSearchResult) bool { return r.Private })
			for _, r := range results {
				out.note(r.FullName, Finding{Phrase: strings.TrimSuffix(phrase, " in:readme"), Model: model})
			}
			ranked = append(ranked, results)
		}
	}
	access, _ := client.(researchClient)
	if access != nil && !plain && len(access.PrivateOwnerGroups()) > 0 {
		out.Warnings = append(out.Warnings, notPlainWarning)
	}
	queries := discoveryPhrases(q.Query)
	// The second phrase waits for the first: its results can change it, and a
	// limited search is not repeated.
	for i, phrase := range queries {
		if ctx.Err() != nil || limited {
			break
		}
		if i == 1 && len(ranked) != 0 {
			phrase = followupPhrase(queries[0], phrase, ranked[0])
		}
		search(false, phrase)
	}
	// The model searches come last, so they cannot take the search limit from
	// the phrases of the description.
	var added []string
	var warning string
	if !limited {
		var phrases []string
		phrases, warning = suggested()
		for _, phrase := range phrases {
			if len(added) < maxModelPhrases && !slices.ContainsFunc(searched, func(s string) bool { return strings.EqualFold(s, phrase) }) {
				added = append(added, phrase)
			}
		}
		if ctx.Err() != nil {
			added = nil
		}
		search(true, added...)
	}
	if len(queries) == 0 && len(added) == 0 {
		out.Warnings = append(out.Warnings, "no searchable public terms, describe the operation or technology")
		return nil, nil, warning
	}
	query, suggestedQueries := rankingQueries(q.Query, added)
	return mergeTargets(ranked, query, suggestedQueries...), added, warning
}

// rankingQueries are what candidate repositories are ranked against.
func rankingQueries(description string, model []string) (reuseQuery, []reuseQuery) {
	query := parseReuseQuery(description)
	query.joined = joinedTerms(description)
	suggested := make([]reuseQuery, len(model))
	for i, phrase := range model {
		suggested[i] = parseReuseQuery(phrase)
		suggested[i].joined = joinedTerms(phrase)
	}
	return query, suggested
}

func sourceIssue(err error) string {
	if rejectedToken(err) {
		return "GitHub rejected the research token"
	}
	// A known status decides alone: a repository name can contain "403".
	if status, ok := forge.GitHubStatus(err); ok && status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return "GitHub source unavailable"
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "request timed out or cancelled"
	}
	if forge.IsGitHubAccessLimited(err) || strings.Contains(err.Error(), "rate limit") || strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "429") {
		return "GitHub rate or access limit"
	}
	return "GitHub source unavailable"
}

func shortText(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}
