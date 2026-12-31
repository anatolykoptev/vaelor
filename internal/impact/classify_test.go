package impact

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// Each tagged fixture line is one text match: keep:<kind> must be listed,
// drop:<reason> must be counted and left out.
var tagRe = regexp.MustCompile(`(?:#|//|<!--) (keep|drop):(\w+)`)

// analyzeHidden runs impact analysis over files with one text match per given
// line. target.File is relative to the fixture root.
func analyzeHidden(t *testing.T, files map[string]string, target parser.Symbol, matches []oxcodes.SearchMatch, others ...*parser.Symbol) *Result {
	t.Helper()
	root := t.TempDir()
	for file, content := range files {
		path := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{Matches: matches})
	}))
	t.Cleanup(srv.Close)
	target.File = filepath.Join(root, target.File)
	cg := &callgraph.CallGraph{Symbols: append([]*parser.Symbol{&target}, others...)}
	return Analyze(context.Background(), cg, target.Name, Options{Target: &target, OxCodes: oxcodes.NewClient(srv.URL), Root: root})
}

func TestAnalyze_HiddenCallerSyntax(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		symbol string
		line   uint32 // the target's declaration, in the file named first
		file   string
		files  map[string]string
	}{
		{"python", "transcribe", 2, "stt.py", map[string]string{
			"stt.py": `class Engine:
    def transcribe(self, path):  # drop:definition
        """Transcribe: call transcribe on the file."""  # drop:string
        return self.transcribe(path)  # keep:code
`,
			"use.py": `from stt import transcribe  # drop:import
from stt import transcribe as t  # keep:code
# transcribe the audio        # drop:comment
log("failed to transcribe")  # drop:string
benchmark_transcribe = None  # drop:substring
model.transcribe("a")  # keep:code
transcribe("a")  # keep:code
register(transcribe)  # keep:code
table = {"transcribe": main}  # keep:string
getattr(engine, 'transcribe')  # keep:string
print(f"{engine.transcribe('a')}")  # keep:code
`,
			"pkg/__init__.py": "from .stt import transcribe  # keep:code\n",
			"README.md":       "Call \"transcribe\" to start. <!-- drop:prose -->\n",
			"doc.mdx":         "`transcribe()` starts it. <!-- drop:prose -->\n",
			"jobs.yaml":       "handler: transcribe  # keep:unparsed\n",
		}},
		{"rust generic impl", "helper", 3, "a.rs", map[string]string{
			"a.rs": `pub struct Foo<T> { x: T }
impl<T> Foo<T> {
    fn helper(&self) {} // drop:definition
    fn run(&self) {
        self.helper(); // keep:code
        Self::helper(self); // keep:code
    }
}
`,
			"m.rs": `use crate::a::helper; // drop:import
use crate::a::helper as h; // keep:code
pub use crate::a::helper; // keep:code
`,
		}},
		{"go field named like a type and method value", "Save", 3, "pg.go", map[string]string{
			"pg.go": "package a\n\nfunc (p *PGStore) Save() error { return nil } // drop:definition\n",
			"use.go": `package a

func run(d Deps) {
	d.Store.Save()   // keep:code
	_ = d.Store.Save // keep:code
}
`,
		}},
		{"go guessed receivers", "Run", 3, "s.go", map[string]string{
			"s.go": "package a\n\nfunc (s *Server) Run() {} // drop:definition\n",
			"m.go": `package a

func a() {
	srv := NewFromConfig(cfg)
	srv.Run() // keep:code
	s := &Worker{}
	s.Run() // keep:code
}

func b() {
	s := openServer()
	s.Run() // keep:code
}

func promoted() {
	wrapped := NewWrapper() // embeds *Server
	wrapped.Run()           // keep:code
}
`,
		}},
		{"cpp qualified", "bar", 3, "f.cpp", map[string]string{
			"f.cpp": "class Foo {\npublic:\n  static void bar(int x) {} // drop:definition\n};\n",
			"m.cpp": `void run() {
  Foo::bar(1); // keep:code
  auto p = &Foo::bar; // keep:code
  math::bar(); // keep:code
}
`,
		}},
		{"kotlin interpolation", "helper", 2, "F.kt", map[string]string{"F.kt": `class F {
  fun helper(): Int = 1 // drop:definition
  fun run() {
    println("v=${helper()}") // keep:code
    println("call helper later") // drop:string
  }
}
`}},
		{"swift interpolation", "helper", 1, "F.swift", map[string]string{"F.swift": `func helper() -> Int { return 1 } // drop:definition
func run() {
  print("v=\(helper())") // keep:code
  print("call helper later") // drop:string
}
`}},
		{"php interpolation", "helper", 7, "F.php", map[string]string{"F.php": `<?php
class F {
  public function run() {
    echo "v={$this->helper()}"; // keep:code
    echo "call helper later"; // drop:string
  }
  public function helper() { return 1; } // drop:definition
}
`}},
		{"typescript aliases and re-exports", "helper", 1, "u.ts", map[string]string{
			"u.ts": "export function helper() {} // drop:definition\n",
			"b.ts": `export { helper } from './u'; // keep:code
export { helper as h2 } from './u'; // keep:code
import { helper as h } from './u'; // keep:code
import { helper } from './u'; // drop:import
const t = ` + "`${helper()}`" + `; // keep:code
`,
		}},
		{"cgo", "c_add", 1, "a.c", map[string]string{
			"a.c":  "int c_add(int a) { return a; } // drop:definition\n",
			"m.go": "package a\n\nfunc x() { C.c_add(1) } // keep:code\n",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var matches []oxcodes.SearchMatch
			want, wantDropped := map[string]string{}, map[string]int{}
			for file, content := range tc.files {
				for i, line := range strings.Split(content, "\n") {
					tag := tagRe.FindStringSubmatch(line)
					if tag == nil {
						continue
					}
					matches = append(matches, oxcodes.SearchMatch{File: file, Line: i + 1, Text: line})
					if tag[1] == "keep" {
						want[fmt.Sprintf("%s:%d %s", file, i+1, line)] = tag[2]
					} else {
						wantDropped[tag[2]]++
					}
				}
			}

			got := analyzeHidden(t, tc.files, parser.Symbol{Name: tc.symbol, File: tc.file, StartLine: tc.line, EndLine: tc.line}, matches)

			listed := map[string]string{}
			for _, h := range got.HiddenCallers {
				listed[fmt.Sprintf("%s:%d %s", h.File, h.Line, h.Text)] = h.Kind
			}
			if !maps.Equal(listed, want) {
				t.Errorf("listed = %v\nwant %v", listed, want)
			}
			if !maps.Equal(got.HiddenDropped, wantDropped) {
				t.Errorf("dropped = %v, want %v", got.HiddenDropped, wantDropped)
			}
		})
	}
}

