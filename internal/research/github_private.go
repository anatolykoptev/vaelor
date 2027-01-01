package research

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/anatolykoptev/go-kit/rerank"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"golang.org/x/sync/errgroup"
)

// researchClient is a source that may carry research credentials.
type researchClient interface {
	Authenticated() bool
	MayReadPrivate(owner string) bool
	PrivateOwnerGroups() [][]string
	SearchPrivateRepos(ctx context.Context, query string, group int) (forge.RepoSearchPage, error)
	SearchPrivateCode(ctx context.Context, query string, group int) ([]forge.CodeHit, bool, error)
	SharedCodeSearch() (ok, alsoPrivate bool)
	SearchPublicCode(ctx context.Context, query string) ([]forge.CodeHit, bool, error)
	ResearchNotes() []string
}

// publicOnlySource is a research client whose private owners are left out, as
// if none were listed.
type publicOnlySource struct {
	githubSource
	researchClient
}

func (publicOnlySource) MayReadPrivate(string) bool     { return false }
func (publicOnlySource) PrivateOwnerGroups() [][]string { return nil }

func (s publicOnlySource) SharedCodeSearch() (ok, alsoPrivate bool) {
	ok, _ = s.researchClient.SharedCodeSearch()
	return ok, false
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

// A group whose repository search and then code search both hang takes 6 s and
// codeSearchTimeout, under half of githubTimeout. The rest is left for the
// public searches and for reading files.
const privateSearchTimeout = githubTimeout / 5

// searchPrivate adds one search for each token, limited to its owners, with
// the same public phrase. The searches run at the same time and are reported in
// the order of the groups. A failing owner does not stop the others. It also
// returns the groups whose token GitHub rejected.
func (out *GitHubReport) searchPrivate(ctx context.Context, q GitHubQuery, phrase string, access researchClient) ([][]forge.RepoSearchResult, map[int]bool) {
	var pages [][]forge.RepoSearchResult
	rejected := make(map[int]bool)
	if ctx.Err() != nil {
		return pages, rejected
	}
	limited, cancel := context.WithTimeout(ctx, cmp.Or(q.privateSearchLimit, privateSearchTimeout))
	defer cancel()
	groups := access.PrivateOwnerGroups()
	found := make([]forge.RepoSearchPage, len(groups))
	errs := make([]error, len(groups))
	var running errgroup.Group
	for i, owners := range groups {
		query := strings.TrimSuffix(phrase, " in:readme") + " is:private archived:false fork:false"
		for _, owner := range owners {
			query += " user:" + owner
		}
		if q.Language != "" {
			query += " language:" + q.Language
		}
		out.Queries = append(out.Queries, query)
		running.Go(func() error {
			found[i], errs[i] = access.SearchPrivateRepos(limited, query, i)
			return nil
		})
	}
	_ = running.Wait()
	for i, owners := range groups {
		if err := errs[i]; err != nil {
			out.Warnings = append(out.Warnings, "private search for "+strings.Join(owners, ", ")+": "+sourceIssue(err))
			rejected[i] = rejectedToken(err)
			continue
		}
		results := slices.DeleteFunc(slices.Clone(found[i].Results), func(r forge.RepoSearchResult) bool {
			owner, _, _ := strings.Cut(r.FullName, "/")
			return !r.Private || !slices.ContainsFunc(owners, func(o string) bool { return strings.EqualFold(o, owner) })
		})
		for _, r := range results {
			out.note(r.FullName, Finding{Phrase: strings.TrimSuffix(phrase, " in:readme")})
		}
		pages = append(pages, results)
	}
	return pages, rejected
}

const notPlainWarning = "private repositories were not searched: the query has characters " +
	"other than letters, digits, spaces and - _ . , + # / ' ?"

// Hanging code searches must leave time to read what the other searches found.
const codeSearchTimeout = 8 * time.Second

// searchPrivateCode searches the code of each owner group for the phrase of the
// description and for the first model phrase. It returns the matching private
// repositories with their files, best first. The groups run at the same time
// and are merged in their order. A group with a rejected token is not searched.
// One deadline covers all.
func (out *GitHubReport) searchPrivateCode(ctx context.Context, q GitHubQuery, phrase string, model []string, rejected map[int]bool, access researchClient) []githubTarget {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(q.codeSearchLimit, codeSearchTimeout))
	defer cancel()
	phrases := []string{strings.ToLower(strings.TrimSuffix(phrase, " in:readme"))}
	phrases = append(phrases, model[:min(len(model), 1)]...)
	groups := access.PrivateOwnerGroups()
	searched := make([]groupCodeSearch, len(groups))
	var running errgroup.Group
	for i, owners := range groups {
		if rejected[i] {
			continue
		}
		var qualifiers string
		for _, owner := range owners {
			qualifiers += " user:" + owner
		}
		if q.Language != "" {
			qualifiers += " language:" + q.Language
		}
		running.Go(func() error {
			searched[i] = searchGroupCode(ctx, phrases, qualifiers, i, access)
			return nil
		})
	}
	_ = running.Wait()
	var lists [][]string
	found := make(map[string]*githubTarget)
	incomplete := false
	for i, owners := range groups {
		group := searched[i]
		for n, query := range group.queries {
			out.Queries = append(out.Queries, query)
			if n > 0 {
				out.ModelQueries = append(out.ModelQueries, query)
			}
		}
		if group.err != nil {
			out.Warnings = append(out.Warnings, "private code search for "+strings.Join(owners, ", ")+": "+sourceIssue(group.err))
		}
		incomplete = incomplete || group.incomplete
		for n, hits := range group.hits {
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
				out.note(hit.Repo, Finding{Phrase: phrases[n], Model: n > 0, Code: true})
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

// groupCodeSearch is what the code searches of one owner group produced.
type groupCodeSearch struct {
	queries    []string // as sent
	hits       [][]forge.CodeHit
	incomplete bool
	err        error
}

// searchGroupCode sends the phrases of one group in order and stops at the
// first failure.
func searchGroupCode(ctx context.Context, phrases []string, qualifiers string, group int, access researchClient) (out groupCodeSearch) {
	for _, phrase := range phrases {
		if out.err = ctx.Err(); out.err != nil {
			break
		}
		query := phrase + qualifiers
		out.queries = append(out.queries, query)
		hits, partial, err := access.SearchPrivateCode(ctx, query, group)
		if err != nil {
			out.err = err
			break
		}
		out.incomplete = out.incomplete || partial
		out.hits = append(out.hits, hits)
	}
	return out
}

// privateTargets fills the private slots by turns from code search and from
// repository search, so that neither can push out the other. A repository that
// both found keeps the matched files, whichever entry took its place.
func privateTargets(code, named []githubTarget) []githubTarget {
	var out []githubTarget
	for i := 0; i < max(len(code), len(named)); i++ {
		for _, list := range [][]githubTarget{code, named} {
			if i >= len(list) {
				continue
			}
			at := slices.IndexFunc(out, func(t githubTarget) bool { return strings.EqualFold(t.repo, list[i].repo) })
			switch {
			case at >= 0 && len(list[i].matched) > 0:
				out[at].matched = list[i].matched
			case at < 0 && len(out) < githubMaxRepos:
				out = append(out, list[i])
			}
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
