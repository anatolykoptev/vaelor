package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// newTextSearchClient serves ox-codes text searches from the files under the
// requested root, with repo-relative paths and 1-based lines. Structural
// searches find nothing.
func newTextSearchClient(t *testing.T) *oxcodes.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in oxcodes.ScopedSearchInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var resp oxcodes.SearchResponse
		if r.URL.Path == "/search" || r.URL.Path == "/search/scoped" {
			match := func(line string) bool { return strings.Contains(line, in.Pattern) }
			if in.IsRegex {
				match = regexp.MustCompile(in.Pattern).MatchString
			}
			err := filepath.WalkDir(in.Root, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				src, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				for i, line := range strings.Split(string(src), "\n") {
					if match(line) && !strings.HasPrefix(line, "func ") {
						resp.Matches = append(resp.Matches, oxcodes.SearchMatch{File: gitRelPath(in.Root, path), Line: i + 1, Text: line})
					}
				}
				return nil
			})
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		resp.TotalMatches = len(resp.Matches)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return oxcodes.NewClient(srv.URL)
}

// Three production and two test callers with six call sites are five affected
// symbols in both tools. Text references are listed without raising the risk.
//
// RED-on-mutation: add len(result.HiddenCallers) to TotalAffected in
// impact.Analyze, or restore depth 10 as the prepare_change default.
func TestImpact_RiskAgreesWithPrepareChange(t *testing.T) {
	root := writePythonRepo(t, map[string]string{
		"embed/format.go": "package embed\n\nfunc formatText(s string, long bool) string {\n\tif long {\n\t\treturn s\n\t}\n\treturn s[:1]\n}\n\n" +
			"func formatShort(s string) string {\n\treturn formatText(s, false)\n}\n",
		"embed/cache.go": "package embed\n\nfunc cacheKey(s string) string {\n\treturn formatText(s, true)\n}\n",
		"embed/index.go": "package embed\n\nfunc indexFile(s string) string {\n\treturn formatText(s, true)\n}\n\n" +
			"func hopA(s string) string {\n\treturn indexFile(s)\n}\n\nfunc hopB(s string) string {\n\treturn hopA(s)\n}\n\n" +
			"func hopC(s string) string {\n\treturn hopB(s)\n}\n\nfunc hopD(s string) string {\n\treturn hopC(s)\n}\n\n" +
			"func hopE(s string) string {\n\treturn hopD(s)\n}\n",
		"embed/format_test.go": "package embed\n\nimport \"testing\"\n\nfunc TestLong(t *testing.T) {\n\toff := formatText(\"ab\", false)\n\ton := formatText(\"ab\", true)\n" +
			"\tif off == on {\n\t\tt.Fatal(\"formatText must honor long\")\n\t}\n}\n\n" +
			"func TestEmpty(t *testing.T) {\n\tif formatText(\"x\", true) == \"\" {\n\t\tt.Fatal(\"empty\")\n\t}\n}\n",
		"embed/registry.go": "package embed\n\nfunc weights() map[string]int {\n\treturn map[string]int{\"formatText\": 1}\n}\n",
	})
	deps := impactLadderDeps()
	deps.OxCodes = newTextSearchClient(t)

	for _, tc := range []struct {
		name  string
		extra map[string]any
		total int
		blast string
	}{
		{"depth 1", map[string]any{"depth": 1}, 5, "low"},
		{"default depth", nil, 9, "medium"}, // hopE is six hops away
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"repo": root, "symbol": "formatText", "language": "go"}
			maps.Copy(args, tc.extra)

			text := textContentOf(t, impactOverWire(t, args, deps, ""))
			var got struct {
				impact.Result
				Notes []string `json:"notes"`
			}
			if err := json.NewDecoder(strings.NewReader(text)).Decode(&got); err != nil {
				t.Fatalf("decode: %v\n%s", err, truncForLog(text, 600))
			}
			if got.TotalAffected != tc.total || len(got.DirectCallers) != 5 || got.BlastRadius != tc.blast {
				t.Errorf("impact_analysis: total=%d direct=%d blast=%s, want %d 5 %s", got.TotalAffected, len(got.DirectCallers), got.BlastRadius, tc.total, tc.blast)
			}
			var hidden []string
			for _, h := range got.HiddenCallers {
				hidden = append(hidden, strings.TrimSpace(h.Text))
			}
			// The message in format_test.go only mentions the name, so it is left out.
			want := []string{`return map[string]int{"formatText": 1}`}
			if !slices.Equal(hidden, want) || !strings.Contains(strings.Join(got.Notes, "\n"), "unconfirmed") {
				t.Errorf("hidden_callers = %q notes = %q, want %q marked unconfirmed", hidden, got.Notes, want)
			}

			_, _, doc := callPrepareChangeOverWire(t, Config{}, deps, args)
			if doc.Impact.TotalAffected != got.TotalAffected || doc.Impact.BlastRadius != got.BlastRadius || doc.Impact.RiskScore != got.RiskScore {
				t.Errorf("prepare_change = %d %s %v, impact_analysis = %d %s %v", doc.Impact.TotalAffected, doc.Impact.BlastRadius, doc.Impact.RiskScore,
					got.TotalAffected, got.BlastRadius, got.RiskScore)
			}
		})
	}
}

