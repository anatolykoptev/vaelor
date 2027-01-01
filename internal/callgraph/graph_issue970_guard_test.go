package callgraph

import (
	"path/filepath"
	"strings"
	"testing"
)

func requireIssue970GuardEdge(t *testing.T, cg *CallGraph, caller, callee, fileSuffix string, heuristic bool) {
	t.Helper()
	for _, edge := range cg.Edges {
		if edge.IsArgRef || edge.Caller == nil || edge.Caller.Name != caller || edge.CalleeName != callee {
			continue
		}
		if edge.Callee == nil {
			continue
		}
		if !strings.HasSuffix(filepath.ToSlash(edge.Callee.File), fileSuffix) {
			continue
		}
		if edge.Heuristic != heuristic {
			t.Errorf("%s -> %s heuristic = %v, want %v", caller, callee, edge.Heuristic, heuristic)
		}
		return
	}
	t.Fatalf("missing real-call edge %s -> %s in %s; edges: %+v", caller, callee, fileSuffix, cg.Edges)
}

func requireNoIssue970GuardEdge(t *testing.T, cg *CallGraph, caller, callee string) {
	t.Helper()
	for _, edge := range cg.Edges {
		if !edge.IsArgRef && edge.Caller != nil && edge.Caller.Name == caller && edge.CalleeName == callee && edge.Callee != nil {
			t.Fatalf("unexpected real-call edge %s -> %s: %+v", caller, callee, edge)
		}
	}
}

type issue970GuardWant struct {
	caller, callee, file string
	heuristic            bool
}

func TestBuildCallGraphIssue970RustRealCallsKeepMainBehaviour(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"src/main.rs": `fn rootfn() {}
fn selfn() {}
struct Thing;
impl Thing {
    fn dflt() {}
}
fn run_connect() { db::pool::connect(); }
fn run_deep() { crate::a::b::deep(); }
fn run_nested() { util::inner::nested(); }
fn run_alias() { p::aliased(); }
fn run_reexport() { facade::reexported(); }
fn run_root() { crate::rootfn(); }
fn run_self() { self::selfn(); }
fn run_dflt<T>() { T::dflt(); }
`,
		"src/db/pool.rs":     "pub fn connect() {}\n",
		"src/a/b.rs":         "pub fn deep() {}\n",
		"src/util/inner.rs":  "pub fn nested() {}\n",
		"src/processor.rs":   "pub fn aliased() {}\n",
		"src/facade_impl.rs": "pub fn reexported() {}\n",
		"src/lib.rs":         "pub fn from_child() {}\n",
		"src/child/mod.rs":   "fn run_super() { super::from_child(); }\n",
	})

	for _, want := range []issue970GuardWant{
		{"run_connect", "connect", "src/db/pool.rs", true},
		{"run_deep", "deep", "src/a/b.rs", true},
		{"run_nested", "nested", "src/util/inner.rs", true},
		{"run_alias", "aliased", "src/processor.rs", true},
		{"run_reexport", "reexported", "src/facade_impl.rs", true},
		{"run_root", "rootfn", "src/main.rs", false},
		{"run_self", "selfn", "src/main.rs", false},
		{"run_super", "from_child", "src/lib.rs", true},
		{"run_dflt", "dflt", "src/main.rs", false},
	} {
		requireIssue970GuardEdge(t, cg, want.caller, want.callee, want.file, want.heuristic)
	}
}

func TestBuildCallGraphIssue970TypeScriptRealCallsKeepMainBehaviour(t *testing.T) {
	cg := buildRound2RepoGraph(t, map[string]string{
		"main.ts": `import { helper } from './helpers'
import * as dates from './dates'
import { reexported } from './facade'
import { reexported2 } from './facade_dir'
import { item } from './values'
import { useState } from 'react'
function runDirect() { helper() }
function runNamespace() { dates.format() }
function runFacadeFile() { reexported() }
function runFacadeDir() { reexported2() }
function runImportedNonFunction() { item() }
function runExternal() { useState() }
`,
		"helpers.ts":          "export function helper() {}\n",
		"dates.ts":            "export function format() {}\n",
		"facade.ts":           "export { reexported } from './impl'\n",
		"impl.ts":             "export function reexported() {}\n",
		"facade_dir/index.ts": "export { reexported2 } from './impl2'\n",
		"facade_dir/impl2.ts": "export function reexported2() {}\n",
		"values.ts":           "export const item = 1\n",
		"namesake.ts":         "export function item() {}\nexport function useState() {}\n",
	})

	for _, want := range []issue970GuardWant{
		{"runDirect", "helper", "helpers.ts", false},
		{"runNamespace", "format", "dates.ts", false},
		{"runFacadeFile", "reexported", "impl.ts", true},
		{"runFacadeDir", "reexported2", "facade_dir/impl2.ts", true},
		{"runImportedNonFunction", "item", "namesake.ts", true},
	} {
		requireIssue970GuardEdge(t, cg, want.caller, want.callee, want.file, want.heuristic)
	}
	requireNoIssue970GuardEdge(t, cg, "runExternal", "useState")
}
