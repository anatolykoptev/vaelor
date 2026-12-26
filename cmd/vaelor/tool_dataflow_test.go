package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

// TestDataflowFocus_PathDetection guards #565 (schema half): when an agent
// passes a FILE PATH as `focus` (the field is an enum, not a path), the error
// must point to file_glob. Non-path invalid values keep the plain enum error.
// Reverting the path-detection branch REDS the path-like rows.
func TestDataflowFocus_PathDetection(t *testing.T) {
	deps := analyze.Deps{OxCodes: oxcodes.NewClient("http://dummy:9999")}
	cases := []struct {
		name         string
		focus        string
		wantIsError  bool
		wantSubstr   string
		wantFileGlob bool
	}{
		{
			name:         "file path with slash points to file_glob",
			focus:        "crates/server/src/turn_credentials.rs",
			wantIsError:  true,
			wantSubstr:   "file_glob",
			wantFileGlob: true,
		},
		{
			name:         "file path with dot points to file_glob",
			focus:        "main.go",
			wantIsError:  true,
			wantSubstr:   "file_glob",
			wantFileGlob: true,
		},
		{
			name:         "bare invalid enum no file_glob hint",
			focus:        "performance",
			wantIsError:  true,
			wantSubstr:   "focus must be 'all', 'quality', 'variables', or 'security'",
			wantFileGlob: false,
		},
		{
			name:        "valid quality accepted",
			focus:       "quality",
			wantIsError: false,
		},
		{
			name:        "valid all accepted",
			focus:       "all",
			wantIsError: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// repo is required to reach the focus check; use a dummy slug.
			// resolveRoot will fail for the dummy, but the focus check runs
			// BEFORE resolveRoot, so the focus error surfaces first for the
			// invalid rows. For valid rows, resolveRoot fails → error, which
			// is fine (we only assert focus acceptance via no-focus-error).
			res, err := handleDataflow(context.Background(), DataflowInput{
				Repo:  "owner/dummy",
				Focus: tc.focus,
			}, deps, "")
			if err != nil {
				t.Fatalf("unexpected go error: %v", err)
			}
			text := resultText(res)
			if tc.wantIsError {
				if res == nil || !res.IsError {
					t.Fatalf("expected error result, got: %s", text)
				}
				if !strings.Contains(text, tc.wantSubstr) {
					t.Errorf("expected %q in error, got: %s", tc.wantSubstr, text)
				}
				hasFileGlob := strings.Contains(text, "file_glob")
				if hasFileGlob != tc.wantFileGlob {
					t.Errorf("file_glob hint presence = %v, want %v; text: %s", hasFileGlob, tc.wantFileGlob, text)
				}
			} else {
				// Valid focus must NOT trip the focus-enum error; it proceeds
				// to resolveRoot (which fails on the dummy slug — that's fine,
				// we only assert the focus check did not fire).
				if strings.Contains(text, "focus must be") {
					t.Errorf("valid focus %q must not trip focus-enum error, got: %s", tc.focus, text)
				}
			}
		})
	}
}

func TestDataflowVariableEvidence(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req oxcodes.DataflowInput
		if r.URL.Path != "/dataflow/analyze" || json.NewDecoder(r.Body).Decode(&req) != nil || req.FileGlob != "p/*.go" || req.ExcludeGlob != "p/tmp.go" || req.MaxResults < 64 {
			t.Errorf("wrong request %s %+v", r.URL.Path, req)
		}
		_, _ = w.Write([]byte(`{"files_analyzed":2,"package_variables_truncated":true,"package_variables":[{"name":"cfg","file":"p/a.go","line":2,"status":"cross_file","readers":[{"file":"p/b.go","line":7}]},{"name":"other","file":"p/a.go","line":4,"status":"partial"}]}`))
	}))
	defer srv.Close()
	deps := analyze.Deps{OxCodes: oxcodes.NewClient(srv.URL)}
	input := DataflowInput{Repo: t.TempDir(), Focus: "variables", Language: "go", FileGlob: "p/*.go", ExcludeGlob: "p/tmp.go", Limit: 1}
	for i, want := range [][]string{{`status="cross_file"`, `<read file="p/b.go" line="7"`, `nextOffset="1"`, `truncated="true"`, `restricted="true"`}, {`name="other"`, `status="partial"`}} {
		input.Offset = i
		r, err := handleDataflow(t.Context(), input, deps, "")
		if err != nil || r.IsError {
			t.Fatalf("handler %v %v", r, err)
		}
		text := resultText(r)
		for _, item := range want {
			if !strings.Contains(text, item) {
				t.Fatalf("missing %s in %s", item, text)
			}
		}
		if strings.Contains(text, "<quality") || strings.Count(text, "<variable ") != 1 {
			t.Fatal(text)
		}
	}
}

func TestDataflowPagesRespectByteBudget(t *testing.T) {
	findings := make([]xmlQualityFinding, 16)
	for i := range findings {
		findings[i] = xmlQualityFinding{Line: i + 1, Message: strings.Repeat("<&", 13)}
	}
	offset := 0
	for offset < len(findings) {
		resp := xmlDataflowResponse{Dataflow: xmlDataflow{Quality: &xmlDfQuality{Count: len(findings), Findings: findings}}}
		r, err := dataflowPage(resp, offset, len(findings), 1024, "")
		if err != nil || r.IsError {
			t.Fatalf("page %d failed: %v %v", offset, r, err)
		}
		text := mcpmeta.StripBudgetMarker(resultText(r))
		var got xmlDataflowResponse
		if len(text) > 1024 || xml.Unmarshal([]byte(text), &got) != nil || got.Dataflow.Quality == nil {
			t.Fatal(text)
		}
		rows := got.Dataflow.Quality.Findings
		if len(rows) == 0 || len(rows) == len(findings) {
			t.Fatal("expected a nonempty partial page")
		}
		for _, row := range rows {
			offset++
			if row.Line != offset {
				t.Fatalf("row %d after %d", row.Line, offset-1)
			}
		}
		want := offset
		if offset == len(findings) {
			want = 0
		}
		if got.Dataflow.NextOffset != want {
			t.Fatalf("nextOffset %d want %d", got.Dataflow.NextOffset, want)
		}
	}
}

func TestDataflowPartialXML(t *testing.T) {
	resp := xmlDataflowResponse{Dataflow: xmlDataflow{Partial: true, PartialReason: "soft deadline", Quality: &xmlDfQuality{Count: 1, Findings: []xmlQualityFinding{{Line: 1}}}}}
	res, err := dataflowPage(resp, 0, 1, 1024, "")
	if err != nil || res.IsError {
		t.Fatalf("partial: %v %v", err, res)
	}
	out := mcpmeta.StripBudgetMarker(resultText(res))
	if !strings.Contains(out, `partial="true"`) || !strings.Contains(out, `retryAfterSeconds="30"`) || !strings.HasSuffix(out, ">") {
		t.Fatal(out)
	}
}