// The hotspot caller names are matched by file, then name, never by bare name:
// a transitive caller named init in a hotspot file must not make a non-hotspot
// direct caller with the same name look like a hotspot (#908 item 1). The
// direct-page rung gets its list from hotspotCallerNames(DirectCallers, ...),
// the same function that builds the both-tier list.
//
// RED-on-mutation: in hotspotCallerNames (cmd/vaelor/tool_impact.go) test
// seen[caller.Name] only (drop the hotspotSet file check) -> the first case
// returns [init] instead of empty.
func TestHotspotCallerNames_MatchesFileNotName(t *testing.T) {
	const root = "/repo"
	hot := map[string]bool{"pkg/hot/y.go": true}

	direct := []impact.AffectedSymbol{{Name: "init", File: "/repo/pkg/plain/x.go"}}
	transitive := []impact.AffectedSymbol{{Name: "init", File: "/repo/pkg/hot/y.go"}}

	if got := hotspotCallerNames(direct, root, hot); len(got) != 0 {
		t.Fatalf("direct page hotspots = %v, want none: the direct init is not in a hotspot file", got)
	}
	// The both-tier list still names init: the transitive one is a hotspot.
	if got := hotspotCallerNames(append(slices.Clone(direct), transitive...), root, hot); !slices.Equal(got, []string{"init"}) {
		t.Fatalf("both-tier hotspots = %v, want [init]", got)
	}
	// A direct caller in the hotspot file is named once, even when two share it.
	onPage := []impact.AffectedSymbol{
		{Name: "New", File: "/repo/pkg/hot/y.go"},
		{Name: "New", File: "/repo/pkg/hot/y.go"},
		{Name: "other", File: "/repo/pkg/plain/x.go"},
	}
	if got := hotspotCallerNames(onPage, root, hot); !slices.Equal(got, []string{"New"}) {
		t.Fatalf("hotspots = %v, want [New]", got)
	}
}

