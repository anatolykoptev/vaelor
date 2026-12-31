package freshness

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestOSVEcosystems_AllLanguages(t *testing.T) {
	t.Parallel()
	languages := []string{"go", "npm", "typescript", "python", "rust", "java", "ruby", "csharp"}
	for _, lang := range languages {
		if _, ok := osvEcosystems[lang]; !ok {
			t.Errorf("missing ecosystem mapping for language %q", lang)
		}
	}
}

func TestOSVEcosystems_Values(t *testing.T) {
	t.Parallel()
	expected := map[string]string{
		"go":         "Go",
		"npm":        "npm",
		"typescript": "npm",
		"python":     "PyPI",
		"rust":       "crates.io",
		"java":       "Maven",
		"ruby":       "RubyGems",
		"csharp":     "NuGet",
	}
	for lang, want := range expected {
		got := osvEcosystems[lang]
		assertEqual(t, want, got)
	}
}

func TestQueryOSV_Vulnerable(t *testing.T) {
	t.Parallel()
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		var req osvRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		resp := `{"vulns":[{"id":"GHSA-1234","summary":"test vuln","database_specific":{"severity":"HIGH"}}]}`
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(resp))
	})
	defer srv.Close()

	vulns, err := queryOSV(context.Background(), srv.Client(), srv.URL, "lodash", "4.17.0", "npm")
	assertNoError(t, err)
	if len(vulns) != 1 {
		t.Fatalf("expected 1 vuln, got %d", len(vulns))
	}
	assertEqual(t, "GHSA-1234", vulns[0].ID)
	assertEqual(t, "HIGH", vulns[0].Severity)
}

func TestQueryOSV_Clean(t *testing.T) {
	t.Parallel()
	srv := newTestServer(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"vulns":[]}`))
	})
	defer srv.Close()

	vulns, err := queryOSV(context.Background(), srv.Client(), srv.URL, "safe-pkg", "1.0.0", "npm")
	assertNoError(t, err)
	if len(vulns) != 0 {
		t.Errorf("expected 0 vulns, got %d", len(vulns))
	}
}

func TestQueryOSV_NoVulnsField(t *testing.T) {
	t.Parallel()
	srv := newTestServer(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})
	defer srv.Close()

	vulns, err := queryOSV(context.Background(), srv.Client(), srv.URL, "pkg", "1.0.0", "Go")
	assertNoError(t, err)
	if len(vulns) != 0 {
		t.Errorf("expected 0 vulns, got %d", len(vulns))
	}
}

func TestExtractSeverity_CVSS(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		vector string
		want   string
	}{
		{"critical", "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H/E:H", "CRITICAL"},
		{"high", "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:L", "HIGH"},
		{"medium", "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:L/A:L", "MEDIUM"},
		{"low", "CVSS:3.1/AV:L/AC:L/PR:N/UI:N/S:U/C:L/I:L/A:L", "LOW"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := osvVuln{Severity: []osvSeverity{{Type: "CVSS_V3", Score: tt.vector}}}
			got := extractSeverity(v)
			assertEqual(t, tt.want, got)
		})
	}
}

func TestExtractSeverity_DatabaseSpecific(t *testing.T) {
	t.Parallel()
	v := osvVuln{
		Severity:         []osvSeverity{{Type: "CVSS_V3", Score: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H/E:H"}},
		DatabaseSpecific: &osvDBSpecific{Severity: "LOW"},
	}
	got := extractSeverity(v)
	assertEqual(t, "LOW", got)
}

func TestCheckVulnerabilities_Mixed(t *testing.T) {
	t.Parallel()
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		var req osvRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Package.Name == "vuln-pkg" {
			_, _ = w.Write([]byte(`{"vulns":[{"id":"CVE-2024-001","summary":"bad","database_specific":{"severity":"HIGH"}}]}`))
		} else {
			_, _ = w.Write([]byte(`{"vulns":[]}`))
		}
	})
	defer srv.Close()

	deps := []Dependency{
		{Name: "vuln-pkg", Version: "1.0.0", Language: "npm"},
		{Name: "safe-a", Version: "2.0.0", Language: "npm"},
		{Name: "safe-b", Version: "3.0.0", Language: "python"},
	}
	result := CheckVulnerabilities(context.Background(), deps, srv.Client(), srv.URL)
	if result.Total != 3 {
		t.Errorf("total: got %d, want 3", result.Total)
	}
	if result.Vulnerable != 1 {
		t.Errorf("vulnerable: got %d, want 1", result.Vulnerable)
	}
	if result.High != 1 {
		t.Errorf("high: got %d, want 1", result.High)
	}
}

func TestCheckVulnerabilities_Empty(t *testing.T) {
	t.Parallel()
	result := CheckVulnerabilities(context.Background(), nil, http.DefaultClient, DefaultOSVURL)
	if result.Ratio != 1.0 {
		t.Errorf("ratio: got %f, want 1.0", result.Ratio)
	}
	if result.Total != 0 {
		t.Errorf("total: got %d, want 0", result.Total)
	}
}

func TestCheckVulnerabilities_UnknownLanguage(t *testing.T) {
	t.Parallel()
	deps := []Dependency{
		{Name: "cobol-pkg", Version: "1.0.0", Language: "cobol"},
	}
	result := CheckVulnerabilities(context.Background(), deps, http.DefaultClient, DefaultOSVURL)
	if result.Total != 0 {
		t.Errorf("total: got %d, want 0 (unknown language should be skipped)", result.Total)
	}
}

func TestCheckVulnerabilities_AllClean(t *testing.T) {
	t.Parallel()
	srv := newTestServer(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"vulns":[]}`))
	})
	defer srv.Close()

	deps := []Dependency{
		{Name: "pkg-a", Version: "1.0.0", Language: "go"},
		{Name: "pkg-b", Version: "2.0.0", Language: "rust"},
	}
	result := CheckVulnerabilities(context.Background(), deps, srv.Client(), srv.URL)
	if result.Vulnerable != 0 {
		t.Errorf("vulnerable: got %d, want 0", result.Vulnerable)
	}
	if result.Ratio != 1.0 {
		t.Errorf("ratio: got %f, want 1.0", result.Ratio)
	}
}

