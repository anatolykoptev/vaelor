package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/forge"
	"github.com/anatolykoptev/vaelor/internal/websearch"
)

// Fixtures under testdata/repo_search are real API responses captured from
// api.github.com and gitlab.com (see the PR for capture commands). The
// *_archived GitLab fixture is the real response with "archived": true added,
// because gitlab.com omits that key for unauthenticated callers.

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "repo_search", name))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return b
}

func fixtureField[T any](t *testing.T, raw []byte, key string) T {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	var v T
	if err := json.Unmarshal(m[key], &v); err != nil {
		t.Fatalf("fixture key %q: %v", key, err)
	}
	return v
}

func TestEnrichRepoResults_PassesPushTopicsArchived(t *testing.T) {
	tests := []struct {
		name         string
		kind         forge.ForgeKind
		fixture      string
		hitURL       string
		owner, repo  string
		pushedKey    string
		starsKey     string
		wantArchived bool
	}{
		{"github", forge.GitHub, "github_repo.json", "https://github.com/cli/cli", "cli", "cli", "pushed_at", "stargazers_count", false},
		{"github archived", forge.GitHub, "github_repo_archived.json", "https://github.com/atom/atom", "atom", "atom", "pushed_at", "stargazers_count", true},
		{"gitlab", forge.GitLab, "gitlab_project.json", "https://gitlab.com/gitlab-org/gitlab", "gitlab-org", "gitlab", "last_activity_at", "star_count", false},
		{"gitlab archived", forge.GitLab, "gitlab_project_archived.json", "https://gitlab.com/gitterHQ/webapp", "gitterHQ", "webapp", "last_activity_at", "star_count", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := readFixture(t, tc.fixture)
			wantPush := fixtureField[string](t, body, tc.pushedKey)
			wantTopics := fixtureField[[]string](t, body, "topics")
			wantStars := fixtureField[int](t, body, tc.starsKey)
			if wantPush == "" || len(wantTopics) == 0 {
				t.Fatalf("fixture %s must carry a push date and topics", tc.fixture)
			}
			if wantStars <= 0 {
				t.Fatalf("fixture %s must carry a positive star count", tc.fixture)
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/readme") || strings.HasSuffix(r.URL.Path, "/repository/files/README.md/raw") {
					_, _ = w.Write([]byte("readme"))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			defer srv.Close()

			reg := forge.NewRegistry()
			switch tc.kind {
			case forge.GitHub:
				reg.Register(forge.GitHub, forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(srv.URL)))
			case forge.GitLab:
				reg.Register(forge.GitLab, forge.NewGitLabForge("", srv.URL))
			}

			enriched := enrichRepoResults(context.Background(),
				[]repoHit{{Owner: tc.owner, Repo: tc.repo, URL: tc.hitURL}},
				analyze.Deps{Forges: reg})
			got := buildRepoSearchContext(enriched)

			if want := fmt.Sprintf("%d stars", wantStars); !strings.Contains(got, want) {
				t.Errorf("missing %q in context:\n%s", want, got)
			}
			wantLabel := "Last push: "
			if tc.kind == forge.GitLab {
				wantLabel = "Last activity: "
			}
			if want := wantLabel + wantPush + "\n"; !strings.Contains(got, want) {
				t.Errorf("missing %q in context:\n%s", want, got)
			}
			if want := "Topics: " + strings.Join(wantTopics, ", ") + "\n"; !strings.Contains(got, want) {
				t.Errorf("missing %q in context:\n%s", want, got)
			}
			if has := strings.Contains(got, "Status: ARCHIVED"); has != tc.wantArchived {
				t.Errorf("ARCHIVED marker = %v, want %v:\n%s", has, tc.wantArchived, got)
			}
			if want := "URL: " + tc.hitURL + "\n"; !strings.Contains(got, want) {
				t.Errorf("missing %q in context:\n%s", want, got)
			}
		})
	}
}

func TestBuildRepoSearchContextUnfetchedMetaIsNA(t *testing.T) {
	got := buildRepoSearchContext([]enrichedRepo{{Owner: "a", Repo: "b"}})
	if !strings.Contains(got, "n/a stars") {
		t.Errorf("expected n/a stars for unfetched meta, got:\n%s", got)
	}
	if strings.Contains(got, "0 stars") {
		t.Errorf("expected no numeric stars for unfetched meta, got:\n%s", got)
	}

	got = buildRepoSearchContext([]enrichedRepo{{Owner: "a", Repo: "b", Stars: 7, metaFetched: true}})
	if !strings.Contains(got, "7 stars") {
		t.Errorf("expected 7 stars for fetched meta, got:\n%s", got)
	}
}