// The handler must build the direct-page hotspot list from the direct callers,
// not reuse the both-tier list: a transitive hotspot init and a non-hotspot
// direct init share the bare name that made the pre-#1030 renderer leak it.
// The git history is real so handleImpact's CollectChurn/BuildSnapshot path —
// not a hand-passed hotspot map — decides which file is hot.
//
// RED-on-mutation: in handleImpact replace
// directHotspotCallers = hotspotCallerNames(result.DirectCallers, root, hotspotSet)
// with directHotspotCallers = hotspotCallers. The direct page then names init
// and the first hotspot_callers assertion goes RED.
func TestImpact_DirectPageHotspotAssignmentUsesDirectCallers(t *testing.T) {
	root := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root}, args...)...)
		// Isolate from the host git config (gpgsign, hooksPath), as internal/biomarkers gitTestEnv does (#811).
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	hotSource := func(i int) string {
		return fmt.Sprintf(`package hot

// churn %d
func init() {
	if true {
	}
	if true {
	}
	if true {
	}
	if true {
	}
	if true {
	}
	if true {
	}
}
`, i)
	}

	git("init", "-b", "main")
	git("config", "user.email", "t@t.t")
	git("config", "user.name", "t")
	write("target/target.go", `package target

func Foo() {
	if true {
	}
}
`)
	write("plain/plain.go", `package plain

func init() {
}
`)
	write("hot/hot.go", hotSource(0))
	git("add", ".")
	git("commit", "-m", "initial")
	for i := 1; i <= 4; i++ {
		write("hot/hot.go", hotSource(i))
		git("add", "hot/hot.go")
		git("commit", "-m", fmt.Sprintf("churn %d", i))
	}

	target := &parser.Symbol{Name: "Foo", Kind: parser.KindFunction, File: filepath.Join(root, "target/target.go"), StartLine: 3, EndLine: 7}
	directInit := &parser.Symbol{Name: "init", Kind: parser.KindFunction, File: filepath.Join(root, "plain/plain.go"), StartLine: 3, EndLine: 4}
	hotInit := &parser.Symbol{Name: "init", Kind: parser.KindFunction, File: filepath.Join(root, "hot/hot.go"), StartLine: 5, EndLine: 20}
	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, directInit, hotInit},
		Edges: []callgraph.CallEdge{
			{Caller: directInit, Callee: target, CalleeName: target.Name, Line: 4},
			{Caller: hotInit, Callee: directInit, CalleeName: directInit.Name, Line: 6},
		},
		Tier: "basic",
	}
	addTransitiveCallers(cg, root, 40)
	defer setupImpactBuildSeam(t, cg)()

	res, err := handleImpact(context.Background(), ImpactInput{
		Repo: root, Symbol: "Foo", Language: "go",
	}, impactLadderDeps(), nil, "")
	if err != nil {
		t.Fatalf("handleImpact: %v", err)
	}
	body := impactResultText(t, res)
	if idx := strings.Index(body, "<!--"); idx >= 0 {
		body = body[:idx]
	}
	var resp struct {
		DirectCallers       []impact.AffectedSymbol `json:"direct_callers"`
		TransitiveCallers   *json.RawMessage        `json:"transitive_callers"`
		HotspotCallers      []string                `json:"hotspot_callers"`
		HotspotCallersCount int                     `json:"hotspot_callers_count"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &resp); err != nil {
		t.Fatalf("parse direct-page response: %v\n%s", err, truncForLog(body, 500))
	}
	if resp.TransitiveCallers != nil {
		t.Fatalf("this test must exercise the direct-page rung; transitive_callers is still listed")
	}
	if len(resp.DirectCallers) != 1 || resp.DirectCallers[0].Name != "init" || !strings.HasSuffix(resp.DirectCallers[0].File, "plain/plain.go") {
		t.Fatalf("direct page = %+v, want only the non-hotspot direct init in plain/plain.go", resp.DirectCallers)
	}
	if len(resp.HotspotCallers) != 0 {
		t.Fatalf("hotspot_callers = %v, want none: the direct init is not in a hotspot file", resp.HotspotCallers)
	}
	if resp.HotspotCallersCount != 1 {
		t.Fatalf("hotspot_callers_count = %d, want 1: the transitive hotspot init is still counted", resp.HotspotCallersCount)
	}
}

// impactCallerNames calls impact_analysis over the wire and returns
// total_affected with the direct caller names, in either format.
func impactCallerNames(t *testing.T, args map[string]any) (int, []string) {
	t.Helper()
	res := impactOverWire(t, args, impactLadderDeps(), "")
	text := textContentOf(t, res)
	var doc struct {
		TotalAffected int `json:"total_affected"`
		DirectCallers []struct {
			Name string   `json:"name"`
			Refs []string `json:"refs"`
		} `json:"direct_callers"`
	}
	// Decode reads the first JSON value; the default format has a footer after it.
	if err := json.NewDecoder(strings.NewReader(text)).Decode(&doc); err != nil || res.IsError {
		t.Fatalf("%v: isError=%v err=%v\n%s", args, res.IsError, err, truncForLog(text, 600))
	}
	var names []string
	for _, c := range doc.DirectCallers {
		if c.Name != "" {
			names = append(names, c.Name)
		}
		for _, ref := range c.Refs {
			name, _, _ := strings.Cut(ref, ":")
			names = append(names, name)
		}
	}
	return doc.TotalAffected, names
}

// Focus picks the declaration and must not hide a caller in another directory.
//
// RED-on-mutation: pass input.Focus to impactBuildFromRepo in handleImpact.
func TestImpact_FocusKeepsOutsideCallers(t *testing.T) {
	root := writePythonRepo(t, map[string]string{
		"core/catalog.py": "def load_catalog():\n    return []\n",
		"ui/page.py":      "from core.catalog import load_catalog\n\n\ndef render():\n    return load_catalog()\n",
	})
	for _, compact := range []bool{false, true} {
		for _, focus := range []string{"", "core", "core/catalog.py", "Core catalog", "core,catalog", "core/*.py"} {
			total, names := impactCallerNames(t, map[string]any{
				"repo": root, "symbol": "load_catalog", "focus": focus, "compact": compact,
			})
			if total != 1 || !slices.Equal(names, []string{"render"}) {
				t.Errorf("compact=%v focus=%q: total=%d callers=%v, want render", compact, focus, total, names)
			}
		}
		server := newTestServer(t)
		registerImpact(server, Config{}, impactLadderDeps(), nil)
		res := callSiteTool(t, server, "impact_analysis", map[string]any{
			"repo": root, "symbol": "load_catalog", "focus": "missing", "compact": compact,
		})
		if text := textContentOf(t, res); !res.IsError || !strings.Contains(text, "exists outside focus") {
			t.Errorf("compact=%v focus without a match: isError=%v %s", compact, res.IsError, truncForLog(text, 600))
		}
	}
}

// A bare name shared by two classes returns the candidates; a qualified name or
// focus selects one of them with its own caller.
//
// RED-on-mutation: drop the len(matches) > 1 branch in analyzeImpactTarget, or
// its opts.Target assignment.
func TestImpact_AmbiguousTarget(t *testing.T) {
	root := t.TempDir()
	symbol := func(receiver, name, file string) *parser.Symbol {
		kind := parser.KindFunction
		if receiver != "" {
			kind = parser.KindMethod
		}
		return &parser.Symbol{Name: name, Receiver: receiver, Kind: kind, File: filepath.Join(root, file), StartLine: 1, EndLine: 3}
	}
	front, back := symbol("Front", "handle", "core/front.py"), symbol("Back", "handle", "legacy/back.py")
	useFront, useBack := symbol("", "use_front", "ui/a.py"), symbol("", "use_back", "ui/b.py")
	defer setupImpactBuildSeam(t, &callgraph.CallGraph{
		Tier:    "basic",
		Symbols: []*parser.Symbol{front, back, useFront, useBack},
		Edges: []callgraph.CallEdge{
			{Caller: useFront, Callee: front, CalleeName: "handle", Line: 2},
			{Caller: useBack, Callee: back, CalleeName: "handle", Line: 2},
		},
	})()

	for _, compact := range []bool{false, true} {
		res := impactOverWire(t, map[string]any{"repo": root, "symbol": "handle", "compact": compact}, impactLadderDeps(), "")
		text := textContentOf(t, res)
		var doc struct {
			Error   string `json:"error"`
			Total   int    `json:"total"`
			Matches []struct {
				Receiver string `json:"receiver"`
			} `json:"matches"`
		}
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			t.Fatalf("compact=%v: not one JSON document: %v\n%s", compact, err, truncForLog(text, 600))
		}
		if !strings.Contains(doc.Error, "ambiguous") || doc.Total != 2 || len(doc.Matches) != 2 ||
			doc.Matches[0].Receiver == doc.Matches[1].Receiver {
			t.Errorf("compact=%v: want both candidates, got %s", compact, truncForLog(text, 600))
		}

		for _, tc := range []struct{ symbol, focus, want string }{
			{"Front.handle", "", "use_front"},
			{"Back.handle", "", "use_back"},
			{"handle", "core", "use_front"},
			{"handle", "legacy back", "use_back"},
		} {
			total, names := impactCallerNames(t, map[string]any{
				"repo": root, "symbol": tc.symbol, "focus": tc.focus, "compact": compact,
			})
			if total != 1 || !slices.Equal(names, []string{tc.want}) {
				t.Errorf("compact=%v %s focus=%q: total=%d callers=%v, want %s", compact, tc.symbol, tc.focus, total, names, tc.want)
			}
		}
	}
}

// A component path has no function symbol and still resolves through the
// file-level USES index when focus is set.
func TestImpact_FocusKeepsUsesFallback(t *testing.T) {
	defer setupImpactBuildSeam(t, &callgraph.CallGraph{Tier: "basic", UsesIndex: map[string][]string{
		"src/components/Card.astro": {"src/pages/index.astro"},
	}})()
	total, names := impactCallerNames(t, map[string]any{
		"repo": t.TempDir(), "symbol": "src/components/Card.astro", "focus": "src/components",
	})
	if total != 1 || len(names) != 1 {
		t.Errorf("USES caller lost: total=%d callers=%v", total, names)
	}
}

// #908 item 2: on the direct-page rung, hotspot_callers_count counts both
// tiers while hotspot_callers holds only the page subset — the fixture has
// B and A on the page and T1 and T2 off it. count > len(list) is the scope
// difference, and the response must say so itself in a note, not only in a
// Go comment: the count still equals the both-tier list it is defined over.
//
// Mutation: in formatImpactDirectPage (cmd/vaelor/tool_impact.go) delete the
// hotspotScopeNote append; the rendered rung then leaves count (4) >
// len(list) ([B A]) unexplained and the note assertion goes RED.
func TestImpact_HotspotCallersCountMatchesReturnedSet(t *testing.T) {
	out := impactOutput{
		Result: &impact.Result{
			Symbol:        "Foo",
			Found:         true,
			DirectCallers: []impact.AffectedSymbol{{Name: "A"}, {Name: "B"}},
			// T1 and T2 are transitive hotspot callers: members of the
			// both-tier set that are NOT on the returned page.
			TransitiveCallers: []impact.AffectedSymbol{{Name: "T1"}, {Name: "T2"}},
		},
		HotspotCallers:       []string{"T1", "B", "T2", "A"}, // both tiers
		DirectHotspotCallers: []string{"B", "A"},             // page-only subset
	}
	var resp struct {
		HotspotCallers      []string `json:"hotspot_callers"`
		HotspotCallersCount int      `json:"hotspot_callers_count"`
		Notes               []string `json:"notes"`
	}
	if err := json.Unmarshal([]byte(formatImpactDirectPage(out)), &resp); err != nil {
		t.Fatal(err)
	}
	if strings.Join(resp.HotspotCallers, ",") != "B,A" {
		t.Fatalf("hotspot_callers = %v, want [B A]: the rung returns the page subset", resp.HotspotCallers)
	}
	if resp.HotspotCallersCount != len(out.HotspotCallers) {
		t.Fatalf("hotspot_callers_count = %d, want %d: the count spans the both-tier list it is defined over", resp.HotspotCallersCount, len(out.HotspotCallers))
	}
	if len(resp.HotspotCallers) == len(out.HotspotCallers) {
		t.Fatalf("fixture must put some hotspot callers off the page: page=%v both-tier=%v", resp.HotspotCallers, out.HotspotCallers)
	}
	wantNote := fmt.Sprintf("hotspot_callers_count (%d) counts hotspot callers across both tiers; "+
		"hotspot_callers (%d) lists only the hotspot callers on this page",
		len(out.HotspotCallers), len(out.DirectHotspotCallers))
	if !strings.Contains(strings.Join(resp.Notes, "\n"), wantNote) {
		t.Fatalf("notes = %q: the response itself must explain count (%d) > len(list) (%d) as a scope difference, want note %q",
			resp.Notes, resp.HotspotCallersCount, len(resp.HotspotCallers), wantNote)
	}
}
