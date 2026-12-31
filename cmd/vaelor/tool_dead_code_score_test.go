//go:build !nointegration

package main

import (
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/anatolykoptev/vaelor/internal/review"
	"github.com/jackc/pgx/v5/pgxpool"
)

// scoreStore seeds scores the way indexing writes them: keyed by the graph of
// root, with repository-relative files.
func scoreStore(t *testing.T, root string) *codegraph.Store {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is required for stored graph scores")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	store := codegraph.NewStore(pool)
	key := codegraph.GraphNameFor(root)
	if err := store.EnsureGraph(ctx, key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.DropGraph(context.Background(), key, key); err != nil {
			t.Error(err)
		}
	})
	_, err = pool.Exec(ctx, `INSERT INTO public.code_dead_code_scores (repo_key, name, file, score)
		VALUES ($1,'zeta','pkg/a.py',0.9), ($1,'main','main.go',0.8)`, key)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestDeadCode_StoredScoreIdentity(t *testing.T) {
	root := t.TempDir()
	store := scoreStore(t, root)
	original := deadCodeBuildFromRepo
	t.Cleanup(func() { deadCodeBuildFromRepo = original })
	deadCodeBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		cg := &callgraph.CallGraph{Tier: "basic"}
		for _, name := range []string{"_alpha", "zeta"} {
			cg.Symbols = append(cg.Symbols, &parser.Symbol{
				Name: name, File: filepath.Join(in.Root, "pkg", "a.py"),
				Language: "python", Kind: parser.KindFunction, StartLine: 1, EndLine: 3,
			})
		}
		return cg, nil
	}
	server := newTestServer(t)
	registerDeadCode(server, Config{}, noLLMDeps(), store)
	type item struct {
		Name  string  `xml:"name,attr"`
		Score float32 `xml:"ceScore,attr"`
	}
	query := func(repo string) []item {
		t.Helper()
		res := callSiteTool(t, server, "dead_code", map[string]any{"repo": repo, "include_exported": true})
		var got struct {
			Symbols []item `xml:"deadCode>symbol"`
		}
		text := textContentOf(t, res)
		if err := xml.Unmarshal([]byte(text), &got); err != nil || len(got.Symbols) != 2 {
			t.Fatalf("unexpected response: %s (%v)", text, err)
		}
		return got.Symbols
	}
	if first := query(root)[0]; first.Name != "zeta" || first.Score != 0.9 {
		t.Errorf("stored score did not reach the first result: %+v", first)
	}
	// Another checkout holds the same relative path; it must not see the score.
	for _, other := range query(t.TempDir()) {
		if other.Score != 0 {
			t.Errorf("score leaked to another checkout: %+v", other)
		}
	}
}

func TestReviewPR_StoredScoreUsesBaseRepository(t *testing.T) {
	repo := warmingSignalPRRepo(t)
	store := scoreStore(t, repo)
	for _, args := range [][]string{
		{"switch", "-c", "remove-main"},
		{"rm", "main.go"},
		{"commit", "-m", "remove entry point"},
		{"push", "origin", "HEAD:refs/pull/2/head"},
		{"switch", "main"},
	} {
		if _, err := review.GitExec(t.Context(), repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	server := newTestServer(t)
	registerReviewPR(server, Config{}, noLLMDeps(), store)
	result := callSiteTool(t, server, "review_pr", map[string]any{"repo": repo, "pr": 2, "dry_run": true})
	var response xmlDeltaResponse
	text := textContentOf(t, result)
	if err := xml.Unmarshal([]byte(text), &response); err != nil || len(response.ChangedSymbols) != 1 {
		t.Fatalf("review: %s (%v)", text, err)
	}
	if removed := response.ChangedSymbols[0]; removed.Name != "main" || removed.DeadCodeScore != 0.8 {
		t.Fatalf("missing score for removal in detached checkout: %+v", removed)
	}
}
