package callgraph

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func buildRound2RepoGraph(t *testing.T, files map[string]string) *CallGraph {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	result, err := BuildAndEnrich(context.Background(), PipelineOpts{Root: root, TypedEnrich: false})
	if err != nil {
		t.Fatalf("BuildAndEnrich: %v", err)
	}
	return result.CG
}

func round2Edges(cg *CallGraph, callerReceiver, callerName, calleeName string) []CallEdge {
	var out []CallEdge
	for _, edge := range cg.Edges {
		if edge.Caller == nil || edge.Caller.Name != callerName || edge.Caller.Receiver != callerReceiver || edge.CalleeName != calleeName {
			continue
		}
		out = append(out, edge)
	}
	return out
}

func requireRound2Edge(t *testing.T, cg *CallGraph, callerReceiver, callerName, calleeName, fileSuffix, calleeReceiver string) CallEdge {
	t.Helper()
	edges := round2Edges(cg, callerReceiver, callerName, calleeName)
	for _, edge := range edges {
		if edge.Callee != nil && strings.HasSuffix(filepath.ToSlash(edge.Callee.File), fileSuffix) && edge.Callee.Receiver == calleeReceiver {
			return edge
		}
	}
	t.Fatalf("missing edge %s.%s -> %s in %s (all matching edges: %+v)", callerReceiver, callerName, calleeName, fileSuffix, edges)
	return CallEdge{}
}

func requireNoRound2Callee(t *testing.T, cg *CallGraph, callerReceiver, callerName, calleeName string) {
	t.Helper()
	edges := round2Edges(cg, callerReceiver, callerName, calleeName)
	if len(edges) == 0 {
		t.Fatalf("missing call site %s.%s -> %s", callerReceiver, callerName, calleeName)
	}
	for _, edge := range edges {
		if edge.Callee != nil {
			t.Fatalf("%s.%s -> %s bound to %s:%s (all matching edges: %+v)", callerReceiver, callerName, calleeName, edge.Callee.File, edge.Callee.Receiver, edges)
		}
	}
}

func TestBuildCallGraph_Issue971PythonImportedClassMethod(t *testing.T) {
	t.Run("duplicate_method_name", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"models.py": "class User:\n    def reload(self):\n        pass\nclass Org:\n    def reload(self):\n        pass\n",
			"app.py":    "from models import User\n\ndef main():\n    User.reload()\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "reload", "/models.py", "User")
		if edge.Heuristic {
			t.Error("imported class method edge must be exact")
		}
		for _, edge := range round2Edges(cg, "", "main", "reload") {
			if edge.Callee != nil && edge.Callee.Receiver == "Org" {
				t.Fatalf("User.reload bound to Org.reload: %+v", edge)
			}
		}
	})

	t.Run("classmethod_decorator", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"models.py": "class User:\n    @classmethod\n    def create(cls):\n        pass\n",
			"app.py":    "from models import User\n\ndef main():\n    User.create()\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "create", "/models.py", "User")
		if edge.Heuristic {
			t.Error("imported classmethod edge must be exact")
		}
	})
}

func TestBuildCallGraph_Issue971PythonPackageReexports(t *testing.T) {
	t.Run("reexport_from_init", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"pkg/__init__.py": "from .helpers import helper\n",
			"pkg/helpers.py":  "def helper():\n    pass\n",
			"app.py":          "from pkg import helper\n\ndef main():\n    helper()\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "helper", "/pkg/helpers.py", "")
		if !edge.Heuristic {
			t.Error("package re-export without direct object evidence must be heuristic")
		}
	})

	t.Run("from_dot_init", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"pkg/__init__.py": "def helper():\n    pass\n",
			"pkg/a.py":        "from . import helper\n\ndef main():\n    helper()\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "helper", "/pkg/__init__.py", "")
		if edge.Heuristic {
			t.Error("direct package __init__ import must be exact")
		}
	})
}

func TestBuildCallGraph_Issue971PythonNestedPackageModule(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"pkg/__init__.py": "",
		"pkg/sub.py":      "def fn():\n    pass\n",
		"app.py":          "import pkg\n\ndef main():\n    pkg.sub.fn()\n",
	})
	edge := requireRound2Edge(t, cg, "", "main", "fn", "/pkg/sub.py", "")
	if edge.Receiver != "pkg.sub" {
		t.Errorf("receiver = %q, want pkg.sub", edge.Receiver)
	}
	if edge.Heuristic {
		t.Error("import-evidence package submodule call must be exact")
	}
}

