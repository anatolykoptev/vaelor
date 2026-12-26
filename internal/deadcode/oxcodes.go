package deadcode

import (
	"cmp"
	"context"
	"errors"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

const (
	oxCodesScope      = "function_bodies"
	oxCodesMaxResults = 1 // HasStringRef only needs to know if at least one reference exists

	maxOxCodesCalls      = 50   // requests per analysis; each one walks the repo
	maxStringRefPasses   = 5    // sequential rounds, the first included, spent on truncated batches
	oxCodesParallelism   = 4    // max concurrent ox-codes requests
	maxBatchNames        = 100  // names per request
	maxBatchPatternBytes = 4096 // regex length per request
	maxBatchResults      = 1000 // matching lines per request
	patternSeparator     = "|"
)

// HasStringRef reports whether name appears as a whole identifier inside any
// function body (ox-codes scoped search). It is the single-name form of the
// second pass in Analyze, outside its call budget, so a caller that cares about
// one target can check it however long the dead list is. A non-nil error means
// the answer is unknown, not "false".
func HasStringRef(ctx context.Context, client *oxcodes.Client, root, language, name string) (bool, error) {
	resp, err := client.SearchScoped(ctx, oxcodes.ScopedSearchInput{
		Root:          root,
		Pattern:       identifierPattern(name),
		Scope:         oxCodesScope,
		Language:      language,
		IsRegex:       true,
		MaxResults:    oxCodesMaxResults,
		CaseSensitive: true,
	})
	if err != nil {
		return false, err
	}
	if resp == nil {
		return false, errors.New("ox-codes returned an empty response")
	}
	return resp.TotalMatches > 0, nil
}

// stringRefKey identifies one lookup. Equal names in different languages have
// separate answers.
type stringRefKey struct {
	language string
	name     string
}

// searchable reports whether ox-codes can answer the key: a scoped search needs
// a language, an empty name matches everything, and the pattern must fit a batch.
func (k stringRefKey) searchable() bool {
	return k.language != "" && k.name != "" && len(identifierPattern(k.name)) <= maxBatchPatternBytes
}

// filterByStringRefs removes from dead any symbol whose name appears inside
// function bodies according to ox-codes scoped search. This catches callbacks
// registered by name, reflection-based dispatch, and config-driven function
// references that tree-sitter call graph cannot see.
//
// An explicit language scopes every search; otherwise each symbol's own
// language does.
//
// Errors from ox-codes are logged as warnings and do not fail the analysis.
// Symbols without an answer (lookup error, truncated result, spent call budget,
// unknown language) stay in the list with StringRefVerified unset; the second
// return value counts them.
func filterByStringRefs(
	ctx context.Context,
	client *oxcodes.Client,
	root string,
	language string,
	dead []DeadSymbol,
) ([]DeadSymbol, int) {
	keyOf := func(sym DeadSymbol) stringRefKey {
		if language != "" {
			return stringRefKey{language: language, name: sym.Name}
		}
		return stringRefKey{language: sym.language, name: sym.Name}
	}

	keys := make(map[stringRefKey]bool, len(dead))
	for _, sym := range dead {
		if key := keyOf(sym); key.searchable() {
			keys[key] = true
		}
	}
	// Sorting groups languages and makes the batches independent of graph order.
	sorted := slices.SortedFunc(maps.Keys(keys), func(a, b stringRefKey) int {
		return cmp.Or(cmp.Compare(a.language, b.language), cmp.Compare(a.name, b.name))
	})
	referenced := lookupStringRefs(ctx, client, root, sorted)

	unverified := 0
	filtered := dead[:0]
	for _, sym := range dead {
		found, checked := referenced[keyOf(sym)]
		if found {
			continue
		}
		sym.StringRefVerified = checked
		if !checked {
			unverified++
		}
		filtered = append(filtered, sym)
	}
	return filtered, unverified
}

// lookupStringRefs answers pending, which is grouped by language, within
// maxOxCodesCalls requests. A key missing from the result has no answer.
//
// A truncated batch proves only the names it found. The others are asked again
// without those names, for at most maxStringRefPasses passes. Failed batches are
// not repeated.
func lookupStringRefs(ctx context.Context, client *oxcodes.Client, root string, pending []stringRefKey) map[stringRefKey]bool {
	referenced := make(map[stringRefKey]bool, len(pending))
	calls := maxOxCodesCalls
	for range maxStringRefPasses {
		if len(pending) == 0 || calls == 0 || ctx.Err() != nil {
			break
		}
		batches := batchStringRefs(pending)
		batches = batches[:min(len(batches), calls)]
		calls -= len(batches)

		answers := make([]batchAnswer, len(batches))
		var g errgroup.Group
		g.SetLimit(oxCodesParallelism)
		for i, batch := range batches {
			g.Go(func() error {
				answers[i] = searchBatch(ctx, client, root, batch)
				return nil
			})
		}
		_ = g.Wait() // searchBatch reports failures as incomplete answers

		pending = nil
		for i, batch := range batches {
			pending = append(pending, answers[i].record(batch, referenced)...)
		}
	}
	return referenced
}

// batchStringRefs splits keys into runs of one language that fit one request.
func batchStringRefs(keys []stringRefKey) [][]stringRefKey {
	var batches [][]stringRefKey
	size := 0
	for _, key := range keys {
		length := len(identifierPattern(key.name))
		last := len(batches) - 1
		if last >= 0 && batches[last][0].language == key.language &&
			len(batches[last]) < maxBatchNames &&
			size+len(patternSeparator)+length <= maxBatchPatternBytes {
			batches[last] = append(batches[last], key)
			size += len(patternSeparator) + length
			continue
		}
		batches = append(batches, []stringRefKey{key})
		size = length
	}
	return batches
}

// batchAnswer is the outcome of one batched search.
type batchAnswer struct {
	found    map[string]bool // names seen in the returned lines
	complete bool            // false when a name missing from found may still be referenced
}

// record stores what the answer proves about batch in referenced and returns the
// keys worth asking again: the open ones, if dropping the found names makes the
// next request smaller.
func (a batchAnswer) record(batch []stringRefKey, referenced map[stringRefKey]bool) []stringRefKey {
	var open []stringRefKey
	for _, key := range batch {
		if a.found[key.name] || a.complete {
			referenced[key] = a.found[key.name]
		} else {
			open = append(open, key)
		}
	}
	if len(open) == len(batch) {
		return nil
	}
	return open
}

// searchBatch asks for every name of a single-language batch in one request.
func searchBatch(ctx context.Context, client *oxcodes.Client, root string, batch []stringRefKey) batchAnswer {
	patterns := make([]string, len(batch))
	for i, key := range batch {
		patterns[i] = identifierPattern(key.name)
	}
	resp, err := client.SearchScoped(ctx, oxcodes.ScopedSearchInput{
		Root:          root,
		Pattern:       strings.Join(patterns, patternSeparator),
		Scope:         oxCodesScope,
		Language:      batch[0].language,
		IsRegex:       true,
		MaxResults:    maxBatchResults,
		CaseSensitive: true,
	})
	if err != nil {
		log.Printf("deadcode: ox-codes %s search for %d names: %v (skipping)", batch[0].language, len(batch), err)
		return batchAnswer{}
	}

	answer := batchAnswer{
		found:    make(map[string]bool),
		complete: !resp.Truncated && resp.TotalMatches <= len(resp.Matches),
	}
	for _, match := range resp.Matches {
		attributed := false
		for _, key := range batch {
			if containsIdentifier(match.Text, key.name) {
				answer.found[key.name] = true
				attributed = true
			}
		}
		// A line that names nothing (e.g. clipped text) hides whose hit it was.
		answer.complete = answer.complete && attributed
	}
	return answer
}

// identifierPattern is the regex for name as a whole identifier. \b goes only
// next to a word character: beside "?" or "$" it would demand the wrong thing.
func identifierPattern(name string) string {
	first, last := edgeRunes(name)
	pattern := regexp.QuoteMeta(name)
	if isWordRune(first) {
		pattern = `\b` + pattern
	}
	if isWordRune(last) {
		pattern += `\b`
	}
	return pattern
}

// containsIdentifier applies identifierPattern's rule to one line. It does not
// use regexp because Go's \b is ASCII-only, while ox-codes' is Unicode-aware.
func containsIdentifier(text, name string) bool {
	first, last := edgeRunes(name)
	for from := 0; ; {
		hit := strings.Index(text[from:], name)
		if hit < 0 {
			return false
		}
		start := from + hit
		_, prev := edgeRunes(text[:start])
		next, _ := edgeRunes(text[start+len(name):])
		joined := isWordRune(prev) && isWordRune(first) || isWordRune(last) && isWordRune(next)
		if !joined {
			return true
		}
		_, size := utf8.DecodeRuneInString(text[start:])
		from = start + size
	}
}

func edgeRunes(s string) (first, last rune) {
	first, _ = utf8.DecodeRuneInString(s)
	last, _ = utf8.DecodeLastRuneInString(s)
	return first, last
}

// isWordRune approximates \w of the Rust regex crate.
func isWordRune(r rune) bool {
	return unicode.In(r, unicode.L, unicode.M, unicode.Nd, unicode.Nl, unicode.Pc)
}
