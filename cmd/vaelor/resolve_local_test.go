package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
		if got := localCheckoutFor(ctx, "anatolykoptev/acme-edge", dirs, nil); got != peDir {
			t.Fatalf("want %q, got %q", peDir, got)
		}
	})

	t.Run("no local checkout returns empty (clone fallback)", func(t *testing.T) {
		if got := localCheckoutFor(ctx, "anatolykoptev/does-not-exist", dirs, nil); got != "" {
			t.Fatalf("want empty, got %q", got)
		}
	})

	t.Run("same name different owner returns empty (collision guard)", func(t *testing.T) {
		if got := localCheckoutFor(ctx, "someoneelse/acme-edge", dirs, nil); got != "" {
			t.Fatalf("want empty (remote slug mismatch), got %q", got)
		}
	})

	t.Run("empty dirs returns empty", func(t *testing.T) {
		if got := localCheckoutFor(ctx, "anatolykoptev/acme-edge", nil, nil); got != "" {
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/outsider/widget" {
			_, _ = fmt.Fprint(w, `{"full_name":"outsider/widget"}`)
			return
		}
		// Even a valid GitHub rename must not override the basename guard.
		_, _ = fmt.Fprint(w, `{"full_name":"new-org/widget"}`)
	}))
	defer srv.Close()
	deps.Forges = forge.NewRegistry()
	deps.Forges.Register(forge.GitHub, forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(srv.URL)))
	for _, repo := range []string{"old-org/widget", "https://github.com/old-org/widget.git"} {
		root, cleanup, err := resolveRoot(t.Context(), repo, "", deps)
		cleanup()
		if err != nil || root != dir {
			t.Errorf("%s: got %q, %v, want %q", repo, root, err, dir)
		}
	}
	reject := func(repo, ref string) {
		t.Helper()
		root, cleanup, err := resolveRoot(t.Context(), repo, ref, deps)
		cleanup()
		if err == nil {
			t.Errorf("%s ref %q unexpectedly matched %q", repo, ref, root)
		}
	}
	reject("outsider/widget", "")
	reject("old-org/widget", "v1")
	if err := exec.Command("git", "-C", dir, "remote", "set-url", "origin", "git@github.com:new-org/other.git").Run(); err != nil {
		t.Fatal(err)
	}
	reject("old-org/widget", "")
}
