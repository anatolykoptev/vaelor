package parser

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"
)

// JSX is legal in .js/.mjs/.cjs files, which the TypeScript grammar cannot parse
// (#1183). Every case runs through the three public entry shapes: ParseFile, the
// handler's ParseWithCalls, and ExtractCalls.
func TestJavaScriptFiles_ParseJSX(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		paths   []string
		src     string
		symbols []string // "kind name start-end"
		calls   []string // "name" or "name argref"
	}{
		{
			name:  "apostrophe in JSX text",
			paths: []string{"a.js", "a.mjs", "a.cjs"},
			src: `export function A() {
  return (
    <p>
      Don't stop {helper()} now
    </p>
  );
}
`,
			symbols: []string{"function A 1-7"},
			calls:   []string{"helper"},
		},
		{
			name:  "component with handler attribute",
			paths: []string{"a.js", "a.mjs", "a.cjs"},
			src: `function handler() { log(); }
const App = () => <div>it's <Child onClick={handler}/> here</div>;
function after() { done(); }
`,
			symbols: []string{"function handler 1-1", "function App 2-2", "function after 3-3"},
			calls:   []string{"log", "handler argref", "done"},
		},
		{
			name:  "ordinary Node module",
			paths: []string{"a.js", "a.mjs", "a.cjs"},
			src: `const fs = require('fs');
class Store {
  load(p) { return fs.readFileSync(p); }
}
function run(n) { if (n < 10 && n > 1) { return new Store().load(n); } }
module.exports = { run };
`,
			symbols: []string{"class Store 2-4", "method load 3-3", "function run 5-5"},
			calls:   []string{"require", "readFileSync", "load"},
		},
		{
			name:  "svelte rune module",
			paths: []string{"store.svelte.js"},
			src: `export function make() { return build(); }
export const count = $state(0);
`,
			symbols: []string{"function make 1-1", "rune count 2-2"},
			calls:   []string{"build", "$state"},
		},
		{
			name:  "Vue script with JSX",
			paths: []string{"a.vue"},
			src: `<script lang="jsx">
export function render() {
  return <p>Don't stop {helper()} now</p>;
}
function after() { done(); }
</script>
`,
			symbols: []string{"function render 2-4", "function after 5-5"},
			calls:   []string{"helper", "done"},
		},
		{
			name:  "TypeScript angle-bracket assertion",
			paths: []string{"a.ts", "a.mts", "a.cts"},
			src: `export function pick(value: unknown) {
  const s = <string>value;
  return after(s);
}
export function tail() { return 1; }
`,
			symbols: []string{"function pick 1-4", "function tail 5-5"},
			calls:   []string{"after", "s argref"},
		},
	}

	for _, tc := range cases {
		for _, path := range tc.paths {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				t.Parallel()
				src := []byte(tc.src)
				wantLang := DetectLanguageFromPath(path)

				checkSymbols := func(entry string, r *ParseResult) {
					t.Helper()
					var got []string
					for _, s := range r.Symbols {
						got = append(got, fmt.Sprintf("%s %s %d-%d", s.Kind, s.Name, s.StartLine, s.EndLine))
						if s.Language != wantLang {
							t.Errorf("%s: symbol %q Language = %q, want %q", entry, s.Name, s.Language, wantLang)
						}
					}
					for _, w := range tc.symbols {
						if !slices.Contains(got, w) {
							t.Errorf("%s: missing symbol %q in %q", entry, w, got)
						}
					}
				}
				checkCalls := func(entry string, calls []CallSite) {
					t.Helper()
					var got []string
					for _, c := range calls {
						name := c.Name
						if c.IsArgRef {
							name += " argref"
						}
						got = append(got, name)
					}
					for _, w := range tc.calls {
						if !slices.Contains(got, w) {
							t.Errorf("%s: missing call %q in %q", entry, w, got)
						}
					}
				}

				parsed, err := ParseFile(path, src, ParseOpts{})
				if err != nil {
					t.Fatalf("ParseFile: %v", err)
				}
				checkSymbols("ParseFile", parsed)

				h, ok := HandlerForExt(filepath.Ext(path)).(interface {
					ParseWithCalls(string, []byte, ParseOpts) (*ParseResult, []CallSite, bool, error)
				})
				if !ok {
					t.Fatalf("no ParseWithCalls for %s", path)
				}
				result, calls, shared, err := h.ParseWithCalls(path, src, ParseOpts{})
				if err != nil {
					t.Fatalf("ParseWithCalls: %v", err)
				}
				// .vue has no shared parse; its callers fall back to the two above.
				if shared != (filepath.Ext(path) != ".vue") {
					t.Fatalf("ParseWithCalls: shared=%v", shared)
				}
				if shared {
					checkSymbols("ParseWithCalls", result)
					checkCalls("ParseWithCalls", calls)
				}

				extracted, err := ExtractCalls(path, src, ParseOpts{})
				if err != nil {
					t.Fatalf("ExtractCalls: %v", err)
				}
				checkCalls("ExtractCalls", extracted)
			})
		}
	}
}
