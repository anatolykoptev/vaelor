package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestHealthCacheKey(t *testing.T) {
	root := t.TempDir()
	base := codegraph.GraphNameFor(root)

	if got := healthCacheKey(root, ""); got != base {
		t.Errorf("key without language = %q, want repository key %q", got, base)
	}
	if got := healthCacheKey(root, "go"); got != base+":go" {
		t.Errorf("key with language = %q, want %q", got, base+":go")
	}
	if got := healthCacheKey(root, "  Go\t"); got != base+":go" {
		t.Errorf("key with unnormalized language = %q, want %q", got, base+":go")
	}
	if healthCacheKey(root, "go") == healthCacheKey(root, "python") {
		t.Error("go and python cache keys must differ")
	}
	if healthCacheKey(root, "go") == healthCacheKey(root, "") {
		t.Error("go and repository-wide cache keys must differ")
	}
}

func newUnreachableHealthStore(t *testing.T) *codegraph.Store {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://testuser:testpass@localhost:1/nodb?connect_timeout=1")
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return codegraph.NewStore(pool)
}

func watchHealthBuilds(t *testing.T) <-chan string {
	t.Helper()
	done := make(chan string, 4)
	prev := healthBuildDone
	t.Cleanup(func() { healthBuildDone = prev })
	healthBuildDone = func(key string) { done <- key }
	return done
}

func cleanBuildingHealth(t *testing.T, keys ...string) {
	t.Helper()
	for _, key := range keys {
		buildingHealth.Delete(key)
	}
	t.Cleanup(func() {
		for _, key := range keys {
			buildingHealth.Delete(key)
		}
	})
}

// A language-filtered report is cached and built under its own key. Entries or
// in-flight builds for another language, or for the repository-wide report,
// must not satisfy it.
func TestCodeHealth_LanguageBuildIgnoresOtherCacheStates(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{"main.go": "package main\n\nfunc main() {}\n"})
	store := newUnreachableHealthStore(t)
	done := watchHealthBuilds(t)

	baseKey := healthCacheKey(root, "")
	goKey := healthCacheKey(root, "go")
	pythonKey := healthCacheKey(root, "python")
	cleanBuildingHealth(t, baseKey, goKey, pythonKey)
	buildingHealth.Store(baseKey, true)
	buildingHealth.Store(pythonKey, true)

	res := callCodeHealthWithGraphStore(t, analyze.Deps{}, store, map[string]any{
		"repo": root, "language": "go",
	})
	text := textContentOf(t, res)
	if !strings.Contains(text, "<status>computing</status>") {
		t.Fatalf("language-filtered call did not use the cacheable background build path:\n%s", text)
	}
	select {
	case key := <-done:
		if key != goKey {
			t.Fatalf("background build key = %q, want %q", key, goKey)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("language-filtered call was blocked by another report's cache state")
	}
}

// The inverse cache-state check: once this language is already building, a
// retry for the same language must wait on it instead of starting another build.
func TestCodeHealth_LanguageBuildSeesOwnBuildingState(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{"main.go": "package main\n\nfunc main() {}\n"})
	store := newUnreachableHealthStore(t)
	done := watchHealthBuilds(t)

	goKey := healthCacheKey(root, "go")
	cleanBuildingHealth(t, healthCacheKey(root, ""), goKey)
	buildingHealth.Store(goKey, true)

	res := callCodeHealthWithGraphStore(t, analyze.Deps{}, store, map[string]any{
		"repo": root, "language": "go",
	})
	text := textContentOf(t, res)
	if !strings.Contains(text, "<status>computing</status>") {
		t.Fatalf("language-filtered retry did not report the in-flight build:\n%s", text)
	}
	select {
	case key := <-done:
		t.Fatalf("retry started a duplicate background build under key %q", key)
	case <-time.After(200 * time.Millisecond):
	}
}
