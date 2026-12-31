package explore

import (
	"context"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/deadcode"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// explore must count what dead_code counts: a registered hook callback is live
// in both. Underscore names are private, so both functions are candidates.
func TestDeadCodeSummaryUsesDeadCodeOptions(t *testing.T) {
	fn := func(name string, line uint32) *parser.Symbol {
		return &parser.Symbol{
			Name: name, Kind: parser.KindFunction, Language: "php",
			File: "/r/plugin.php", StartLine: line, EndLine: line,
		}
	}
	cg := &callgraph.CallGraph{Symbols: []*parser.Symbol{fn("_on_init", 1), fn("_orphan", 3)}}
	if got := buildDeadCodeSummary(context.Background(), cg, Input{Root: "/r"}); got == nil || got.Count != 2 {
		t.Fatalf("control without hook callbacks: %+v, want 2", got)
	}

	cg.HookCallbacks = []string{"_on_init"}
	got := buildDeadCodeSummary(context.Background(), cg, Input{Root: "/r"})
	want := deadcode.Analyze(cg, deadcode.RepoOptions(context.Background(), cg, "/r", "", nil))

	if got == nil || got.Count != 1 || want.DeadCount != 1 {
		t.Fatalf("explore = %+v, dead_code = %d; want 1 for both", got, want.DeadCount)
	}
}
