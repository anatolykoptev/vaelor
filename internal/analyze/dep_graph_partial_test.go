package analyze

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type depGraphPartialInfo struct {
	Notice    string   `json:"notice"`
	Focus     string   `json:"focus"`
	Depth     int      `json:"depth"`
	Expanded  []string `json:"expanded"`
	Truncated []string `json:"truncated"`
}

func depGraphPartialJSON(t *testing.T, out string) depGraphPartialInfo {
	t.Helper()
	var envelope struct {
		Partial json.RawMessage `json:"partial"`
	}
	if err := json.Unmarshal([]byte(out), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Partial) == 0 {
		t.Fatalf("focused JSON graph has no partial notice in its envelope: %s", out)
	}
	var meta depGraphPartialInfo
	if err := json.Unmarshal(envelope.Partial, &meta); err != nil {
		t.Fatalf("partial notice is not an object: %v", err)
	}
	return meta
}

func makeCycleRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for name, src := range map[string]string{
		"go.mod": "module example.com/m\n",
		"a/a.go": "package a\n\nimport _ \"example.com/m/b\"\n",
		"b/b.go": "package b\n\nimport _ \"example.com/m/a\"\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}
	return root
}

func TestDepGraphFocusedGraphSaysItIsPartial(t *testing.T) {
	t.Parallel()
	root := makeCycleRepo(t)
	for _, format := range []string{"mermaid", "dot", "summary"} {
		out, err := BuildDepGraph(context.Background(), DepGraphInput{
			Root: root, Format: format, Focus: "a/", MaxDepth: 1,
		})
		if err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		first, _, _ := strings.Cut(out, "\n")
		if !strings.Contains(first, "Partial graph:") || !strings.Contains(first, "depth 1") || !strings.Contains(first, "expanded a") {
			t.Errorf("%s: first line is not a partial-graph notice with depth and expansion: %q", format, first)
		}
	}

	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: root, Format: "json", Focus: "a/", MaxDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := depGraphPartialJSON(t, out)
	if meta.Notice == "" || meta.Focus != "a/" || meta.Depth != 1 || !slices.Equal(meta.Expanded, []string{"a"}) {
		t.Errorf("partial metadata = %+v, want notice, focus a/, depth 1, expanded [a]", meta)
	}
}

func TestDepGraphFocusedSummaryDoesNotClaimGlobalFacts(t *testing.T) {
	t.Parallel()
	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: makeCycleRepo(t), Format: "summary", Focus: "a/", MaxDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Cycles: none") {
		t.Errorf("partial summary presents missing cycles as proven absent:\n%s", out)
	}
	if strings.Contains(out, "Root packages (not imported):") {
		t.Errorf("partial summary presents locally unimported packages as repository roots:\n%s", out)
	}
	if !strings.Contains(out, "unknown outside the expanded portion") {
		t.Errorf("partial summary does not qualify incomplete cycle evidence:\n%s", out)
	}
}

// zzz sorts past the one-file walk cap. It is a real local dependency, but its
// files cannot be expanded; the notice must say so instead of leaving zzz as a
// silent leaf.
func TestDepGraphNamesDependencyFilesPastTheWalkCap(t *testing.T) {
	t.Setenv("MAX_WALK_FILES", "1")
	root := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":   "module example.com/m\n",
		"aaa/a.go": "package aaa\n\nimport _ \"example.com/m/zzz\"\n",
		"zzz/z.go": "package zzz\n\nimport _ \"example.com/m/aaa\"\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}
	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: root, Format: "json", Focus: "aaa", MaxDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := depGraphPartialJSON(t, out)
	if !slices.Contains(meta.Truncated, "zzz") {
		t.Errorf("truncated dependencies = %v, want zzz; notice %q", meta.Truncated, meta.Notice)
	}
	if !strings.Contains(meta.Notice, "zzz") || !strings.Contains(meta.Notice, "walk cap") {
		t.Errorf("notice does not name the walk-capped dependency: %q", meta.Notice)
	}
}

// A capped TS/JS walk needs the same proof: the relative target is still on
// disk even though its file did not survive ingestion.
func TestDepGraphNamesWalkCappedTypeScriptDependency(t *testing.T) {
	t.Setenv("MAX_WALK_FILES", "1")
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "aaa", "a.ts"), "import { z } from \"../zzz/z\";\nexport const a = z;\n")
	writeFile(t, filepath.Join(root, "zzz", "z.ts"), "export const z = 1;\n")
	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: root, Format: "json", Focus: "aaa", MaxDepth: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := depGraphPartialJSON(t, out)
	if !slices.Contains(meta.Truncated, "zzz") {
		t.Errorf("truncated dependencies = %v, want zzz; notice %q", meta.Truncated, meta.Notice)
	}
}

func TestDepGraphPartialJSONKeepsPartialPackageAdjacency(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for name, src := range map[string]string{
		"go.mod":         "module example.com/m\n",
		"partial/p.go":   "package partial\n\nimport _ \"example.com/m/b\"\n",
		"b/b.go":         "package b\n",
		"unrelated/u.go": "package unrelated\n",
	} {
		writeFile(t, filepath.Join(root, filepath.FromSlash(name)), src)
	}

	out, err := BuildDepGraph(context.Background(), DepGraphInput{
		Root: root, Format: "json", Focus: "partial", MaxDepth: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Graph   map[string][]string `json:"graph"`
		Partial depGraphPartialInfo `json:"partial"`
	}
	if err := json.Unmarshal([]byte(out), &envelope); err != nil {
		t.Fatal(err)
	}
	if want := []string{"b"}; !slices.Equal(envelope.Graph["partial"], want) {
		t.Errorf("partial package adjacency = %v, want %v in graph field; output %s", envelope.Graph["partial"], want, out)
	}
	if envelope.Partial.Focus != "partial" || envelope.Partial.Notice == "" {
		t.Errorf("partial metadata = %+v, want focus and notice; output %s", envelope.Partial, out)
	}
}
