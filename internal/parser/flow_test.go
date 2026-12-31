package parser

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

const flowFixture = `// @flow
import {helper} from './helper';

export type Options = {|
  fetch: Input => Thenable<Value>,
|};

opaque type ID = string;
declare function log(x: ID): void;

interface Store extends Base {
  get(): void;
}

export class Cache extends Map implements Store {
  load(options: Options): ?Value {
    return helper(options);
  }
}

export function read(cb: Value => void): void {
  cb(decode());
}

export const write = async (x: ID): Promise<void> => {
  await send(x);
};

export default component Panel(title: string) renders Card {
  return <Card onClick={handle}>{format(title)}</Card>;
}

hook useValue(): Value {
  return useState(init());
}

declare class Remote extends Base implements Store {}
declare interface Leaf extends Store {}
declare class Mixed extends compose(Trait) {}
`

var (
	flowSymbols = []string{
		"type Options 4-6", "type ID 8-8", "function log 9-9", "interface Store 11-13",
		"class Cache 15-19", "method load 16-18",
		"function read 21-23", "function write 25-27",
		"function Panel 29-31", "function useValue 33-35",
		"class Remote 37-37", "interface Leaf 38-38", "class Mixed 39-39",
	}
	flowCalls = []string{"helper", "cb", "decode", "send", "handle argref", "format", "useState", "init",
		"options argref", "x argref", "title argref"}
)

func describeSymbols(syms []*Symbol) []string {
	var got []string
	for _, s := range syms {
		got = append(got, fmt.Sprintf("%s %s %d-%d", s.Kind, s.Name, s.StartLine, s.EndLine))
	}
	return got
}

func describeCalls(calls []CallSite) []string {
	var got []string
	for _, c := range calls {
		name := c.Name
		if c.IsArgRef {
			name += " argref"
		}
		got = append(got, name)
	}
	return got
}

func assertSameSet(t *testing.T, entry string, got, want []string) {
	t.Helper()
	got, want = slices.Clone(got), slices.Clone(want)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(slices.Compact(got), want) {
		t.Errorf("%s:\n got %q\nwant %q", entry, got, want)
	}
}

// Flow syntax is not TypeScript; JavaScript files that the TSX grammar cannot
// read are parsed with the Flow grammar instead (#1185).
func TestFlowFiles(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"a.js", "a.jsx", "a.mjs", "a.cjs"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			src := []byte(flowFixture)

			parsed, err := ParseFile(path, src, ParseOpts{IncludeTypeRels: true})
			if err != nil {
				t.Fatalf("ParseFile: %v", err)
			}
			assertSameSet(t, "ParseFile symbols", describeSymbols(parsed.Symbols), flowSymbols)
			for _, s := range parsed.Symbols {
				if s.Language != "javascript" {
					t.Errorf("symbol %q Language = %q, want javascript", s.Name, s.Language)
				}
			}

			result, calls, err := ParseFileWithCalls(path, src, ParseOpts{})
			if err != nil {
				t.Fatalf("ParseFileWithCalls: %v", err)
			}
			assertSameSet(t, "ParseFileWithCalls symbols", describeSymbols(result.Symbols), flowSymbols)
			assertSameSet(t, "ParseFileWithCalls calls", describeCalls(calls), flowCalls)

			extracted, err := ExtractCalls(path, src, ParseOpts{})
			if err != nil {
				t.Fatalf("ExtractCalls: %v", err)
			}
			assertSameSet(t, "ExtractCalls", describeCalls(extracted), flowCalls)

			rels, err := ExtractRelationships(path, src, ParseOpts{})
			if err != nil {
				t.Fatalf("ExtractRelationships: %v", err)
			}
			for entry, got := range map[string][]TypeRelationship{"ExtractRelationships": rels, "ParseFile": parsed.TypeRels} {
				var lines []string
				for _, r := range got {
					lines = append(lines, fmt.Sprintf("%s %s %s", r.Subject, r.Kind, r.Target))
				}
				assertSameSet(t, entry+" rels", lines, []string{
					"Cache extends Map", "Cache implements Store", "Store extends Base",
					"Remote extends Base", "Remote implements Store", "Leaf extends Store",
					"Mixed extends Trait",
				})
			}
		})
	}
}

func TestFlowFiles_AliasKinds(t *testing.T) {
	t.Parallel()
	parsed, err := ParseFile("a.js", []byte(flowFixture), ParseOpts{ExpandSymbolKinds: true})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	got := describeSymbols(parsed.Symbols)
	for _, want := range []string{"type_alias Options 4-6", "type_alias ID 8-8"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q in %q", want, got)
		}
	}
}

// A file TSX reads cleanly must be parsed once, and a file the second grammar
// reads no better must keep its TSX tree.
func TestParseSource_AlternateGrammar(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, path, src string
		wantTried       bool
		wantAlternate   bool
	}{
		{name: "clean JavaScript", path: "a.js", src: "export function f(a) { return g(a); }\n"},
		{name: "Flow", path: "a.js", src: flowFixture, wantTried: true, wantAlternate: true},
		{name: "equally broken", path: "a.js", src: "}\n", wantTried: true},
		{name: "broken .tsx", path: "a.tsx", src: flowFixture, wantTried: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			caps := tsxLang.Capabilities()
			offer := caps.Alternate
			tried := false
			caps.Alternate = func(path string) (Capabilities, bool) {
				tried = true
				return offer(path)
			}
			used, _, closeTree, err := parseSource(context.Background(), caps, tc.path, []byte(tc.src), nil)
			if err != nil {
				t.Fatalf("parseSource: %v", err)
			}
			defer closeTree()
			if tried != tc.wantTried {
				t.Errorf("second grammar offered = %v, want %v", tried, tc.wantTried)
			}
			if got := used.TagsQuery == flowCapabilities().TagsQuery; got != tc.wantAlternate {
				t.Errorf("Flow grammar used = %v, want %v", got, tc.wantAlternate)
			}
		})
	}
}
