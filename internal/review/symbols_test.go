package review

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// revisionRepo commits base on main and head on the feature branch, then
// returns to main, so the checkout never shows head's tree. A file missing
// from head is deleted there.
func revisionRepo(t *testing.T, base, head map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s: %s", args, err, out)
		}
	}
	write := func(files map[string]string) {
		t.Helper()
		for name, src := range files {
			file := filepath.Join(dir, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		run("add", "-A")
		run("commit", "-m", "revision")
	}
	run("init", "-b", "main")
	run("config", "user.email", "test@test.com")
	run("config", "user.name", "test")
	write(base)
	run("checkout", "-b", "feature")
	run("rm", "-r", "-q", ".")
	write(head)
	run("checkout", "main")
	return dir
}

// changeSet renders changed symbols as "path receiver.name" -> change type.
func changeSet(t *testing.T, changed []ChangedSymbol) map[string]ChangeType {
	t.Helper()
	got := make(map[string]ChangeType, len(changed))
	for _, cs := range changed {
		key := cs.FileDiff.Path + " " + cs.Symbol.Receiver + "." + cs.Symbol.Name
		if _, dup := got[key]; dup {
			t.Errorf("%s reported twice", key)
		}
		got[key] = cs.ChangeType
	}
	return got
}

func reviewFeature(t *testing.T, dir string, cg *callgraph.CallGraph) *DeltaResult {
	t.Helper()
	result, err := DeltaReview(context.Background(), DeltaInput{
		Root: dir, Base: "main", Head: "feature", IncludeSnippets: true,
		BuildCallGraph: func(context.Context, callgraph.TraceRepoInput) (*callgraph.CallGraph, error) {
			return cg, nil
		},
	})
	if err != nil {
		t.Fatalf("DeltaReview: %v", err)
	}
	return result
}

func TestDeltaReview_ClassifiesByBothRevisions(t *testing.T) {
	t.Parallel()
	const types = "package p\n\ntype A struct{}\n\ntype B struct{}\n\n"
	base := map[string]string{
		"p/a.go": types +
			"func (A) Run() int { return 1 }\n\nfunc (B) Run() int { return 2 }\n\n" +
			"func Gone() {}\n\nfunc Keep() int { return 3 }\n\n" +
			"func Trim() int {\n\tx := 1\n\tx++\n\treturn x\n}\n",
		"p/dead.go":     "package p\n\nfunc (A) Dead() {}\n",
		"p/old.go":      "package p\n\nfunc Moved() int { return 4 }\n\nfunc MovedEdited() int { return 5 }\n",
		"vendor/v/v.go": "package v\n\nfunc Vendored() {}\n",
	}
	head := map[string]string{
		// Fresh lands directly above Keep, whose text does not change.
		"p/a.go": types +
			"func (A) Run() int { return 1 }\n\nfunc (B) Run() int { return 20 }\n\n" +
			"func Fresh() {}\nfunc Keep() int { return 3 }\n\n" +
			"func Trim() int {\n\tx := 1\n\treturn x\n}\n",
		"p/wire.pb.go": "package p\n\nfunc Generated() {}\n",
		"p/new.go":     "package p\n\nfunc Moved() int { return 4 }\n\nfunc MovedEdited() int { return 50 }\n\nfunc InNewFile() {}\n",
	}
	dir := revisionRepo(t, base, head)

	graph := func(name, receiver, file string) *parser.Symbol {
		return &parser.Symbol{Name: name, Receiver: receiver, Kind: parser.KindMethod, Language: "go", File: filepath.Join(dir, file)}
	}
	runA, runB := graph("Run", "A", "p/a.go"), graph("Run", "B", "p/a.go")
	callsA, callsB := graph("CallsA", "", "p/c.go"), graph("CallsB", "", "p/c.go")
	otherGone := graph("Gone", "Other", "q/q.go")
	callsOther := graph("CallsOther", "", "q/q.go")
	result := reviewFeature(t, dir, &callgraph.CallGraph{
		Symbols: []*parser.Symbol{runA, runB, callsA, callsB, otherGone, callsOther},
		Edges: []callgraph.CallEdge{
			{Caller: callsA, Callee: runA, CalleeName: "Run"},
			{Caller: callsB, Callee: runB, CalleeName: "Run"},
			{Caller: callsOther, Callee: otherGone, CalleeName: "Gone"},
		},
	})

	want := map[string]ChangeType{
		"p/a.go B.Run":          ChangeModified,
		"p/a.go .Trim":          ChangeModified,
		"p/a.go .Fresh":         ChangeAdded,
		"p/a.go .Gone":          ChangeRemoved,
		"p/dead.go A.Dead":      ChangeRemoved,
		"p/new.go .MovedEdited": ChangeModified,
		"p/new.go .InNewFile":   ChangeAdded,
	}
	if got := changeSet(t, result.ChangedSymbols); !maps.Equal(got, want) {
		t.Errorf("changed symbols:\n got %v\nwant %v", got, want)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("unexpected warnings: %v", result.Warnings)
	}

	var impacted []string
	for _, is := range result.ImpactedSymbols {
		impacted = append(impacted, is.Name)
	}
	if !slices.Equal(impacted, []string{"CallsB"}) {
		t.Errorf("impacted = %v, want only the caller of the changed B.Run", impacted)
	}
	if slices.Contains(result.UntestedSymbols, "Gone") {
		t.Error("a removed symbol must not be reported as untested")
	}
	for _, s := range result.Snippets {
		if s.Symbol == "Gone" || s.Symbol == "Dead" {
			t.Errorf("snippet for removed symbol %s would show unrelated head code", s.Symbol)
		}
	}
}

// A file readable at only one revision must be reported as uncompared, never as
// a batch of additions or removals.
func TestDeltaReview_UnreadableRevisionIsWarnedNotGuessed(t *testing.T) {
	t.Parallel()
	padding := strings.Repeat("// padding\n", revisionFileMaxBytes/len("// padding\n")+1)
	dir := revisionRepo(t,
		map[string]string{"big.go": "package p\n\nfunc Big() {}\n\n" + padding, "ok.go": "package p\n\nfunc Old() {}\n"},
		map[string]string{"big.go": "package p\n\nfunc Big() {}\n", "ok.go": "package p\n\nfunc New() {}\n"},
	)
	result := reviewFeature(t, dir, &callgraph.CallGraph{})

	want := map[string]ChangeType{"ok.go .New": ChangeAdded, "ok.go .Old": ChangeRemoved}
	if got := changeSet(t, result.ChangedSymbols); !maps.Equal(got, want) {
		t.Errorf("changed symbols = %v, want %v", got, want)
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "big.go") {
		t.Errorf("warnings = %v, want one naming big.go", result.Warnings)
	}
}

func TestDeltaReview_RejectsOptionLikeRef(t *testing.T) {
	t.Parallel()
	dir := setupGitRepo(t)
	target := filepath.Join(dir, "written")
	if _, err := DeltaReview(context.Background(), DeltaInput{Root: dir, Head: "--output=" + target}); err == nil {
		t.Error("expected an error for a ref that git would parse as an option")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("the ref reached git as an option")
	}
}

func TestDeltaReviewMoveToTestFile(t *testing.T) {
	const src = "package p\nfunc Helper(){}\n"
	for _, paths := range [][2]string{{"p/a.go", "p/a_test.go"}, {"p/a_test.go", "p/a.go"}, {"p/test_execution.go", "p/test_execution_test.go"}, {"p/tests/a_test.go", "p/tests/a.go"}} {
		dir := revisionRepo(t, map[string]string{paths[0]: src}, map[string]string{paths[1]: src})
		got := changeSet(t, reviewFeature(t, dir, &callgraph.CallGraph{}).ChangedSymbols)
		if len(got) != 2 || got[paths[0]+" .Helper"] != ChangeRemoved || got[paths[1]+" .Helper"] != ChangeAdded {
			t.Errorf("move %v: %v", paths, got)
		}
	}
}
