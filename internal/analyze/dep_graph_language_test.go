package analyze

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func depGraphAdjacency(t *testing.T, out string) map[string][]string {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	got := make(map[string][]string, len(raw))
	for key, value := range raw {
		if key == "partial" {
			continue
		}
		var deps []string
		if err := json.Unmarshal(value, &deps); err != nil {
			t.Fatalf("%s is not an adjacency entry: %v", key, err)
		}
		got[key] = deps
	}
	return got
}

func focusedAdjacency(t *testing.T, root, focus string, depth int) map[string][]string {
	t.Helper()
	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: root, Format: "json", Focus: focus, MaxDepth: depth,
	})
	if err != nil {
		t.Fatal(err)
	}
	return depGraphAdjacency(t, out)
}

func TestDepGraphDepthFollowsPythonImports(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"app/main.py":            "import app.db\nfrom .x import y\n",
		"app/db/__init__.py":     "import app.store\n",
		"app/store/__init__.py":  "value = 1\n",
		"app/x/__init__.py":      "y = 1\n",
		"unrelated/unrelated.py": "value = 1\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	one := focusedAdjacency(t, root, "app/main.py", 1)
	if want := map[string][]string{"app": {"app/db", "app/x"}}; !reflect.DeepEqual(one, want) {
		t.Errorf("depth 1 graph = %v, want %v", one, want)
	}
	two := focusedAdjacency(t, root, "app/main.py", 2)
	wantTwo := map[string][]string{"app": {"app/db", "app/x"}, "app/db": {"app/store"}}
	if !reflect.DeepEqual(two, wantTwo) {
		t.Errorf("depth 2 graph = %v, want %v", two, wantTwo)
	}
}

func TestDepGraphDepthFollowsRustCrateImports(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"src/lib.rs":        "use crate::db;\n",
		"src/db/mod.rs":     "use crate::store;\n",
		"src/store/mod.rs":  "pub fn store() {}\n",
		"unrelated/main.rs": "fn unrelated() {}\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	one := focusedAdjacency(t, root, "src/lib.rs", 1)
	if want := map[string][]string{"src": {"src/db"}}; !reflect.DeepEqual(one, want) {
		t.Errorf("depth 1 graph = %v, want %v", one, want)
	}
	two := focusedAdjacency(t, root, "src/lib.rs", 2)
	wantTwo := map[string][]string{"src": {"src/db"}, "src/db": {"src/store"}}
	if !reflect.DeepEqual(two, wantTwo) {
		t.Errorf("depth 2 graph = %v, want %v", two, wantTwo)
	}
}

func TestDepGraphBareJSImportStaysExternal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"app/index.ts":     "import React from \"react\";\nexport const x = React;\n",
		"react/index.ts":   "import { hidden } from \"../hidden/hidden\";\nexport const react = hidden;\n",
		"hidden/hidden.ts": "export const hidden = 1;\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	got := focusedAdjacency(t, root, "app", 2)
	if want := []string{"react"}; !reflect.DeepEqual(got["app"], want) {
		t.Errorf("app imports %v, want %v: graph %v", got["app"], want, got)
	}
	if deps, followed := got["react"]; followed {
		t.Errorf("external react was followed as a local package, imports %v: graph %v", deps, got)
	}
}

func TestDepGraphUsesWorkspaceAliases(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"app/index.ts":              "import { ui } from \"@acme/ui\";\nexport const x = ui;\n",
		"packages/ui/package.json":  "{\"name\":\"@acme/ui\"}\n",
		"packages/ui/index.ts":      "import { hidden } from \"../hidden/hidden\";\nexport const ui = hidden;\n",
		"packages/hidden/hidden.ts": "export const hidden = 1;\n",
		"packages/unused/unused.ts": "export const unused = 1;\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	got := focusedAdjacency(t, root, "app", 2)
	want := map[string][]string{"app": {"packages/ui"}, "packages/ui": {"packages/hidden"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want %v", got, want)
	}
}
