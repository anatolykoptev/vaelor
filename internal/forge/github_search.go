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
	"sync"
	"time"

	"github.com/anatolykoptev/vaelor/internal/cache"
	"golang.org/x/sync/errgroup"
)

const (
	codeSearchCacheTTL = 15 * time.Minute
	repoStarsCacheTTL  = time.Hour
	repoStarsWorkers   = 4
)

// SearchCode implements Forge.
// It supports repo restriction, language/extension filters, exclude_repos,
// min_stars, sort/order, pagination and result caching.
func (g *GitHubForge) SearchCode(ctx context.Context, query string, repos []string, opts ...SearchCodeOptions) (CodeSearchResult, error) {
	var opt SearchCodeOptions
	if len(opts) > 0 {
		opt = opts[0]
	}

	page := normalizePage(opt.Page)
	perPage, maxResults := resolveSearchParams(opt.PerPage, opt)

	q, err := buildGitHubCodeSearchQuery(query, repos, opt.ExcludeRepos, opt.FileExtensions, opt.Language, opt.ExcludePaths)
	if err != nil {
		return CodeSearchResult{}, err
	}

	sort, order, err := validateGitHubCodeSearchSortOrder(opt.Sort, opt.Order)
	if err != nil {
		return CodeSearchResult{}, err
	}

	key := cache.Key("github:code:search:v2", q, sort, order, strconv.Itoa(perPage), strconv.Itoa(page), strconv.Itoa(maxResults), strconv.Itoa(opt.MinStars), strconv.Itoa(opt.MaxFragmentChars), strconv.Itoa(opt.MaxTotalChars), strconv.Itoa(opt.ContextLines), strconv.Itoa(opt.ContextResults))

	engine := strings.ToLower(strings.TrimSpace(opt.Engine))
	if engine == "" {
		engine = "auto"
	}
	if engine == "sourcegraph" {
		if g.sg == nil {
			return CodeSearchResult{}, errors.New("sourcegraph engine not configured")
		}
		return g.searchCodeSourcegraph(ctx, query, repos, opt, 0)
	}
	if engine == "blackbird" {
		if g.bb == nil {
			return CodeSearchResult{}, errors.New("blackbird engine not configured")
		}
		return g.searchCodeBlackbird(ctx, query, repos, opt, 0)
	}

	terms := searchQueryTerms(q)

	result, err := cacheGetOrLoadJSONWithTTL(g.cache, ctx, key, codeSearchCacheTTL, func(ctx context.Context) (CodeSearchResult, error) {
		return g.collectCodeSearchResults(ctx, q, sort, order, perPage, page, maxResults, opt.MinStars, terms, opt.MaxFragmentChars, opt.MaxTotalChars, opt.ContextLines, opt.ContextResults)
	})
	if err != nil {
		if engine != "auto" || (g.sg == nil && g.bb == nil) {
			return CodeSearchResult{}, err
		}
		// auto with fallback engines configured: a GitHub failure (e.g. 422 on
		// blackbird-only syntax like NOT/is:/symbol:) escalates instead of
		// failing. The error is reported only if every engine comes back empty.
		result = CodeSearchResult{}
	}
	result.Query = q
	result.normalizeTotal()

	if engine == "auto" && g.sg != nil {
		result = g.supplementFromSourcegraph(ctx, result, query, repos, opt, maxResults, perPage)
	}
	if engine == "auto" && g.bb != nil {
		result = g.supplementFromBlackbird(ctx, result, query, repos, opt, maxResults, perPage)
	}
	if err != nil && len(result.Results) == 0 {
		// GitHub failed AND no fallback produced anything — surface the
		// original error rather than an ambiguous empty result.
		return CodeSearchResult{}, err
	}
	return result, nil
}

// codeSearchNeedsMore reports whether the result still underfills the caller's
// budget or was flagged incomplete — the gate for asking a fallback engine.
func codeSearchNeedsMore(result CodeSearchResult, want int) bool {
	return len(result.Results) < want || result.Incomplete
}

