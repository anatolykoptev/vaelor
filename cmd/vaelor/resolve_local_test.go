package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
)

// gitInitWithOrigin creates a git repo at dir with origin set to originURL.
func gitInitWithOrigin(t *testing.T, dir, originURL string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", originURL},
	} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// TestLocalCheckoutFor verifies resolveRoot's local-first helper: a slug whose
// repo lives under one of the configured dirs (with a matching origin remote)
// resolves to the local checkout instead of triggering a clone. The remote-slug
// check guards against same-name-different-owner collisions.
func TestLocalCheckoutFor(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	peDir := filepath.Join(base, "acme-edge")
	gitInitWithOrigin(t, peDir, "git@github.com:anatolykoptev/acme-edge.git")
	dirs := []string{base}

	t.Run("matching slug returns local path", func(t *testing.T) {
		if got := localCheckoutFor(ctx, "anatolykoptev/acme-edge", dirs, forge.GitHub); got != peDir {
			t.Fatalf("want %q, got %q", peDir, got)
		}
	})

	t.Run("no local checkout returns empty (clone fallback)", func(t *testing.T) {
		if got := localCheckoutFor(ctx, "anatolykoptev/does-not-exist", dirs, forge.GitHub); got != "" {
			t.Fatalf("want empty, got %q", got)
		}
	})

	t.Run("same name different owner returns empty (collision guard)", func(t *testing.T) {
		if got := localCheckoutFor(ctx, "someoneelse/acme-edge", dirs, forge.GitHub); got != "" {
			t.Fatalf("want empty (remote slug mismatch), got %q", got)
		}
	})

	t.Run("empty dirs returns empty", func(t *testing.T) {
		if got := localCheckoutFor(ctx, "anatolykoptev/acme-edge", nil, forge.GitHub); got != "" {
			t.Fatalf("want empty, got %q", got)
		}
	})
}

func TestResolveRootTransferredCheckout(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "widget")
	gitInitWithOrigin(t, dir, "git@github.com:new-org/widget.git")
	deps := analyze.Deps{LocalRepoDirs: []string{base}, CloneTokenFunc: func(context.Context) (string, error) {
		return "", errors.New("unexpected clone")
	}}
	owners := filepath.Join(base, "utilities", "repo-owner", "owners")
	if err := os.MkdirAll(filepath.Dir(owners), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(owners, []byte("old-org\nNew-Org\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"old-org/widget", "https://github.com/old-org/widget.git"} {
		root, cleanup, err := resolveRoot(t.Context(), repo, "", deps)
		cleanup()
		if err != nil || root != dir {
			t.Errorf("%s: got %q, %v, want %q", repo, root, err, dir)
		}
	}
	if root, cleanup, err := resolveRoot(t.Context(), "outsider/widget", "", deps); err == nil {
		cleanup()
		t.Errorf("unlisted owner matched %q", root)
	}
}
