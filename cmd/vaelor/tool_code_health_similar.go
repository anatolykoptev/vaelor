package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"go/ast"
	goparser "go/parser"
	"go/scanner"
	"go/token"
	"slices"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/compare"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// similarFocus selects the similar function report; "similar:<path>" limits
	// it to one directory or file.
	similarFocus = "similar"

	// similarAllFocus is similarFocus without template suppression. It accepts
	// the same ":<path>" suffix.
	similarAllFocus = "similar_all"

	similarLanguage = "go"

	// similarShingleTokens is the length of the token runs compared. One edited
	// token changes at most this many runs.
	similarShingleTokens = 4

	// similarMinShingles skips getters, thin wrappers and repetitive tables,
	// which look alike without sharing an implementation.
	similarMinShingles = 40

	similarMinPercent = 70

	// similarProbes and similarReach bound the search: a function is compared
	// only with its nearest neighbors, on both sides, among the functions that
	// share one of its rarest runs.
	similarProbes = 16
	similarReach  = 8

	// similarDiceScale turns shared/(a+b) into a Dice coefficient in percent.
	similarDiceScale = 200

	// similarIdentical is the similarity of two equal sets of runs.
	similarIdentical = 100

	// similarFamilySize is the number of functions that make a repeated shape a
	// template: a function needs that many relatives, itself included, and a run
	// that many owners. Smaller families are always reported.
	similarFamilySize = 8

	// similarRareShare keeps a pair inside a template family when at least one
	// in this many of its shared runs is not part of a template.
	similarRareShare = 5

	// similarLongRuns is the shared code, in runs, that is worth reporting
	// however often it repeats. It is roughly 40 lines.
	similarLongRuns = 200

	// similarLocal replaces local names. It is not a Go token.
	similarLocal = "$"

	similarMatchNote = "Go only. similarity_pct is the overlap (Dice, minimum 70) of distinct 4-token runs. " +
		"The function's own name and names declared inside it are masked; operators, literals, types, selectors " +
		"and package-level names are kept; comments, commas and line breaks are ignored. " +
		"Ranked by similarity times shared code. This is textual evidence, not equivalence: even 100 can hide " +
		"swapped variables or reordered code, so read both functions. The search is bounded and can miss pairs. " +
		"Exact copies are represented by one function (see focus=duplicates). " +
		"Tests, vendored code, files with generated-code names and small functions are skipped."

	similarSuppressedNote = " suppressed_pairs counts pairs left out because they only repeat a template common to " +
		"many of the scanned functions; same-file, long, 100% and otherwise distinctive pairs are kept. " +
		"focus=similar_all or similar_all:<path> lists every pair."
)

type xmlSimilarResponse struct {
	XMLName xml.Name          `xml:"response"`
	Report  xmlExactDupReport `xml:"similar"`
}

// similarFunc is one function; shingles holds its sorted distinct run ids.
type similarFunc struct {
	decl     xmlDupSymbol
	body     string
	shingles []int
}

// similarPair refers to two functions by index, a before b.
type similarPair struct {
	a, b, shared, percent int
}

// interner numbers distinct keys in order of first use.
type interner[K comparable] map[K]int

func (in interner[K]) id(key K) int {
	id, ok := in[key]
	if !ok {
		id = len(in)
		in[key] = id
	}
	return id
}

// similarFunctionsResult reports pairs of Go functions with similar token
// sequences. Like the exact report it uses no database or embeddings. Pairs that
// only repeat a template are counted but not listed, except in similarAllFocus.
func similarFunctionsResult(ctx context.Context, root, scope string, input CodeHealthInput) *mcp.CallToolResult {
	mode, _, _ := strings.Cut(input.Focus, ":")
	report, files, err := loadSimilarFiles(ctx, root, scope, mode, input)
	if err != nil {
		return errResult(err.Error())
	}
	groups, suppressed, err := collectSimilar(ctx, files, mode == similarAllFocus)
	if err != nil {
		return errResult(fmt.Sprintf("compare functions: %s", err))
	}
	report.SuppressedPairs = suppressed
	report.Match = similarMatchNote
	if suppressed > 0 {
		report.Match += similarSuppressedNote
	}
	if report, err = pageDupGroups(report, groups); err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return dupXMLResult(xmlSimilarResponse{Report: report})
}