// Closeness orders the list, then the kind; the totals cover what the cut off
// tail holds; a name declared once raises the confidence.
func TestAnalyze_HiddenCallerRank(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lib/render.go":  "package lib\n\nfunc render() {}\nvar _ = render\n",
		"lib/near.go":    "package lib\n\nvar _ = \"render\"\nvar _ = render\n",
		"app/imports.go": "package app\n\nimport \"x/lib\"\n\nvar _ = lib.render\n",
		"app/far.go":     "package app\n\nvar _ = page.render\n",
	}
	matches := []oxcodes.SearchMatch{
		{File: "app/far.go", Line: 3}, {File: "app/imports.go", Line: 5},
		{File: "lib/near.go", Line: 3}, {File: "lib/near.go", Line: 4}, {File: "lib/render.go", Line: 4},
	}
	for i := range maxHiddenCallers {
		matches = append(matches, oxcodes.SearchMatch{File: "gone/z.go", Line: i + 1, Text: "render()"})
	}
	target := parser.Symbol{Name: "render", File: "lib/render.go", StartLine: 3, EndLine: 3}

	got := analyzeHidden(t, files, target, matches)
	var head []string
	for _, h := range got.HiddenCallers[:5] {
		head = append(head, fmt.Sprintf("%s:%d %.1f", h.File, h.Line, h.Confidence))
	}
	want := []string{"lib/render.go:4 0.9", "lib/near.go:4 0.9", "lib/near.go:3 0.7", "app/imports.go:5 0.9", "app/far.go:3 0.9"}
	if !slices.Equal(head, want) {
		t.Errorf("head = %q, want %q", head, want)
	}
	totals := map[string]int{"code": 4, "string": 1, "unparsed": maxHiddenCallers}
	if len(got.HiddenCallers) != maxHiddenCallers || !maps.Equal(got.HiddenTotals, totals) {
		t.Errorf("listed = %d totals = %v, want %d %v", len(got.HiddenCallers), got.HiddenTotals, maxHiddenCallers, totals)
	}

	namesake := &parser.Symbol{Name: "render", File: "other.go", StartLine: 1}
	if got := analyzeHidden(t, files, target, matches[:1], namesake); got.HiddenCallers[0].Confidence != 0.6 {
		t.Errorf("confidence with a namesake = %v, want 0.6", got.HiddenCallers[0].Confidence)
	}
}

// A minified line is listed without parsing its file, and a cancelled request
// reads nothing.
func TestHiddenCallerWorkIsBounded(t *testing.T) {
	t.Parallel()
	line := strings.Repeat("v.get();", maxParseLineBytes/8+1) + "// get"
	root := t.TempDir()
	path := filepath.Join(root, "m.js")
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &classifier{ctx: context.Background(), root: root, target: &parser.Symbol{Name: "get"}, files: map[string]*sourceFile{}}
	defer c.close()
	kind, _ := c.classify(path, oxcodes.SearchMatch{File: "m.js", Line: 1})
	if kind != kindUnparsed || c.files[path].tree != nil {
		t.Errorf("kind = %q parsed = %v, want unparsed and no tree", kind, c.files[path].tree != nil)
	}

	ctx, cancel := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(oxcodes.SearchResponse{Matches: []oxcodes.SearchMatch{{File: "m.js", Line: 1}}})
		cancel()
	}))
	defer srv.Close()
	hidden, _, truncated := FindHiddenCallers(ctx, oxcodes.NewClient(srv.URL), root, &parser.Symbol{Name: "get", File: path}, nil)
	if len(hidden) != 0 {
		t.Errorf("listed %d after cancel (truncated=%v)", len(hidden), truncated)
	}
}
