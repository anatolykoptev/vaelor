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
	if graphJSON, ok := raw["graph"]; ok {
		if partialJSON, hasPartial := raw["partial"]; hasPartial {
			var meta map[string]json.RawMessage
			var nested map[string]json.RawMessage
			if json.Unmarshal(partialJSON, &meta) == nil && json.Unmarshal(graphJSON, &nested) == nil {
				raw = nested
			}
		}
	}
	got := make(map[string][]string, len(raw))
	for key, value := range raw {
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

	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: root, Format: "json", Focus: "app", MaxDepth: 2, IncludeStdlib: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := depGraphAdjacency(t, out)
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

func TestDepGraphKeepsLocalPythonImportThatLooksStdlib(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"svc/s.py":       "import logging\nimport os\n",
		"logging/x.py":   "value = 1\n",
		"unrelated/u.py": "value = 1\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	got := focusedAdjacency(t, root, "svc", 1)
	if want := map[string][]string{"svc": {"logging"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want local logging without os: %v", got, want)
	}
}

func TestDepGraphExpandsRustUseBraceGroups(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"src/api/mod.rs":    "use crate::{db::{Pool, store::Store}, cfg};\n",
		"src/lib.rs":        "pub mod api;\n",
		"src/db/mod.rs":     "pub struct Pool;\n",
		"src/db/store.rs":   "pub struct Store;\n",
		"src/cfg.rs":        "pub struct Config;\n",
		"unrelated/main.rs": "fn unrelated() {}\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	got := focusedAdjacency(t, root, "src/api/mod.rs", 1)
	if want := map[string][]string{"src/api": {"src", "src/db"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want expanded crate imports %v", got, want)
	}
}

func TestDepGraphDefaultExternalOutputKeepsRustCrates(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"src/api/mod.rs": "use serde::{Serialize, Deserialize};\nuse tokio::sync::Mutex;\nuse anyhow::Result;\n",
		"src/lib.rs":     "pub mod api;\n",
		"web/index.ts":   "import React from \"react\";\nimport dotted from \"example.com/lib\";\nexport const x = [React, dotted];\n",
		"app/main.py":    "import requests\nimport example.com.lib\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	var got map[string][]string
	if err := json.Unmarshal([]byte(depGraph(t, root, "json")), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"src/api": {"anyhow::Result", "serde::Deserialize", "serde::Serialize", "tokio::sync::Mutex"},
		"web":     {"example.com/lib"},
		"app":     {"example.com.lib"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want default external output %v", got, want)
	}
}

func TestDepGraphRustUseAliasesResolveLocalModules(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"src/api/mod.rs":     "use crate::cfg as config;\nuse crate::net::tcp as t;\n",
		"src/lib.rs":         "pub mod api;\n",
		"src/cfg/mod.rs":     "pub struct Config;\n",
		"src/net/mod.rs":     "pub mod tcp;\n",
		"src/net/tcp/mod.rs": "pub struct Tcp;\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	got := focusedAdjacency(t, root, "src/api/mod.rs", 1)
	want := map[string][]string{"src/api": {"src/cfg", "src/net/tcp"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want aliased Rust imports %v", got, want)
	}
}

func TestDepGraphRustUseItemsIgnoreComments(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"src/api/mod.rs": "use crate::{\n // storage, and config\n db,\n cfg, // trailing\n log,\n};\n",
		"src/lib.rs":     "pub mod api;\n",
		"src/db/mod.rs":  "pub struct Db;\n",
		"src/cfg/mod.rs": "pub struct Config;\n",
		"src/log/mod.rs": "pub struct Log;\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	got := focusedAdjacency(t, root, "src/api/mod.rs", 1)
	want := map[string][]string{"src/api": {"src/cfg", "src/db", "src/log"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("graph = %v, want commented use items %v", got, want)
	}
}

func TestDepGraphRustSuperDependsOnTheImportingFileKind(t *testing.T) {
	t.Parallel()
	files := func(importingFile string) map[string]string {
		return map[string]string{
			importingFile:       "use super::db::Pool;\n",
			"src/api/db.rs":     "pub struct Pool;\n",
			"src/db/mod.rs":     "pub struct Pool;\n",
			"unrelated/main.rs": "fn unrelated() {}\n",
		}
	}

	t.Run("plain module file starts in its own directory", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for name, src := range files("src/api/handlers.rs") {
			writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
		}
		got := focusedAdjacency(t, root, "src/api/handlers.rs", 1)
		if want := map[string][]string{"src/api": {}}; !reflect.DeepEqual(got, want) {
			t.Errorf("graph = %v, want no src/db edge because src/api/db.rs is in the same package", got)
		}
	})

	t.Run("mod file starts in the parent module", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		for name, src := range files("src/api/mod.rs") {
			writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
		}
		got := focusedAdjacency(t, root, "src/api/mod.rs", 1)
		if want := map[string][]string{"src/api": {"src/db"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("graph = %v, want src/db", got)
		}
	})
}
