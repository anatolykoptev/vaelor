package analyze

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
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

func TestDepGraphResolvesOnlyRealLocalImports(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		files map[string]string
		want  map[string][]string
	}{
		{"external path ending in a local directory stays external", map[string]string{
			"go.mod":            "module example.com/shop\n",
			"pkg/errors/e.go":   "package errors\n\nimport \"example.com/shop/internal/svc\"\n\nvar _ = svc.X\n",
			"internal/svc/s.go": "package svc\n\nimport \"github.com/pkg/errors\"\n\nvar X = errors.New(\"x\")\n",
		}, map[string][]string{
			"pkg/errors":   {"internal/svc"},
			"internal/svc": {"github.com/pkg/errors"},
		}},
		{"root package and nested module", map[string]string{
			"go.mod":           "module example.com/other/v2 // comment\n",
			"root.go":          "package other\n\nimport \"example.com/tools/gen\"\n\nvar X = gen.X\n",
			"cmd/app/main.go":  "package main\n\nimport \"example.com/other/v2\"\n\nfunc main() { _ = other.X }\n",
			"tools/go.mod":     "module example.com/tools\n",
			"tools/gen/gen.go": "package gen\n\nimport \"example.com/toolsmith\"\n\nvar X = toolsmith.X\n",
		}, map[string][]string{
			"shop":      {"tools/gen"},
			"cmd/app":   {"shop"},
			"tools/gen": {"example.com/toolsmith"},
		}},
		{"module declared twice", map[string]string{
			"a/go.mod":       "module example.com/demo\n",
			"a/util/util.go": "package util\n\nimport \"example.com/demo/x\"\n\nvar X = x.X\n",
			"b/go.mod":       "module (\n\texample.com/demo\n)\n",
			"b/x/x.go":       "package x\n\nimport \"example.com/demo/util\"\n\nvar X = util.X\n",
		}, map[string][]string{
			"a/util": {"example.com/demo/x"},
			"b/x":    {"example.com/demo/util"},
		}},
		{"relative imports to, from and beside root files", map[string]string{
			"main.ts":     "import { u } from \"./lib/util\";\nexport const m = u;\n",
			"index.ts":    "import { m } from \"./main\";\nexport const i = m;\n",
			"lib/util.ts": "import { i } from \"../index\";\nexport const u = i;\n",
		}, map[string][]string{
			"shop": {"lib"},
			"lib":  {"shop"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(t.TempDir(), "shop")
			for name, src := range tt.files {
				writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
			}
			var got map[string][]string
			if err := json.Unmarshal([]byte(depGraph(t, root, "json")), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("graph = %v, want %v", got, tt.want)
			}
		})
	}
}

// A go.mod in a checkout is untrusted: a link can point outside it or at a device.
func TestDepGraphDoesNotFollowGoModLinks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "outside.mod"), "module example.com/shop\n")
	root := filepath.Join(dir, "shop")
	writeFile(t, filepath.Join(root, "app", "a.go"), "package app\n\nimport \"example.com/shop/lib\"\n\nvar X = lib.X\n")
	if err := os.Symlink(filepath.Join(dir, "outside.mod"), filepath.Join(root, "go.mod")); err != nil {
		t.Skip("no symlink support:", err)
	}
	if out := depGraph(t, root, "json"); !strings.Contains(out, "example.com/shop/lib") {
		t.Errorf("read go.mod through a link out of the checkout: %s", out)
	}
}
