package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/impact"
)

// The direct-page rung must name only the hotspot callers on the page,
// matched by file and name, not by bare name: a transitive caller named init
// in a hotspot file must not make a non-hotspot direct caller with the same
// name look like a hotspot.
//
// RED-on-mutation: in formatImpactDirectPage (cmd/vaelor/tool_impact.go) go
// back to hotspotsOnPage(output.HotspotCallers, output.DirectCallers) — the
// first case renders ["init"].
func TestDirectPageHotspots_MatchesFileNotName(t *testing.T) {
	var resp struct {
		HotspotCallers []string `json:"hotspot_callers"`
	}
	render := func(t *testing.T, out impactOutput) []string {
		t.Helper()
		if err := json.Unmarshal([]byte(formatImpactDirectPage(out)), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.HotspotCallers
	}

	// Case 1: a transitive caller named init in pkg/hot/y.go (hotspot file)
	// must not make the non-hotspot direct caller init (pkg/plain/x.go) look
	// like a hotspot.
	out := impactOutput{
		Result: &impact.Result{
			Symbol:            "Foo",
			Found:             true,
			DirectCallers:     []impact.AffectedSymbol{{Name: "init", File: "pkg/plain/x.go"}},
			TransitiveCallers: []impact.AffectedSymbol{{Name: "init", File: "pkg/hot/y.go"}},
		},
		HotspotCallers:       []string{"init"}, // the transitive init in pkg/hot/y.go
		DirectHotspotCallers: []string{},       // the page carries no hotspot caller
	}
	if got := render(t, out); len(got) != 0 {
		t.Fatalf("hotspot_callers = %v, want empty — the direct caller init is not in a hotspot file", got)
	}

	// Case 2: a direct caller New in pkg/hot/y.go, on the page, is a hotspot.
	out = impactOutput{
		Result: &impact.Result{
			Symbol:        "Foo",
			Found:         true,
			DirectCallers: []impact.AffectedSymbol{{Name: "New", File: "pkg/hot/y.go"}},
		},
		HotspotCallers:       []string{"New"},
		DirectHotspotCallers: []string{"New"},
	}
	if got := render(t, out); strings.Join(got, ",") != "New" {
		t.Fatalf("hotspot_callers = %v, want [New]", got)
	}
}
