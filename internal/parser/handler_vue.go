package parser

import (
	"regexp"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/anatolykoptev/vaelor/internal/parser/preproc"
)

// vueHandler parses .vue single-file components (SFCs) by extracting their
// <script setup> and <script> blocks and delegating to the TypeScript
// tree-sitter grammar. Symbol line numbers are remapped back to the .vue
// file's coordinates via preproc.RemapSymbolLines.
//
// Supported:
//   - <script setup> … </script>         (Composition API, Vue 3)
//   - <script setup lang="ts"> … </script>
//   - <script> … </script>               (Options API or plain script)
//   - <script lang="ts"> … </script>
//   - Both blocks in the same SFC — both contribute symbols
//
// Call extraction (ExtractCalls) uses the two-region split shared with Astro and
// Svelte (issue #409): ScriptCalls (markup_calls.go) runs the delegated TS
// CallsQuery over the extracted <script> VirtualSource ONLY — never a raw
// whole-file CallsQuery, which relied on the plain-TS grammar error-recovering
// the <template> region into junk nodes (no clean calls) and leaked garbled
// cross-region calls when a template expression reached the TS parser. MarkupCalls is implemented as the required
// second region but returns nil: Vue template-expression call extraction is
// deferred (see below).
//
// Not supported (silently ignored, matches plan scope):
//   - <template> expressions (mustache / v-directive) as calls or component refs
//   - <style> blocks
type vueHandler struct {
	parserBase
}

var vueLang = &vueHandler{}

func init() {
	// Set only the language name. Capabilities are borrowed lazily from tsLang
	// to avoid Go init-order issues (handler_vue.go < handler_typescript.go
	// alphabetically, so tsLang can still be uninitialized here).
	vueLang.parserBase = parserBase{lang: "vue"}
	registerHandler(vueLang)
}

func (h *vueHandler) Extensions() []string { return []string{".vue"} }

// Capabilities delegates to TypeScript's capabilities — <script> blocks are
// parsed with the TS grammar and queries (TSX for JSX blocks, see
// vueScriptBase). Called lazily, after all inits.
func (h *vueHandler) Capabilities() Capabilities { return tsLang.Capabilities() }

// MapCapture delegates to the TypeScript capture mapper since <script> blocks are TypeScript.
func (h *vueHandler) MapCapture(captureName string, node *sitter.Node, source []byte) *Symbol {
	return tsLang.MapCapture(captureName, node, source)
}

// vueJSXScript matches a <script> opening tag that declares JSX.
var vueJSXScript = regexp.MustCompile(`<script\b[^>]*\slang=["'][jt]sx["']`)

// vueScriptBase picks the grammar for an SFC's <script> blocks: TSX when a block
// declares lang="jsx" or lang="tsx", which the TypeScript grammar cannot parse.
func vueScriptBase(src []byte) *parserBase {
	if vueJSXScript.Match(src) {
		return &tsxLang.parserBase
	}
	return &tsLang.parserBase
}

// Parse extracts <script setup> and <script> blocks, delegates to the TypeScript
// parser, and remaps symbol line numbers back to the original .vue file coordinates.
func (h *vueHandler) Parse(path string, src []byte, opts ParseOpts) (*ParseResult, error) {
	vs := preproc.ExtractVue(src)
	result, err := parseVirtualWithRemap(vueScriptBase(src), path, vs, "vue", opts)
	if err != nil {
		return nil, err
	}
	return result, nil
}
