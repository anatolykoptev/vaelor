package research

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/anatolykoptev/go-kit/rerank"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"golang.org/x/sync/errgroup"
)

// GitHub allows ten code searches a minute for each token. This is the most
// one request sends with one of them.
const codeSearchesPerToken = 3

// codeSearchQueries turns a description into at most n short queries. Code
// search wants every word of a query in one file, so a sentence finds nothing.
// Pairs of neighbouring words keep a word that the code does not have from
// spoiling more than its own pair. Longer words are taken to be rarer.
func codeSearchQueries(text string, n int) []string {
	var words []string
	for _, field := range strings.Fields(strings.ToLower(text)) {
		// A leading "-" would exclude the word.
		word := strings.Trim(field, "-_.,/'?")
		if len(word) > 2 && !taskSeparator(word) && !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	if len(words) == 0 || n < 1 {
		return nil
	}
	if keep := 2 * n; len(words) > keep {
		longest := slices.Clone(words)
		slices.SortStableFunc(longest, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
		words = slices.DeleteFunc(words, func(w string) bool { return !slices.Contains(longest[:keep], w) })
	}
	var queries []string
	for i := 0; i < len(words); i += 2 {
		// A last word on its own shares the one before it.
		from := max(0, min(i, len(words)-2))
		queries = append(queries, strings.Join(words[from:min(from+2, len(words))], " "))
	}
	return queries
}

// searchPublicCode looks for the public phrase inside the confirmed public
// candidates and records the files to read in each. It needs the shared token.
// One search covers every candidate and one deadline covers all searches.
func (out *GitHubReport) searchPublicCode(ctx context.Context, q GitHubQuery, model []string, discovery bool, access researchClient, opened []openedProject) {
	ok, alsoPrivate := access.SharedCodeSearch()
	if !ok || ctx.Err() != nil || !plainText(q.Query) {
		return
	}
	var qualifiers string
	index := make(map[string]int)
	for i, p := range opened {
		if p.ok && !p.scan.Private {
			index[strings.ToLower(p.scan.Repo)] = i
			qualifiers += " repo:" + p.scan.Repo
		}
	}
	if len(index) == 0 {
		return
	}
	if q.Language != "" {
		qualifiers += " language:" + q.Language
	}
	allowed := codeSearchesPerToken
	if discovery && alsoPrivate {
		// The private searches of this token take the other two.
		allowed = 1
	}
	model = model[:min(len(model), 1, allowed-1)]
	phrases := codeSearchQueries(q.Query, allowed-len(model))
	plain := len(phrases)
	phrases = append(phrases, model...)
	limited, cancel := context.WithTimeout(ctx, cmp.Or(q.codeSearchLimit, codeSearchTimeout))
	defer cancel()
	hits := make([][]forge.CodeHit, len(phrases))
	partial := make([]bool, len(phrases))
	errs := make([]error, len(phrases))
	var running errgroup.Group
	for i, phrase := range phrases {
		out.Queries = append(out.Queries, phrase+qualifiers)
		if i >= plain {
			out.ModelQueries = append(out.ModelQueries, phrase+qualifiers)
		}
		running.Go(func() error {
			hits[i], partial[i], errs[i] = access.SearchPublicCode(limited, phrase+qualifiers)
			return nil
		})
	}
	_ = running.Wait()
	if err := cmp.Or(errs...); err != nil {
		out.Warnings = append(out.Warnings, "code search: "+sourceIssue(err))
	}
	if slices.Contains(partial, true) {
		out.Warnings = append(out.Warnings, "GitHub reported incomplete code search results")
	}
	lists := make([][]string, len(hits))
	for i := range hits {
		for _, hit := range hits[i] {
			if _, asked := index[strings.ToLower(hit.Repo)]; asked && !hit.Private {
				out.note(hit.Repo, Finding{Phrase: phrases[i], Model: i >= plain, Code: true})
				lists[i] = append(lists[i], strings.ToLower(hit.Repo)+"\x00"+hit.Path)
			}
		}
	}
	for _, ranked := range rerank.RRF(0, lists...) {
		repo, file, _ := strings.Cut(ranked.ID, "\x00")
		opened[index[repo]].found = append(opened[index[repo]].found, file)
	}
}
