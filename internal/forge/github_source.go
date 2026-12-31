package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// NewPublicGitHub is an anonymous, GitHub-only source reader. It never uses
// the server's app, token, browser session, cache, or other search backends.
func NewPublicGitHub() *GitHubForge {
	return &GitHubForge{
		apiBase: ghDefaultAPIBase,
		rawBase: "https://raw.githubusercontent.com",
		http: &http.Client{
			Timeout:       ghDefaultTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

const (
	maxCommitBytes = 256 << 10
	maxTreeBytes   = 8 << 20
)

// SourceTree binds a file selection to an immutable commit, distinct from
// both the tree object ID and each individual file's blob ID.
type SourceTree struct {
	Commit    string
	Truncated bool
	Files     []SourceFile
}

type SourceFile struct {
	Path string `json:"path"`
	Size int    `json:"size"`
	Mode string `json:"mode"`
	Type string `json:"type"`
}

// SourceTree resolves the default branch exactly once, or verifies a caller's
// pin. A truncated Git tree remains usable but is never presented as complete.
func (g *GitHubForge) SourceTree(ctx context.Context, repo, pin string) (SourceTree, error) {
	if !validSourceRepo(repo) || (pin != "" && !IsCommitSHA(pin)) {
		return SourceTree{}, errors.New("invalid GitHub repository or revision")
	}
	root := g.apiBase + "/repos/" + repo
	endpoint := root + "/commits?per_page=1"
	if pin != "" {
		endpoint += "&sha=" + pin
	}
	var commits []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Tree struct {
				SHA string `json:"sha"`
			} `json:"tree"`
		} `json:"commit"`
	}
	if err := g.sourceJSON(ctx, endpoint, maxCommitBytes, &commits); err != nil {
		return SourceTree{}, fmt.Errorf("resolve commit: %w", err)
	}
	if len(commits) != 1 || !IsCommitSHA(commits[0].SHA) || (pin != "" && commits[0].SHA != pin) || !IsCommitSHA(commits[0].Commit.Tree.SHA) {
		return SourceTree{}, errors.New("could not verify GitHub revision")
	}
	treeID := commits[0].Commit.Tree.SHA
	if len(treeID) != len(commits[0].SHA) {
		return SourceTree{}, errors.New("inconsistent GitHub object ID lengths")
	}
	var listing struct {
		SHA       string       `json:"sha"`
		Tree      []SourceFile `json:"tree"`
		Truncated bool         `json:"truncated"`
	}
	if err := g.sourceJSON(ctx, root+"/git/trees/"+treeID+"?recursive=1", maxTreeBytes, &listing); err != nil {
		return SourceTree{}, fmt.Errorf("read tree: %w", err)
	}
	if listing.SHA != treeID {
		return SourceTree{}, errors.New("GitHub returned a different tree")
	}
	return SourceTree{Commit: commits[0].SHA, Files: listing.Tree, Truncated: listing.Truncated}, nil
}

func (g *GitHubForge) sourceJSON(ctx context.Context, address string, limit int64, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	g.setHeaders(req)
	resp, err := g.doGitHubRequestLimited(ctx, req, limit)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, limit)).Decode(dst)
}
