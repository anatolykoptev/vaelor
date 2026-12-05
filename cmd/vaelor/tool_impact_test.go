package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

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
