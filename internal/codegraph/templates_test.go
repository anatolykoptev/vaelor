package codegraph

import (
	"strings"
	"testing"
)

func TestTemplateRender(t *testing.T) {
	cases := []struct {
		id     string
		params map[string]string
		want   string // substring expected in output
	}{
		{
			id:     "who_calls",
			params: map[string]string{"name": "MyFunc"},
			want:   "MyFunc",
		},
		{
			id:     "calls_of",
			params: map[string]string{"name": "Handler"},
			want:   "Handler",
		},
		{
			id:     "imports_of",
			params: map[string]string{"path": "internal/foo"},
			want:   "internal/foo",
		},
		{
			id:     "importers_of",
			params: map[string]string{"name": "fmt"},
			want:   "fmt",
		},
		{
			id:     "symbols_in",
			params: map[string]string{"path": "cmd/main.go"},
			want:   "cmd/main.go",
		},
		{
			id:     "call_chain",
			params: map[string]string{"from": "A", "to": "B"},
			want:   "CALLS*1..10",
		},
		{
			id:     "most_connected",
			params: map[string]string{"limit": "10"},
			want:   "10",
		},
		{
			id:     "dead_code",
			params: map[string]string{},
			want:   "function",
		},
		{
			id:     "depends_on",
			params: map[string]string{"pkg": "internal/store"},
			want:   "internal/store",
		},
		{
			id:     "dependents_of",
			params: map[string]string{"name": "database/sql"},
			want:   "database/sql",
		},
		{
			id:     "api_routes",
			params: map[string]string{"path": "/api/users"},
			want:   "/api/users",
		},
		{
			id:     "cross_calls",
			params: map[string]string{"path": "/api"},
			want:   "/api",
		},
		{
			id:     "layer_deps",
			params: map[string]string{},
			want:   "BELONGS_TO",
		},
		{
			id:     "polyglot_overview",
			params: map[string]string{},
			want:   "Layer",
		},
		{
			id:     "complex_symbols",
			params: map[string]string{"limit": "10"},
			want:   "10",
		},
		{
			id:     "hotspots",
			params: map[string]string{"limit": "5"},
			want:   "5",
		},
		{
			id:     "inherits",
			params: map[string]string{"name": "MyReader"},
			want:   "MyReader",
		},
		{
			id:     "implementations",
			params: map[string]string{"name": "Reader"},
			want:   "Reader",
		},
		{
			id:     "type_hierarchy",
			params: map[string]string{"name": "Animal"},
			want:   "Animal",
		},
		{
			id:     "subtypes",
			params: map[string]string{"name": "BaseModel"},
			want:   "BaseModel",
		},
		{
			id:     "important_symbols",
			params: map[string]string{"limit": "10"},
			want:   "10",
		},
	}

	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			tmpl := GetTemplate(tc.id)
			if tmpl == nil {
				t.Fatalf("template %q not found", tc.id)
			}
			got := tmpl.Render(tc.params)
			if !strings.Contains(got, tc.want) {
				t.Errorf("Render(%v) = %q, want substring %q", tc.params, got, tc.want)
			}
			// Verify no unsubstituted {param} placeholders remain for provided params.
			for k := range tc.params {
				if strings.Contains(got, "{"+k+"}") {
					t.Errorf("Render left unsubstituted placeholder {%s} in %q", k, got)
				}
			}
		})
	}
}

func TestDeadCodeTemplateFiltersRuntimeCalledSymbols(t *testing.T) {
	tmpl := GetTemplate("dead_code")
	if tmpl == nil {
		t.Fatal("dead_code template not found")
	}
	if tmpl.Cols != 1 {
		t.Fatalf("dead_code Cols = %d, want 1 vertex column for downstream parsers", tmpl.Cols)
	}

	got := tmpl.Render(nil)
	for _, want := range []string{
		"NOT (s.name STARTS WITH 'Test' AND s.file ENDS WITH '_test.go')",
		"s.name <> 'main'",
		"NOT (s.name = 'init' AND s.file ENDS WITH '.go')",
		"RETURN s LIMIT 100",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dead_code Cypher missing %q: %s", want, got)
		}
	}
}

