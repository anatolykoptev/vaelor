package analyze

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/ingest"
)

// makeLayeredRepo has app -> service -> store, one external import and no cycle.
func makeLayeredRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":                      "module example.com/shop\n",
		"cmd/app/main.go":             "package main\n\nimport \"example.com/shop/internal/service\"\n\nfunc main() { service.Run() }\n",
		"internal/service/service.go": "package service\n\nimport (\n\t\"example.com/shop/internal/store\"\n\t\"example.org/log\"\n)\n\nfunc Run() { log.Print(store.Get()) }\n",
		"internal/store/store.go":     "package store\n\nimport \"errors\"\n\nfunc Get() error { return errors.New(\"x\") }\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}
	return root
}

func depGraph(t *testing.T, root, format string) string {
	t.Helper()
	out, err := BuildDepGraph(context.Background(), DepGraphInput{Root: root, Format: format})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDepGraphNamesBothEndsOfALocalEdgeAlike(t *testing.T) {
	t.Parallel()
	var got map[string][]string
	if err := json.Unmarshal([]byte(depGraph(t, makeLayeredRepo(t), "json")), &got); err != nil {
		t.Fatal(err)
	}
	if want := []string{"internal/service"}; !slices.Equal(got["cmd/app"], want) {
		t.Errorf("cmd/app imports %v, want %v", got["cmd/app"], want)
	}
	if want := []string{"example.org/log", "internal/store"}; !slices.Equal(got["internal/service"], want) {
		t.Errorf("internal/service imports %v, want %v", got["internal/service"], want)
	}
}

func TestDepGraphSummaryListsOnlyUnimportedPackagesAsRoots(t *testing.T) {
	t.Parallel()
	out := depGraph(t, makeLayeredRepo(t), "summary")
	if want := "Root packages (not imported): cmd/app\n"; !strings.Contains(out, want) {
		t.Errorf("summary lacks %q:\n%s", want, out)
	}
	if !strings.Contains(out, "Cycles: none") {
		t.Errorf("acyclic repo reports a cycle:\n%s", out)
	}
}

func TestDepGraphSummaryFindsCycleBetweenPackages(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "a", "a.ts"), "import { b } from \"../b/b\";\nexport const a = () => b;\n")
	writeFile(t, filepath.Join(root, "b", "b.ts"), "import { a } from \"../a/a\";\nexport const b = () => a;\n")
	out := depGraph(t, root, "summary")
	if want := "Cycles detected: 1\n  a → b → a\n"; !strings.Contains(out, want) {
		t.Errorf("summary lacks %q:\n%s", want, out)
	}
}

func parsedAt(rel string) fileParseResult {
	return fileParseResult{file: &ingest.File{Path: "/r/" + rel, RelPath: rel}}
}

func TestFilterGraphFollowsLocalImports(t *testing.T) {
	t.Parallel()
	graph := importGraph{
		"cmd/app":          {"example.com/shop/internal/service": {}},
		"internal/service": {"example.com/shop/internal/store": {}},
		"internal/store":   {},
	}
	results := []fileParseResult{parsedAt("cmd/app/main.go"), parsedAt("internal/service/s.go"), parsedAt("internal/store/s.go")}
	got := filterGraph(resolveLocalImports(graph, "/r", results), "cmd/app", 1)
	if want := []string{"cmd/app", "internal/service"}; !slices.Equal(sortedKeys(got), want) {
		t.Errorf("one hop from cmd/app reaches %v, want %v", sortedKeys(got), want)
	}
}
