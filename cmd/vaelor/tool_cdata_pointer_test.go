package main

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-kit/llm"
	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// assertNoEmptyTag fails if the XML output contains an empty element for tagName
// in either of two forms: <tag></tag> or <tag/>. The bare <tag> form is
// intentionally NOT checked because it false-positives on legitimate tags with
// content (e.g. <tag><![CDATA[...]]></tag> where content follows immediately).
func assertNoEmptyTag(t *testing.T, out, tagName string) {
	t.Helper()
	if strings.Contains(out, "<"+tagName+"></"+tagName+">") {
		t.Fatalf("empty <%s></%s> must be omitted:\n%s", tagName, tagName, out)
	}
	if strings.Contains(out, "<"+tagName+"/>") {
		t.Fatalf("empty <%s/> must be omitted:\n%s", tagName, out)
	}
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	data, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatalf("xml.Marshal: %v", err)
	}
	return string(data)
}

// TestCallTrace_EmptyNarrativeOmitted asserts that a trace response with no
// narrative does not emit an empty <narrative> tag (omitempty on a value-type
// xmlCDATA silently failed — pointer form is the fix, same as PR #19/#20).
func TestCallTrace_EmptyNarrativeOmitted(t *testing.T) {
	resp := xmlTraceResponse{
		Trace: xmlTrace{
			Symbol:    "foo",
			Direction: "forward",
		},
	}
	out := marshal(t, resp)
	assertNoEmptyTag(t, out, "narrative")
}

// TestCallTrace_NarrativePresentWhenSet asserts the <narrative> tag is emitted
// when Narrative is non-nil.
func TestCallTrace_NarrativePresentWhenSet(t *testing.T) {
	resp := xmlTraceResponse{
		Trace: xmlTrace{
			Symbol:    "foo",
			Direction: "forward",
			Narrative: &xmlCDATA{Inner: wrapCDATA("call path summary")},
		},
	}
	out := marshal(t, resp)
	if !strings.Contains(out, "call path summary") {
		t.Fatalf("narrative content must be present:\n%s", out)
	}
}

// TestCallTrace_EmptyNodeSignatureOmitted asserts that a trace node without a
// signature (e.g. unresolved call site) does not emit an empty <signature>.
func TestCallTrace_EmptyNodeSignatureOmitted(t *testing.T) {
	node := xmlTraceNode{
		Kind: "function",
		Name: "bar",
		File: "bar.go",
		Line: 10,
		// Signature intentionally nil
	}
	out := marshal(t, node)
	assertNoEmptyTag(t, out, "signature")
}

// TestCallTrace_SignaturePresentWhenSet asserts the <signature> tag is emitted
// when Signature is non-nil.
func TestCallTrace_SignaturePresentWhenSet(t *testing.T) {
	node := xmlTraceNode{
		Kind:      "function",
		Name:      "bar",
		File:      "bar.go",
		Line:      10,
		Signature: &xmlCDATA{Inner: wrapCDATA("func bar(x int) error")},
	}
	out := marshal(t, node)
	if !strings.Contains(out, "func bar(x int) error") {
		t.Fatalf("signature content must be present:\n%s", out)
	}
}

// TestDeadCode_EmptyNarrativeOmitted asserts that a dead_code response with no
// narrative does not emit an empty <narrative> tag.
func TestDeadCode_EmptyNarrativeOmitted(t *testing.T) {
	resp := xmlDeadCodeResponse{
		DeadCode: xmlDeadCode{
			Total: 10,
			Dead:  3,
			Ratio: 0.3,
		},
	}
	out := marshal(t, resp)
	assertNoEmptyTag(t, out, "narrative")
}

// TestDeadCode_NarrativePresentWhenSet asserts the <narrative> tag is emitted
// when Narrative is non-nil.
func TestDeadCode_NarrativePresentWhenSet(t *testing.T) {
	resp := xmlDeadCodeResponse{
		DeadCode: xmlDeadCode{
			Total:     10,
			Dead:      3,
			Ratio:     0.3,
			Narrative: &xmlCDATA{Inner: wrapCDATA("3 dead exports found")},
		},
	}
	out := marshal(t, resp)
	if !strings.Contains(out, "3 dead exports found") {
		t.Fatalf("narrative content must be present:\n%s", out)
	}
}

