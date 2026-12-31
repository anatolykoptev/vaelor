package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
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
		a.notes = append(a.notes, "private search is off for owners without a token: set RESEARCH_GITHUB_TOKEN")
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
	if token, ok := req.Context().Value(researchTokenKey{}).(string); ok {
		return token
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

// SearchPrivateRepos runs one search with the token of an owner group.
func (g *GitHubForge) SearchPrivateRepos(ctx context.Context, query string, group int) (RepoSearchPage, error) {
	if group < 0 || group >= len(g.PrivateOwnerGroups()) {
		return RepoSearchPage{}, errors.New("unknown private owner group")
	}
	return g.SearchRepos(context.WithValue(ctx, researchTokenKey{}, g.research.tokens[group]), query, "")
}