// mergeCodeSearchExtras merges supplemental engine results into dst: same
// repo+path enriches the existing entry with engine-only fields; identical
// content fingerprints are dropped; new hits append until want.
func mergeCodeSearchExtras(dst CodeSearchResult, extras []CodeResult, want int) CodeSearchResult {
	existing := make(map[string]int, len(dst.Results))
	seen := make(map[uint64]struct{}, len(dst.Results))
	for i := range dst.Results {
		r := &dst.Results[i]
		existing[r.Repo+"\x00"+r.Path] = i
		seen[contentFingerprint(r.Content)] = struct{}{}
	}
	for _, r := range extras {
		key := r.Repo + "\x00" + r.Path
		if idx, ok := existing[key]; ok {
			// Same file hit by both engines — merge engine-only fields into
			// the earlier result, which carries richer fragment data.
			existing := &dst.Results[idx]
			// A shared path is not evidence of a shared revision or hit.
			// Preserve the primary URL and fragment as a single unit.
			if len(existing.Lines) == 0 && IsCommitSHA(existing.Commit) &&
				existing.Commit == r.Commit && existing.Content == r.Content {
				existing.Lines = r.Lines
			}
			if r.Stars > 0 {
				existing.Stars = r.Stars
			}
			continue
		}
		if _, dup := seen[contentFingerprint(r.Content)]; dup {
			continue
		}
		existing[key] = len(dst.Results)
		seen[contentFingerprint(r.Content)] = struct{}{}
		dst.Results = append(dst.Results, r)
		if want > 0 && len(dst.Results) >= want {
			break
		}
	}
	// Supplemental indexes can overlap, even if this particular page
	// contains distinct files. The union total is not their sum.
	if len(extras) > 0 {
		dst.TotalKnown = false
		dst.Total = len(dst.Results)
	}
	return dst
}

// supplementFromBlackbird is the last-resort tier: when GitHub legacy and
// Sourcegraph both underfill, ask the logged-in web session. Best-effort —
// session errors (incl. errBlackbirdLoggedOut) never fail the search.
func (g *GitHubForge) supplementFromBlackbird(ctx context.Context, result CodeSearchResult, query string, repos []string, opt SearchCodeOptions, maxResults, perPage int) CodeSearchResult {
	want := maxResults
	if want <= 0 {
		want = perPage
	}
	if !codeSearchNeedsMore(result, want) {
		return result
	}

	extra, err := g.searchCodeBlackbird(ctx, query, repos, opt, want-len(result.Results))
	if err != nil {
		return result
	}
	if len(extra.Results) == 0 {
		return result
	}
	return mergeCodeSearchExtras(result, extra.Results, want)
}

// supplementFromSourcegraph fills an underfilled or incomplete GitHub result
// with Sourcegraph matches. The GitHub result is returned untouched when the
// Sourcegraph call fails — supplementation is best-effort.
func (g *GitHubForge) supplementFromSourcegraph(ctx context.Context, result CodeSearchResult, query string, repos []string, opt SearchCodeOptions, maxResults, perPage int) CodeSearchResult {
	want := maxResults
	if want <= 0 {
		want = perPage
	}
	if len(result.Results) >= want && !result.Incomplete {
		return result
	}

	extra, err := g.searchCodeSourcegraph(ctx, query, repos, opt, want-len(result.Results))
	if err != nil {
		return result
	}
	if len(extra.Results) == 0 {
		return result
	}

	return mergeCodeSearchExtras(result, extra.Results, want)
}

// ghCodeSearchResponse is the GitHub Code Search API response.
type ghCodeSearchResponse struct {
	TotalCount        *int               `json:"total_count"`
	IncompleteResults bool               `json:"incomplete_results"`
	Items             []ghCodeSearchItem `json:"items"`
}

