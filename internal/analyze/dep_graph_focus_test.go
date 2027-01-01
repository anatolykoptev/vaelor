package analyze

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/ingest"
)

// makeGoRepo writes module example.com/m with one file per key of imports,
// which names the file and lists the packages of the module it imports.
func makeGoRepo(t *testing.T, imports map[string][]string) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "go.mod"), "module example.com/m\n")
	for name, deps := range imports {
		src := "package p\n"
		for _, dep := range deps {
			src += "import _ \"example.com/m/" + dep + "\"\n"
		}
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}
	return root
}

func focusedDeps(t *testing.T, root, focus string, depth int) map[string][]string {
	t.Helper()
	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: root, Format: "json", Focus: focus, MaxDepth: depth,
	})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	got := make(map[string][]string, len(raw))
	for pkg, depsJSON := range raw {
		if pkg == "partial" {
			continue
		}
		var deps []string
		if err := json.Unmarshal(depsJSON, &deps); err != nil {
			t.Fatal(err)
		}
		got[pkg] = deps
	}
	return got
}

func TestDepGraphDepthCountsImportsFromFocus(t *testing.T) {
	t.Parallel()
	root := makeGoRepo(t, map[string][]string{
		"a/a.go": {"b"}, "b/b.go": {"c"}, "c/c.go": {"d"}, "d/d.go": {"e"}, "e/e.go": nil,
	})
	tests := []struct {
		name  string
		depth int
		want  map[string][]string
	}{
		{"omitted", 0, map[string][]string{"a": {"b"}}},
		{"negative", -1, map[string][]string{"a": {"b"}}},
		{"direct", 1, map[string][]string{"a": {"b"}}},
		{"two", 2, map[string][]string{"a": {"b"}, "b": {"c"}}},
		{"past the end", 9, map[string][]string{"a": {"b"}, "b": {"c"}, "c": {"d"}, "d": {"e"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := focusedDeps(t, root, "a", tt.depth); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("depth %d: graph = %v, want %v", tt.depth, got, tt.want)
			}
		})
	}
}

// d is two imports from a through c, and three through b and x. A depth-first
// walk that takes the long way first does not expand it at depth 3. Map order
// decides which way such a walk goes, hence the repeats.
func TestDepGraphExpandsANodeByItsShortestPath(t *testing.T) {
	t.Parallel()
	root := makeGoRepo(t, map[string][]string{
		"a/a.go": {"b", "d"}, "b/b.go": {"x"}, "x/x.go": {"d"}, "d/d.go": {"e"}, "e/e.go": nil,
	})
	want := map[string][]string{"a": {"b", "d"}, "b": {"x"}, "x": {"d"}, "d": {"e"}}
	for range 20 {
		if got := focusedDeps(t, root, "a", 3); !reflect.DeepEqual(got, want) {
			t.Fatalf("graph = %v, want %v", got, want)
		}
	}
}

func TestFocusedImportGraphReadsEachShownPackageOnce(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	var files []*ingest.File
	for _, rel := range []string{"a/a.go", "b/b.go", "c/c.go", "other/o.go"} {
		files = append(files, &ingest.File{Path: filepath.Join(root, rel), RelPath: rel})
	}
	edges := map[string]string{"a/a.go": "b", "b/b.go": "a", "c/c.go": "a", "other/o.go": "c"}
	tests := []struct {
		name  string
		depth int
		want  []string
	}{
		{"direct", 1, []string{"a/a.go"}},
		{"cycle", 10, []string{"a/a.go", "b/b.go"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var read []string
			focusedImportGraph(root, files, "a/", tt.depth, func(level []*ingest.File) parsedImportGraph {
				g := make(importGraph)
				local := make(map[string]map[string]struct{})
				for _, f := range level {
					read = append(read, f.RelPath)
					pkg := filepath.Dir(f.RelPath)
					dep := edges[f.RelPath]
					g[pkg] = map[string]struct{}{dep: {}}
					local[pkg] = map[string]struct{}{dep: {}}
				}
				return parsedImportGraph{graph: g, localEdges: local}
			})
			if !slices.Equal(read, tt.want) {
				t.Errorf("read %v, want %v", read, tt.want)
			}
		})
	}
}

func TestDepGraphFocusForms(t *testing.T) {
	t.Parallel()
	root := makeGoRepo(t, map[string][]string{
		"internal/billing/handler.go": {"internal/store"},
		"internal/billing/model.go":   {"internal/clock"},
		"internal/store/store.go":     nil,
		"internal/clock/clock.go":     nil,
		"cmd/app/main.go":             {"internal/billing"},
		"cmd/app/flags.go":            {"internal/clock"},
	})
	// A package is in focus when one of its files is, and is then shown whole.
	billing := map[string][]string{"internal/billing": {"internal/clock", "internal/store"}}
	app := map[string][]string{"cmd/app": {"internal/billing", "internal/clock"}}
	tests := []struct {
		name, focus string
		want        map[string][]string
	}{
		{"keywords", "billing handler", billing},
		{"comma keywords", "HANDLER,billing", billing},
		{"glob", "cmd/*/main.go", app},
		{"one file", "cmd/app/flags.go", app},
		{"nothing", "internal/missing", map[string][]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := focusedDeps(t, root, tt.focus, 1); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("focus %q: graph = %v, want %v", tt.focus, got, tt.want)
			}
		})
	}
}

func TestDepGraphResolvesImportsThatLeaveTheFocus(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"app/a.ts":  "import { b } from \"../lib/b\";\nexport const a = b;\n",
		"lib/b.ts":  "import { c } from \"../core/c\";\nexport const b = c;\n",
		"core/c.ts": "export const c = 1;\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}
	want := map[string][]string{"app": {"lib"}, "lib": {"core"}}
	if got := focusedDeps(t, root, "app", 2); !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want %v", got, want)
	}
}

func TestDepGraphWithoutFocusShowsEverythingWhateverTheDepth(t *testing.T) {
	t.Parallel()
	root := makeGoRepo(t, map[string][]string{"a/a.go": {"b"}, "b/b.go": {"c"}, "c/c.go": nil})
	want := map[string][]string{"a": {"b"}, "b": {"c"}}
	for _, depth := range []int{0, 1} {
		if got := focusedDeps(t, root, "", depth); !reflect.DeepEqual(got, want) {
			t.Errorf("depth %d: graph = %v, want %v", depth, got, want)
		}
	}
}

// The walk cap keeps the first files in directory order: here zzz is past it.
func TestDepGraphKeepsFocusedFilesPastTheWalkCap(t *testing.T) {
	t.Setenv("MAX_WALK_FILES", "2")
	root := makeGoRepo(t, map[string][]string{"aaa/a.go": {"bbb"}, "bbb/b.go": nil, "zzz/z.go": {"aaa"}})
	want := map[string][]string{"zzz": {"aaa"}, "aaa": {"bbb"}}
	if got := focusedDeps(t, root, "zzz", 2); !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want %v", got, want)
	}
}

// A second call lists files from the ingest cache, so only BuildDepGraph is left
// to notice that the parse was cancelled.
func TestDepGraphRefusesACancelledParse(t *testing.T) {
	t.Parallel()
	root := makeGoRepo(t, map[string][]string{"a/a.go": {"b"}, "b/b.go": nil})
	focusedDeps(t, root, "a", 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out, err := BuildDepGraph(ctx, DepGraphInput{Root: root, Format: "json", Focus: "a"})
	if err == nil {
		t.Errorf("cancelled call returned %q, want an error", out)
	}
}
