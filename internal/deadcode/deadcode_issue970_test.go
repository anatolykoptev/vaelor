package deadcode

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
)

const issue970App = `import threading
import mod

def _prep_raw():
    pass

def _prep_ext():
    pass

def _serve():
    pass

class Engine:
    pass

class Service:
    def start(self):
        threading.Thread(target=self._worker)

    def _worker(self):
        pass

def run():
    call(mod.compute, a, b)

_PREP = {"raw": _prep_raw, "ext": _prep_ext}
Engine.serve = _serve
`

const issue970Mod = `def compute(a, b):
    return a
`

func writeIssue970File(t *testing.T, root, name, source string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(source), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func buildIssue970(t *testing.T, appSource string) (*callgraph.CallGraph, *Result) {
	t.Helper()
	root := t.TempDir()
	writeIssue970File(t, root, "app.py", appSource)
	writeIssue970File(t, root, "mod.py", issue970Mod)
	res, err := callgraph.BuildAndEnrich(context.Background(), callgraph.PipelineOpts{Root: root, TypedEnrich: false})
	if err != nil {
		t.Fatalf("BuildAndEnrich: %v", err)
	}
	return res.CG, Analyze(res.CG, Options{IncludeExported: true})
}

func issue970Edge(cg *callgraph.CallGraph, callee string) *callgraph.CallEdge {
	for i := range cg.Edges {
		if cg.Edges[i].Callee != nil && cg.Edges[i].Callee.Name == callee {
			return &cg.Edges[i]
		}
	}
	return nil
}

func issue970IsReference(edge callgraph.CallEdge) bool {
	field := reflect.ValueOf(edge).FieldByName("IsArgRef")
	return field.IsValid() && field.Kind() == reflect.Bool && field.Bool()
}

func issue970Dead(result *Result, name string) bool {
	for _, sym := range result.DeadSymbols {
		if sym.Name == name {
			return true
		}
	}
	return false
}

func TestIssue970PythonFunctionReferencesKeepTargetsLive(t *testing.T) {
	cg, dead := buildIssue970(t, issue970App)
	for _, target := range []string{"_worker", "compute", "_prep_raw", "_prep_ext", "_serve"} {
		edge := issue970Edge(cg, target)
		if edge == nil {
			t.Errorf("missing resolved reference edge to %s", target)
			continue
		}
		if !issue970IsReference(*edge) {
			t.Errorf("edge to %s is not marked as a function reference", target)
		}
		if issue970Dead(dead, target) {
			t.Errorf("%s reported dead despite an incoming function reference", target)
		}
	}
	for _, target := range []string{"_prep_raw", "_prep_ext", "_serve"} {
		edge := issue970Edge(cg, target)
		if edge == nil {
			continue
		}
		if edge.Caller == nil || edge.Caller.Name != "<module>" {
			t.Errorf("module-level reference to %s caller = %+v, want synthetic <module>", target, edge.Caller)
		}
	}
}

func TestIssue970PythonFunctionReferenceWithdrawalReportsDead(t *testing.T) {
	cases := []struct {
		name    string
		remove  string
		targets []string
		control string
	}{
		{"keyword argument", "        threading.Thread(target=self._worker)\n", []string{"_worker"}, "compute"},
		{"positional argument", "    call(mod.compute, a, b)\n", []string{"compute"}, "_worker"},
		{"dict values", "_PREP = {\"raw\": _prep_raw, \"ext\": _prep_ext}\n", []string{"_prep_raw", "_prep_ext"}, "_serve"},
		{"attribute assignment", "Engine.serve = _serve\n", []string{"_serve"}, "_prep_raw"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			variant := strings.Replace(issue970App, tc.remove, "", 1)
			if variant == issue970App {
				t.Fatalf("fixture did not contain removal text %q", tc.remove)
			}
			_, dead := buildIssue970(t, variant)
			for _, target := range tc.targets {
				if !issue970Dead(dead, target) {
					t.Errorf("%s is not reported dead after removing the %s reference", target, tc.name)
				}
			}
			if issue970Dead(dead, tc.control) {
				t.Errorf("control target %s is dead although its %s-independent reference remains", tc.control, tc.name)
			}
		})
	}
}
