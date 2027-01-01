package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// MaxResearchOwners bounds the private searches one research request can add.
const MaxResearchOwners = 5

// ResearchOwner is one GitHub user or organisation whose private repositories
// research may read. Token is empty when the shared research token serves it.
type ResearchOwner struct{ Login, Token string }

var githubLogin = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

// ParseResearchOwners reads "owner,owner=token". An error names the position
// of the bad entry and never its content, which may hold a token.
func ParseResearchOwners(list string) ([]ResearchOwner, error) {
	var owners []ResearchOwner
	seen := make(map[string]bool)
	for i, entry := range strings.Split(list, ",") {
		if entry = strings.TrimSpace(entry); entry == "" {
			continue
		}
		login, token, own := strings.Cut(entry, "=")
		login, token = strings.TrimSpace(login), strings.TrimSpace(token)
		badToken := own && (token == "" || strings.ContainsFunc(token, func(r rune) bool {
			return r > unicode.MaxASCII || !unicode.IsGraphic(r) || unicode.IsSpace(r)
		}))
		if !githubLogin.MatchString(login) || badToken || seen[strings.ToLower(login)] {
			return nil, fmt.Errorf("private owner entry %d is malformed or repeated: use owner or owner=token", i+1)
		}
		seen[strings.ToLower(login)] = true
		owners = append(owners, ResearchOwner{Login: login, Token: token})
	}
	return owners, nil
}

type researchAccess struct {
	token  string
	owners map[string]string // lower-case login to the token for its repositories
	groups [][]string        // logins served by one token, one private search each
	tokens []string          // the token of each group
	notes  []string
}

type researchTokenKey struct{}

type researchSharedTokenKey struct{}

// NewResearchGitHub is the public source reader with the optional research
// credentials. Without any it is exactly NewPublicGitHub. It never uses the
// server's own token or app.
func NewResearchGitHub(token string, owners []ResearchOwner, opts ...GitHubForgeOption) *GitHubForge {
	g := NewPublicGitHub()
	for _, opt := range opts {
		opt(g)
	}
	a := &researchAccess{token: token, owners: make(map[string]string)}
	if len(owners) > MaxResearchOwners {
		a.notes = append(a.notes, fmt.Sprintf("only the first %d private owners are used", MaxResearchOwners))
		owners = owners[:MaxResearchOwners]
	}
	group := make(map[string]int)
	missing := false
	for _, o := range owners {
		use := o.Token
		if use == "" {
			use = token
		}
		if use == "" {
			missing = true
			continue
		}
		a.owners[strings.ToLower(o.Login)] = use
		i, ok := group[use]
		if !ok {
			i = len(a.groups)
			group[use] = i
			a.groups, a.tokens = append(a.groups, nil), append(a.tokens, use)
		}
		a.groups[i] = append(a.groups[i], o.Login)
	}
	if missing {
		a.notes = append(a.notes, "private search is off for owners without a token: use owner=token or a shared research token")
	}
	g.research = a
	if token != "" || len(a.owners) > 0 {
		g.http.Transport = &researchRoundTripper{forge: g}
	}
	return g
}

// researchRoundTripper adds a research token to requests for the API host and
// to nothing else. The client follows no redirects.
type researchRoundTripper struct{ forge *GitHubForge }

func (rt *researchRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	api, err := url.Parse(rt.forge.apiBase)
	if err != nil {
		return nil, errors.New("invalid GitHub API base")
	}
	req = req.Clone(req.Context())
	req.Header.Del(ghHeaderAuth)
	if req.URL.Scheme == api.Scheme && req.URL.Host == api.Host {
		if token := rt.forge.research.tokenFor(req); token != "" {
			req.Header.Set(ghHeaderAuth, "Bearer "+token)
		}
	}
	return http.DefaultTransport.RoundTrip(req)
}

// An owner's token serves that owner's repositories and its own search.
// Everything else uses the shared token.
func (a *researchAccess) tokenFor(req *http.Request) string {
	sharedOnly, _ := req.Context().Value(researchSharedTokenKey{}).(bool)
	if token, ok := req.Context().Value(researchTokenKey{}).(string); ok {
		if sharedOnly && token != "" {
			return a.token
		}
		return token
	}
	if sharedOnly {
		return a.token
	}
	if _, rest, ok := strings.Cut(req.URL.Path, "/repos/"); ok {
		owner, _, _ := strings.Cut(rest, "/")
		if token, ok := a.owners[strings.ToLower(owner)]; ok {
			return token
		}
	}
	return a.token
}

// WithoutResearchToken makes the requests under ctx anonymous.
func WithoutResearchToken(ctx context.Context) context.Context {
	return context.WithValue(ctx, researchTokenKey{}, "")
}

