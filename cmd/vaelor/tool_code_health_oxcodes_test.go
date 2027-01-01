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
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

// healthOxFake stands in for ox-codes /search/scoped. Like the real service it
// answers 422 when language is missing and fails on a language it does not know.
// failScope makes one check fail.
type healthOxFake struct {
	mu        sync.Mutex
	languages []string
	inputs    []map[string]any
	failScope string
	respond   func(map[string]any) oxcodes.SearchResponse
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
	f.inputs = append(f.inputs, cloneOxInput(in))
	f.mu.Unlock()
	if !ok {
		http.Error(w, "missing field `language`", http.StatusUnprocessableEntity)
		return
	}
	if language != "go" && language != "python" {
		http.Error(w, "unsupported language: "+language, http.StatusBadRequest)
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
	resp := oxcodes.SearchResponse{TotalMatches: total}
	if f.respond != nil {
		resp = f.respond(in)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func cloneOxInput(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func (f *healthOxFake) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.languages)
}

func (f *healthOxFake) requests() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.inputs)
}

// oxHealthReport runs code_health against the fake on a repo holding one file.
func oxHealthReport(t *testing.T, fake *healthOxFake, file string, args map[string]any) string {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	return oxHealthReportAt(t, srv.URL, file, args)
}

// oxHealthReportAt is oxHealthReport against the ox-codes at url.
func oxHealthReportAt(t *testing.T, url, file string, args map[string]any) string {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, file), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return oxHealthReportOnRepo(t, url, root, args)
}

// oxHealthReportOnRepo runs code_health against the ox-codes at url on root.
func oxHealthReportOnRepo(t *testing.T, url, root string, args map[string]any) string {
	t.Helper()
	args["repo"] = root
	res := callCodeHealthWith(t, analyze.Deps{OxCodes: oxcodes.NewClient(url)}, args)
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
		"cobol":  `<oxChecks><notRun check="todoCount">unsupported language</notRun>`,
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
		`<notRun check="todoCount">ox-codes returned HTTP 500</notRun>`)
}

func TestCodeHealth_OxChecksWithoutDetectableLanguage(t *testing.T) {
	fake := &healthOxFake{}
	text := oxHealthReport(t, fake, "notes.txt", map[string]any{})
	wantContains(t, text,
		`<oxChecks><notRun check="todoCount">no language detected</notRun>`,
		`<notRun check="unhandledErrors">`, `<notRun check="magicNumbers">`)
	if got := fake.seen(); len(got) != 0 {
		t.Errorf("ox-codes must not be called without a language, got %q", got)
	}
}

// The report must not echo the transport error, which carries the address.
func TestCodeHealth_OxCheckReasonHidesAddress(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close() // nothing listens, so every request fails to connect
	text := oxHealthReportAt(t, srv.URL, "main.go", map[string]any{})
	wantContains(t, text, `<notRun check="todoCount">ox-codes unreachable</notRun>`)
	if address := strings.TrimPrefix(srv.URL, "http://"); strings.Contains(text, address) {
		t.Errorf("report leaks the ox-codes address %s:\n%s", address, text)
	}
}

// SARIF never lists these counts, so it must not pay for the searches.
func TestCodeHealth_SARIFRunsNoOxChecks(t *testing.T) {
	fake := &healthOxFake{}
	oxHealthReport(t, fake, "main.go", map[string]any{"format": healthFormatSARIF})
	if got := fake.seen(); len(got) != 0 {
		t.Errorf("ox-codes called %d times for a SARIF report", len(got))
	}
}

func TestCodeHealth_OxChecksCountOnlyFocusedFiles(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"focused/auth.go": "package focused\n\nfunc auth() {}\n",
		"other/other.go":  "package other\n\nfunc other() {}\n",
	})
	fake := &healthOxFake{respond: func(in map[string]any) oxcodes.SearchResponse {
		match := func(file string) oxcodes.SearchMatch {
			return oxcodes.SearchMatch{File: file, Line: 3, Text: "match"}
		}
		var matches []oxcodes.SearchMatch
		switch in["pattern"] {
		case "TODO|FIXME|HACK|XXX":
			matches = []oxcodes.SearchMatch{match("focused/auth.go"), match("other/other.go")}
		case "_ =":
			matches = []oxcodes.SearchMatch{match("focused/auth.go"), match("other/other.go")}
		default:
			matches = []oxcodes.SearchMatch{match("focused/auth.go"), match("other/other.go")}
		}
		return oxcodes.SearchResponse{Matches: matches, TotalMatches: len(matches)}
	}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	text := oxHealthReportOnRepo(t, srv.URL, root, map[string]any{"focus": "focused"})
	wantContains(t, text, `scope="focus"`, `todoCount="1"`, `unhandledErrors="1"`, `magicNumbers="1"`)
	if strings.Contains(text, "lowerBound") {
		t.Errorf("complete match lists must not be marked as lower bounds:\n%s", text)
	}
	requests := fake.requests()
	if len(requests) != 3 {
		t.Fatalf("ox-codes requests = %d, want 3", len(requests))
	}
	for _, in := range requests {
		if got := in["file_glob"]; got != "focused/**" {
			t.Errorf("file_glob = %v, want focused/**", got)
		}
		if got := in["max_results"]; got != float64(2000) {
			t.Errorf("max_results = %v, want 2000", got)
		}
	}
}

