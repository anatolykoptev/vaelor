package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SearchCode implements Forge.
// GitLab code search is per-project, so we iterate over repos.
// When repos is empty we return an empty result — GitLab has no global code search in v4 REST.
func (g *GitLabForge) SearchCode(ctx context.Context, query string, repos []string, opts ...SearchCodeOptions) (CodeSearchResult, error) {
	var opt SearchCodeOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	out := CodeSearchResult{Query: query, TotalKnown: true}
	seenRepos := make(map[string]bool)
	perPage := opt.PerPage
	if perPage <= 0 {
		perPage = glSearchPerPage
	}
	page := max(1, opt.Page)
	for idx, repo := range repos {
		if seenRepos[repo] {
			out.TotalKnown = false
		}
		seenRepos[repo] = true
		hits, err := g.searchCodeInRepo(ctx, repo, query, perPage, page)
		if err != nil {
			return CodeSearchResult{}, err
		}
		out.Results = append(out.Results, hits.Results...)
		out.Incomplete = out.Incomplete || hits.Incomplete
		out.TotalKnown = out.TotalKnown && hits.TotalKnown
		out.Total += hits.Total
		if opt.MaxResults > 0 && len(out.Results) >= opt.MaxResults {
			if idx+1 < len(repos) {
				out.TotalKnown = false
			}
			out.Incomplete = out.Incomplete || !out.TotalKnown || len(out.Results) > opt.MaxResults
			out.Results = out.Results[:opt.MaxResults]
			break
		}
	}
	out.normalizeTotal()
	limitGitLabContent(&out, opt.MaxTotalChars)
	return out, nil
}

// GitLab returns whole search fragments. Respect the same per-result byte
// limit as the GitHub reader without splitting a multi-byte character.
func limitGitLabContent(out *CodeSearchResult, limit int) {
	if limit <= 0 {
		return
	}
	for i, hit := range out.Results {
		if len(hit.Content) <= limit {
			continue
		}
		n := limit
		for n > 0 && !utf8.RuneStart(hit.Content[n]) {
			n--
		}
		out.Results[i].Content = hit.Content[:n]
		out.Incomplete = true
	}
}

// searchCodeInRepo searches blobs in a single GitLab project.
func (g *GitLabForge) searchCodeInRepo(ctx context.Context, repo, query string, perPage, page int) (_ CodeSearchResult, err error) {
	apiURL := fmt.Sprintf("%s/api/v4/projects/%s/search?scope=blobs&search=%s&per_page=%d&page=%d",
		g.apiBase, encodeSlug(repo), url.QueryEscape(query), perPage, page)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return CodeSearchResult{}, fmt.Errorf("build search code request: %w", err)
	}

	g.setHeaders(req)

	resp, err := g.http.Do(req) //nolint:gosec // URL built from validated inputs
	if err != nil {
		return CodeSearchResult{}, fmt.Errorf("search code in %s: %w", repo, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode != http.StatusOK {
		return CodeSearchResult{}, fmt.Errorf("gitlab search/blobs returned %d for %s", resp.StatusCode, repo)
	}

	var raw []struct {
		Filename string `json:"filename"`
		Path     string `json:"path"`
		Data     string `json:"data"`
		Ref      string `json:"ref"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return CodeSearchResult{}, fmt.Errorf("decode search code response: %w", err)
	}

	results := make([]CodeResult, 0, len(raw))
	for _, item := range raw {
		results = append(results, CodeResult{
			Engine:  GitLab.String(),
			Name:    item.Filename,
			Path:    item.Path,
			Repo:    repo,
			Content: item.Data,
		})
	}
	return gitLabCodePage(results, resp.Header, perPage, page), nil
}

// A full page alone cannot establish the total for a project.
func gitLabCodePage(results []CodeResult, header http.Header, perPage, page int) CodeSearchResult {
	more := header.Get("X-Next-Page") != ""
	total, err := strconv.Atoi(header.Get("X-Total"))
	if err == nil && total >= len(results) {
		return CodeSearchResult{Results: results, Total: total, TotalKnown: true, Incomplete: more || page > 1 || total > len(results)}
	}
	if more || page > 1 || len(results) >= perPage {
		return CodeSearchResult{Results: results, Total: len(results), Incomplete: true}
	}
	return CodeSearchResult{Results: results, Total: len(results), TotalKnown: true}
}

// SearchIssues implements Forge.
// Extracts a repo slug from "repo:owner/name" token in query if present,
// then searches that project's issues. Falls back to empty when no repo specified.
func (g *GitLabForge) SearchIssues(ctx context.Context, query string) (_ []IssueItem, err error) {
	repo, cleanQuery := extractRepoFromQuery(query)
	if repo == "" {
		return nil, nil
	}

	apiURL := fmt.Sprintf("%s/api/v4/projects/%s/search?scope=issues&search=%s",
		g.apiBase, encodeSlug(repo), url.QueryEscape(cleanQuery))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build search issues request: %w", err)
	}

	g.setHeaders(req)

	resp, err := g.http.Do(req) //nolint:gosec // URL built from validated inputs
	if err != nil {
		return nil, fmt.Errorf("search issues: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gitlab search/issues returned %d", resp.StatusCode)
	}

	var raw []struct {
		IID    int    `json:"iid"`
		Title  string `json:"title"`
		WebURL string `json:"web_url"`
		State  string `json:"state"`
		Author struct {
			Username string `json:"username"`
		} `json:"author"`
		Labels []struct {
			Title string `json:"title"`
		} `json:"labels"`
		Description    string `json:"description"`
		UserNotesCount int    `json:"user_notes_count"`
		CreatedAt      string `json:"created_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode search issues response: %w", err)
	}

	results := make([]IssueItem, 0, len(raw))
	for _, item := range raw {
		labels := make([]string, 0, len(item.Labels))
		for _, l := range item.Labels {
			labels = append(labels, l.Title)
		}
		results = append(results, IssueItem{
			Number:    item.IID,
			Title:     item.Title,
			URL:       item.WebURL,
			State:     item.State,
			Author:    item.Author.Username,
			Labels:    labels,
			Body:      item.Description,
			Comments:  item.UserNotesCount,
			CreatedAt: item.CreatedAt,
			Repo:      repo,
		})
	}
	return results, nil
}

