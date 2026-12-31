// Package forge defines the Forge interface and shared types for source-code
// hosting integrations (GitHub, GitLab, …).
//
// Concrete implementations: GitHubForge (github.go) and GitLabForge (gitlab.go).
package forge

import "context"

// ForgeKind identifies the type of a forge.
type ForgeKind int

const (
	// Unknown is returned when the forge type cannot be determined.
	Unknown ForgeKind = iota
	// GitHub represents github.com.
	GitHub
	// GitLab represents gitlab.com or a self-hosted GitLab instance.
	GitLab
)

// String returns the lowercase name of the forge kind.
func (k ForgeKind) String() string {
	switch k {
	case GitHub:
		return "github"
	case GitLab:
		return "gitlab"
	default:
		return "unknown"
	}
}

// RepoMeta contains key metadata about a repository.
// JSON tags are present so implementations can decode API responses directly
// into this type.
type RepoMeta struct {
	// FullName is the "owner/repo" slug.
	FullName string `json:"full_name"`

	// Description is the repository description.
	Description string `json:"description"`

	// DefaultBranch is the default branch name.
	DefaultBranch string `json:"default_branch"`

	// Language is the primary programming language.
	Language string `json:"language"`

	// Stars is the stargazer count.
	Stars int `json:"stargazers_count"`

	// Forks is the fork count.
	Forks int `json:"forks_count"`

	// CloneURL is the HTTPS clone URL.
	CloneURL string `json:"clone_url"`

	// Private indicates whether the repository is private.
	Private bool `json:"private"`

	// Visibility is "public", "private" or "internal" when GitHub reports it.
	Visibility string `json:"visibility,omitempty"`

	// Size is the approximate disk size in kilobytes.
	Size int `json:"size"`

	// PushedAt is the RFC 3339 timestamp of the last push (GitLab:
	// last_activity_at). Empty when the forge does not report it.
	PushedAt string `json:"pushed_at"`

	// PushedAtIsActivity is true when PushedAt is a last-activity timestamp
	// (it also moves on issues, merge requests and comments) rather than a
	// push time. Set by the forge that maps the field.
	PushedAtIsActivity bool `json:"-"`

	// Topics are the repository topics/tags.
	Topics []string `json:"topics"`

	// License is the repository-level label GitHub currently reports, not a file-level grant.
	License struct {
		SPDXID string `json:"spdx_id"`
	} `json:"license"`

	// Archived indicates whether the repository is archived (read-only).
	Archived bool `json:"archived"`
}

// CodeResult represents a single result from a code search.
type CodeResult struct {
	Name    string
	Path    string
	URL     string
	Repo    string
	Content string   // joined text-match fragments
	Matched []string // distinct matched terms reported by the search API
	// Engine identifies which search engine produced the result:
	// "github" or "sourcegraph".
	Engine string
	// Lines are the absolute 1-based line numbers of matches in the file,
	// reported by engines that know them (Sourcegraph).
	Lines []int
	// Commit is the blob/commit the match was found on (Sourcegraph).
	Commit string
	// Stars is the repository stargazer count (Sourcegraph).
	Stars int
	// Context is a window of ContextLines lines around the first match in the
	// full file, populated only when SearchCodeOptions.ContextLines > 0 and the
	// file fetch succeeds. ContextStart is its 1-based line number in the file.
	Context      string
	ContextStart int

	rawFrag string // unexported probe for locating the fragment inside the file
}

// CodeSearchResult is the full result of a code search.
type CodeSearchResult struct {
	Results []CodeResult
	Total   int
	// TotalKnown requires positive producer evidence for a total in this
	// result's scope. Old cache records default to false.
	TotalKnown bool
	Query      string
	Incomplete bool
}

// normalizeTotal preserves a numeric observed lower bound for records without
// positive count provenance, including JSON cached before TotalKnown existed.
func (r *CodeSearchResult) normalizeTotal() {
	if !r.TotalKnown || r.Total < len(r.Results) {
		r.TotalKnown = false
		r.Total = len(r.Results)
	}
}

// SearchCodeOptions holds optional server-side filters for code search.
type SearchCodeOptions struct {
	ExcludeRepos []string
	// ExcludePaths adds -path: qualifiers (e.g. "vendor", "docs").
	ExcludePaths   []string
	FileExtensions []string
	Language       string
	Sort           string
	Order          string
	MinStars       int
	MaxResults     int
	PerPage        int
	Page           int
	// MaxFragmentChars limits each text-match fragment. 0 means no limit.
	MaxFragmentChars int
	// MaxTotalChars limits the total joined content per result. 0 means no limit.
	MaxTotalChars int
	// ContextLines > 0 fetches the file around the first match for the top
	// ContextResults results and populates CodeResult.Context.
	ContextLines   int
	ContextResults int
	// Engine selects the search backend: "auto" (default) queries GitHub and
	// falls back to Sourcegraph when GitHub underfills or reports incomplete
	// results; "github" and "sourcegraph" force a single engine.
	Engine string
}

// IssueItem represents an issue or pull request from a forge search.
type IssueItem struct {
	Number    int
	Title     string
	URL       string
	State     string
	Author    string
	Labels    []string
	Body      string
	Comments  int
	CreatedAt string
	MergedAt  string
	Repo      string
}

// RepoSearchPage carries provider status even for an empty page.
type RepoSearchPage struct {
	Results    []RepoSearchResult
	Incomplete bool
}

// RepoSearchResult represents a repository returned by a forge search.
type RepoSearchResult struct {
	// PublicMeta is set only for repositories explicitly reported as
	// public by GitHub. Do not expose a second metadata record to clients.
	PublicMeta  *RepoMeta `json:"-"`
	Private     bool
	FullName    string
	Description string
	Stars       int
	Language    string
	Topics      []string
	Archived    bool
	HTMLURL     string
}

// Forge is the common interface that every forge implementation must satisfy.
type Forge interface {
	// Kind returns the ForgeKind for this implementation.
	Kind() ForgeKind

	// FetchRepoMeta returns metadata for the repository identified by slug
	// ("owner/repo" or a full URL).
	FetchRepoMeta(ctx context.Context, slug string) (*RepoMeta, error)

	// FetchREADME returns the raw README content for the repository.
	// Implementations should return an empty string (not an error) when no
	// README exists.
	FetchREADME(ctx context.Context, slug string) (string, error)

	// SearchCode searches for code matching query, optionally restricted to
	// the given repos ("owner/repo" slugs).
	SearchCode(ctx context.Context, query string, repos []string, opts ...SearchCodeOptions) (CodeSearchResult, error)

	// SearchIssues searches issues and pull requests matching query.
	SearchIssues(ctx context.Context, query string) ([]IssueItem, error)

	// SearchRepos searches for repositories matching query.
	// sort may be forge-specific (e.g. "stars", "forks", "updated") or empty
	// for relevance ordering.
	SearchRepos(ctx context.Context, query, sort string) (RepoSearchPage, error)
}
