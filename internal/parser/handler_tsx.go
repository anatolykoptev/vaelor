package parser

import (
	_ "embed"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/typescript/tsx"
)

//go:embed queries/tsx_calls.scm
var tsxCallsQueryBytes []byte

// tsxHandler handles .tsx and JavaScript files using the TSX grammar (TypeScript +
// JSX). JSX is legal in .js/.mjs/.cjs as well as .jsx, and the TypeScript grammar
// cannot parse it (#1183).
// Reuses the TypeScript tags/rels queries (all TS node types exist in TSX grammar)
// but uses a separate calls query with JSX-specific patterns.
// A JavaScript file it cannot read cleanly is retried with the Flow grammar.
type tsxHandler struct {
	parserBase
}

var tsxLang = &tsxHandler{}

func init() {
	tsxLang.parserBase = newParserBase("typescript", func() Capabilities {
		lang := tsx.GetLanguage()
		return Capabilities{
			SitterLanguage:     lang,
			TagsQuery:          mustCompileQuery(typescriptQueryBytes, lang, "typescript.scm (tsx)"),
			CallsQuery:         mustCompileQuery(tsxCallsQueryBytes, lang, "tsx_calls.scm"),
			RelationshipsQuery: mustCompileQuery(tsRelsQueryBytes, lang, "typescript_rels.scm (tsx)"),
			MapCapture:         tsxLang.MapCapture,
			Alternate:          flowAlternate,
		}
	})
	registerHandler(tsxLang)
}

func (h *tsxHandler) Extensions() []string { return []string{".tsx", ".jsx", ".js", ".mjs", ".cjs"} }

// MapCapture delegates to the shared TypeScript capture mapper.
// TSX shares all symbol types with TypeScript (function, class, method, etc.)
func (h *tsxHandler) MapCapture(captureName string, node *sitter.Node, source []byte) *Symbol {
	return tsLang.MapCapture(captureName, node, source)
}

// Parse overrides parserBase.Parse to apply the shared post-processing: the
// MapCapture it borrows from tsLang hardcodes Language:"typescript", which is
// right for .tsx and wrong for JavaScript files, and .svelte.js rune modules
// need their rune symbols.
func (h *tsxHandler) Parse(path string, src []byte, opts ParseOpts) (*ParseResult, error) {
	result, err := h.parserBase.Parse(path, src, opts)
	if err != nil {
		return nil, err
	}
	if err := finalizeJSFamilySymbols(result, path, src, opts); err != nil {
		return nil, err
	}
	return result, nil
}

// ParseWithCalls shares ONE tree-sitter parse for symbols+calls (issue #400) then
// applies the same post-processing as Parse. The shared parse runs the identical
// TSX grammar over the identical raw src, so symbols equal Parse's and calls equal
// ExtractCalls's.
func (h *tsxHandler) ParseWithCalls(path string, src []byte, opts ParseOpts) (*ParseResult, []CallSite, bool, error) {
	result, calls, shared, err := h.parserBase.ParseWithCalls(path, src, opts)
	if err != nil || !shared {
		return result, calls, shared, err
	}
	if err := finalizeJSFamilySymbols(result, path, src, opts); err != nil {
		return nil, nil, true, err
	}
	return result, calls, true, nil
}
