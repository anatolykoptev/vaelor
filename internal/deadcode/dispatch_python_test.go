package deadcode

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// analyzePythonDead runs the real parse and call graph over a Python fixture
// and returns the dead-symbol list, keeping same-named classes in different
// files distinct for tests that need file evidence.
func analyzePythonDead(t *testing.T, files map[string]string) []DeadSymbol {
	t.Helper()
	root := t.TempDir()
	for name, src := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cg, err := callgraph.BuildFromRepo(t.Context(), callgraph.TraceRepoInput{Root: root, Language: "python"})
	if err != nil {
		t.Fatal(err)
	}
	return Analyze(cg, RepoOptions(t.Context(), cg, root, "python", nil)).DeadSymbols
}

// deadMethods runs the real parse and call graph over a Python fixture and
// returns "Class.method" -> confidence for every dead method.
func deadMethods(t *testing.T, files map[string]string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, d := range analyzePythonDead(t, files) {
		out[d.receiver+"."+d.Name] = d.Confidence
	}
	return out
}

func wantDead(t *testing.T, got map[string]string, want ...string) {
	t.Helper()
	var names []string
	for name := range got {
		names = append(names, name)
	}
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("dead = %v, want %v", names, want)
	}
}

func TestPythonDataclassHookIsNotDead(t *testing.T) {
	got := deadMethods(t, map[string]string{"model.py": `
class Order:
    def __post_init__(self):
        pass

    def _post_init(self):
        pass
`})
	wantDead(t, got, "Order._post_init")
}

func TestPythonSelfCallDispatch(t *testing.T) {
	got := deadMethods(t, map[string]string{
		"base.py": `
class Saga:
    def run(self):
        self._step_read()
        self._step_place()

    def _step_place(self):
        pass
`,
		"mixin.py": `
class Audit:
    def _step_audit(self):
        pass
`,
		"impl.py": `
from base import Saga
from mixin import Audit

class Middle(Saga):
    def _step_place(self):
        pass

class Order(Middle, Audit):
    def _step_read(self):
        self._step_audit()
        self._inherited()

    def _never(self):
        pass

class Unrelated:
    def _step_read(self):
        pass
`,
		"helpers.py": `
class Helpers:
    def _inherited(self):
        pass
`,
		"more.py": `
import base

class Child(base.Saga):
    def _step_read(self):
        self._shared()

class Root:
    def _shared(self):
        pass
`,
	})
	// Root is not in Child's hierarchy and Helpers is not in Order's, so both
	// namesakes stay dead, as does the override in an unrelated class.
	wantDead(t, got, "Unrelated._step_read", "Order._never", "Root._shared", "Helpers._inherited")
}

func TestPythonInheritedSelfCallIsNotDead(t *testing.T) {
	got := deadMethods(t, map[string]string{
		"base.py": `
class Base:
    def _helper(self):
        pass

    def _unused(self):
        pass
`,
		"child.py": `
from base import Base

class Child(Base):
    def run(self):
        self._helper()
`,
	})
	wantDead(t, got, "Base._unused")
}

// Only self and cls dispatch on the instance: a call on another object does not
// make the subclass override reachable.
func TestPythonCallOnAnotherObjectDoesNotDispatch(t *testing.T) {
	got := deadMethods(t, map[string]string{
		"base.py": `
class Base:
    def run(self, other):
        other._hook()

    def _hook(self):
        pass
`,
		"child.py": `
from base import Base

class Child(Base):
    def _hook(self):
        pass
`,
	})
	wantDead(t, got, "Child._hook")
}

// A base defined in the subclass's own file is the one it extends, whatever
// other files call theirs.
func TestPythonSameFileBaseIsNotAmbiguous(t *testing.T) {
	got := deadMethods(t, map[string]string{
		"one.py": `
class Base:
    def _helper(self):
        pass

class Child(Base):
    def run(self):
        self._helper()
`,
		"two.py": "class Base:\n    def _helper(self):\n        pass\n",
	})
	wantDead(t, got, "Base._helper")
	if got["Base._helper"] != ConfidenceMedium {
		t.Errorf("unrelated namesake: %v, want Base._helper at %q", got, ConfidenceMedium)
	}
}