func TestBuildCallGraph_Issue971PythonSuperResolvesBase(t *testing.T) {
	t.Run("unambiguous", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"a.py": "class Base:\n    def setup(self):\n        pass\nclass Child(Base):\n    def setup(self):\n        super().setup()\n",
		})
		edge := requireRound2Edge(t, cg, "Child", "setup", "setup", "/a.py", "Base")
		if edge.Heuristic {
			t.Error("unambiguous base-class super() edge must be exact")
		}
		for _, edge := range round2Edges(cg, "Child", "setup", "setup") {
			if edge.Callee != nil && edge.Callee.Receiver == "Child" {
				t.Fatalf("super().setup bound to the overriding method: %+v", edge)
			}
		}
	})

	t.Run("competing_bases", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"a.py": "class Left:\n    def setup(self):\n        pass\nclass Right:\n    def setup(self):\n        pass\nclass Child(Left, Right):\n    def setup(self):\n        super().setup()\n",
		})
		edge := requireRound2Edge(t, cg, "Child", "setup", "setup", "/a.py", "Left")
		if !edge.Heuristic {
			t.Error("competing base-class super() edge must be heuristic")
		}
		for _, edge := range round2Edges(cg, "Child", "setup", "setup") {
			if edge.Callee != nil && edge.Callee.Receiver == "Child" {
				t.Fatalf("super().setup bound to the overriding method: %+v", edge)
			}
		}
	})

	t.Run("external_dotted_base_ignores_local_namesake", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"app.py": "from django.db import models\n\nclass Model:\n    def save(self):\n        pass\n\nclass User(models.Model):\n    def save(self):\n        super().save()\n",
		})
		requireNoRound2Callee(t, cg, "User", "save", "save")
	})

	t.Run("multiline_base_list", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"a.py": "class Base:\n    def setup(self):\n        pass\n\nclass C(\n    Base,\n):\n    def setup(self):\n        super().setup()\n",
		})
		edge := requireRound2Edge(t, cg, "C", "setup", "setup", "/a.py", "Base")
		if edge.Heuristic {
			t.Error("multiline same-file base super() edge must be exact")
		}
	})

	t.Run("stdlib_dotted_base_never_binds_self", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"worker.py": "import threading\n\nclass Thread(threading.Thread):\n    def run(self):\n        super().run()\n",
		})
		requireNoRound2Callee(t, cg, "Thread", "run", "run")
	})

	t.Run("imported_duplicate_base", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"a.py":   "class Base:\n    def setup(self):\n        pass\n",
			"b.py":   "class Base:\n    def setup(self):\n        pass\n",
			"app.py": "from b import Base\n\nclass Child(Base):\n    def setup(self):\n        super().setup()\n",
		})
		edge := requireRound2Edge(t, cg, "Child", "setup", "setup", "/b.py", "Base")
		if edge.Heuristic {
			t.Error("import-selected base super() edge must be exact")
		}
	})
}

func TestBuildCallGraph_Issue971ProductionMayImportTestHelpers(t *testing.T) {
	t.Run("typescript", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"tests/fixtures.ts": "export function loadFixtureData() {}\n",
			"seed.ts":           "import { loadFixtureData } from './tests/fixtures';\nexport function main() { loadFixtureData(); }\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "loadFixtureData", "/tests/fixtures.ts", "")
		if edge.Heuristic {
			t.Error("named import into a test fixture must be exact")
		}
	})

	t.Run("go", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"go.mod":             "module m\n\ngo 1.22\n",
			"internal/test/h.go": "package test\n\nfunc Helper() {}\n",
			"app/a.go":           "package app\n\nimport \"m/internal/test\"\n\nfunc Main() { test.Helper() }\n",
		})
		edge := requireRound2Edge(t, cg, "", "Main", "Helper", "/internal/test/h.go", "")
		if edge.Heuristic {
			t.Error("Go qualified import into a test package must be exact")
		}
	})
}

func TestBuildCallGraph_Issue971TestBoundaryUniqueNameWithoutImportEvidence(t *testing.T) {
	symbols := []*parser.Symbol{
		{Name: "main", Kind: parser.KindFunction, File: "/r/app.rb", StartLine: 1, EndLine: 8, Language: "ruby"},
		{Name: "fixture", Kind: parser.KindFunction, File: "/r/tests/fixture.rb", StartLine: 1, EndLine: 4, Language: "ruby"},
	}
	calls := []parser.CallSite{{Name: "fixture", File: "/r/app.rb", Line: 3}}
	cg := BuildCallGraph(symbols, calls)
	if len(cg.Edges) != 1 || cg.Edges[0].Callee == nil {
		t.Fatalf("unique test helper was dropped for a language without import evidence: %+v", cg.Edges)
	}
	if !cg.Edges[0].Heuristic {
		t.Error("test helper without import evidence must be heuristic")
	}
}

func TestBuildCallGraph_Issue971TypeScriptNamespaceImports(t *testing.T) {
	t.Run("duplicate_export", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"dates.ts": "export function formatDate() {}\n",
			"other.ts": "export function formatDate() {}\n",
			"app.ts":   "import * as dates from './dates';\nexport function main() { dates.formatDate(); }\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "formatDate", "/dates.ts", "")
		if edge.Heuristic {
			t.Error("namespace import evidence must be exact")
		}
	})

	t.Run("builtin_like_name", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"codec.ts": "export function parse() {}\n",
			"app.ts":   "import * as codec from './codec';\nexport function main() { codec.parse(); }\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "parse", "/codec.ts", "")
		if edge.Heuristic {
			t.Error("namespace import evidence must beat the builtin-name filter")
		}
	})
}

func TestBuildCallGraph_Issue971TypeScriptImportBeatsSameDirectoryNamesake(t *testing.T) {
	t.Run("namespace_import", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"lib/dates.ts": "export function formatDate() {}\n",
			"app/dates.ts": "export function formatDate() {}\n",
			"app/main.ts":  "import * as dates from '../lib/dates';\nexport function main() { dates.formatDate(); }\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "formatDate", "/lib/dates.ts", "")
		if edge.Heuristic {
			t.Error("namespace import across directories must be exact")
		}
	})

	t.Run("named_import", func(t *testing.T) {
		cg := buildRound2RepoGraph(t, map[string]string{
			"lib/dates.ts": "export function formatDate() {}\n",
			"app/dates.ts": "export function formatDate() {}\n",
			"app/main.ts":  "import { formatDate } from '../lib/dates';\nexport function main() { formatDate(); }\n",
		})
		edge := requireRound2Edge(t, cg, "", "main", "formatDate", "/lib/dates.ts", "")
		if edge.Heuristic {
			t.Error("named import across directories must be exact")
		}
	})
}
