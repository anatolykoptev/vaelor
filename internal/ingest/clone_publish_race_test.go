package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// These tests exercise the cross-process publish race in CloneRepo's cold
// clone flight (#1130 N1): the os.Stat(localPath) check and the publish
// rename are not atomic, so another process can publish localPath in between
// and the rename fails ENOTEMPTY although a complete clone exists. They swap
// runCloneFn for the fakeCloneTree builder and publishRenameFn for a stub
// that deterministically reproduces the interleaving, the same seam shape as
// clone_singleflight_test.go.
//
// Mutation: drop the re-Stat on rename error (return the wrapped error
// straight away) -> TestCloneRepo_PublishRenameRace_ServesExisting fails.
//
// NOTE: deliberately NOT t.Parallel — these tests swap the package-level
// runCloneFn/publishRenameFn seams (see clone_singleflight_test.go).

// TestCloneRepo_PublishRenameRace_ServesExisting: another process wins the
// race — it publishes localPath between the flight's Stat and the rename, so
// the rename fails ENOTEMPTY. CloneRepo must re-stat, drop the tmp sibling
// and serve the existing tree untouched.
func TestCloneRepo_PublishRenameRace_ServesExisting(t *testing.T) {
	tmp := t.TempDir()
	dest := filepath.Join(tmp, "workspace")

	origClone := runCloneFn
	origRename := publishRenameFn
	t.Cleanup(func() { runCloneFn = origClone; publishRenameFn = origRename })
	runCloneFn = func(_ context.Context, _, _ string, d string, _ []string) error {
		return fakeCloneTree(d)
	}

	opts := CloneOpts{Slug: "test/race", DestDir: dest, CloneURL: "file:///unused"}
	localPath := filepath.Join(dest, "test_race")

	publishRenameFn = func(oldpath, newpath string) error {
		// Another process publishes its own complete clone first.
		if err := os.MkdirAll(newpath, dirPerm); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(newpath, "SENTINEL"), []byte("existing\n"), 0o644); err != nil {
			return err
		}
		// The real rename now fails (ENOTEMPTY) because newpath is non-empty.
		return os.Rename(oldpath, newpath)
	}

	res, err := CloneRepo(context.Background(), opts)
	if err != nil {
		t.Fatalf("CloneRepo error: %v", err)
	}
	if res == nil || res.LocalPath != localPath {
		t.Fatalf("LocalPath = %v, want %s", res, localPath)
	}

	// The existing tree is untouched: its SENTINEL content is intact.
	got, err := os.ReadFile(filepath.Join(localPath, "SENTINEL"))
	if err != nil {
		t.Fatalf("read existing SENTINEL: %v", err)
	}
	if string(got) != "existing\n" {
		t.Fatalf("existing SENTINEL content = %q, want %q (existing tree was overwritten)", got, "existing\n")
	}

	// Nothing from the tmp tree was merged in: fakeCloneTree writes SENTINEL
	// with "ok\n", already covered above, and no tmp sibling may be left.
	assertNoTmpSiblings(t, dest)
}

// TestCloneRepo_PublishRenameError_NoExisting: the rename fails and localPath
// still does not exist — behaviour is unchanged: the wrapped error comes back
// and the tmp sibling is removed.
func TestCloneRepo_PublishRenameError_NoExisting(t *testing.T) {
	tmp := t.TempDir()
	dest := filepath.Join(tmp, "workspace")

	origClone := runCloneFn
	origRename := publishRenameFn
	t.Cleanup(func() { runCloneFn = origClone; publishRenameFn = origRename })
	runCloneFn = func(_ context.Context, _, _ string, d string, _ []string) error {
		return fakeCloneTree(d)
	}

	renameErr := errors.New("injected rename failure")
	publishRenameFn = func(oldpath, newpath string) error {
		return renameErr
	}

	opts := CloneOpts{Slug: "test/fail", DestDir: dest, CloneURL: "file:///unused"}
	_, err := CloneRepo(context.Background(), opts)
	if err == nil {
		t.Fatal("CloneRepo succeeded, want wrapped rename error")
	}
	if !strings.Contains(err.Error(), "git clone fail") || !strings.Contains(err.Error(), renameErr.Error()) {
		t.Fatalf("error = %v, want it wrapping %q with the repo name", err, renameErr)
	}

	localPath := filepath.Join(dest, "test_fail")
	if _, statErr := os.Stat(localPath); !os.IsNotExist(statErr) {
		t.Fatalf("localPath stat err = %v, want not-exist", statErr)
	}
	assertNoTmpSiblings(t, dest)
}

func assertNoTmpSiblings(t *testing.T, dest string) {
	t.Helper()
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatalf("read dest dir: %v", err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Fatalf("tmp sibling left in dest dir: %s", e.Name())
		}
	}
}