func TestCommunityMembersTemplateUsesCommunityIDParam(t *testing.T) {
	tmpl := GetTemplate("community_members")
	if tmpl == nil {
		t.Fatal("community_members template not found")
	}
	for _, p := range tmpl.Params {
		if p == paramName {
			t.Fatalf("community_members still uses param %q for a community ID", paramName)
		}
	}

	got := tmpl.Render(map[string]string{"community_id": "c7"})
	if !strings.Contains(got, "{community: 'c7'}") {
		t.Errorf("community_id was not rendered as the community filter: %s", got)
	}
	if _, err := ExplicitClassification("community_members", map[string]string{"community_id": "c7"}); err != nil {
		t.Errorf("ExplicitClassification rejects community_id: %v", err)
	}
	if _, err := ExplicitClassification("community_members", map[string]string{"name": "c7"}); err == nil {
		t.Error("ExplicitClassification accepts the old ambiguous name param")
	}

	list := TemplateList()
	if !strings.Contains(list, "community_members") || !strings.Contains(list, "community_id") {
		t.Errorf("classifier template list does not advertise community_id for community_members: %s", list)
	}
}

func TestTemplateRenderEscaping(t *testing.T) {
	tmpl := GetTemplate("who_calls")
	if tmpl == nil {
		t.Fatal("who_calls template not found")
	}
	got := tmpl.Render(map[string]string{"name": "it's a 'trap'"})
	if strings.Contains(got, "it's") {
		t.Errorf("Render did not escape single quotes: %q", got)
	}
}

// TestTemplatesPresent verifies the registry contains a non-trivial set of
// templates. Replaces the previous hardcoded count (28) which became a
// fragile canary — every new template addition required a paired test
// update, easy to forget. Lower bound (20) catches accidental wholesale
// removal without flagging legitimate additions.
func TestTemplatesPresent(t *testing.T) {
	got := len(templates)
	const minExpected = 20
	if got < minExpected {
		t.Errorf("templates registry too small: got %d, want at least %d", got, minExpected)
	}
}

// TestTemplatesContainsCoreSet verifies a stable subset of templates is
// always registered. Catches accidental removal of foundational templates
// without locking the test to the exact full count.
func TestTemplatesContainsCoreSet(t *testing.T) {
	core := []string{
		"who_calls", "calls_of", "imports_of", "importers_of",
		"symbols_in", "call_chain", "most_connected", "dead_code",
		"depends_on", "dependents_of", "api_routes",
	}
	for _, name := range core {
		if _, ok := templates[name]; !ok {
			t.Errorf("core template %q missing from registry", name)
		}
	}
}

func TestAllTemplatesHaveColumns(t *testing.T) {
	for id, tmpl := range templates {
		if tmpl.Cols < 1 {
			t.Errorf("template %q has Cols=%d, want >= 1", id, tmpl.Cols)
		}
	}
}

func TestGetTemplate(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		tmpl := GetTemplate("dead_code")
		if tmpl == nil {
			t.Fatal("expected non-nil template for 'dead_code'")
		}
		if tmpl.ID != "dead_code" {
			t.Errorf("got ID=%q, want 'dead_code'", tmpl.ID)
		}
	})

	t.Run("not_found", func(t *testing.T) {
		tmpl := GetTemplate("nonexistent_template")
		if tmpl != nil {
			t.Errorf("expected nil for unknown template, got %+v", tmpl)
		}
	})
}

func TestTemplateList(t *testing.T) {
	list := TemplateList()
	if list == "" {
		t.Fatal("TemplateList() returned empty string")
	}
	// Each template ID should appear in the list.
	for id := range templates {
		if !strings.Contains(list, id) {
			t.Errorf("TemplateList() missing template ID %q", id)
		}
	}
}

