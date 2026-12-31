package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/strutil"
)

// twoBranchOrigin builds a local origin whose README is "v1" on main and
// "other" on branch other, and returns its file:// URL.
func twoBranchOrigin(t *testing.T) string {
	t.Helper()
	origin := filepath.Join(t.TempDir(), "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit(t, origin)
	mustRun(t, origin, "git", "checkout", "-q", "-b", "other")
	if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, origin, "git", "commit", "-q", "-am", "other")
	mustRun(t, origin, "git", "checkout", "-q", "main")
	return "file://" + origin
}

// TestCloneRepo_ConcurrentRefsReadTheirOwnRevision: two refs of one repo
// requested at once, cold and then cached, each yield a tree at that ref.
func TestCloneRepo_ConcurrentRefsReadTheirOwnRevision(t *testing.T) {
	t.Parallel()
	cloneURL := twoBranchOrigin(t)
	dest := t.TempDir()
	want := map[string]string{"main": "v1", "other": "other"}

	for round := range 2 { // cold clone, then cache-hit refresh
		var mu sync.Mutex
		var wg sync.WaitGroup
		paths := map[string]string{}
		for ref := range want {
			wg.Go(func() {
				res, err := CloneRepo(context.Background(), CloneOpts{
					Slug: "test/demo", Ref: ref, DestDir: dest, CloneURL: cloneURL,
				})
				if err != nil {
					t.Errorf("round %d, ref %s: %v", round, ref, err)
					return
				}
				mu.Lock()
				paths[ref] = res.LocalPath
				mu.Unlock()
			})
		}
		wg.Wait()
		// Read only after both calls returned: a shared tree holds one revision.
		for ref, path := range paths {
			assertReadme(t, path, want[ref])
		}
	}
}

// TestCloneRepo_DefaultBranchKeepsItsPathAndIdentity: the default branch stays
// at <owner>_<repo>; a ref clone lives elsewhere but keys as the same repo.
func TestCloneRepo_DefaultBranchKeepsItsPathAndIdentity(t *testing.T) {
	t.Parallel()
	cloneURL := twoBranchOrigin(t)
	dest := t.TempDir()
	clone := func(ref string) string {
		t.Helper()
		res, err := CloneRepo(context.Background(), CloneOpts{
			Slug: "test/demo", Ref: ref, DestDir: dest, CloneURL: cloneURL,
		})
		if err != nil {
			t.Fatalf("clone ref %q: %v", ref, err)
		}
		return res.LocalPath
	}
	def := filepath.Join(dest, "test_demo")
	for _, ref := range []string{"", "HEAD"} {
		if got := clone(ref); got != def {
			t.Fatalf("ref %q cloned to %s, want %s", ref, got, def)
		}
	}
	other := clone("other")
	if other == def {
		t.Fatalf("ref clone shares the default-branch directory %s", def)
	}
	if got, want := strutil.RepoKey(other), strutil.RepoKey(def); got != want {
		t.Fatalf("RepoKey of ref clone = %s, want %s", got, want)
	}
	if got := strutil.RepoName(other); got != "test_demo" {
		t.Fatalf("RepoName of ref clone = %q, want test_demo", got)
	}
}

// TestCloneRepo_RejectsOptionLikeRef: a ref starting with "-" is refused
// before any git process runs, also over an existing clone.
func TestCloneRepo_RejectsOptionLikeRef(t *testing.T) {
	t.Parallel()
	dest := t.TempDir()
	for _, ref := range []string{"-q", "--upload-pack=true"} {
		// A directory already at the destination takes the refresh path.
		if err := os.MkdirAll(strutil.CloneRefDir(filepath.Join(dest, "test_demo"), ref), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := CloneRepo(context.Background(), CloneOpts{
			Slug: "test/demo", Ref: ref, DestDir: dest, CloneURL: "file:///unused",
		})
		if !errors.Is(err, ErrInvalidRef) {
			t.Fatalf("ref %q: err = %v, want ErrInvalidRef", ref, err)
		}
	}
}