// WithoutPrivateResearchTokens makes the requests under ctx use only the
// shared research token, never a token assigned to one owner.
func WithoutPrivateResearchTokens(ctx context.Context) context.Context {
	return context.WithValue(ctx, researchSharedTokenKey{}, true)
}

// Authenticated reports whether research requests may carry a token.
func (g *GitHubForge) Authenticated() bool {
	return g.research != nil && (g.research.token != "" || len(g.research.owners) > 0)
}

// MayReadPrivate reports whether the owner is listed and has a token.
func (g *GitHubForge) MayReadPrivate(owner string) bool {
	return g.research != nil && g.research.owners[strings.ToLower(owner)] != ""
}

// PrivateOwnerGroups lists the owners to search, one group for each token.
func (g *GitHubForge) PrivateOwnerGroups() [][]string {
	if g.research == nil {
		return nil
	}
	return g.research.groups
}

// ResearchNotes are configuration warnings for the report.
func (g *GitHubForge) ResearchNotes() []string {
	if g.research == nil {
		return nil
	}
	return g.research.notes
}

// AddResearchNote adds a warning to the reports of a client from
// NewResearchGitHub.
func (g *GitHubForge) AddResearchNote(note string) {
	g.research.notes = append(g.research.notes, note)
}

// CodeHit is one file that GitHub code search matched.
type CodeHit struct {
	Repo, Path string
	Private    bool
}

const maxCodeSearchBytes = 4 << 20

// SearchPrivateCode runs one code search with the token of an owner group.
// It sends one request and never waits for a rate limit, as GitHub allows ten
// code searches a minute. Unlike SearchCode it has no fallback engine, so the
// phrase reaches GitHub only.
func (g *GitHubForge) SearchPrivateCode(ctx context.Context, query string, group int) ([]CodeHit, bool, error) {
	if group < 0 || group >= len(g.PrivateOwnerGroups()) {
		return nil, false, errors.New("unknown private owner group")
	}
	return g.searchCodeWith(ctx, query, g.research.tokens[group])
}

// SharedCodeSearch reports whether public code may be searched, which GitHub
// allows only with a token, and whether that shared token also serves a group
// of private owners. Both kinds of search then count against one limit.
func (g *GitHubForge) SharedCodeSearch() (ok, alsoPrivate bool) {
	if g.research == nil || g.research.token == "" {
		return false, false
	}
	return true, slices.Contains(g.research.tokens, g.research.token)
}

// SearchPublicCode runs one code search with the shared research token, under
// the same rules as SearchPrivateCode. The caller names public repositories
// only, as the token may see more.
func (g *GitHubForge) SearchPublicCode(ctx context.Context, query string) ([]CodeHit, bool, error) {
	if ok, _ := g.SharedCodeSearch(); !ok {
		return nil, false, errors.New("public code search needs a research token")
	}
	return g.searchCodeWith(ctx, query, g.research.token)
}

func (g *GitHubForge) searchCodeWith(ctx context.Context, query, token string) (hits []CodeHit, incomplete bool, err error) {
	address := fmt.Sprintf("%s/search/code?q=%s&per_page=%d", g.apiBase, url.QueryEscape(query), ghSearchPerPageCode)
	req, err := http.NewRequestWithContext(context.WithValue(ctx, researchTokenKey{}, token), http.MethodGet, address, nil)
	if err != nil {
		return nil, false, err
	}
	g.setHeaders(req)
	resp, err := g.http.Do(req) //nolint:gosec // URL built from the API base and an escaped query
	if err != nil {
		return nil, false, fmt.Errorf("search code: %w", err)
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode != http.StatusOK {
		return nil, false, NewGitHubAPIError(resp.StatusCode, fmt.Sprintf("github search/code returned %d", resp.StatusCode))
	}
	body, err := readGitHubBody(resp.Body, maxCodeSearchBytes)
	if err != nil {
		return nil, false, err
	}
	var raw struct {
		Incomplete bool `json:"incomplete_results"`
		Items      []struct {
			Path       string `json:"path"`
			Repository struct {
				FullName string `json:"full_name"`
				Private  bool   `json:"private"`
			} `json:"repository"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, false, fmt.Errorf("decode search code response: %w", err)
	}
	for _, item := range raw.Items {
		hits = append(hits, CodeHit{Repo: item.Repository.FullName, Path: item.Path, Private: item.Repository.Private})
	}
	return hits, raw.Incomplete, nil
}

// SearchPrivateRepos runs one search with the token of an owner group.
func (g *GitHubForge) SearchPrivateRepos(ctx context.Context, query string, group int) (RepoSearchPage, error) {
	if group < 0 || group >= len(g.PrivateOwnerGroups()) {
		return RepoSearchPage{}, errors.New("unknown private owner group")
	}
	return g.SearchRepos(context.WithValue(ctx, researchTokenKey{}, g.research.tokens[group]), query, "")
}