type ghCodeSearchItem struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	HTMLURL    string `json:"html_url"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	TextMatches []ghCodeSearchTextMatch `json:"text_matches"`
}

// ghMatchSpan is one match GitHub reported inside a text-match fragment:
// Text is the matched substring, Indices is [start, end) byte offsets into
// the fragment.
type ghMatchSpan struct {
	Text    string `json:"text"`
	Indices []int  `json:"indices"`
}

// ghCodeSearchTextMatch is a single text-match entry of a code-search item.
type ghCodeSearchTextMatch struct {
	Fragment string `json:"fragment"`
	// Matches carries the exact match spans inside Fragment (byte offsets);
	// used to protect matched lines from fragment cleanup.
	Matches []ghMatchSpan `json:"matches"`
}

// collectCodeSearchResults fetches code search pages, applies min_stars
// filtering, and stops when maxResults is reached or there are no more results.
func (g *GitHubForge) collectCodeSearchResults(ctx context.Context, q, sort, order string, perPage, page, maxResults, minStars int, terms []string, maxFragmentChars, maxTotalChars, contextLines, contextResults int) (CodeSearchResult, error) {
	var result CodeSearchResult
	currentPage := page
	firstPage := true
	seen := make(map[uint64]struct{})

	for {
		if ctx.Err() != nil {
			return CodeSearchResult{}, ctx.Err()
		}

		data, err := g.fetchCodeSearchPage(ctx, q, sort, order, perPage, currentPage)
		if err != nil {
			return CodeSearchResult{}, err
		}

		if firstPage {
			if data.TotalCount != nil && *data.TotalCount >= 0 {
				result.Total = *data.TotalCount
				result.TotalKnown = minStars <= 0
			}
			firstPage = false
		} else if data.TotalCount == nil || *data.TotalCount != result.Total {
			result.TotalKnown = false
		}
		if data.IncompleteResults {
			result.Incomplete = true
			result.TotalKnown = false
		}

		if len(data.Items) == 0 {
			break
		}

		pageResults, err := g.filterCodeSearchPage(ctx, data.Items, minStars, terms, maxFragmentChars, maxTotalChars)
		if err != nil {
			return CodeSearchResult{}, err
		}

		if len(pageResults) != len(data.Items) {
			// The provider total does not include local filtering.
			result.TotalKnown = false
		}

		// Dedupe results whose fragments are identical modulo whitespace —
		// vendored/copied files surface the same snippet across repos.
		for _, r := range pageResults {
			h := contentFingerprint(r.Content)
			if _, dup := seen[h]; dup {
				result.TotalKnown = false
				continue
			}
			seen[h] = struct{}{}
			result.Results = append(result.Results, r)
		}

		if maxResults > 0 && len(result.Results) >= maxResults {
			result.Results = result.Results[:maxResults]
			break
		}

		if maxResults == 0 {
			break
		}

		if len(data.Items) < perPage {
			break
		}

		currentPage++
	}

	result.normalizeTotal()
	g.expandCodeSearchContext(ctx, result.Results, terms, contextLines, contextResults)
	return result, nil
}

// fetchCodeSearchPage calls the GitHub Code Search API for a single page.
func (g *GitHubForge) fetchCodeSearchPage(ctx context.Context, q, sort, order string, perPage, page int) (ghCodeSearchResponse, error) {
	apiURL := buildGitHubCodeSearchURL(g.apiBase, q, sort, order, perPage, page)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return ghCodeSearchResponse{}, fmt.Errorf("build search code request: %w", err)
	}

	req.Header.Set(ghHeaderAccept, ghMediaTypeText)
	req.Header.Set(ghHeaderAPIVersion, ghAPIVersion)

	resp, err := g.doGitHubRequest(ctx, req)
	if err != nil {
		return ghCodeSearchResponse{}, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	var data ghCodeSearchResponse
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return ghCodeSearchResponse{}, fmt.Errorf("decode search code response: %w", err)
	}
	return data, nil
}

// filterCodeSearchPage converts API items into CodeResult and applies min_stars filtering.
func (g *GitHubForge) filterCodeSearchPage(ctx context.Context, items []ghCodeSearchItem, minStars int, terms []string, maxFragmentChars, maxTotalChars int) ([]CodeResult, error) {
	results := convertCodeSearchItems(items, terms, maxFragmentChars, maxTotalChars)
	if minStars <= 0 {
		return results, nil
	}
	return g.filterByMinStars(ctx, results, minStars)
}

// buildCodeSearchContent joins text-match fragments into a snippet and optionally
// limits per-fragment and total length. If maxFragmentChars or maxTotalChars is 0,
// no limit is applied for that axis.
func buildCodeSearchContent(item ghCodeSearchItem, terms []string, maxFragmentChars, maxTotalChars int) string {
	mdPath := isMarkdownSearchPath(item.Path)
	var fragments []string
	for _, tm := range item.TextMatches {
		raw := tm.Fragment
		if mdPath {
			raw = sanitizeSearchFragment(raw, tm.Matches, terms)
		}
		frag := strings.TrimSpace(raw)
		if frag == "" {
			continue
		}
		if maxFragmentChars > 0 && len(frag) > maxFragmentChars {
			frag = frag[:maxFragmentChars-3] + "..."
		}
		fragments = append(fragments, frag)
	}

	content := strings.Join(fragments, "\n---\n")
	if content == "" {
		return "File: " + item.Path
	}
	if maxTotalChars > 0 && len(content) > maxTotalChars {
		return content[:maxTotalChars-3] + "..."
	}
	return content
}

// convertCodeSearchItems converts GitHub code search API items into CodeResult values.
func convertCodeSearchItems(items []ghCodeSearchItem, terms []string, maxFragmentChars, maxTotalChars int) []CodeResult {
	results := make([]CodeResult, 0, len(items))
	for _, item := range items {
		if item.HTMLURL == "" {
			continue
		}
		results = append(results, CodeResult{
			Name:    item.Name,
			Path:    item.Path,
			URL:     item.HTMLURL,
			Repo:    item.Repository.FullName,
			Content: buildCodeSearchContent(item, terms, maxFragmentChars, maxTotalChars),
			Matched: collectMatchTexts(item),
			Engine:  "github",
			Commit:  searchCommit(item.HTMLURL, item.Repository.FullName, item.Path),
			rawFrag: rawFragmentProbe(item),
		})
	}
	return results
}

// collectMatchTexts returns the distinct matched strings the API reported
// across the item's text-match fragments.
func collectMatchTexts(item ghCodeSearchItem) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, tm := range item.TextMatches {
		for _, m := range tm.Matches {
			if m.Text == "" {
				continue
			}
			if _, ok := seen[m.Text]; ok {
				continue
			}
			seen[m.Text] = struct{}{}
			out = append(out, m.Text)
		}
	}
	return out
}

// rawFragmentProbe returns the first non-empty raw fragment, used to locate
// the match inside the fetched file for context expansion.
func rawFragmentProbe(item ghCodeSearchItem) string {
	for _, tm := range item.TextMatches {
		if s := strings.TrimSpace(tm.Fragment); s != "" {
			return s
		}
	}
	return ""
}

// fetchRepoStars returns the stargazers count for a repo, using cache.
func (g *GitHubForge) fetchRepoStars(ctx context.Context, repo string) (int, error) {
	key := cache.Key("github:repo:stars", repo)
	return cacheGetOrLoadJSONWithTTL(g.cache, ctx, key, repoStarsCacheTTL, func(ctx context.Context) (int, error) {
		return g.fetchRepoStarsImpl(ctx, repo)
	})
}

// fetchRepoStarsImpl performs the actual GitHub API call for repo star counts.
func (g *GitHubForge) fetchRepoStarsImpl(ctx context.Context, repo string) (int, error) {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid repo %q", repo)
	}

	apiURL := fmt.Sprintf("%s/repos/%s", g.apiBase, repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build repo stars request: %w", err)
	}

	g.setHeaders(req)

	resp, err := g.doGitHubRequest(ctx, req)
	if err != nil {
		var apiErr *githubAPIError
		if errors.As(err, &apiErr) && apiErr.statusCode == http.StatusNotFound {
			return 0, nil
		}
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	var data struct {
		StargazersCount int `json:"stargazers_count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return 0, fmt.Errorf("decode repo stars response: %w", err)
	}
	return data.StargazersCount, nil
}

