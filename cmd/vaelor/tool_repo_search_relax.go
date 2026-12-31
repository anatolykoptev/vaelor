package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"

	"github.com/anatolykoptev/vaelor/internal/websearch"
)

// webSearchQueries generates multiple search variations for better coverage.
// Instead of a single "query github repository", tries several angles.
func webSearchQueries(query string) []string {
	queries := []string{
		query + " github repository",
		query + " github",
	}

	// If query has 3+ words, also try a shorter "open source" variant.
	words := strings.Fields(query)
	if len(words) >= 3 {
		queries = append(queries, query+" open source")
	}

	return queries
}

// webSearchMultiQuery runs multiple web search queries and merges results.
func webSearchMultiQuery(ctx context.Context, query string, client *websearch.Client) []repoHit {
	if client == nil {
		return nil
	}

	queries := webSearchQueries(query)
	type result struct {
		hits []repoHit
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	var all []repoHit

	wg.Add(len(queries))
	for _, q := range queries {
		go func(q string) {
			defer wg.Done()
			results, err := client.Search(ctx, q)
			if err != nil {
				slog.Warn("repo_search: web search failed", slog.String("query", q), slog.Any("error", err))
				return
			}
			var hits []repoHit
			for _, r := range results {
				owner, repo, rootURL, ok := normalizeWebHitURL(r.URL)
				if !ok {
					continue
				}
				hits = append(hits, repoHit{Owner: owner, Repo: repo, URL: rootURL})
			}
			mu.Lock()
			all = append(all, hits...)
			mu.Unlock()
		}(q)
	}
	wg.Wait()

	return all
}

// normalizeWebHitURL reduces a web search result URL to its repository root.
// GitHub URLs keep only the owner/repo segments — issue, pull, file, and tree
// paths are path noise. GitLab URLs keep the full subgroup path, dropping
// anything after GitLab's "-/" internal separator (blob, tree, issues, ...).
// Returns ok=false when no repository root can be determined.
func normalizeWebHitURL(rawURL string) (owner, repo, rootURL string, ok bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", "", false
	}
	host := u.Hostname()
	if host != "github.com" && host != "gitlab.com" {
		return "", "", "", false
	}
	path := strings.Trim(u.Path, "/")
	path = strings.TrimSuffix(path, ".git")
	if path == "" {
		return "", "", "", false
	}
	if host == "github.com" {
		return githubRepoRoot(u, path)
	}
	return gitlabRepoRoot(u, path)
}

// githubRepoRoot extracts owner/repo from a github.com path, keeping only the
// first two segments. Everything after them (issues, pulls, blob, tree, ...)
// is path noise.
func githubRepoRoot(u *url.URL, path string) (owner, repo, rootURL string, ok bool) {
	segments := strings.Split(path, "/")
	if len(segments) < 2 || segments[0] == "" || segments[1] == "" {
		return "", "", "", false
	}
	owner, repo = segments[0], segments[1]
	return owner, repo, fmt.Sprintf("%s://%s/%s/%s", u.Scheme, u.Host, owner, repo), true
}

// gitlabRepoRoot keeps the full subgroup path (group/subgroup/repo), dropping
// anything after the "-/" internal separator.
func gitlabRepoRoot(u *url.URL, path string) (owner, repo, rootURL string, ok bool) {
	if idx := strings.Index(path, "/-/"); idx >= 0 {
		path = path[:idx]
	}
	segments := strings.Split(path, "/")
	if len(segments) < 2 {
		return "", "", "", false
	}
	repo = segments[len(segments)-1]
	owner = strings.Join(segments[:len(segments)-1], "/")
	if owner == "" || repo == "" {
		return "", "", "", false
	}
	return owner, repo, fmt.Sprintf("%s://%s/%s", u.Scheme, u.Host, path), true
}

// relaxQuery generates progressively simpler subqueries from the original.
// Returns nil if the query cannot be relaxed (single word or only GitHub syntax).
func relaxQuery(query string) []string {
	// Split into regular words and GitHub syntax (language:X, stars:>100, etc.)
	var words, syntax []string
	for _, w := range strings.Fields(query) {
		if strings.Contains(w, ":") {
			syntax = append(syntax, w)
		} else {
			words = append(words, w)
		}
	}

	if len(words) <= 1 {
		return nil
	}

	suffixStr := ""
	if len(syntax) > 0 {
		suffixStr = " " + strings.Join(syntax, " ")
	}

	var relaxed []string
	// Strategy 1: drop last word.
	relaxed = append(relaxed, strings.Join(words[:len(words)-1], " ")+suffixStr)

	// Strategy 2: first word only (the most specific term, usually the project name).
	if len(words) > 2 {
		relaxed = append(relaxed, words[0]+suffixStr)
	}

	return relaxed
}