// SearchRepos implements Forge.
// Uses the GitLab projects listing API, sorted by star_count descending.
func (g *GitLabForge) SearchRepos(ctx context.Context, query, _ string) (_ RepoSearchPage, err error) {
	apiURL := fmt.Sprintf("%s/api/v4/projects?search=%s&order_by=star_count&sort=desc&per_page=%d",
		g.apiBase, url.QueryEscape(query), glSearchPerPage)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return RepoSearchPage{}, fmt.Errorf("build search repos request: %w", err)
	}

	g.setHeaders(req)

	resp, err := g.http.Do(req) //nolint:gosec // URL built from validated inputs
	if err != nil {
		return RepoSearchPage{}, fmt.Errorf("search repos: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		err = errors.Join(err, resp.Body.Close())
	}()

	if resp.StatusCode != http.StatusOK {
		return RepoSearchPage{}, fmt.Errorf("gitlab projects search returned %d", resp.StatusCode)
	}

	var raw []struct {
		PathWithNamespace string `json:"path_with_namespace"`
		Description       string `json:"description"`
		StarCount         int    `json:"star_count"`
		Archived          bool   `json:"archived"`
		WebURL            string `json:"web_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return RepoSearchPage{}, fmt.Errorf("decode search repos response: %w", err)
	}

	results := make([]RepoSearchResult, 0, len(raw))
	for _, item := range raw {
		results = append(results, RepoSearchResult{
			FullName:    item.PathWithNamespace,
			Description: item.Description,
			Stars:       item.StarCount,
			Archived:    item.Archived,
			HTMLURL:     item.WebURL,
		})
	}
	return RepoSearchPage{Results: results, Incomplete: resp.Header.Get("X-Next-Page") != ""}, nil
}

// extractRepoFromQuery parses a "repo:owner/name" token from query.
// Returns the repo slug and the query with that token removed.
func extractRepoFromQuery(query string) (repo, clean string) {
	parts := strings.Fields(query)
	var keep []string
	for _, p := range parts {
		if strings.HasPrefix(p, "repo:") {
			repo = strings.TrimPrefix(p, "repo:")
		} else {
			keep = append(keep, p)
		}
	}
	return repo, strings.Join(keep, " ")
}
