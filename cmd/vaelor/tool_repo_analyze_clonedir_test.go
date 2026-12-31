package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/strutil"
)

// Both repo_analyze renderings name a ref clone after its repository.
func TestRepoAnalyze_RefCloneReportsRepoName(t *testing.T) {
	t.Parallel()
	root := strutil.CloneRefDir(filepath.Join(t.TempDir(), "owner_repo"), "v1")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := handleLocalQuickMode(context.Background(), RepoAnalyzeInput{Repo: root}, analyze.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if got := textOf(t, res); !strings.Contains(got, `repo="owner_repo"`) {
		t.Fatalf("quick mode output lacks repo=\"owner_repo\":\n%s", got)
	}

	full, err := analyze.AnalyzeRepo(context.Background(),
		analyze.RepoAnalysisInput{Root: root, Query: "main"}, analyze.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if full.RepoName != "owner_repo" {
		t.Fatalf("RepoName = %q, want owner_repo", full.RepoName)
	}
}
