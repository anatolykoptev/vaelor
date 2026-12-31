package forge

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"testing"

	kitcache "github.com/anatolykoptev/go-kit/cache"
	"github.com/anatolykoptev/vaelor/internal/cache"
)

func TestGitHubCodeTotalProducerEvidence(t *testing.T) {
	t.Parallel()
	const row = `{"name":"a.go","path":"a.go","html_url":"https://github.com/o/r/blob/main/a.go","repository":{"full_name":"o/r"},"text_matches":[{"fragment":"needle x","matches":[{"text":"needle","indices":[0,6]}]}]}`
	for _, tc := range []struct {
		name, body string
		wantTotal  int
		known      bool
	}{
		{"provider count", `{"total_count":40,"items":[` + row + `]}`, 40, true},
		{"provider incomplete", `{"total_count":40,"incomplete_results":true,"items":[` + row + `]}`, 1, false},
		{"provider count omitted", `{"items":[` + row + `]}`, 1, false},
		{"deduplicated sample", `{"total_count":2,"items":[` + row + `,` + row + `]}`, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := fixtureForge(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/search/code" {
					t.Errorf("unexpected route %s", r.URL.Path)
				}
				fmt.Fprint(w, tc.body)
			}))
			result, err := g.SearchCode(t.Context(), "needle", nil, SearchCodeOptions{Engine: "github", PerPage: 10, MaxResults: 5})
			if err != nil || result.Total != tc.wantTotal || result.TotalKnown != tc.known || len(result.Results) != 1 {
				t.Fatalf("count provenance lost: %+v (%v)", result, err)
			}
		})
	}
}

func TestGitHubCodeLegacyCacheDoesNotInventKnownTotal(t *testing.T) {
	t.Parallel()
	c := kitcache.New(kitcache.Config{L1MaxItems: 16})
	opt := SearchCodeOptions{Engine: "github", PerPage: 10, MaxResults: 1}
	perPage, maxResults := resolveSearchParams(opt.PerPage, opt)
	q, err := buildGitHubCodeSearchQuery("needle", nil, opt.ExcludeRepos, opt.FileExtensions, opt.Language, opt.ExcludePaths)
	if err != nil {
		t.Fatal(err)
	}
	sort, order, err := validateGitHubCodeSearchSortOrder(opt.Sort, opt.Order)
	if err != nil {
		t.Fatal(err)
	}
	key := cache.Key("github:code:search:v2", q, sort, order, strconv.Itoa(perPage), strconv.Itoa(normalizePage(opt.Page)), strconv.Itoa(maxResults), strconv.Itoa(opt.MinStars), strconv.Itoa(opt.MaxFragmentChars), strconv.Itoa(opt.MaxTotalChars), strconv.Itoa(opt.ContextLines), strconv.Itoa(opt.ContextResults))
	// v1.85/legacy cache records do not contain positive count provenance.
	c.Set(context.Background(), key, []byte(`{"Results":[{"Repo":"o/r","Path":"a.go","Engine":"github","Content":"needle"}],"Total":99,"Query":"needle"}`))
	g := fixtureForge(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected network on seeded cache hit")
		http.Error(w, "unexpected", 500)
	}), WithCache(c))
	result, err := g.SearchCode(t.Context(), "needle", nil, opt)
	if err != nil || len(result.Results) != 1 || result.TotalKnown || result.Total != 1 {
		t.Fatalf("legacy cache invented a precise total: %+v (%v)", result, err)
	}
}
