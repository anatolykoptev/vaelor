package parser

import (
	"context"
	_ "embed"
	"path/filepath"
	"sync"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/typescript/tsx"

	"github.com/anatolykoptev/vaelor/internal/parser/flow"
)

//go:embed queries/flow.scm
var flowQueryBytes []byte

//go:embed queries/flow_rels.scm
var flowRelsQueryBytes []byte

// flowCapabilities pairs the Flow grammar with queries written for its node
// names. It is not a registered handler: JavaScript is read with TSX, and Flow
// is tried only for a JavaScript file TSX could not read cleanly (#1185).
// JSX and call nodes have the same names in both grammars, so the calls query
// is shared.
var flowCapabilities = sync.OnceValue(func() Capabilities {
	lang := flow.GetLanguage()
	return Capabilities{
		SitterLanguage:     lang,
		TagsQuery:          mustCompileQuery(flowQueryBytes, lang, "flow.scm"),
		CallsQuery:         mustCompileQuery(tsxCallsQueryBytes, lang, "tsx_calls.scm (flow)"),
		RelationshipsQuery: mustCompileQuery(flowRelsQueryBytes, lang, "flow_rels.scm"),
		MapCapture:         tsLang.MapCapture,
	}
})

// flowAlternate offers the Flow grammar for JavaScript files. .tsx is
// TypeScript and never Flow.
func flowAlternate(path string) (Capabilities, bool) {
	switch filepath.Ext(path) {
	case ".js", ".jsx", ".mjs", ".cjs":
		return flowCapabilities(), true
	}
	return Capabilities{}, false
}

// parseSource parses src with caps. When that tree has errors and caps offers
// another grammar for path, it parses again and keeps whichever tree has less
// unreadable source, preferring the first on a tie. It returns the capabilities
// that match the returned tree: queries must run against their own grammar.
// A source that parses cleanly is parsed once. closeFn follows parseTree.
func parseSource(ctx context.Context, caps Capabilities, path string, src []byte, ps *sitter.Parser) (Capabilities, *sitter.Node, func(), error) {
	root, closeTree, err := parseTree(ctx, caps.SitterLanguage, src, ps)
	if err != nil || caps.Alternate == nil || !root.HasError() {
		return caps, root, closeTree, err
	}
	alt, ok := caps.Alternate(path)
	if !ok {
		return caps, root, closeTree, nil
	}
	altRoot, closeAlt, err := parseTree(ctx, alt.SitterLanguage, src, ps)
	if err != nil {
		closeTree()
		return caps, nil, nil, err
	}
	if errorBytes(altRoot) < errorBytes(root) {
		closeTree()
		return alt, altRoot, closeAlt, nil
	}
	closeAlt()
	return caps, root, closeTree, nil
}

// errorBytes measures how much of a tree the grammar could not read: the bytes
// under its outermost ERROR nodes, plus one for each MISSING token.
func errorBytes(root *sitter.Node) int {
	cursor := sitter.NewTreeCursor(root)
	defer cursor.Close()
	total := 0
	var walk func()
	walk = func() {
		node := cursor.CurrentNode()
		switch {
		case !node.HasError():
		case node.IsError():
			total += max(1, int(node.EndByte()-node.StartByte()))
		case node.IsMissing():
			total++
		case cursor.GoToFirstChild():
			for ok := true; ok; ok = cursor.GoToNextSibling() {
				walk()
			}
			cursor.GoToParent()
		}
	}
	walk()
	return total
}

// JavaScriptGrammar returns the grammar to read JavaScript fragments with: TSX,
// or Flow when TSX leaves errors in them and Flow leaves fewer. All fragments
// get the same grammar, so their trees can be compared.
func JavaScriptGrammar(ctx context.Context, srcs ...[]byte) *sitter.Language {
	primary, alternate := tsx.GetLanguage(), flow.GetLanguage()
	score := func(lang *sitter.Language) (int, bool) {
		total := 0
		for _, src := range srcs {
			root, closeTree, err := parseTree(ctx, lang, src, nil)
			if err != nil {
				return 0, false
			}
			total += errorBytes(root)
			closeTree()
		}
		return total, true
	}
	a, ok := score(primary)
	if !ok || a == 0 {
		return primary
	}
	if b, ok := score(alternate); ok && b < a {
		return alternate
	}
	return primary
}
