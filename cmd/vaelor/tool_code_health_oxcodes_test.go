package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/compare"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

// healthOxFake stands in for ox-codes /search/scoped. Like the real service it
// answers 422 when language is missing and fails on a language it does not know.
// failScope makes one check fail.
type healthOxFake struct {
	mu        sync.Mutex
	languages []string
	failScope string
}

func (f *healthOxFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	language, ok := in["language"].(string)
	f.mu.Lock()
	f.languages = append(f.languages, language)
	f.mu.Unlock()
	if !ok {
		http.Error(w, "missing field `language`", http.StatusUnprocessableEntity)
		return
	}
	if language != "go" && language != "python" {
		http.Error(w, "unsupported language: "+language, http.StatusInternalServerError)
		return
	}
	if in["scope"] == f.failScope {
		http.Error(w, "scope exploded", http.StatusInternalServerError)
		return
	}
	total := 4 // magic numbers
	switch {
	case in["scope"] == "comments":
		total = 2
	case in["pattern"] == "_ =":
		total = 3
	}
	_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{TotalMatches: total})
}

func (f *healthOxFake) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.languages)
}

// oxHealthReport runs code_health against the fake on a repo holding one file.
func oxHealthReport(t *testing.T, fake *healthOxFake, file string, args map[string]any) string {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, file), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args["repo"] = root
	res := callCodeHealthWith(t, analyze.Deps{OxCodes: oxcodes.NewClient(srv.URL)}, args)
	text := textContentOf(t, res)
	if res.IsError {
		t.Fatalf("unexpected error result: %s", text)
	}
	return text
}

func wantContains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("report lacks %q:\n%s", p, text)
		}
	}
}

func TestCodeHealth_OxChecksUseDetectedLanguage(t *testing.T) {
	fake := &healthOxFake{}
	text := oxHealthReport(t, fake, "main.go", map[string]any{})
	wantContains(t, text, `<oxChecks todoCount="2" unhandledErrors="3" magicNumbers="4"></oxChecks>`)
	if got := fake.seen(); !slices.Equal(got, []string{"go", "go", "go"}) {
		t.Errorf("languages sent = %q, want go three times", got)
	}
}

func TestCodeHealth_OxChecksKeepExplicitLanguage(t *testing.T) {
	// No file matches the filter, so only the argument can supply the language.
	for language, want := range map[string]string{
		"python": `<oxChecks todoCount="2" unhandledErrors="3" magicNumbers="4"></oxChecks>`,
		"cobol":  `<oxChecks><notRun check="todoCount">oxcodes: HTTP 500: unsupported language: cobol</notRun>`,
	} {
		t.Run(language, func(t *testing.T) {
			fake := &healthOxFake{}
			text := oxHealthReport(t, fake, "main.go", map[string]any{"language": language})
			wantContains(t, text, want)
			if got := fake.seen(); !slices.Equal(got, []string{language, language, language}) {
				t.Errorf("languages sent = %q, want %s three times", got, language)
			}
		})
	}
}

func TestCodeHealth_OxCheckFailureIsNamed(t *testing.T) {
	text := oxHealthReport(t, &healthOxFake{failScope: "comments"}, "main.go", map[string]any{})
	wantContains(t, text,
		`<oxChecks unhandledErrors="3" magicNumbers="4">`,
		`<notRun check="todoCount">oxcodes: HTTP 500: scope exploded</notRun>`)
}

func TestCodeHealth_OxChecksWithoutDetectableLanguage(t *testing.T) {
	fake := &healthOxFake{}
	text := oxHealthReport(t, fake, "notes.txt", map[string]any{})
	wantContains(t, text,
		`<oxChecks><notRun check="todoCount">no language given and none detected</notRun>`,
		`<notRun check="unhandledErrors">`, `<notRun check="magicNumbers">`)
	if got := fake.seen(); len(got) != 0 {
		t.Errorf("ox-codes must not be called without a language, got %q", got)
	}
}

func TestCodeHealth_SARIFNamesChecksNotRun(t *testing.T) {
	for _, tc := range []struct {
		name, failScope string
		want            []string
	}{
		{name: "all ran"},
		{name: "one failed", failScope: "comments", want: []string{
			"Check todoCount did not run: oxcodes: HTTP 500: scope exploded",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := oxHealthReport(t, &healthOxFake{failScope: tc.failScope}, "main.go",
				map[string]any{"format": healthFormatSARIF})
			var report compare.SARIFReport
			// The tool appends a provenance footer after the JSON document.
			if err := json.NewDecoder(strings.NewReader(text)).Decode(&report); err != nil {
				t.Fatalf("decode SARIF: %v\n%s", err, text)
			}
			var got []string
			for _, r := range report.Runs[0].Results {
				if r.RuleID == "code-health/check-not-run" {
					got = append(got, r.Message.Text)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("not-run results = %q, want %q", got, tc.want)
			}
			declared := slices.ContainsFunc(report.Runs[0].Tool.Driver.Rules, func(r compare.SARIFRule) bool {
				return r.ID == "code-health/check-not-run"
			})
			if declared != (tc.want != nil) {
				t.Errorf("rule declared = %v with results %q", declared, got)
			}
		})
	}
}
