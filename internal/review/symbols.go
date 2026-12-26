package review

import (
	"path"
	"slices"

	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// ChangeType describes how a symbol was modified.
type ChangeType string

const (
	ChangeAdded    ChangeType = "added"
	ChangeModified ChangeType = "modified"
	ChangeRemoved  ChangeType = "removed"
)

const languageGo = "go"

// ChangedSymbol pairs a symbol with its change type.
type ChangedSymbol struct {
	// Symbol is the head declaration, or the base one for ChangeRemoved: its
	// line numbers then refer to the base revision.
	Symbol                 *parser.Symbol
	ChangeType             ChangeType
	FileDiff               FileDiff
	sharedStart, sharedEnd bool

	// Flag is a non-fatal classification attached by the review pipeline when
	// graph signals indicate something noteworthy (e.g. community_move, high_surprise).
	// Empty when no flag applied.
	Flag string `json:"flag,omitempty"`
	// Note is a human-readable explanation of Flag. Empty when Flag is empty.
	Note string `json:"note,omitempty"`

	// DeadCodeScore is the CE reranker probability [0..1] that this symbol is
	// genuine dead code. Set only for ChangeRemoved symbols when a score is
	// available in code_dead_code_scores (score > 0.25).
	DeadCodeScore float32 `json:"dead_code_score,omitempty"`
	// DeadCodeNote is a human-readable explanation of the dead-code probability.
	DeadCodeNote string `json:"dead_code_note,omitempty"`
}

// symbolKey identifies a declaration within one file.
type symbolKey struct {
	receiver, name string
	kind           parser.NodeKind
}

// keyOf returns the identity of s. Go has one namespace per package plus one
// per receiver, so a Go declaration that changes kind keeps its identity.
func keyOf(s *parser.Symbol) symbolKey {
	k := symbolKey{receiver: s.Receiver, name: s.Name, kind: s.Kind}
	if s.Language == languageGo {
		k.kind = ""
	}
	return k
}

// diffFileSymbols compares the declarations of one file at base and head.
// Declarations whose own text is unchanged are not reported, even when a
// neighbouring edit moved them.
func diffFileSymbols(base, head []*parser.Symbol, diff FileDiff) []ChangedSymbol {
	earlier, removed := pairSymbols(base, head)
	// Line coverage cannot distinguish adjacent declarations, including
	// declarations whose bodies did not change in this revision.
	boundaries := make(map[uint32]int)
	for _, s := range head {
		boundaries[s.StartLine]++
		if s.EndLine != s.StartLine {
			boundaries[s.EndLine]++
		}
	}
	var out []ChangedSymbol
	for _, h := range head {
		b := earlier[h]
		switch {
		case b == nil:
			out = append(out, ChangedSymbol{Symbol: h, ChangeType: ChangeAdded, FileDiff: diff})
		case b.Body != h.Body, h.Body == "" && overlaps(h, diff.LineRanges):
			// Languages parsed without a grammar carry no body: use the hunks.
			out = append(out, ChangedSymbol{Symbol: h, ChangeType: ChangeModified, FileDiff: diff})
		}
	}
	for i, c := range out {
		out[i].sharedStart = boundaries[c.Symbol.StartLine] > 1
		out[i].sharedEnd = boundaries[c.Symbol.EndLine] > 1
	}
	for _, b := range removed {
		out = append(out, ChangedSymbol{Symbol: b, ChangeType: ChangeRemoved, FileDiff: diff})
	}
	return out
}

// pairSymbols maps each head declaration to its base version and returns the
// base declarations left without one. Several declarations can share a key
// (overloads, repeated Go init functions): identical text pairs first, then
// equal signatures, then source order.
func pairSymbols(base, head []*parser.Symbol) (map[*parser.Symbol]*parser.Symbol, []*parser.Symbol) {
	left := slices.Clone(base)
	pairs := make(map[*parser.Symbol]*parser.Symbol, len(head))
	for _, same := range []func(b, h *parser.Symbol) bool{
		func(b, h *parser.Symbol) bool { return b.Body == h.Body && b.Signature == h.Signature },
		func(b, h *parser.Symbol) bool { return b.Signature == h.Signature },
		func(_, _ *parser.Symbol) bool { return true },
	} {
		for _, h := range head {
			if pairs[h] != nil {
				continue
			}
			i := slices.IndexFunc(left, func(b *parser.Symbol) bool { return keyOf(b) == keyOf(h) && same(b, h) })
			if i >= 0 {
				pairs[h] = left[i]
				left = slices.Delete(left, i, i+1)
			}
		}
	}
	return pairs, left
}

// goDeclaration identifies a Go declaration within its package directory.
type goDeclaration struct {
	dir      string
	testFile bool
	symbolKey
}

// collapseGoMoves joins the removal and the addition of a Go declaration that
// only changed files inside its package: its identity is unchanged, so it is
// modified when its text differs and unchanged otherwise.
func collapseGoMoves(changes []ChangedSymbol) []ChangedSymbol {
	removed := make(map[goDeclaration][]int)
	for i, c := range changes {
		if c.ChangeType == ChangeRemoved && movableGo(c.Symbol) {
			k := goDeclarationOf(c)
			removed[k] = append(removed[k], i)
		}
	}
	drop := make(map[int]bool)
	for i, c := range changes {
		if c.ChangeType != ChangeAdded || !movableGo(c.Symbol) {
			continue
		}
		for _, from := range removed[goDeclarationOf(c)] {
			drop[from] = true
			changes[i].ChangeType = ChangeModified
			if changes[from].Symbol.Body == c.Symbol.Body {
				drop[i] = true
			}
		}
	}
	var out []ChangedSymbol
	for i, c := range changes {
		if !drop[i] {
			out = append(out, c)
		}
	}
	return out
}

// movableGo reports whether s has a package-wide Go identity. init and the
// blank identifier may be declared any number of times.
func movableGo(s *parser.Symbol) bool {
	return s.Language == languageGo && s.Name != "init" && s.Name != "_"
}

func goDeclarationOf(c ChangedSymbol) goDeclaration {
	return goDeclaration{dir: path.Dir(c.FileDiff.Path), testFile: langutil.IsTestFile(c.FileDiff.Path), symbolKey: keyOf(c.Symbol)}
}

// graphDeclaration finds sym among the call-graph symbols of its file,
// preferring the declaration on the same line. Nil when the graph has none.
func graphDeclaration(fileSymbols []*parser.Symbol, sym *parser.Symbol) *parser.Symbol {
	var found *parser.Symbol
	for _, s := range fileSymbols {
		if keyOf(s) != keyOf(sym) {
			continue
		}
		if s.StartLine == sym.StartLine {
			return s
		}
		if found == nil {
			found = s
		}
	}
	return found
}

func overlaps(sym *parser.Symbol, ranges []LineRange) bool {
	for _, r := range ranges {
		if int(sym.StartLine) <= r.End && r.Start <= int(sym.EndLine) {
			return true
		}
	}
	return false
}

func relPath(absPath, root string) string {
	return langutil.RelPath(absPath, root)
}
