package main

import (
	"context"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TestCodeHealth_LanguageBypassesRepoWideCache proves that a language-filtered
// call does not enter the repository-only cache path. Port 1 is not listening,
// so any cache read fails fast; the pre-existing buildingHealth entry also
// prevents a background build when the regression is present.
func TestCodeHealth_LanguageBypassesRepoWideCache(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{"main.go": "package main\n\nfunc main() {}\n"})

	cfg, err := pgxpool.ParseConfig("postgres://testuser:testpass@localhost:1/nodb?connect_timeout=1")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	defer pool.Close()
	store := codegraph.NewStore(pool)

	repoKey := codegraph.GraphNameFor(root)
	buildingHealth.Store(repoKey, true)
	defer buildingHealth.Delete(repoKey)

	res := callCodeHealthWithGraphStore(t, analyze.Deps{}, store, map[string]any{
		"repo": root, "language": "go",
	})
	text := textContentOf(t, res)
	if strings.Contains(text, "<status>computing</status>") {
		t.Fatalf("language-filtered call entered the repository-only cache path:\n%s", text)
	}
	if !strings.Contains(text, "<health repo=") {
		t.Fatalf("language-filtered call did not compute an inline health report:\n%s", text)
	}
}
