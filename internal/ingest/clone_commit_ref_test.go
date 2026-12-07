package ingest

import (
	"context"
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