func TestQueryOSV_LastKnownAffectedRange(t *testing.T) {
	t.Parallel()

	const (
		base = "go.opentelemetry.io/otel/exporters/otlp/otlptrace"
		grpc = base + "/otlptracegrpc"
	)
	// Trimmed copy of the OSV.dev answer for GHSA-fjhj-hvgg-j937.
	entry := func(name, events, dbSpecific string) string {
		return `{"package":{"name":"` + name + `","ecosystem":"Go"},` +
			`"ranges":[{"type":"SEMVER","events":[` + events + `]}],` +
			`"database_specific":{` + dbSpecific + `}}`
	}
	open := `{"introduced":"1.0.0-RC1"}`
	bound := func(v string) string { return `"last_known_affected_version_range":"` + v + `"` }
	// Listed first: its bound must not be applied to another package.
	other := entry(grpc, open, bound("< 1.0.0"))

	tests := []struct {
		name    string
		version string
		entries []string
		want    int
	}{
		{"above bound", "1.48.0", []string{entry(base, open, bound("< 1.3.0"))}, 0},
		{"below bound", "1.2.0", []string{entry(base, open, bound("< 1.3.0"))}, 1},
		{"equal to exclusive bound", "1.3.0", []string{entry(base, open, bound("< 1.3.0"))}, 0},
		{"equal to inclusive bound", "1.17.0", []string{entry(base, open, bound("<= 1.17.0"))}, 1},
		{"above inclusive bound", "1.17.1", []string{entry(base, open, bound("<= 1.17.0"))}, 0},
		{"leading v in bound", "1.48.0", []string{entry(base, open, bound("< v1.3.0"))}, 0},
		{"unparsable bound", "1.48.0", []string{entry(base, open, bound("< 1.3.0-RC1"))}, 1},
		{"bound without operator", "1.48.0", []string{entry(base, open, bound("1.3.0"))}, 1},
		{"four-segment bound", "1.2.3.1", []string{entry(base, open, bound("< 1.2.3.4"))}, 1},
		{"pre-release version", "1.48.0-rc.1", []string{entry(base, open, bound("< 1.3.0"))}, 1},
		{"non-string bound", "1.48.0", []string{entry(base, open, `"last_known_affected_version_range":7`)}, 1},
		{"missing bound", "1.48.0", []string{other, entry(base, open, "")}, 1},
		{"bound on a different package", "1.48.0", []string{entry(grpc, open, bound("< 1.3.0"))}, 1},
		{"other package ignored", "1.2.0", []string{other, entry(base, open, bound("< 1.3.0"))}, 1},
		{"range has fixed", "1.48.0", []string{entry(base, open+`,{"fixed":"1.49.0"}`, bound("< 1.3.0"))}, 1},
		{"range has last_affected", "1.48.0", []string{entry(base, open+`,{"last_affected":"1.50.0"}`, bound("< 1.3.0"))}, 1},
		{"second entry covers", "1.48.0", []string{entry(base, open, bound("< 1.3.0")), entry(base, open, bound("< 2.0.0"))}, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			resp := `{"vulns":[{"id":"GHSA-fjhj-hvgg-j937","affected":[` + strings.Join(tt.entries, ",") + `]}]}`
			srv := newTestServer(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(resp))
			})
			defer srv.Close()

			vulns, err := queryOSV(context.Background(), srv.Client(), srv.URL, base, tt.version, "Go")
			assertNoError(t, err)
			if len(vulns) != tt.want {
				t.Fatalf("version %s: got %d vulns, want %d", tt.version, len(vulns), tt.want)
			}
		})
	}
}