// TestHandleDeadCode_OmittedLanguage drives the real handler without a language:
// the string-referenced Python function is dropped, and the symbol whose lookup
// failed stays listed, marked and counted in stringRefUnverified. Without a
// backend every row is marked and the count stays absent.
func TestHandleDeadCode_OmittedLanguage(t *testing.T) {
	orig := deadCodeBuildFromRepo
	defer func() { deadCodeBuildFromRepo = orig }()
	deadCodeBuildFromRepo = func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		return &callgraph.CallGraph{Tier: "basic", Symbols: []*parser.Symbol{
			{Name: "registered_task", Kind: parser.KindFunction, Language: "python", File: "tasks.py", StartLine: 1, EndLine: 2},
			{Name: "truly_unused", Kind: parser.KindFunction, Language: "python", File: "tasks.py", StartLine: 5, EndLine: 6},
			{Name: "lookup_fails", Kind: parser.KindFunction, Language: "ruby", File: "tasks.rb", StartLine: 1, EndLine: 2},
		}}, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in oxcodes.ScopedSearchInput
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Language != "python" {
			http.Error(w, "boom", http.StatusBadRequest)
			return
		}
		var resp oxcodes.SearchResponse
		if line := `globals()["registered_task"]()`; regexp.MustCompile(in.Pattern).MatchString(line) {
			resp = oxcodes.SearchResponse{TotalMatches: 1, Matches: []oxcodes.SearchMatch{{File: "run.py", Line: 1, Text: line}}}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name           string
		client         *oxcodes.Client
		want           []string // name:stringRef
		wantUnverified int
	}{
		{"backend", oxcodes.NewClient(srv.URL), []string{"truly_unused:", "lookup_fails:unverified"}, 1},
		{"disabled", nil, []string{"registered_task:unverified", "truly_unused:unverified", "lookup_fails:unverified"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := handleDeadCode(context.Background(), DeadCodeInput{Repo: t.TempDir(), IncludeExported: true},
				analyze.Deps{LLM: llm.NoOp{}, OxCodes: tc.client}, "", nil)
			if err != nil {
				t.Fatalf("handleDeadCode: %v", err)
			}
			out := textContentOf(t, res)
			var resp xmlDeadCodeResponse
			if err := xml.Unmarshal([]byte(out), &resp); err != nil {
				t.Fatalf("unmarshal: %v\n%s", err, out)
			}
			var got []string
			for _, s := range resp.DeadCode.Symbols {
				got = append(got, s.Name+":"+s.StringRef)
			}
			if !slices.Equal(got, tc.want) || resp.DeadCode.Unverified != tc.wantUnverified {
				t.Errorf("symbols = %v, unverified = %d, want %v, %d",
					got, resp.DeadCode.Unverified, tc.want, tc.wantUnverified)
			}
		})
	}
}