// loadSimilarFiles is loadDupFiles for the reports on similar functions: Go
// only, without generated files. mode names the focus in the language error.
func loadSimilarFiles(
	ctx context.Context, root, scope, mode string, input CodeHealthInput,
) (xmlExactDupReport, []compare.SnapshotFile, error) {
	if input.Language != "" && !strings.EqualFold(input.Language, similarLanguage) {
		return xmlExactDupReport{}, nil, fmt.Errorf("focus=%s supports only language=go, got %q", mode, input.Language)
	}
	input.Language = similarLanguage
	report, files, err := loadDupFiles(ctx, root, scope, input)
	if err != nil {
		return report, nil, err
	}
	files = slices.DeleteFunc(files, func(f compare.SnapshotFile) bool { return langutil.IsGeneratedFile(f.RelPath) })
	report.Files = len(files)
	return report, files, nil
}

// collectSimilar returns the pairs of rankSimilarPairs as report groups.
func collectSimilar(
	ctx context.Context, files []compare.SnapshotFile, all bool,
) (groups []xmlExactDupGroup, suppressed int, err error) {
	funcs, pairs, suppressed, err := rankSimilarPairs(ctx, files, all)
	if err != nil {
		return nil, 0, err
	}
	groups = make([]xmlExactDupGroup, len(pairs))
	for i, p := range pairs {
		a, b := funcs[p.a], funcs[p.b]
		groups[i] = xmlExactDupGroup{
			Lines:      min(countCodeLines(a.body), countCodeLines(b.body)),
			Similarity: p.percent,
			Symbols:    []xmlDupSymbol{a.decl, b.decl},
		}
	}
	return groups, suppressed, nil
}

// rankSimilarPairs returns the comparable functions, the similar pairs among
// them, best first, and the number of template pairs it left out. With all set
// it leaves out none.
func rankSimilarPairs(
	ctx context.Context, files []compare.SnapshotFile, all bool,
) (funcs []similarFunc, pairs []similarPair, suppressed int, err error) {
	funcs, err = loadSimilarFuncs(ctx, files)
	if err != nil {
		return nil, nil, 0, err
	}
	owners := runOwners(funcs)
	pairs, err = findSimilarPairs(ctx, funcs, owners)
	if err != nil {
		return nil, nil, 0, err
	}
	if !all {
		found := len(pairs)
		pairs = dropTemplatePairs(funcs, pairs, owners)
		suppressed = found - len(pairs)
	}
	slices.SortFunc(pairs, func(x, y similarPair) int {
		return cmp.Or(
			cmp.Compare(y.percent*y.shared, x.percent*x.shared),
			cmp.Compare(x.a, y.a),
			cmp.Compare(x.b, y.b),
		)
	})
	return funcs, pairs, suppressed, nil
}

// dropTemplatePairs removes, in place, the pairs that only show that both
// functions follow a template: each has a whole family of relatives in other
// files, and nearly all the code the two share is common to a family as well.
func dropTemplatePairs(funcs []similarFunc, pairs []similarPair, owners map[int][]int) []similarPair {
	relatives := make([]int, len(funcs))
	for _, p := range pairs {
		if funcs[p.a].decl.File != funcs[p.b].decl.File {
			relatives[p.a]++
			relatives[p.b]++
		}
	}
	return slices.DeleteFunc(pairs, func(p similarPair) bool {
		a, b := funcs[p.a], funcs[p.b]
		if a.decl.File == b.decl.File || p.percent == similarIdentical || p.shared >= similarLongRuns {
			return false
		}
		if min(relatives[p.a], relatives[p.b]) < similarFamilySize-1 {
			return false
		}
		return rareSharedRuns(a.shingles, b.shingles, owners)*similarRareShare < p.shared
	})
}

// rareSharedRuns counts the runs in both sorted sets that too few functions
// contain to be part of a template.
func rareSharedRuns(a, b []int, owners map[int][]int) int {
	rare := 0
	for _, id := range a {
		if len(owners[id]) >= similarFamilySize {
			continue
		}
		if _, ok := slices.BinarySearch(b, id); ok {
			rare++
		}
	}
	return rare
}

// loadSimilarFuncs returns the comparable functions in file order, keeping only
// the first of each set of exact copies.
func loadSimilarFuncs(ctx context.Context, files []compare.SnapshotFile) ([]similarFunc, error) {
	var funcs []similarFunc
	for _, f := range files {
		for _, sym := range f.Symbols {
			if isExactDupCandidate(sym, f.Language) {
				decl := xmlDupSymbol{Name: sym.Name, File: f.RelPath, Line: int(sym.StartLine), Kind: string(sym.Kind)}
				funcs = append(funcs, similarFunc{decl: decl, body: sym.Body})
			}
		}
	}
	slices.SortStableFunc(funcs, func(a, b similarFunc) int { return compareDupSymbols(a.decl, b.decl) })

	words := make(interner[string])
	runs := make(interner[[similarShingleTokens]int])
	seen := make(map[string]bool)
	var kept []similarFunc
	for _, fn := range funcs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text := maskDeclaredName(fn.body, fn.decl.Name)
		if seen[text] {
			continue
		}
		seen[text] = true
		fn.shingles = shingleIDs(goTokens(fn.body), words, runs)
		if len(fn.shingles) >= similarMinShingles {
			kept = append(kept, fn)
		}
	}
	return kept, nil
}

