package forge

import "testing"

func TestRepoKey_GitHubBareConvention(t *testing.T) {
	for _, in := range []string{
		"owner/repo",
		"github.com/owner/repo",
		"https://github.com/owner/repo",
		"git@github.com:owner/repo.git",
	} {
		if got := RepoKey(in); got != "owner/repo" {
			t.Errorf("RepoKey(%q) = %q, want owner/repo", in, got)
		}
	}
}

func TestRepoKey_GitLabPreservesForge(t *testing.T) {
	for _, in := range []string{
		"gitlab.com/owner/repo",
		"https://gitlab.com/owner/repo",
		"git@gitlab.com:owner/repo.git",
	} {
		if got := RepoKey(in); got != "gitlab.com/owner/repo" {
			t.Errorf("RepoKey(%q) = %q, want gitlab.com/owner/repo", in, got)
		}
	}
	// GitLab subgroup paths are preserved verbatim.
	if got := RepoKey("https://gitlab.com/group/sub/repo"); got != "gitlab.com/group/sub/repo" {
		t.Errorf("RepoKey subgroup = %q, want gitlab.com/group/sub/repo", got)
	}
	// GitHub and GitLab inputs with the same path stay distinct.
	if RepoKey("https://github.com/owner/repo") == RepoKey("https://gitlab.com/owner/repo") {
		t.Error("GitHub and GitLab with the same path must not share a RepoKey")
	}
}

func TestRepoKey_RejectedKeepsRaw(t *testing.T) {
	if got := RepoKey("not-a-valid-slug"); got != "not-a-valid-slug" {
		t.Errorf("RepoKey rejected = %q, want not-a-valid-slug", got)
	}
}

func TestPRURL_ForgeDerived(t *testing.T) {
	if got := PRURL("https://github.com/owner/repo", 9); got != "https://github.com/owner/repo/pull/9" {
		t.Errorf("PRURL GitHub = %q", got)
	}
	if got := PRURL("owner/repo", 9); got != "https://github.com/owner/repo/pull/9" {
		t.Errorf("PRURL bare = %q", got)
	}
	if got := PRURL("https://gitlab.com/owner/repo", 9); got != "https://gitlab.com/owner/repo/-/merge_requests/9" {
		t.Errorf("PRURL GitLab = %q", got)
	}
	if got := PRURL("https://gitlab.com/group/sub/repo", 9); got != "https://gitlab.com/group/sub/repo/-/merge_requests/9" {
		t.Errorf("PRURL GitLab subgroup = %q", got)
	}
	// Rejected value falls back to the raw GitHub-shaped URL.
	if got := PRURL("not-a-valid-slug", 9); got != "https://github.com/not-a-valid-slug/pull/9" {
		t.Errorf("PRURL rejected = %q", got)
	}
}
