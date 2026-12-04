package main

import (
	"slices"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/impact"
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
