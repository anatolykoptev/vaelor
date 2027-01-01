package callgraph

import (
	"path/filepath"
	"testing"
)

func TestBuildCallGraph_Issue971TypeScriptUnresolvedImportFallsBackToHeuristic(t *testing.T) {
	tests := []struct {
		name       string
		files      map[string]string
		calleeName string
		wantFile   string
		wantEdge   bool
	}{
		{
			name: "named_src_alias",
			files: map[string]string{
				"src/lib/utils.ts": "export function cn() {}\n",
				"src/app.ts":       "import { cn } from '@/lib/utils';\nexport function main() { cn(); }\n",
			},
			calleeName: "cn",
			wantFile:   "/src/lib/utils.ts",
			wantEdge:   true,
		},
		{
			name: "namespace_src_alias",
			files: map[string]string{
				"src/lib/utils.ts": "export function cn() {}\n",
				"src/app.ts":       "import * as u from '@/lib/utils';\nexport function main() { u.cn(); }\n",
			},
			calleeName: "cn",
			wantFile:   "/src/lib/utils.ts",
			wantEdge:   true,
		},
		{
			name: "named_relative_directory_reexport",
			files: map[string]string{
				"lib/index.ts": "export { cn } from './x';\n",
				"lib/x.ts":     "export function cn() {}\n",
				"other/cn.ts":  "export function cn() {}\n",
				"app.ts":       "import { cn } from './lib';\nexport function main() { cn(); }\n",
			},
			calleeName: "cn",
			wantFile:   "/lib/x.ts",
			wantEdge:   true,
		},
		{
			name: "namespace_relative_directory_star_reexport",
			files: map[string]string{
				"lib/index.ts": "export * from './x';\n",
				"lib/x.ts":     "export function cn() {}\n",
				"other/cn.ts":  "export function cn() {}\n",
				"app.ts":       "import * as l from './lib';\nexport function main() { l.cn(); }\n",
			},
			calleeName: "cn",
			wantFile:   "/lib/x.ts",
			wantEdge:   true,
		},
		{
			name: "workspace_package",
			files: map[string]string{
				"packages/ui/package.json": "{\"name\":\"@scope/ui\"}\n",
				"packages/ui/src/index.ts": "export function cn() {}\n",
				"apps/web/src/app.ts":      "import { cn } from '@scope/ui';\nexport function main() { cn(); }\n",
			},
			calleeName: "cn",
			wantFile:   "/packages/ui/src/index.ts",
			wantEdge:   true,
		},
		{
			name: "base_url_import",
			files: map[string]string{
				"src/lib/utils.ts": "export function cn() {}\n",
				"src/app.ts":       "import { cn } from 'lib/utils';\nexport function main() { cn(); }\n",
			},
			calleeName: "cn",
			wantFile:   "/src/lib/utils.ts",
			wantEdge:   true,
		},
		{
			name: "bare_external_package",
			files: map[string]string{
				"src/lib/utils.ts": "export function cn() {}\n",
				"src/app.ts":       "import { cn } from 'react';\nexport function main() { cn(); }\n",
			},
			calleeName: "cn",
			wantEdge:   false,
		},
		{
			name: "node_builtin",
			files: map[string]string{
				"src/lib/utils.ts": "export function readFile() {}\n",
				"src/app.ts":       "import { readFile } from 'node:fs';\nexport function main() { readFile(); }\n",
			},
			calleeName: "readFile",
			wantEdge:   false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cg := buildRound2RepoGraph(t, tc.files)
			if !tc.wantEdge {
				requireNoRound2Callee(t, cg, "", "main", tc.calleeName)
				return
			}
			edge := requireRound2Edge(t, cg, "", "main", tc.calleeName, tc.wantFile, "")
			if !edge.Heuristic {
				t.Errorf("unresolved import fallback edge must be heuristic: %s", filepath.ToSlash(edge.Callee.File))
			}
		})
	}
}

func TestBuildCallGraph_Issue971PythonReexportedBaseSuper(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{
			name: "module_facade",
			files: map[string]string{
				"base.py":   "class Base:\n    def setup(self):\n        pass\n",
				"facade.py": "from base import Base\n",
				"c.py":      "from facade import Base\n\nclass C(Base):\n    def setup(self):\n        super().setup()\n",
			},
			want: "/base.py",
		},
		{
			name: "package_init",
			files: map[string]string{
				"pkg/base.py":     "class Base:\n    def setup(self):\n        pass\n",
				"pkg/__init__.py": "from .base import Base\n",
				"c.py":            "from pkg import Base\n\nclass C(Base):\n    def setup(self):\n        super().setup()\n",
			},
			want: "/pkg/base.py",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cg := buildRound2RepoGraph(t, tc.files)
			edge := requireRound2Edge(t, cg, "C", "setup", "setup", tc.want, "Base")
			if edge.Heuristic {
				t.Errorf("single repository base behind a re-export must resolve exactly")
			}
			for _, other := range round2Edges(cg, "C", "setup", "setup") {
				if other.Callee != nil && other.Callee.Receiver == "C" {
					t.Fatalf("super().setup bound to the overriding method: %+v", other)
				}
			}
		})
	}
}
