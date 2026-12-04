package forge

import (
	"fmt"

	"github.com/anatolykoptev/vaelor/internal/slugparse"
)

// RepoKey derives the canonical identity for a repository identifier.
//
// This is the one repository-identity rule shared by the learnings store
// (read and write) and the derived PR URL:
//
//   - GitHub inputs (and bare slugs) keep the existing bare "owner/repo"
//     convention ("https://github.com/o/r", "github.com/o/r" and "o/r" all
//     collapse to "o/r").
//   - GitLab inputs keep the forge in the identity as "gitlab.com/<slug>" so
//     a GitLab repository can never share an identity with the GitHub
//     repository that has the same path (e.g. "gitlab.com/o/r" and
//     "https://github.com/o/r" are distinct). GitLab subgroup paths
//     ("group/sub/repo") are preserved verbatim.
//   - Values the parser rejects (e.g. local paths, malformed inputs) keep
//     their raw value.
func RepoKey(repo string) string {
	slug, err := parseIdentitySlug(repo)
	if err != nil {
		return repo
	}
	if DetectForge(repo) == GitLab {
		return "gitlab.com/" + slug
	}
	return slug
}

// PRURL derives the canonical PR/merge-request URL for a repository.
// GitHub inputs produce "https://github.com/<slug>/pull/<pr>"; GitLab inputs
// produce "https://gitlab.com/<slug>/-/merge_requests/<pr>". Rejected values
// fall back to the GitHub-shaped URL with the raw slug, matching the
// historical best-effort behaviour.
func PRURL(repo string, pr int) string {
	slug, err := parseIdentitySlug(repo)
	if err != nil {
		return fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr)
	}
	if DetectForge(repo) == GitLab {
		return fmt.Sprintf("https://gitlab.com/%s/-/merge_requests/%d", slug, pr)
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", slug, pr)
}

// parseIdentitySlug extracts the canonical path slug for the identity rule.
// GitHub inputs use the strict two-segment contract; GitLab inputs allow
// subgroup paths ("group/sub/repo"). Anything the parser rejects returns the
// error unchanged so callers keep the raw input.
func parseIdentitySlug(repo string) (string, error) {
	opts := slugparse.Options{}
	if DetectForge(repo) == GitLab {
		opts = slugparse.Options{AllowSubgroups: true}
	}
	return slugparse.ParseWithOptions(repo, opts)
}