// TestDeadCode_LargeListPagesAsWholeXML pages a large list through the
// registered tool, including its response-budget wrapper. Every reply must be
// complete XML within the budget, and following nextOffset must yield each
// symbol once, in order, except the one that cannot fit in any reply.
func TestDeadCode_LargeListPagesAsWholeXML(t *testing.T) {
	const total, oversizedAt = 250, 120
	nameAt := func(i int) string {
		name := fmt.Sprintf(`fn_é_%03d<&>"`, i)
		if i == oversizedAt {
			name += strings.Repeat("x", 9000)
		}
		return name
	}
	count := total
	orig := deadCodeBuildFromRepo
	defer func() { deadCodeBuildFromRepo = orig }()
	deadCodeBuildFromRepo = func(_ context.Context, in callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
		cg := &callgraph.CallGraph{Tier: "basic"}
		// All on one line and in reverse, so only the total order keeps pages aligned.
		for i := count - 1; i >= 0; i-- {
			cg.Symbols = append(cg.Symbols, &parser.Symbol{
				Name: nameAt(i), Kind: parser.KindFunction, Language: "python",
				File: in.Root + "/pkg/a&b<é>.py", StartLine: 1, EndLine: 1,
			})
		}
		return cg, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusBadRequest)
	}))
	defer srv.Close()
	narrator := &countingNarrativeLLM{narrative: strings.Repeat("aé]]>", 3000)} // the byte cap lands inside é
	server := newTestServer(t)
	registerDeadCode(server, Config{}, analyze.Deps{LLM: narrator, OxCodes: oxcodes.NewClient(srv.URL)}, nil)

	repo := t.TempDir()
	call := func(offset int) xmlDeadCode {
		t.Helper()
		res := callSiteTool(t, server, "dead_code", map[string]any{
			"repo": repo, "include_exported": true, "offset": offset,
		})
		out := textContentOf(t, res)
		if res.IsError {
			t.Fatalf("offset %d: %s", offset, out)
		}
		body, _, _ := strings.Cut(out, "\n\n<!-- meta: ")
		if len(body) > mcpmeta.DefaultBudget {
			t.Fatalf("offset %d: body is %d bytes", offset, len(body))
		}
		// Read to EOF: Unmarshal alone would ignore text after the root element.
		dec := xml.NewDecoder(strings.NewReader(out))
		for {
			if _, err := dec.Token(); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("offset %d: malformed XML: %v", offset, err)
			}
		}
		var resp xmlDeadCodeResponse
		if err := xml.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("offset %d: %v", offset, err)
		}
		if dc := resp.DeadCode; dc.Total != count || dc.Dead != count {
			t.Fatalf("offset %d: totals changed: total=%d dead=%d", offset, dc.Total, dc.Dead)
		}
		return resp.DeadCode
	}

	var got []string
	oversized, pages := 0, 0
	for offset := 0; ; pages++ {
		dc := call(offset)
		p := dc.Page
		if p == nil {
			t.Fatalf("offset %d: no page element", offset)
		}
		if p.Offset != offset || p.Returned != len(dc.Symbols) || p.Omitted != total-len(dc.Symbols) {
			t.Fatalf("offset %d: page %+v does not describe %d symbols", offset, *p, len(dc.Symbols))
		}
		if dc.Unverified != total {
			t.Errorf("offset %d: stringRefUnverified = %d, want %d", offset, dc.Unverified, total)
		}
		if (dc.Narrative != nil) != (offset == 0) || p.NarrativeTruncated != (offset == 0) {
			t.Errorf("offset %d: want a truncated narrative on the first page only", offset)
		}
		for _, s := range dc.Symbols {
			if s.File != "pkg/a&b<é>.py" || s.Package != "pkg" {
				t.Fatalf("path not repo-relative: file=%q package=%q", s.File, s.Package)
			}
			if s.StringRef != stringRefUnverified {
				t.Errorf("%s: stringRef = %q, want %q", s.Name, s.StringRef, stringRefUnverified)
			}
			got = append(got, s.Name)
		}
		oversized += p.Oversized
		if p.NextOffset == 0 {
			break
		}
		if p.NextOffset <= offset {
			t.Fatalf("offset %d: nextOffset %d does not advance", offset, p.NextOffset)
		}
		offset = p.NextOffset
	}
	var want []string
	for i := range total {
		if i != oversizedAt {
			want = append(want, nameAt(i))
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("pages returned %d symbols, want %d, each once and in order", len(got), len(want))
	}
	if oversized != 1 || pages < 2 {
		t.Errorf("oversized = %d, further pages = %d", oversized, pages)
	}
	if narrator.calls != 1 {
		t.Errorf("narrative generated %d times, want once", narrator.calls)
	}

	if p := call(total + 5).Page; p == nil || p.Returned != 0 || p.Omitted != total || p.NextOffset != 0 {
		t.Errorf("offset past the end: page = %+v", p)
	}

	// A list that fits keeps its original shape.
	count, narrator.narrative = 3, "short"
	if dc := call(0); dc.Page != nil || len(dc.Symbols) != 3 || !strings.HasPrefix(dc.Symbols[0].File, "/") {
		t.Errorf("small reply changed: %+v", dc)
	}
}