// Two classes named Base: which one Child extends cannot be told from the name,
// so neither candidate is reported with certainty and neither is hidden.
func TestPythonAmbiguousBaseLowersConfidence(t *testing.T) {
	got := deadMethods(t, map[string]string{
		"one.py": "class Base:\n    def _helper(self):\n        pass\n",
		"two.py": "class Base:\n    def _helper(self):\n        pass\n",
		"child.py": `
import os
import one
import two

# Either module may provide Base at runtime, so the static base stays ambiguous.
Base = two.Base if os.environ.get("USE_TWO") else one.Base

class Child(Base):
    def run(self):
        self._helper()

class Other:
    def _helper(self):
        pass
`,
	})
	if got["Base._helper"] != ConfidenceLow {
		t.Errorf("ambiguous base: %v, want Base._helper at %q", got, ConfidenceLow)
	}
	if got["Other._helper"] != ConfidenceMedium {
		t.Errorf("unrelated class: %v, want Other._helper at %q", got, ConfidenceMedium)
	}
}

// Import evidence decides between same-named base classes in dead-code
// dispatch just as it does for super() resolution.
func TestPythonImportedBaseDispatchUsesImportedClass(t *testing.T) {
	dead := analyzePythonDead(t, map[string]string{
		"one.py": "class Base:\n    def _helper(self):\n        pass\n",
		"two.py": "class Base:\n    def _helper(self):\n        pass\n",
		"child.py": `
from two import Base

class Child(Base):
    def run(self):
        self._helper()
`,
	})
	var matches []DeadSymbol
	for _, d := range dead {
		if d.receiver == "Base" && d.Name == "_helper" {
			matches = append(matches, d)
		}
	}
	if len(matches) != 1 || !strings.HasSuffix(filepath.ToSlash(matches[0].File), "/one.py") {
		t.Fatalf("dead Base._helper matches = %+v, want only the unimported one.py class", matches)
	}
	if matches[0].Confidence != ConfidenceMedium {
		t.Errorf("unimported namesake confidence = %q, want %q", matches[0].Confidence, ConfidenceMedium)
	}
}

// A typed backend replaces the tree-sitter edge with one that has no receiver.
func TestPythonTypedSelfCallReachesOverride(t *testing.T) {
	method := func(name, class string, line uint32) *parser.Symbol {
		return &parser.Symbol{
			Name: name, Receiver: class, Kind: parser.KindMethod, Language: "python",
			File: "/r/a.py", StartLine: line, EndLine: line + 1,
		}
	}
	run, hook, override := method("_run", "Base", 2), method("_hook", "Base", 4), method("_hook", "Child", 8)
	got := Analyze(&callgraph.CallGraph{
		Symbols: []*parser.Symbol{
			{Name: "Base", Kind: parser.KindClass, Language: "python", File: "/r/a.py"},
			run, hook, override,
		},
		Edges:    []callgraph.CallEdge{{Caller: run, Callee: hook, CalleeName: "_hook"}},
		TypeRels: []parser.TypeRelationship{{Subject: "Child", Target: "Base", Kind: parser.RelExtends, File: "/r/a.py"}},
	}, Options{})
	if got.DeadCount != 1 || got.DeadSymbols[0].Name != "_run" {
		t.Errorf("dead = %+v, want only _run", got.DeadSymbols)
	}
}

func TestPythonReexportedBaseSelfDispatch(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
	}{
		{
			name: "module_facade",
			files: map[string]string{
				"base.py": `
class Base:
    def run(self):
        self._hook()

    def _hook(self):
        pass

    def _helper(self):
        pass

    def _unused(self):
        pass
`,
				"facade.py": "from base import Base\n",
				"c.py": `
from facade import Base

class C(Base):
    def run(self):
        self._helper()

    def _hook(self):
        pass
`,
			},
		},
		{
			name: "package_init",
			files: map[string]string{
				"pkg/base.py": `
class Base:
    def run(self):
        self._hook()

    def _hook(self):
        pass

    def _helper(self):
        pass

    def _unused(self):
        pass
`,
				"pkg/__init__.py": "from .base import Base\n",
				"c.py": `
from pkg import Base

class C(Base):
    def run(self):
        self._helper()

    def _hook(self):
        pass
`,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := deadMethods(t, tc.files)
			if _, dead := got["Base._helper"]; dead {
				t.Errorf("inherited Base._helper reached through the re-exported base is dead: %v", got)
			}
			if _, dead := got["C._hook"]; dead {
				t.Errorf("override C._hook reached from Base.run is dead: %v", got)
			}
			if _, dead := got["Base._unused"]; !dead {
				t.Errorf("unrelated Base._unused must stay dead: %v", got)
			}
		})
	}
}
