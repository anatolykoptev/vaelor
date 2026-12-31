package forge

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/sync/errgroup"
)

const (
	githubWebHost = "github.com"
	// defaultContextResults caps how many top results get their Context
	// populated when ContextResults is unset.
	defaultContextResults = 5
	// maxContextFileBytes bounds the file read for context expansion —
	// larger files are skipped rather than truncated mid-line.
	maxContextFileBytes = 1 << 20
)

// contentFingerprint hashes a fragment normalized by whitespace so copied
// files (vendored READMEs, generated stubs) dedupe across results.
func contentFingerprint(content string) uint64 {
	h := fnv.New64a()
	for _, line := range strings.Split(content, "\n") {
		h.Write([]byte(strings.Join(strings.Fields(line), " ")))
		h.Write([]byte{0})
	}
	return h.Sum64()
}

var fullCommit = regexp.MustCompile(`^([a-fA-F0-9]{40}|[a-fA-F0-9]{64})$`)

// IsCommitSHA accepts full Git object IDs in either repository format.
// A pinned read must also compare the full ID returned by the repository.
func IsCommitSHA(s string) bool { return fullCommit.MatchString(s) }

// The SHA in a code-search item identifies the blob. Only the canonical
// file permalink can identify the commit that the snippet came from.
func searchCommit(raw, repo, file string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != githubWebHost || u.User != nil {
		return ""
	}
	tail, ok := strings.CutPrefix(u.Path, "/"+repo+"/blob/")
	sha, path, found := strings.Cut(tail, "/")
	if !ok || !found || path != file || !IsCommitSHA(sha) {
		return ""
	}
	return sha
}

// expandCodeSearchContext fetches the full file for the top results and
// fills Context/ContextStart with a window of contextLines around the first
// match. Failures are tolerated per result — context is enrichment, the
// fragment already carries the match.
func (g *GitHubForge) expandCodeSearchContext(ctx context.Context, results []CodeResult, terms []string, contextLines, contextResults int) {
	if contextLines <= 0 {
		return
	}
	limit := contextResults
	if limit <= 0 {
		limit = defaultContextResults
	}
	if limit > len(results) {
		limit = len(results)
	}

	grp, ctx := errgroup.WithContext(ctx)
	grp.SetLimit(repoStarsWorkers)
	for i := 0; i < limit; i++ {
		r := &results[i]
		grp.Go(func() error {
			content, err := g.FileAtCommit(ctx, r.Repo, r.Commit, r.Path)
			if err != nil || content == "" {
				return nil
			}
			win, start := contextWindow(content, r.rawFrag, r.Matched, contextLines)
			if win == "" {
				return nil
			}
			if isMarkdownSearchPath(r.Path) {
				win = sanitizeSearchFragment(win, nil, append(terms[:len(terms):len(terms)], r.Matched...))
			}
			r.Context, r.ContextStart = win, start
			return nil
		})
	}
	_ = grp.Wait()
}

// FileAtCommit reads a bounded source file at exactly the supplied revision.
// An unknown revision never falls back to the default branch.
func (g *GitHubForge) FileAtCommit(ctx context.Context, repo, commit, filePath string) (string, error) {
	if !IsCommitSHA(commit) || !validSourceRepo(repo) || !fs.ValidPath(filePath) || filePath == "." || strings.ContainsAny(filePath, "\\\x00") {
		return "", errors.New("invalid GitHub source coordinates")
	}
	apiURL := fmt.Sprintf("%s/repos/%s/contents/%s?ref=%s", g.apiBase, repo, escapeContentPath(filePath), commit)

	// The public raw host never receives a token, so a listed private owner
	// is read through the API like any authenticated GitHub API client.
	owner, _, _ := strings.Cut(repo, "/")
	if g.rawBase != "" && !g.MayReadPrivate(owner) {
		apiURL = g.rawBase + "/" + repo + "/" + commit + "/" + escapeContentPath(filePath)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return "", fmt.Errorf("build contents request: %w", err)
	}
	req.Header.Set(ghHeaderAccept, ghMediaTypeRaw)
	req.Header.Set(ghHeaderAPIVersion, ghAPIVersion)

	resp, err := g.doGitHubRequestLimited(ctx, req, maxContextFileBytes)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read contents response: %w", err)
	}
	return string(body), nil
}

func validSourceRepo(repo string) bool {
	slug, err := NormalizeGitHubRepo(repo)
	return err == nil && slug == repo && fs.ValidPath(repo)
}

// escapeContentPath escapes a repo file path for use in a contents URL,
// keeping "/" separators intact.
func escapeContentPath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// contextWindow locates the match inside the full file and returns a window
// of n lines around it plus its 1-based start line. The probe is the raw
// fragment (verbatim file slice); on mismatch it falls back to the longest
// matched term. Returns ("", 0) when nothing can be located.
func contextWindow(content, rawFrag string, matched []string, n int) (string, int) {
	probe, off := locateMatch(content, rawFrag, matched)
	if off < 0 {
		return "", 0
	}

	lines := strings.Split(content, "\n")
	startLine := strings.Count(content[:off], "\n")
	endLine := strings.Count(content[:off+len(probe)], "\n")
	lo := max(0, startLine-n)
	hi := min(len(lines), endLine+n+1)
	return strings.Join(lines[lo:hi], "\n"), lo + 1
}

// locateMatch finds the fragment (or, failing that, the longest matched
// term) inside the file content. Returns the probe actually located and its
// byte offset, or ("", -1).
func locateMatch(content, rawFrag string, matched []string) (string, int) {
	if rawFrag != "" {
		if i := strings.Index(content, rawFrag); i >= 0 {
			return rawFrag, i
		}
	}
	longest := ""
	for _, m := range matched {
		if len(m) > len(longest) {
			longest = m
		}
	}
	if longest != "" {
		if i := strings.Index(content, longest); i >= 0 {
			return longest, i
		}
	}
	return "", -1
}