// TestCodeSearch_EmptyBodyOmitted asserts that an xmlExpandedBlock with an
// empty body does not emit an empty <body> tag.
func TestCodeSearch_EmptyBodyOmitted(t *testing.T) {
	block := xmlExpandedBlock{
		SymbolName: "Login",
		SymbolKind: "function",
		LineStart:  10,
		LineEnd:    20,
		// Body intentionally nil
	}
	out := marshal(t, block)
	assertNoEmptyTag(t, out, "body")
}

// TestCodeSearch_BodyPresentWhenSet asserts the <body> tag is emitted when
// Body is non-nil.
func TestCodeSearch_BodyPresentWhenSet(t *testing.T) {
	block := xmlExpandedBlock{
		SymbolName: "Login",
		SymbolKind: "function",
		LineStart:  10,
		LineEnd:    20,
		Body:       &xmlCDATA{Inner: wrapCDATA("func Login() {}")},
	}
	out := marshal(t, block)
	if !strings.Contains(out, "func Login() {}") {
		t.Fatalf("body content must be present:\n%s", out)
	}
}

// TestCodeSearch_EmptyContextLinesFiltered asserts that formatCodeSearchXML
// does not produce empty <ctx> entries for empty context strings.
func TestCodeSearch_EmptyContextLinesFiltered(t *testing.T) {
	input := CodeSearchInput{Pattern: "foo"}
	matches := []searchMatchForTest{
		{file: "a.go", line: 5, text: "foo()", context: []string{"", "// comment", ""}},
	}
	resp := xmlSearchResponse{
		Search: xmlSearch{
			Pattern: input.Pattern,
			Matches: 1,
			Items: []xmlSearchMatch{
				{
					File: matches[0].file,
					Line: matches[0].line,
					Text: xmlCDATA{Inner: wrapCDATA(matches[0].text)},
				},
			},
		},
	}
	for _, c := range matches[0].context {
		if c != "" {
			resp.Search.Items[0].Context = append(resp.Search.Items[0].Context, xmlCDATA{Inner: wrapCDATA(c)})
		}
	}
	out := marshal(t, resp)
	assertNoEmptyTag(t, out, "ctx")
	// Only one non-empty context line: "// comment"
	if !strings.Contains(out, "// comment") {
		t.Fatalf("non-empty context line must be present:\n%s", out)
	}
	ctxCount := strings.Count(out, "<ctx>")
	if ctxCount != 1 {
		t.Fatalf("expected 1 <ctx> entry (empty ones filtered), got %d:\n%s", ctxCount, out)
	}
}

// TestCodeSearch_AllEmptyContextFiltered asserts that when all context lines are
// empty, no <ctx> tags appear at all — including no self-closing <ctx/> form.
func TestCodeSearch_AllEmptyContextFiltered(t *testing.T) {
	item := xmlSearchMatch{
		File: "a.go",
		Line: 5,
		Text: xmlCDATA{Inner: wrapCDATA("foo()")},
	}
	for _, c := range []string{"", ""} {
		if c != "" {
			item.Context = append(item.Context, xmlCDATA{Inner: wrapCDATA(c)})
		}
	}
	out := marshal(t, item)
	assertNoEmptyTag(t, out, "ctx")
}

// TestRewrite_EmptyDiffOmitted asserts that an xmlRewriteFile with an empty
// diff does not emit an empty <diff> tag.
func TestRewrite_EmptyDiffOmitted(t *testing.T) {
	f := xmlRewriteFile{
		Path:    "cmd/main.go",
		Matches: 2,
		// Diff intentionally nil
	}
	out := marshal(t, f)
	assertNoEmptyTag(t, out, "diff")
}

// TestRewrite_DiffPresentWhenSet asserts the <diff> tag is emitted when Diff
// is non-nil.
func TestRewrite_DiffPresentWhenSet(t *testing.T) {
	f := xmlRewriteFile{
		Path:    "cmd/main.go",
		Matches: 2,
		Diff:    &xmlCDATA{Inner: wrapCDATA("--- a\n+++ b\n@@ -1 +1 @@\n-old\n+new")},
	}
	out := marshal(t, f)
	if !strings.Contains(out, "-old") {
		t.Fatalf("diff content must be present:\n%s", out)
	}
}

// searchMatchForTest is a local helper to avoid importing codesearch in test.
type searchMatchForTest struct {
	file    string
	line    int
	text    string
	context []string
}
