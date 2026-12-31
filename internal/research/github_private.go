package research

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/anatolykoptev/vaelor/internal/forge"
)

// researchClient is a source that may carry research credentials.
type researchClient interface {
	Authenticated() bool
	MayReadPrivate(owner string) bool
	PrivateOwnerGroups() [][]string
	SearchPrivateRepos(ctx context.Context, query string, group int) (forge.RepoSearchPage, error)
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
