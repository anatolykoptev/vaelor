package research

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/anatolykoptev/vaelor/internal/forge"
	"golang.org/x/sync/errgroup"
)

// requestsPerSide is the most GitHub requests in flight for the public side of
// a report, and again for the private side: eight in all, which stays well
// under what GitHub counts as too many at once.
const requestsPerSide = 4

// research finds and inspects the candidates. Public and private candidates
// are two sides with their own report and request slots, so that neither waits
// for the other. The sides are joined public first, whichever ended first. It
// returns the query that ranks examples and the warning about the model.
func (out *GitHubReport) research(ctx context.Context, q GitHubQuery, client githubSource, targets []githubTarget, suggested func() ([]string, string)) (GitHubQuery, string) {
	var public, private GitHubReport
	if len(targets) > 0 {
		public.inspect(ctx, limit(client), q, targets, true, nil, false)
		out.join(&public)
		return q, ""
	}
	var added []string
	var warning string
	ranked := q
	discovered := make(chan struct{})
	var running errgroup.Group
	running.Go(func() error {
		source := limit(client)
		var found []githubTarget
		func() {
			defer close(discovered)
			found, added, warning = public.discover(ctx, q, source, suggested)
			// Source code is written in Latin script. A description without
			// any cannot rank examples, so rank them by the model phrases.
			if len(added) > 0 && !strings.ContainsFunc(q.Query, func(r rune) bool { return unicode.Is(unicode.Latin, r) }) {
				ranked.Query = strings.Join(added, " ")
			}
		}()
		public.inspect(ctx, source, ranked, found, plainText(q.Query), added, true)
		return nil
	})
	running.Go(func() error {
		source := limit(client)
		access, ok := source.(researchClient)
		phrases := discoveryPhrases(q.Query)
		if !ok || len(access.PrivateOwnerGroups()) == 0 || len(phrases) == 0 || !plainText(q.Query) {
			return nil
		}
		pages, rejected := private.searchPrivate(ctx, q, phrases[0], access)
		<-discovered
		code := private.searchPrivateCode(ctx, q, phrases[0], added, rejected, access)
		query, suggestedQueries := rankingQueries(q.Query, added)
		found := privateTargets(code, mergeTargets(pages, query, suggestedQueries...))
		private.inspect(ctx, source, ranked, found, false, nil, true)
		return nil
	})
	_ = running.Wait()
	out.join(&public)
	out.join(&private)
	return ranked, warning
}

// join adds one side to the report.
func (out *GitHubReport) join(side *GitHubReport) {
	out.Queries = append(out.Queries, side.Queries...)
	out.ModelQueries = append(out.ModelQueries, side.ModelQueries...)
	out.Warnings = append(out.Warnings, side.Warnings...)
	out.Examples = append(out.Examples, side.Examples...)
	for _, scan := range side.Projects {
		scan.FoundBy = side.found[strings.ToLower(scan.Repo)]
		out.Projects = append(out.Projects, scan)
	}
}

func (out *GitHubReport) warnOnce(warning string) {
	if !slices.Contains(out.Warnings, warning) {
		out.Warnings = append(out.Warnings, warning)
	}
}

// inspect reads the candidates at the same time and reports every one of them
// in their own order, also those the time budget cut short. codeSearch allows
// looking inside the public ones with the shared token.
func (out *GitHubReport) inspect(ctx context.Context, client githubSource, q GitHubQuery, targets []githubTarget, codeSearch bool, model []string, discovery bool) {
	opened := make([]openedProject, len(targets))
	// Reading starts once every candidate is open, so that one search covers
	// them all. A candidate that does not answer must leave time to read the
	// others, so opening has at most half of what is left.
	opens := ctx
	if deadline, ok := ctx.Deadline(); ok {
		half, cancel := context.WithDeadline(ctx, time.Now().Add(time.Until(deadline)/2))
		defer cancel()
		opens = half
	}
	var opening errgroup.Group
	for i, t := range targets {
		opening.Go(func() error {
			opened[i] = openProject(opens, client, t)
			return nil
		})
	}
	_ = opening.Wait()
	if access, ok := client.(researchClient); ok && codeSearch && q.Path == "" {
		out.searchPublicCode(ctx, q, model, discovery, access, opened)
	}
	scans := make([]ProjectScan, len(targets))
	examples := make([][]Example, len(targets))
	var reading errgroup.Group
	for i := range opened {
		reading.Go(func() error {
			scans[i], examples[i] = opened[i].inspect(ctx, client, q)
			return nil
		})
	}
	_ = reading.Wait()
	out.Projects = append(out.Projects, scans...)
	for _, found := range examples {
		out.Examples = append(out.Examples, found...)
	}
}

// slots bounds the requests of one side that are in flight.
type slots chan struct{}

func held[T any](ctx context.Context, s slots, request func() (T, error)) (T, error) {
	select {
	case s <- struct{}{}:
	case <-ctx.Done():
		var none T
		return none, ctx.Err()
	}
	defer func() { <-s }()
	return request()
}

type limitedSource struct {
	source githubSource
	slots  slots
}

// limitedResearch also bounds the searches of a client with research
// credentials.
type limitedResearch struct {
	limitedSource
	researchClient
}

func limit(client githubSource) githubSource {
	limited := limitedSource{client, make(slots, requestsPerSide)}
	if access, ok := client.(researchClient); ok {
		return limitedResearch{limited, access}
	}
	return limited
}

func (l limitedSource) SearchRepos(ctx context.Context, query, sort string) (forge.RepoSearchPage, error) {
	return held(ctx, l.slots, func() (forge.RepoSearchPage, error) { return l.source.SearchRepos(ctx, query, sort) })
}

func (l limitedSource) FetchRepoMeta(ctx context.Context, repo string) (*forge.RepoMeta, error) {
	return held(ctx, l.slots, func() (*forge.RepoMeta, error) { return l.source.FetchRepoMeta(ctx, repo) })
}

func (l limitedSource) SourceTree(ctx context.Context, repo, pin string) (forge.SourceTree, error) {
	return held(ctx, l.slots, func() (forge.SourceTree, error) { return l.source.SourceTree(ctx, repo, pin) })
}

func (l limitedSource) FileAtCommit(ctx context.Context, repo, commit, file string) (string, error) {
	return held(ctx, l.slots, func() (string, error) { return l.source.FileAtCommit(ctx, repo, commit, file) })
}

func (l limitedResearch) SearchPrivateRepos(ctx context.Context, query string, group int) (forge.RepoSearchPage, error) {
	return held(ctx, l.slots, func() (forge.RepoSearchPage, error) { return l.researchClient.SearchPrivateRepos(ctx, query, group) })
}

type codeAnswer struct {
	hits       []forge.CodeHit
	incomplete bool
}

func (l limitedResearch) SearchPrivateCode(ctx context.Context, query string, group int) ([]forge.CodeHit, bool, error) {
	answer, err := held(ctx, l.slots, func() (codeAnswer, error) {
		hits, incomplete, err := l.researchClient.SearchPrivateCode(ctx, query, group)
		return codeAnswer{hits, incomplete}, err
	})
	return answer.hits, answer.incomplete, err
}

func (l limitedResearch) SearchPublicCode(ctx context.Context, query string) ([]forge.CodeHit, bool, error) {
	answer, err := held(ctx, l.slots, func() (codeAnswer, error) {
		hits, incomplete, err := l.researchClient.SearchPublicCode(ctx, query)
		return codeAnswer{hits, incomplete}, err
	})
	return answer.hits, answer.incomplete, err
}