// goTokens returns the normalized tokens of one function declaration, or nil
// when it does not parse on its own.
func goTokens(body string) []string {
	src := []byte("package p\n" + body)
	fset := token.NewFileSet()
	file, err := goparser.ParseFile(fset, "", src, 0)
	if err != nil {
		return nil
	}
	local := localNames(file)
	var s scanner.Scanner
	// Scanning into the parsed file keeps positions equal to those in the AST.
	s.Init(fset.File(file.Pos()), src, nil, 0)
	var tokens []string
	for {
		pos, tok, lit := s.Scan()
		switch {
		case tok == token.EOF:
			return tokens
		case pos < file.Name.End(), tok == token.SEMICOLON, tok == token.COMMA:
			// The package clause is ours; the separators depend on line breaks.
		case local[pos]:
			tokens = append(tokens, similarLocal)
		case tok.IsLiteral(): // includes identifiers
			tokens = append(tokens, lit)
		default:
			tokens = append(tokens, tok.String())
		}
	}
}

// localNames returns the positions of the function's own name and of names the
// parser resolves to a declaration inside the function.
func localNames(file *ast.File) map[token.Pos]bool {
	local := make(map[token.Pos]bool)
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			local[n.Name.Pos()] = true
		case *ast.KeyValueExpr:
			// T{name: name}: the parser also resolves the key, but without
			// types it is most likely a struct field, so keep it.
			if key, ok := n.Key.(*ast.Ident); ok {
				local[key.Pos()] = false
			}
		case *ast.Ident:
			if _, decided := local[n.Pos()]; !decided {
				local[n.Pos()] = n.Obj != nil && n.Name != "_"
			}
		}
		return true
	})
	return local
}

// shingleIDs returns the sorted distinct ids of all token runs.
func shingleIDs(tokens []string, words interner[string], runs interner[[similarShingleTokens]int]) []int {
	var run [similarShingleTokens]int
	var ids []int
	for i, tok := range tokens {
		copy(run[:], run[1:])
		run[len(run)-1] = words.id(tok)
		if i >= len(run)-1 {
			ids = append(ids, runs.id(run))
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// runOwners maps each run id to the functions containing it, ascending.
func runOwners(funcs []similarFunc) map[int][]int {
	owners := make(map[int][]int)
	for i, fn := range funcs {
		for _, id := range fn.shingles {
			owners[id] = append(owners[id], i)
		}
	}
	return owners
}

// findSimilarPairs compares each function with its candidates only, so the work
// grows with the number of functions, not with the number of possible pairs.
func findSimilarPairs(ctx context.Context, funcs []similarFunc, owners map[int][]int) ([]similarPair, error) {
	var pairs []similarPair
	seen := make(map[similarPair]bool)
	for i, fn := range funcs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for _, j := range similarCandidates(i, fn.shingles, owners) {
			if i == j {
				continue
			}
			shared, percent := similarity(fn.shingles, funcs[j].shingles)
			// Either side can find the pair, so it may come up twice.
			pair := similarPair{a: min(i, j), b: max(i, j), shared: shared, percent: percent}
			if percent >= similarMinPercent && !seen[pair] {
				seen[pair] = true
				pairs = append(pairs, pair)
			}
		}
	}
	return pairs, nil
}

// similarCandidates returns the functions near self in the owner lists of its
// rarest shared runs. Rare runs are the ones that are not boilerplate.
func similarCandidates(self int, shingles []int, owners map[int][]int) []int {
	var shared []int
	for _, id := range shingles {
		if len(owners[id]) > 1 {
			shared = append(shared, id)
		}
	}
	slices.SortFunc(shared, func(a, b int) int {
		return cmp.Or(cmp.Compare(len(owners[a]), len(owners[b])), cmp.Compare(a, b))
	})
	var found []int
	for _, id := range shared[:min(len(shared), similarProbes)] {
		list := owners[id]
		at, _ := slices.BinarySearch(list, self)
		found = append(found, list[max(0, at-similarReach):min(len(list), at+similarReach+1)]...)
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// similarity counts the ids two sorted sets share and returns their Dice
// coefficient as a percentage, rounded down.
func similarity(a, b []int) (shared, percent int) {
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			shared++
			i++
			j++
		}
	}
	return shared, similarDiceScale * shared / (len(a) + len(b))
}
