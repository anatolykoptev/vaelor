package main

import (
	"context"
	"encoding/xml"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// SymbolSearchInput is the input schema for the symbol_search tool.
type SymbolSearchInput struct {
	// Repo is the GitHub repo slug (owner/repo) or local filesystem path.
	Repo string `json:"repo" jsonschema:"GitHub repo slug (owner/repo), full GitHub URL, or absolute local host path (e.g. /home/user/src/project)"`

	// Query is the symbol name or pattern to search for.
	Query string `json:"query,omitempty" jsonschema:"Symbol name, Receiver.Method, wildcard pattern (Auth* or *Handler), or words from the name (search scoped)"`

	// Symbol is an alias for Query — matches call_trace/impact_analysis naming.
	Symbol string `json:"symbol,omitempty" jsonschema:"Alias for query — symbol name or pattern (supports wildcards: Auth* or *Handler)"`

	// Kind filters by symbol kind: function, method, type, struct, interface, const, var.
	Kind string `json:"kind,omitempty" jsonschema:"Filter by kind: function | method | type | struct | interface | const | var (default: all)"`

	// Language filters to files of a specific language.
	Language string `json:"language,omitempty" jsonschema:"Limit search to files of this language (e.g. go, python)"`

	// IncludeBody includes the full function/type body in results.
	IncludeBody bool `json:"include_body,omitempty" jsonschema:"Include the full source body in results (default: false, only signatures)"`

	// Limit caps the number of results returned.
	Limit int `json:"limit,omitempty" jsonschema:"Maximum number of results to return. Default 100, max 500."`

	// Offset continues a name search from an earlier page.
	Offset int `json:"offset,omitempty" jsonschema:"Matches to skip: pass next_offset from the previous response to get the next page (name search only)"`

	// Pattern is an ast-grep structural pattern for shape-based search.
	// Required to run via ox-codes; mutually exclusive with name-based query
	// (Pattern wins when both are set). Requires Language.
	Pattern string `json:"pattern,omitempty" jsonschema:"ast-grep structural pattern (e.g. 'func $NAME($CTX context.Context, $$$) error' to find error-returning funcs taking context). Requires language. When set, name-based query is ignored."`
}

type xmlSymbolSearchResponse struct {
	XMLName xml.Name         `xml:"response"`
	Symbols xmlSymbolResults `xml:"symbols"`
}

type xmlSymbolResults struct {
	Query string `xml:"query,attr"`
	Count int    `xml:"count,attr"`
	// Total and NextOffset are set only when matches remain after this page.
	Total      int                `xml:"total,attr,omitempty"`
	NextOffset int                `xml:"next_offset,attr,omitempty"`
	Items      []xmlSymSearchItem `xml:"symbol"`
}

type xmlSymSearchItem struct {
	Kind       string    `xml:"kind,attr"`
	Name       string    `xml:"name,attr"`
	Receiver   string    `xml:"receiver,attr,omitempty"`
	File       string    `xml:"file,attr"`
	Line       uint32    `xml:"line,attr"`
	End        uint32    `xml:"end,attr"`
	Complexity int       `xml:"complexity,attr,omitempty"`
	Omitted    string    `xml:"omitted,attr,omitempty"`
	Signature  *xmlCDATA `xml:"signature,omitempty"`
	Doc        string    `xml:"doc,omitempty"`
	Body       *xmlCDATA `xml:"body,omitempty"`
}

// registerSymbolSearch registers the symbol_search MCP tool.
// Searches for symbols across a repository's AST index.
func registerSymbolSearch(server *mcp.Server, cfg Config, deps analyze.Deps, sem *SemanticDeps) {
	outputDir := cfg.OutputDir

	addTool(server, &mcp.Tool{
		Name: "symbol_search",
		Description: "Search for functions, types, methods, constants, or variables across a repository. " +
			"Uses tree-sitter AST parsing for accurate symbol extraction (no grep heuristics). " +
			"Supports Receiver.Method, words from the name ('search scoped'), wildcard patterns (Auth*, *Handler), kind filtering, and language filtering. " +
			"When next_offset is present, pass it as offset for the next page. " +
			"Set 'pattern' for shape-based ast-grep search (requires language) — finds symbols by code shape rather than name, e.g. 'func $N($$$) error' or 'class $C extends $B'. " +
			"Optionally returns full source bodies for matched symbols. " +
			"Falls back to semantic search when no AST matches found.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input SymbolSearchInput) (*mcp.CallToolResult, error) {
		// Allow "symbol" as alias for "query" — matches call_trace/impact_analysis naming.
		if input.Symbol != "" && input.Query == "" {
			input.Query = input.Symbol
		}

		if input.Repo == "" {
			return errResult("repo is required"), nil
		}

		// Shape-based search via ast-grep (ox-codes).
		if input.Pattern != "" {
			if input.Language == "" {
				return errResult("pattern requires language (ast-grep is per-language)"), nil
			}
			if deps.OxCodes == nil {
				return errResult("pattern requires ox-codes backend (OX_CODES_URL not configured)"), nil
			}
			return handleStructuralSymbolSearch(ctx, input, deps, outputDir)
		}

		if input.Query == "" && input.Kind != "" {
			input.Query = "*"
		}
		if input.Query == "" {
			return errResult("query (or symbol or pattern) is required"), nil
		}

		return handleNameSymbolSearch(ctx, input, deps, sem)
	})
}

// handleNameSymbolSearch answers a name query with one page of whole symbols
// that fits the response budget. It never spills to a file.
func handleNameSymbolSearch(ctx context.Context, input SymbolSearchInput, deps analyze.Deps, sem *SemanticDeps) (*mcp.CallToolResult, error) {
	root, cleanup, err := resolveRoot(ctx, input.Repo, "", deps)
	if err != nil {
		return errResult(fmt.Sprintf("resolve repo: %s", err)), nil
	}
	defer cleanup()

	offset := max(input.Offset, 0)
	page, err := analyze.SearchSymbolPage(ctx, analyze.SymbolSearchInput{
		Root:        root,
		Query:       input.Query,
		Kind:        parser.NodeKind(input.Kind),
		Language:    input.Language,
		IncludeBody: input.IncludeBody,
		Limit:       input.Limit,
		Offset:      offset,
	})
	if err != nil {
		return errResult(fmt.Sprintf("symbol search: %s", err)), nil
	}
	if page.Total == 0 {
		return symbolSearchNoMatch(ctx, input, root, deps, sem), nil
	}
	if len(page.Symbols) == 0 {
		return textResult(fmt.Sprintf("No more symbols matching %q: offset %d, total %d.", input.Query, offset, page.Total)), nil
	}

	// Exactly 1 result → suggest understand on that symbol.
	var firstSym string
	if page.Total == 1 {
		firstSym = compactTraceName(page.Symbols[0].Receiver, page.Symbols[0].Name)
	}
	env := mcpmeta.Envelope{Hint: mcpmeta.HintAfterCodeSearch(input.Query, page.Total, firstSym)}
	recordEnvelope(ctx, mcpmeta.WithFreshness(env, root, deps.IndexedSHA(ctx, codegraph.GraphNameFor(root))))

	// addTool appends the provenance footer after the body: reserve its size.
	footer := envelopeSnapshot(ctx)
	footer.DurationMS = math.MaxInt64
	budget := mcpmeta.DefaultBudget - len(appendMetaFooter("", footer))
	body := formatSymbolSearchPage(input.Query, page, offset, root, budget)
	if len(body) > budget {
		return errResult("symbol query or declaration is too large to fit in one page"), nil
	}
	return textResult(body), nil
}

// symbolSearchNoMatch reports zero matches, with semantic suggestions if any.
func symbolSearchNoMatch(ctx context.Context, input SymbolSearchInput, root string, deps analyze.Deps, sem *SemanticDeps) *mcp.CallToolResult {
	hint := indexedPathsHint()
	suggestions := semanticSuggest(ctx, sem, root, input.Query, input.Language)
	if suggestions == "" {
		return textResult(fmt.Sprintf("No symbols found matching %q.\n\n%s", input.Query, hint))
	}
	recordEnvelope(ctx, mcpmeta.WithFreshness(mcpmeta.Envelope{},
		root, deps.IndexedSHA(ctx, codegraph.GraphNameFor(root))))
	return textResult(formatSymbolSearchNoMatch(input.Query, suggestions) + "\n\n" + hint)
}

// formatSymbolSearchPage renders as many whole symbols as fit budget. When
// matches remain, total and next_offset tell the caller how to continue.
func formatSymbolSearchPage(query string, page analyze.SymbolSearchPage, offset int, root string, budget int) string {
	render := func(items []xmlSymSearchItem) string {
		results := xmlSymbolResults{Query: query, Count: len(items), Items: items}
		if next := offset + len(items); next < page.Total {
			results.Total, results.NextOffset = page.Total, next
		}
		return marshalSymbolSearch(results)
	}

	items := symbolSearchItems(page.Symbols, root)
	// A page only needs to shorten its first symbol. Leave later oversized
	// declarations for their own page, without marshaling every source body.
	trimSymbolItem(&items[0], func() bool { return len(render(items[:1])) <= budget })
	upper := 1
	for upper < len(items) && len(render(items[:upper])) <= budget {
		upper = min(upper*2, len(items))
	}
	fitting := sort.Search(upper, func(i int) bool { return len(render(items[:i+1])) > budget })
	return render(items[:max(fitting, 1)])
}

// trimSymbolItem drops whole fields from a symbol too large for a page of its
// own and names them in omitted. File, line and end still locate the source.
func trimSymbolItem(item *xmlSymSearchItem, fits func() bool) {
	for _, field := range []struct {
		name    string
		present bool
		drop    func()
	}{
		{"body", item.Body != nil, func() { item.Body = nil }},
		{"doc", item.Doc != "", func() { item.Doc = "" }},
		{"signature", item.Signature != nil, func() { item.Signature = nil }},
	} {
		if fits() {
			return
		}
		if field.present {
			field.drop()
			item.Omitted = strings.TrimSpace(item.Omitted + " " + field.name)
		}
	}
}

// formatSymbolSearchXML formats matched symbols as XML output.
func formatSymbolSearchXML(query string, symbols []*parser.Symbol, root string) string {
	return marshalSymbolSearch(xmlSymbolResults{
		Query: query,
		Count: len(symbols),
		Items: symbolSearchItems(symbols, root),
	})
}

func marshalSymbolSearch(results xmlSymbolResults) string {
	return marshalXMLDocument(xmlSymbolSearchResponse{Symbols: results})
}

// symbolSearchItems converts symbols to XML items with paths relative to root.
func symbolSearchItems(symbols []*parser.Symbol, root string) []xmlSymSearchItem {
	items := make([]xmlSymSearchItem, len(symbols))
	for i, sym := range symbols {
		file := sym.File
		if rel, err := filepath.Rel(root, file); err == nil && !strings.HasPrefix(rel, "..") {
			file = rel
		}
		item := xmlSymSearchItem{
			Kind:       string(sym.Kind),
			Name:       sym.Name,
			Receiver:   sym.Receiver,
			File:       file,
			Line:       sym.StartLine,
			End:        sym.EndLine,
			Complexity: sym.Complexity,
			Doc:        sym.DocComment,
		}
		if sym.Signature != "" {
			item.Signature = &xmlCDATA{Inner: wrapCDATA(sym.Signature)}
		}
		if sym.Body != "" {
			item.Body = &xmlCDATA{Inner: wrapCDATA(sym.Body)}
		}
		items[i] = item
	}
	return items
}
