// Package flow is the tree-sitter grammar for JavaScript with Flow type
// annotations and JSX. It extends tree-sitter-javascript and keeps its node
// names; Flow nodes are named after Hermes ESTree.
//
// The C sources are copied from https://github.com/VladimirMakaev/tree-sitter-flow,
// tag v0.2.0 (MIT, see LICENSE in this directory). scanner.c carries local
// edits, each marked "vaelor", that bound how deep and how far its lookahead
// goes; keep them when updating. parser.c is regenerated from the tag's src/grammar.json because the tag ships
// a newer language ABI than the runtime in smacker/go-tree-sitter accepts.
//
// To regenerate, with tree-sitter CLI 0.27.2, in a checkout of the tag:
//
//	tree-sitter generate --abi 14 src/grammar.json
//
// then copy src/parser.c, src/scanner.c, src/tree_sitter/*.h and LICENSE here
// and reapply the scanner.c edits.
package flow

//#include "tree_sitter/parser.h"
//const TSLanguage *tree_sitter_flow(void);
import "C"

import (
	"unsafe"

	sitter "github.com/smacker/go-tree-sitter"
)

// GetLanguage returns the Flow grammar.
func GetLanguage() *sitter.Language {
	return sitter.NewLanguage(unsafe.Pointer(C.tree_sitter_flow()))
}