func TestWebSearchMultiQuery_NormalizesWebHits(t *testing.T) {
	sources := `[
		{"title":"issue","url":"https://github.com/o/r/issues/12"},
		{"title":"file","url":"https://github.com/o/r/blob/main/x.go"},
		{"title":"subgroup","url":"https://gitlab.com/group/sub/repo"},
		{"title":"undeterminable","url":"https://example.com/a/b"}
	]`
	searchText := `{"query":"q","sources":` + sources + `}`
	resp := fmt.Sprintf(`{"result":{"content":[{"type":"text","text":%q}]}}`, searchText)
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(resp))
	}))
	defer searchSrv.Close()

	hits := webSearchMultiQuery(context.Background(), "q", websearch.NewClient(searchSrv.URL))

	seen := map[string]bool{}
	for _, h := range hits {
		seen[h.Owner+"/"+h.Repo] = true
		if strings.Contains(h.URL, "issues/12") || strings.Contains(h.URL, "blob/main") || strings.Contains(h.URL, "example.com") {
			t.Errorf("hit URL not normalized to repository root: %+v", h)
		}
		if h.Owner == "o" && h.Repo == "r" && h.URL != "https://github.com/o/r" {
			t.Errorf("github hit URL = %q, want repository root", h.URL)
		}
		if h.Owner == "group/sub" && h.Repo == "repo" && h.URL != "https://gitlab.com/group/sub/repo" {
			t.Errorf("gitlab subgroup hit URL = %q, want full path", h.URL)
		}
	}
	if !seen["o/r"] {
		t.Errorf("missing o/r hit from issue/file URLs: %+v", hits)
	}
	if !seen["group/sub/repo"] {
		t.Errorf("missing group/sub/repo subgroup hit: %+v", hits)
	}
	if len(seen) > 2 {
		t.Errorf("expected exactly o/r and group/sub/repo, got: %+v", hits)
	}

	// Enrich and render through the production path.
	body := readFixture(t, "github_repo.json")
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/readme") || strings.HasSuffix(r.URL.Path, "/repository/files/README.md/raw") {
			_, _ = w.Write([]byte("readme"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}))
	defer metaSrv.Close()

	reg := forge.NewRegistry()
	reg.Register(forge.GitHub, forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(metaSrv.URL)))
	reg.Register(forge.GitLab, forge.NewGitLabForge("", metaSrv.URL))

	enriched := enrichRepoResults(context.Background(), hits, analyze.Deps{Forges: reg})
	got := buildRepoSearchContext(enriched)

	if !strings.Contains(got, "## o/r") {
		t.Errorf("context missing github slug:\n%s", got)
	}
	if !strings.Contains(got, "URL: https://github.com/o/r\n") {
		t.Errorf("github hits did not render as repository root:\n%s", got)
	}
	if !strings.Contains(got, "## group/sub/repo") {
		t.Errorf("context missing subgroup slug:\n%s", got)
	}
	if !strings.Contains(got, "URL: https://gitlab.com/group/sub/repo\n") {
		t.Errorf("gitlab subgroup did not keep its full path:\n%s", got)
	}
	if strings.Contains(got, "example.com") || strings.Contains(got, "issues/12") || strings.Contains(got, "blob/main") {
		t.Errorf("context contains unnormalized paths:\n%s", got)
	}
}

func TestEnrichRepoResults_UnknownHostNotLookedUpOnGitHub(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(readFixture(t, "github_repo.json"))
	}))
	defer srv.Close()

	reg := forge.NewRegistry()
	reg.Register(forge.GitHub, forge.NewGitHubForge("", forge.AppConfig{}, forge.WithAPIBase(srv.URL)))

	enriched := enrichRepoResults(context.Background(),
		[]repoHit{{Owner: "o", Repo: "r", URL: "https://codeberg.org/o/r"}},
		analyze.Deps{Forges: reg})

	if got := requests.Load(); got != 0 {
		t.Errorf("server saw %d requests, want 0", got)
	}
	if len(enriched) != 1 {
		t.Fatalf("expected 1 enriched entry, got %d", len(enriched))
	}
	if enriched[0].Description != "" {
		t.Errorf("Description = %q, want empty", enriched[0].Description)
	}
	if enriched[0].Stars != 0 {
		t.Errorf("Stars = %d, want 0", enriched[0].Stars)
	}
	if enriched[0].metaFetched {
		t.Errorf("metaFetched = true, want false")
	}
}