func TestCodeHealth_OxChecksNoGlobWithoutCommonDirectory(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"auth.go":     "package main\n\nfunc auth() {}\n",
		"sub/auth.go": "package sub\n\nfunc auth() {}\n",
	})
	fake := &healthOxFake{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	text := oxHealthReportOnRepo(t, srv.URL, root, map[string]any{"focus": "auth"})
	wantContains(t, text, `scope="focus"`)
	requests := fake.requests()
	if len(requests) != 3 {
		t.Fatalf("ox-codes requests = %d, want 3", len(requests))
	}
	for _, in := range requests {
		if glob, ok := in["file_glob"]; ok {
			t.Errorf("file_glob = %v, want no glob without a common directory", glob)
		}
		if got := in["max_results"]; got != float64(2000) {
			t.Errorf("max_results = %v, want 2000", got)
		}
	}
}

func TestCodeHealth_OxChecksNoGlobWithSpecialCharacters(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"pkg/a,b/auth.go": "package auth\n\nfunc auth() {}\n",
	})
	fake := &healthOxFake{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	text := oxHealthReportOnRepo(t, srv.URL, root, map[string]any{"focus": "pkg"})
	wantContains(t, text, `scope="focus"`)
	requests := fake.requests()
	if len(requests) != 3 {
		t.Fatalf("ox-codes requests = %d, want 3", len(requests))
	}
	for _, in := range requests {
		if glob, ok := in["file_glob"]; ok {
			t.Errorf("file_glob = %v, want no glob for a special character", glob)
		}
		if got := in["max_results"]; got != float64(2000) {
			t.Errorf("max_results = %v, want 2000", got)
		}
	}
}

func TestCodeHealth_OxChecksIncompleteZeroIsNotRun(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"focused/auth.go": "package focused\n\nfunc auth() {}\n",
		"other/other.go":  "package other\n\nfunc other() {}\n",
	})
	fake := &healthOxFake{respond: func(in map[string]any) oxcodes.SearchResponse {
		if in["pattern"] != "TODO|FIXME|HACK|XXX" {
			return oxcodes.SearchResponse{}
		}
		return oxcodes.SearchResponse{
			Matches:      []oxcodes.SearchMatch{{File: "other/other.go", Line: 3, Text: "// TODO"}},
			TotalMatches: 201,
			Truncated:    true,
		}
	}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	text := oxHealthReportOnRepo(t, srv.URL, root, map[string]any{"focus": "focused"})
	wantContains(t, text,
		`scope="focus"`,
		`<notRun check="todoCount">search cap reached before the focused files</notRun>`)
	if strings.Contains(text, `todoCount=`) {
		t.Errorf("incomplete zero must not be reported as a count:\n%s", text)
	}
	if strings.Contains(text, `<lowerBound check="todoCount"`) {
		t.Errorf("incomplete zero must not be reported as a lower bound:\n%s", text)
	}
}

func TestCodeHealth_OxChecksFocusedCountIsLowerBoundWhenCapped(t *testing.T) {
	root := writeRepoFiles(t, map[string]string{
		"focused/auth.go": "package focused\n\nfunc auth() {}\n",
		"other/other.go":  "package other\n\nfunc other() {}\n",
	})
	fake := &healthOxFake{respond: func(in map[string]any) oxcodes.SearchResponse {
		if in["pattern"] != "TODO|FIXME|HACK|XXX" {
			return oxcodes.SearchResponse{}
		}
		return oxcodes.SearchResponse{
			Matches:      []oxcodes.SearchMatch{{File: "focused/auth.go", Line: 3, Text: "// TODO"}},
			TotalMatches: 201,
			Truncated:    true,
		}
	}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	text := oxHealthReportOnRepo(t, srv.URL, root, map[string]any{"focus": "focused"})
	wantContains(t, text, `scope="focus"`, `todoCount="1"`, `lowerBound check="todoCount"`)
}
