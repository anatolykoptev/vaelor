package research

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/anatolykoptev/go-kit/rerank"
	"github.com/anatolykoptev/vaelor/internal/forge"
)

// researchClient is a source that may carry research credentials.
type researchClient interface {
	Authenticated() bool
	MayReadPrivate(owner string) bool
	PrivateOwnerGroups() [][]string
	SearchPrivateRepos(ctx context.Context, query string, group int) (forge.RepoSearchPage, error)
	SearchPrivateCode(ctx context.Context, query string, group int) ([]forge.CodeHit, bool, error)
	ResearchNotes() []string
}

var errMissing = errors.New("no such GitHub repository")

func rejectedToken(err error) bool {
	status, ok := forge.GitHubStatus(err)
	return ok && status == http.StatusUnauthorized
}

// hidden reports a repository that must look missing. With a token, only an
// explicit "public" counts as public. The owner is taken from the metadata.
func hidden(access researchClient, meta *forge.RepoMeta) bool {
	public := !meta.Private && (meta.Visibility == "public" ||
		meta.Visibility == "" && (access == nil || !access.Authenticated()))
	owner, _, _ := strings.Cut(meta.FullName, "/")
	return !public && (access == nil || !access.MayReadPrivate(owner))
}

// plainText allows letters, digits, spaces and the punctuation of technical
// names. It lists what is safe, not the known forms of search syntax.
func plainText(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsSpace(r) && !strings.ContainsRune("-_.,+#/'?", r)
	})
}

// searchPrivate adds one search for each token, limited to its owners, with
// the same public phrase. A failing owner does not stop the others.
func (out *GitHubReport) searchPrivate(ctx context.Context, language, phrase string, access researchClient) [][]forge.RepoSearchResult {
	var pages [][]forge.RepoSearchResult
	for i, owners := range access.PrivateOwnerGroups() {
		if ctx.Err() != nil {
			break
		}
		query := strings.TrimSuffix(phrase, " in:readme") + " is:private archived:false fork:false"
		for _, owner := range owners {
			query += " user:" + owner
		}
		if language != "" {
			query += " language:" + language
		}
		out.Queries = append(out.Queries, query)
		page, err := access.SearchPrivateRepos(ctx, query, i)
		if err != nil {
			out.Warnings = append(out.Warnings, "private search for "+strings.Join(owners, ", ")+": "+sourceIssue(err))
			continue
		}
		pages = append(pages, slices.DeleteFunc(slices.Clone(page.Results), func(r forge.RepoSearchResult) bool {
			owner, _, _ := strings.Cut(r.FullName, "/")
			return !r.Private || !slices.ContainsFunc(owners, func(o string) bool { return strings.EqualFold(o, owner) })
		}))
	}
	return pages
}

const notPlainWarning = "private repositories were not searched: the query has characters " +
	"other than letters, digits, spaces and - _ . , + # / ' ?"

// searchPrivateCode searches the code of each owner group for the phrase of the
// description and for the first model phrase. It returns the matching private
// repositories with their files, best first. A group stops at its first failure.
func (out *GitHubReport) searchPrivateCode(ctx context.Context, language, phrase string, model []string, access researchClient) []githubTarget {
	phrases := []string{strings.ToLower(strings.TrimSuffix(phrase, " in:readme"))}
	phrases = append(phrases, model[:min(len(model), 1)]...)
	var lists [][]string
	found := make(map[string]*githubTarget)
	incomplete := false
	for i, owners := range access.PrivateOwnerGroups() {
		for n, text := range phrases {
			if ctx.Err() != nil {
				break
			}
			query := text
			for _, owner := range owners {
				query += " user:" + owner
			}
			if language != "" {
				query += " language:" + language
			}
			out.Queries = append(out.Queries, query)
			if n > 0 {
				out.ModelQueries = append(out.ModelQueries, query)
			}
			hits, partial, err := access.SearchPrivateCode(ctx, query, i)
			if err != nil {
				out.Warnings = append(out.Warnings, "private code search for "+strings.Join(owners, ", ")+": "+sourceIssue(err))
				break
			}
			incomplete = incomplete || partial
			var list []string
			for _, hit := range hits {
				owner, _, _ := strings.Cut(hit.Repo, "/")
				if !hit.Private || !validCandidate(hit.Repo) ||
					!slices.ContainsFunc(owners, func(o string) bool { return strings.EqualFold(o, owner) }) {
					continue
				}
				key := strings.ToLower(hit.Repo)
				if found[key] == nil {
					found[key] = &githubTarget{repo: hit.Repo}
				}
				if !slices.Contains(found[key].matched, hit.Path) {
					found[key].matched = append(found[key].matched, hit.Path)
				}
				list = append(list, key)
			}
			lists = append(lists, list)
		}
	}
	if incomplete {
		out.Warnings = append(out.Warnings, "GitHub reported incomplete code search results")
	}
	var targets []githubTarget
	for _, hit := range rerank.RRF(0, lists...) {
		targets = append(targets, *found[hit.ID])
	}
	return targets
}

// privateTargets fills the private slots by turns from code search and from
// repository search, so that neither can push out the other.
func privateTargets(code, named []githubTarget) []githubTarget {
	var out []githubTarget
	for i := 0; i < max(len(code), len(named)); i++ {
		for _, list := range [][]githubTarget{code, named} {
			if i >= len(list) || len(out) == githubMaxRepos ||
				slices.ContainsFunc(out, func(t githubTarget) bool { return strings.EqualFold(t.repo, list[i].repo) }) {
				continue
			}
			out = append(out, list[i])
		}
	}
	return out
}

// selectApart picks public and private examples separately, so that neither
// can push out or bury the other.
func (out *GitHubReport) selectApart(q GitHubQuery, publicOnly bool) {
	var public, private []Example
	for _, e := range out.Examples {
		if e.Private {
			private = append(private, e)
		} else {
			public = append(public, e)
		}
	}
	if len(private) > 0 {
		local := slices.Clone(out.Local)
		out.Examples = private
		out.selectExamples(q, publicOnly)
		// The public selection keeps the local row of the top private one.
		out.PrivateExamples, out.Local = out.Examples, local
	}
	out.Examples = public
	if out.Examples == nil {
		out.Examples = []Example{}
	}
	out.selectExamples(q, publicOnly)
}