// filterByMinStars filters results so only results from repos with at least
// minStars remain.
func (g *GitHubForge) filterByMinStars(ctx context.Context, results []CodeResult, minStars int) ([]CodeResult, error) {
	if minStars <= 0 {
		return results, nil
	}

	uniqueRepos := make(map[string]struct{})
	for _, r := range results {
		if r.Repo != "" {
			uniqueRepos[r.Repo] = struct{}{}
		}
	}

	starCache := make(map[string]int, len(uniqueRepos))
	var mu sync.Mutex

	ggrp, ctx := errgroup.WithContext(ctx)
	ggrp.SetLimit(repoStarsWorkers)

	for repo := range uniqueRepos {
		repo := repo
		ggrp.Go(func() error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			n, err := g.fetchRepoStars(ctx, repo)
			if err != nil {
				return err
			}
			mu.Lock()
			starCache[repo] = n
			mu.Unlock()
			return nil
		})
	}

	if err := ggrp.Wait(); err != nil {
		return nil, err
	}

	filtered := make([]CodeResult, 0, len(results))
	for _, r := range results {
		n, ok := starCache[r.Repo]
		if !ok {
			continue
		}
		if n >= minStars {
			filtered = append(filtered, r)
		}
	}
	return filtered, nil
}

// SearchIssues implements Forge.
func (g *GitHubForge) SearchIssues(ctx context.Context, query string) (_ []IssueItem, err error) {
	apiURL := fmt.Sprintf("%s/search/issues?q=%s&per_page=%d&sort=updated&order=desc",
		g.apiBase, urlQueryEscape(query), ghSearchPerPageIssue)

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

	if resp.StatusCode == http.StatusUnprocessableEntity {
		return nil, errors.New("github issues search failed (repo may not exist or query is invalid)")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("github search/issues returned %d", resp.StatusCode)
	}

	var raw struct {
		Items []struct {
			Number  int    `json:"number"`
			Title   string `json:"title"`
			HTMLURL string `json:"html_url"`
			State   string `json:"state"`
			User    struct {
				Login string `json:"login"`
			} `json:"user"`
			Labels []struct {
				Name string `json:"name"`
			} `json:"labels"`
			Body      string `json:"body"`
			Comments  int    `json:"comments"`
			CreatedAt string `json:"created_at"`
			Repo      struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
			PR *struct {
				MergedAt string `json:"merged_at"`
			} `json:"pull_request"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode search issues response: %w", err)
	}

	results := make([]IssueItem, 0, len(raw.Items))
	for _, item := range raw.Items {
		var labels []string
		for _, l := range item.Labels {
			labels = append(labels, l.Name)
		}
		var mergedAt string
		if item.PR != nil {
			mergedAt = item.PR.MergedAt
		}
		results = append(results, IssueItem{
			Number:    item.Number,
			Title:     item.Title,
			URL:       item.HTMLURL,
			State:     item.State,
			Author:    item.User.Login,
			Labels:    labels,
			Body:      item.Body,
			Comments:  item.Comments,
			CreatedAt: item.CreatedAt,
			MergedAt:  mergedAt,
			Repo:      item.Repo.FullName,
		})
	}
	return results, nil
}

// SearchRepos implements Forge.
// sort may be "stars", "forks", "updated", or "" for relevance.
func (g *GitHubForge) SearchRepos(ctx context.Context, query, sort string) (_ RepoSearchPage, err error) {
	apiURL := fmt.Sprintf("%s/search/repositories?q=%s&per_page=%d",
		g.apiBase, urlQueryEscape(query), ghSearchPerPageRepos)
	if sort != "" {
		apiURL += "&sort=" + urlQueryEscape(sort)
	}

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
		return RepoSearchPage{}, NewGitHubAPIError(resp.StatusCode, fmt.Sprintf("github search/repositories returned %d", resp.StatusCode))
	}

	var raw struct {
		Incomplete bool `json:"incomplete_results"`
		Items      []struct {
			RepoMeta
			Visibility string `json:"visibility"`
			HTMLURL    string `json:"html_url"`
		} `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return RepoSearchPage{}, fmt.Errorf("decode search repos response: %w", err)
	}

	results := make([]RepoSearchResult, 0, len(raw.Items))
	for _, item := range raw.Items {
		var public *RepoMeta
		if item.Visibility == "public" && !item.Private {
			public = &item.RepoMeta
		}
		results = append(results, RepoSearchResult{
			PublicMeta:  public,
			FullName:    item.FullName,
			Description: item.Description,
			Stars:       item.Stars,
			Language:    item.Language,
			Topics:      item.Topics,
			Archived:    item.Archived,
			HTMLURL:     item.HTMLURL,
		})
	}
	return RepoSearchPage{Results: results, Incomplete: raw.Incomplete}, nil
}

// urlQueryEscape is a small helper that wraps url.QueryEscape without importing
// net/url in this file. It is used by SearchIssues and SearchRepos.
func urlQueryEscape(s string) string {
	return url.QueryEscape(s)
}
