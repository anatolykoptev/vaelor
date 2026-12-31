package ingest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// commitRefOrigin builds a local origin with five commits (gitInit's "initial"
// plus c2..c5) and a tag on the tip. It returns the origin path, the full id of
// the non-tip commit HEAD~2 and that commit's README content.
func commitRefOrigin(t *testing.T) (origin, midSHA, midContent string) {
	t.Helper()
	origin = filepath.Join(t.TempDir(), "origin")
	if err := os.MkdirAll(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	gitInit(t, origin)
	for i := 2; i <= 5; i++ {
		content := "content-" + strconv.Itoa(i)
		if err := os.WriteFile(filepath.Join(origin, "README.md"), []byte(content+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustRun(t, origin, "git", "add", ".")
		mustRun(t, origin, "git", "commit", "-q", "-m", "c"+strconv.Itoa(i))
		if i == 3 {
			midContent = content
		}
	}
	mustRun(t, origin, "git", "tag", "v-test")
	return origin, gitOut(t, origin, "rev-parse", "HEAD~2"), midContent
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

func assertReadme(t *testing.T, dest, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dest, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	if got := string(data); got != want+"\n" {
		t.Fatalf("README.md = %q, want %q", got, want+"\n")
	}
}

// TestRunClone_FullCommitSHARef asserts runClone at the full id of a non-tip
// commit leaves HEAD at that commit and the working tree at its content.
//
// Mutation: remove the hex fallback in runClone (the isHexCommitRef branch)
// -> this test goes RED by assertion: the --branch clone fails with
// "Remote branch <sha> not found" and runClone returns an error.
func TestRunClone_FullCommitSHARef(t *testing.T) {
	t.Parallel()
	origin, sha, wantContent := commitRefOrigin(t)
	dest := filepath.Join(t.TempDir(), "clone")

	if err := runClone(context.Background(), "file://"+origin, sha, dest, nil); err != nil {
		t.Fatalf("runClone at full SHA %s: %v", sha, err)
	}
	if got := gitOut(t, dest, "rev-parse", "HEAD"); got != sha {
		t.Fatalf("HEAD = %s, want %s", got, sha)
	}
	assertReadme(t, dest, wantContent)
}

// TestRunClone_AbbreviatedCommitSHARef asserts the same for an abbreviated id:
// it cannot be fetched by name, so the remote heads are fetched blobless and
// the abbreviation is checked out.
//
// Mutation: remove the hex fallback in runClone -> this test goes RED by
// assertion (same failure as above).
func TestRunClone_AbbreviatedCommitSHARef(t *testing.T) {
	t.Parallel()
	origin, sha, wantContent := commitRefOrigin(t)
	dest := filepath.Join(t.TempDir(), "clone")
	short := sha[:10]

	if err := runClone(context.Background(), "file://"+origin, short, dest, nil); err != nil {
		t.Fatalf("runClone at abbreviated SHA %s: %v", short, err)
	}
	if got := gitOut(t, dest, "rev-parse", "HEAD"); got != sha {
		t.Fatalf("HEAD = %s, want %s (abbreviation %s)", got, sha, short)
	}
	assertReadme(t, dest, wantContent)
}

// TestRunClone_BranchAndTagRefsStillClone is a plain control: a branch and a
// tag ref take the unchanged --branch path and clone the tip.
func TestRunClone_BranchAndTagRefsStillClone(t *testing.T) {
	t.Parallel()
	origin, _, _ := commitRefOrigin(t)

	for _, ref := range []string{"main", "v-test"} {
		dest := filepath.Join(t.TempDir(), "clone-"+ref)
		if err := runClone(context.Background(), "file://"+origin, ref, dest, nil); err != nil {
			t.Fatalf("runClone at ref %q: %v", ref, err)
		}
		assertReadme(t, dest, "content-5")
	}
}

// TestRunClone_CommitOnlyOnNonDefaultBranch asserts the "fetch all heads"
// claim in cloneCommitRef's doc: an abbreviated id of a commit that exists
// only on a non-default branch is resolved locally after fetching every
// head, and the checkout lands on that commit.
//
// Mutation: fetch only the default branch's heads in the abbreviated path
// (e.g. "fetch origin main" instead of "fetch origin") -> the abbreviation
// is unresolvable, checkout fails and this test goes RED by assertion.
func TestRunClone_CommitOnlyOnNonDefaultBranch(t *testing.T) {
	t.Parallel()
	origin, _, _ := commitRefOrigin(t)
	mustRun(t, origin, "git", "checkout", "-q", "-b", "side")
	if err := os.WriteFile(filepath.Join(origin, "side.md"), []byte("side\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustRun(t, origin, "git", "add", ".")
	mustRun(t, origin, "git", "commit", "-q", "-m", "side-commit")
	sideSHA := gitOut(t, origin, "rev-parse", "HEAD")
	mustRun(t, origin, "git", "checkout", "-q", "main")

	dest := filepath.Join(t.TempDir(), "clone")
	short := sideSHA[:10]

	if err := runClone(context.Background(), "file://"+origin, short, dest, nil); err != nil {
		t.Fatalf("runClone at abbreviated SHA %s on a non-default branch: %v", short, err)
	}
	if got := gitOut(t, dest, "rev-parse", "HEAD"); got != sideSHA {
		t.Fatalf("HEAD = %s, want %s (abbreviation %s, side branch only)", got, sideSHA, short)
	}
}

// TestRunClone_HexCloneFailureCarriesFirstAttemptOutput asserts that when a
// hex-looking ref fails both the --branch clone and the pinned-commit
// fallback, the returned error carries git's own sentence from the first
// attempt (sanitized), not only the fallback's report. Full and abbreviated
// ids are covered.
//
// Mutation: drop sanitizeGitOutput(string(out)) from the hex-branch Errorf
// in runClone -> the error keeps only the "commit-id fallback:" report,
// and this test goes RED by assertion.
func TestRunClone_HexCloneFailureCarriesFirstAttemptOutput(t *testing.T) {
	t.Parallel()
	origin, _, _ := commitRefOrigin(t)

	cases := []struct{ name, ref string }{
		{"full", strings.Repeat("cd", 20)},
		{"abbreviated", strings.Repeat("cd", 5)},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dest := filepath.Join(t.TempDir(), "clone-"+tc.name)
			err := runClone(context.Background(), "file://"+origin, tc.ref, dest, nil)
			if err == nil {
				t.Fatalf("runClone at unknown hex ref %s: expected error, got nil", tc.ref)
			}
			if !strings.Contains(err.Error(), "Remote branch") {
				t.Errorf("error missing the first attempt's git output:\n%s", err)
			}
			if !strings.Contains(err.Error(), "commit-id fallback:") {
				t.Errorf("error missing the fallback report:\n%s", err)
			}
		})
	}
}

// TestRunClone_UnknownCommitSHARefErrors is a plain control: a full-length id
// the origin does not have returns an error (no fallback to the default
// branch) and leaves no half-built dest behind for the caller's retry.
func TestRunClone_UnknownCommitSHARefErrors(t *testing.T) {
	t.Parallel()
	origin, _, _ := commitRefOrigin(t)
	dest := filepath.Join(t.TempDir(), "clone")
	unknown := strings.Repeat("ab", 20) // 40 hex characters, absent from origin

	if err := runClone(context.Background(), "file://"+origin, unknown, dest, nil); err == nil {
		t.Fatal("runClone at unknown SHA: expected error, got nil")
	}
	if _, err := os.Stat(dest); err == nil {
		t.Fatalf("failed clone left a half-built dest at %s", dest)
	}
}

// TestGitOutputError_EmptyOutputHasNoBlankLine asserts the error built from a
// failed git child carries the sanitised output on a new line when there is
// any, and is the bare err text — no trailing newline — when the child
// printed nothing.
// Mutation: put "%w\n%s" back (always appends the newline).
func TestGitOutputError_EmptyOutputHasNoBlankLine(t *testing.T) {
	t.Parallel()
	base := errors.New("exit status 128")
	withOut := gitOutputError("", base, []byte("fatal: boom"))
	if withOut.Error() != "exit status 128\nfatal: boom" {
		t.Errorf("non-empty output shape = %q", withOut.Error())
	}
	empty := gitOutputError("", base, nil)
	if empty.Error() != "exit status 128" {
		t.Errorf("empty output shape = %q, want bare err text", empty.Error())
	}
	prefixed := gitOutputError("git fetch", base, nil)
	if prefixed.Error() != "git fetch: exit status 128" {
		t.Errorf("prefixed empty shape = %q", prefixed.Error())
	}
	prefixedOut := gitOutputError("git fetch", base, []byte("fatal: boom"))
	if prefixedOut.Error() != "git fetch: exit status 128\nfatal: boom" {
		t.Errorf("prefixed non-empty shape = %q", prefixedOut.Error())
	}
}

// TestGitFailureWithoutOutput_NoTrailingNewline drives every production site
// that wraps a failed git child (runClone, the commit-id fallback steps,
// refreshClone's fetch and reset) with a git that exits 1 and prints nothing:
// the error must be the bare text, with no blank line after it.
// Mutation: put fmt.Errorf("%w\n%s", err, sanitizeGitOutput(string(out))) back at
// any one of those call sites in clone.go and the matching case fails.
func TestGitFailureWithoutOutput_NoTrailingNewline(t *testing.T) { // not parallel: PATH is process-wide
	fakeGit := func(t *testing.T, script string) {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
	}
	ctx := context.Background()

	t.Run("runClone", func(t *testing.T) {
		fakeGit(t, "exit 1")
		err := runClone(ctx, "file:///nowhere", "main", filepath.Join(t.TempDir(), "d"), nil)
		if err == nil || err.Error() != "exit status 1" {
			t.Fatalf("runClone error = %q, want %q", err, "exit status 1")
		}
	})
	t.Run("commit-id fallback", func(t *testing.T) {
		fakeGit(t, "exit 1")
		err := runClone(ctx, "file:///nowhere", strings.Repeat("ab", 20), filepath.Join(t.TempDir(), "d"), nil)
		if err == nil {
			t.Fatal("runClone with a failing git: expected an error")
		}
		if strings.Contains(err.Error(), "\n\n") || strings.HasSuffix(err.Error(), "\n") {
			t.Errorf("blank line in the error: %q", err)
		}
	})
	t.Run("refresh fetch", func(t *testing.T) {
		fakeGit(t, "exit 1")
		err := refreshClone(ctx, t.TempDir(), "main", "file:///nowhere", "", "", nil)
		if err == nil || err.Error() != "git fetch: exit status 1" {
			t.Fatalf("refreshClone error = %q, want %q", err, "git fetch: exit status 1")
		}
	})
	t.Run("refresh reset", func(t *testing.T) {
		fakeGit(t, `case "$*" in *" reset --hard"*) exit 1;; esac`)
		err := refreshClone(ctx, t.TempDir(), "main", "file:///nowhere", "", "", nil)
		if err == nil || err.Error() != "git reset: exit status 1" {
			t.Fatalf("refreshClone error = %q, want %q", err, "git reset: exit status 1")
		}
	})
}