// TestTemplates_TestsOfAndUntestedRegistered verifies both #797 item 2
// templates are registered and render with their params.
//
// Mutation: removing either the `templates["tests_of"]` or the
// `templates["untested"]` registration from the templates map in
// templates.go must turn this test RED.
func TestTemplates_TestsOfAndUntestedRegistered(t *testing.T) {
	cases := []struct {
		id     string
		params map[string]string
	}{
		{"tests_of", map[string]string{"name": "Handler", "file": "internal/http"}},
		{"untested", map[string]string{}},
	}
	for _, tc := range cases {
		tmpl := GetTemplate(tc.id)
		if tmpl == nil {
			t.Errorf("template %q not registered", tc.id)
			continue
		}
		got := tmpl.Render(tc.params)
		for _, p := range tmpl.Params {
			if strings.Contains(got, "{"+p+"}") {
				t.Errorf("%s: unrendered placeholder {%s} remains: %s", tc.id, p, got)
			}
		}
		if !strings.Contains(got, "LIMIT ") {
			t.Errorf("%s: rendered query has no LIMIT: %s", tc.id, got)
		}
		if !strings.Contains(got, "_test.go") {
			t.Errorf("%s: Cypher must reference _test.go: %s", tc.id, got)
		}
		if !strings.Contains(TemplateSignatures(), tc.id+"(") {
			t.Errorf("TemplateSignatures missing %q", tc.id)
		}
	}

	untested := GetTemplate("untested")
	if untested != nil {
		got := untested.Render(nil)
		for _, want := range []string{
			"NOT (s.name STARTS WITH 'Test' AND s.file ENDS WITH '_test.go')",
			"s.name <> 'main'",
			"NOT (s.name = 'init' AND s.file ENDS WITH '.go')",
			"AND NOT s.file ENDS WITH '_test.go'",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("untested Cypher missing exclusion %q: %s", want, got)
			}
		}
	}
}

// TestTemplates_TestsOfAndUntestedPinSemantics pins the exact Cypher
// fragments that define the target set and the test-caller predicate of the
// `tests_of` and `untested` templates (PR #1067 round 2).
//
// Mutation: each of the following must turn this test RED when mutated in
// templates.go:
//   - dropping `s.file ENDS WITH '.go'` from untested (target restricted to Go)
//   - flipping `WHERE caller IS NULL` to `WHERE caller IS NOT NULL` in untested
//   - dropping `WHERE caller.file ENDS WITH '_test.go'` from either template
func TestTemplates_TestsOfAndUntestedPinSemantics(t *testing.T) {
	cases := []struct {
		id     string
		params map[string]string
		wants  []string
	}{
		{
			id:     "tests_of",
			params: map[string]string{"name": "Handler", "file": "internal/http"},
			wants: []string{
				// Target set: the named symbol in the given file.
				"target.name = 'Handler'",
				"target.file CONTAINS 'internal/http'",
				// Test-caller predicate: callers live in _test.go files.
				"caller.file ENDS WITH '_test.go'",
			},
		},
		{
			id:     "untested",
			params: nil,
			wants: []string{
				// Target set: Go functions only (s.file ENDS WITH '.go').
				"WHERE s.file ENDS WITH '.go' AND s.kind = 'function'",
				// Test-caller predicate: incoming calls only from _test.go.
				"WHERE caller.file ENDS WITH '_test.go'",
				// Untested semantics: symbols with NO such caller survive.
				"WITH s, caller WHERE caller IS NULL",
			},
		},
	}
	for _, tc := range cases {
		tmpl := GetTemplate(tc.id)
		if tmpl == nil {
			t.Fatalf("template %q not found", tc.id)
		}
		got := tmpl.Render(tc.params)
		for _, want := range tc.wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s Cypher missing pinned fragment %q:\n%s", tc.id, want, got)
			}
		}
	}
}

// TestSharedCandidateRulesInDeadCodeAndUntested verifies dead_code and
// untested both render the shared function-candidate predicate defined once
// in functionCandidateRules (#1074 item 2). The expected fragment is the
// constant itself — not a hand-typed copy — so the test pins sharing, not
// spelling (the existing per-template tests pin the spelling).
//
// Mutation: hand-typing a differing fragment into the untested template in
// templates.go (e.g. dropping `s.name <> 'main'` from its copy) must turn
// this test RED by assertion; restoring the shared constant turns it green.
func TestSharedCandidateRulesInDeadCodeAndUntested(t *testing.T) {
	for _, id := range []string{"dead_code", "untested"} {
		tmpl := GetTemplate(id)
		if tmpl == nil {
			t.Fatalf("template %q not found", id)
		}
		got := tmpl.Render(nil)
		if !strings.Contains(got, functionCandidateRules) {
			t.Errorf("%s Cypher does not contain the shared candidate rules:\n%s", id, got)
		}
	}
}
