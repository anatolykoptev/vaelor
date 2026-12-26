package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/compare"
	"github.com/anatolykoptev/vaelor/internal/deadcode"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/prompts"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type xmlDeadCodeResponse struct {
	XMLName  xml.Name    `xml:"response"`
	DeadCode xmlDeadCode `xml:"deadCode"`
}

type xmlDeadCode struct {
	Total      int             `xml:"total,attr"`
	Dead       int             `xml:"dead,attr"`
	Ratio      float64         `xml:"ratio,attr"`
	Tier       string          `xml:"tier,attr,omitempty"`
	Warming    string          `xml:"warming,attr,omitempty"`
	DeadStores int             `xml:"dataflowDeadStores,attr,omitempty"`
	UnusedVars int             `xml:"dataflowUnusedVars,attr,omitempty"`
	Unverified int             `xml:"stringRefUnverified,attr,omitempty"`
	Page       *xmlDeadPage    `xml:"page,omitempty"`
	Symbols    []xmlDeadSymbol `xml:"symbol"`
	Narrative  *xmlCDATA       `xml:"narrative,omitempty"`
}

// xmlDeadPage is present only when the reply is not the complete original list.
type xmlDeadPage struct {
	Offset     int    `xml:"offset,attr"`
	Returned   int    `xml:"returned,attr"`
	Omitted    int    `xml:"omitted,attr"`              // dead symbols not in this reply, on either side of the page
	NextOffset int    `xml:"nextOffset,attr,omitempty"` // absent on the last page
	Oversized  int    `xml:"oversized,attr,omitempty"`  // symbols skipped because one alone exceeds the budget
	Paths      string `xml:"paths,attr"`
	// NarrativeTruncated marks a narrative cut to deadCodeNarrativeMax bytes.
	NarrativeTruncated bool `xml:"narrativeTruncated,attr,omitempty"`
}

// deadCodeNarrativeMax bounds the narrative on a paged reply so the symbols
// keep most of the response budget.
const deadCodeNarrativeMax = mcpmeta.DefaultBudget / 4

type xmlDeadSymbol struct {
	Kind       string  `xml:"kind,attr"`
	Name       string  `xml:"name,attr"`
	File       string  `xml:"file,attr"`
	Package    string  `xml:"package,attr"`
	Line       int     `xml:"line,attr"`
	Lines      int     `xml:"lines,attr"`
	Exported   bool    `xml:"exported,attr,omitempty"`
	Confidence string  `xml:"confidence,attr"`
	CEScore    float32 `xml:"ceScore,attr,omitempty"` // CE dead-code probability [0..1]
	// StringRef is stringRefUnverified, or absent when the check found no reference.
	StringRef string `xml:"stringRef,attr,omitempty"`
}

// stringRefUnverified marks a symbol whose string-reference check has no answer,
// including when the ox-codes backend is disabled.
const stringRefUnverified = "unverified"

// deadCodeBuildFromRepo is the production seam for callgraph.BuildFromRepo;
// handler-level tests can override it to avoid heavy parsing.
var deadCodeBuildFromRepo = callgraph.BuildFromRepo

// DeadCodeInput is the input schema for the dead_code tool.
type DeadCodeInput struct {
	Repo            string `json:"repo" jsonschema:"Repository: GitHub slug (owner/repo), full GitHub URL, or absolute local host path"`
	Language        string `json:"language,omitempty" jsonschema:"Limit analysis to files of this language (e.g. go, python)"`
	IncludeExported bool   `json:"include_exported,omitempty" jsonschema:"Include exported/public functions (usually false positives, default: false)"`
	Focus           string `json:"focus,omitempty" jsonschema:"Optional focus area for the LLM narrative"`
	Offset          int    `json:"offset,omitempty" jsonschema:"Skip the first N dead symbols (for pagination). Pass nextOffset from the previous reply and keep the other arguments unchanged."`
}

func registerDeadCode(server *mcp.Server, cfg Config, deps analyze.Deps, store *codegraph.Store) {
	outputDir := cfg.OutputDir

	addTool(server, &mcp.Tool{
		Name: "dead_code",
		Description: "Detect functions and methods with zero incoming calls. " +
			"Filters out entry points (main, init), test functions, and exported symbols " +
			"to reduce false positives. Shows confidence levels: high (unexported), " +
			"medium (methods, may satisfy interfaces), low (exported). " +
			"When the repository has a code_graph snapshot, results are enriched with " +
			"CE dead-code probability scores (ceScore attribute, ceScore 0..1: higher = more likely genuine dead code). " +
			"stringRef=\"unverified\" marks a symbol not checked for references by name (callbacks, reflection); " +
			"confirm those before removal. " +
			"A list too large for one reply carries a page element with the omitted count; " +
			"call again with offset=nextOffset for more.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input DeadCodeInput) (*mcp.CallToolResult, error) {
		return handleDeadCode(ctx, input, deps, outputDir, store)
	})
}

func handleDeadCode(ctx context.Context, input DeadCodeInput, deps analyze.Deps, outputDir string, store *codegraph.Store) (*mcp.CallToolResult, error) {
	if input.Repo == "" {
		return errResult("repo is required"), nil
	}
	if input.Offset < 0 {
		return errResult("offset must be 0 or greater"), nil
	}

	root, cleanup, err := resolveRoot(ctx, input.Repo, "", deps)
	if err != nil {
		return errResult(fmt.Sprintf("resolve repo: %s", err)), nil
	}
	defer cleanup()

	cg, err := deadCodeBuildFromRepo(ctx, callgraph.TraceRepoInput{
		Root:     root,
		Focus:    input.Focus,
		Language: input.Language,
	})
	if err != nil {
		return errResult(fmt.Sprintf("build call graph: %s", err)), nil
	}

	result := deadcode.Analyze(cg, deadcode.Options{
		IncludeExported: input.IncludeExported,
		HookCallbacks:   cg.HookCallbacks,
		Relationships:   cg.TypeRels,
		OxCodes:         deps.OxCodes,
		Root:            root,
		Language:        input.Language,
		Ctx:             ctx,
	})

	// Convert dead symbols to XML structs.
	symbols := make([]xmlDeadSymbol, len(result.DeadSymbols))
	for i, s := range result.DeadSymbols {
		symbols[i] = xmlDeadSymbol{
			Kind:       s.Kind,
			Name:       s.Name,
			File:       s.File,
			Package:    s.Package,
			Line:       s.StartLine,
			Lines:      s.Lines,
			Exported:   s.Exported,
			Confidence: s.Confidence,
		}
		if !s.StringRefVerified {
			symbols[i].StringRef = stringRefUnverified
		}
	}

	// Enrich with pre-computed CE scores from AGE graph.
	if store != nil {
		repoKey := codegraph.GraphNameFor(root)
		for i := range symbols {
			if score, ok := store.LoadDeadCodeScore(ctx, repoKey, symbols[i].Name, symbols[i].File); ok {
				symbols[i].CEScore = score
			}
		}
	}
	sortDeadSymbols(symbols)

	// Dataflow analysis via ox-codes (non-fatal, 10s timeout, language-gated).
	var dfStats *compare.DataflowStats
	if deps.OxCodes != nil && input.Language != "" {
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		defer dcancel()
		dfStats = compare.GatherDataflow(dctx, deps.OxCodes, root, input.Language)
	}

	resp := xmlDeadCodeResponse{
		DeadCode: xmlDeadCode{
			Total:   result.TotalFunctions,
			Dead:    result.DeadCount,
			Ratio:   result.DeadRatio,
			Tier:    cg.Tier,
			Warming: warmingAttr(cg.Warm, cg.WarmCause),
			Symbols: symbols,

			Unverified: result.StringRefUnverified,
		},
	}
	if dfStats != nil {
		resp.DeadCode.DeadStores = dfStats.DeadStores
		resp.DeadCode.UnusedVars = dfStats.UnusedVars
	}

	// LLM narrative (optional, non-fatal). It covers the whole list, so only the
	// first page pays for it.
	var narrative string
	if result.DeadCount > 0 && input.Offset == 0 {
		prefix := "Repository dead code analysis:\n"
		if result.StringRefUnverified > 0 {
			prefix = fmt.Sprintf("%d listed symbols were not checked for string references; do not present the list as verified safe to remove.\n%s",
				result.StringRefUnverified, prefix)
		}
		if input.Focus != "" {
			prefix = fmt.Sprintf("Focus area: %s\n\n%s", input.Focus, prefix)
		}
		narrative = generateNarrative(ctx, deps.LLM, prompts.SystemPromptDeadCode, result, prefix)
		if narrative != "" {
			resp.DeadCode.Narrative = &xmlCDATA{Inner: wrapCDATA(narrative)}
		}
	}

	// Build hint: find the worst-offender file by dead-symbol count.
	worstFile, worstCount := deadCodeWorstFile(symbols)
	hint := mcpmeta.HintAfterDeadCode(worstFile, worstCount)
	env := mcpmeta.Envelope{Hint: hint}
	env = mcpmeta.WithFreshness(env, root, deps.IndexedSHA(ctx, codegraph.GraphNameFor(root)))
	recordEnvelope(ctx, env)
	resp, err = pageDeadCode(resp, narrative, root, input.Offset, xmlBodyBudget(ctx, mcpmeta.DefaultBudget))
	if err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err)), nil
	}
	return xmlMarshalResult(resp, "dead_code", outputDir), nil
}

// sortDeadSymbols puts CE-scored symbols first (highest score = most likely
// dead), then orders by location. The order is total, because each page is a
// separate call and offsets must address the same list.
func sortDeadSymbols(symbols []xmlDeadSymbol) {
	slices.SortStableFunc(symbols, func(a, b xmlDeadSymbol) int {
		return cmp.Or(
			cmp.Compare(b.CEScore, a.CEScore), // unscored is 0, so it sorts last
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.Line, b.Line),
			cmp.Compare(a.Name, b.Name),
			cmp.Compare(a.Kind, b.Kind),
			cmp.Compare(a.Lines, b.Lines),
		)
	})
}

// pageDeadCode returns resp unchanged when it is the first page and fits the
// response budget. Otherwise it keeps the whole symbols from offset that fit,
// with repo-relative paths and a bounded narrative, and describes the cut in
// the page element.
func pageDeadCode(resp xmlDeadCodeResponse, narrative, root string, offset, budget int) (xmlDeadCodeResponse, error) {
	all := resp.DeadCode.Symbols
	if offset == 0 {
		n, err := deadCodeFit(resp, all, budget)
		if err != nil || n == len(all) {
			return resp, err
		}
	}

	offset = min(offset, len(all))
	rest := all[offset:]
	root = strings.TrimSuffix(root, "/")
	for i := range rest {
		rest[i].File = strings.TrimPrefix(rest[i].File, root+"/")
		if rest[i].Package == root {
			rest[i].Package = "."
		}
		rest[i].Package = strings.TrimPrefix(rest[i].Package, root+"/")
	}

	// Measure with the widest values the page attributes can take.
	page := &xmlDeadPage{
		Offset: len(all), Returned: len(all), Omitted: len(all), NextOffset: len(all),
		Oversized: 1, Paths: "repo-relative",
	}
	if len(narrative) > deadCodeNarrativeMax {
		cut := deadCodeNarrativeMax
		for cut > 0 && !utf8.RuneStart(narrative[cut]) {
			cut--
		}
		// Break up CDATA terminators: escaping them would grow the text past its bound.
		clipped := strings.ReplaceAll(narrative[:cut], "]]>", "]] ")
		resp.DeadCode.Narrative = &xmlCDATA{Inner: wrapCDATA(clipped)}
		page.NarrativeTruncated = true
	}
	resp.DeadCode.Page = page
	n, err := deadCodeFit(resp, rest, budget)
	if err != nil {
		return resp, err
	}

	next := offset + n
	page.Oversized = 0
	if n == 0 && len(rest) > 0 {
		// Step over a symbol that cannot fit even alone, so paging always advances.
		page.Oversized = 1
		next++
	}
	page.Offset, page.Returned, page.Omitted = offset, n, len(all)-n
	page.NextOffset = 0
	if next < len(all) {
		page.NextOffset = next
	}
	resp.DeadCode.Symbols = rest[:n]
	return resp, nil
}

// deadCodeFit counts the leading symbols that fit the response budget next to
// the rest of resp. It stops at the first one that does not, so the work is
// bounded by the budget and not by the list.
func deadCodeFit(resp xmlDeadCodeResponse, symbols []xmlDeadSymbol, budget int) (int, error) {
	resp.DeadCode.Symbols = nil
	base, err := xml.Marshal(resp)
	if err != nil {
		return 0, err
	}
	size := len(xml.Header) + len(base)
	if size > budget && resp.DeadCode.Page != nil {
		return 0, fmt.Errorf("dead code metadata exceeds the response budget")
	}
	if size > budget && len(symbols) == 0 {
		return 0, fmt.Errorf("dead code summary exceeds the response budget")
	}
	start := xml.StartElement{Name: xml.Name{Local: "symbol"}}
	var buf bytes.Buffer
	for i := range symbols {
		buf.Reset()
		if err := xml.NewEncoder(&buf).EncodeElement(symbols[i], start); err != nil {
			return 0, err
		}
		if size += buf.Len(); size > budget {
			return i, nil
		}
	}
	return len(symbols), nil
}

// deadCodeWorstFile returns the file with the most dead symbols and its count.
// Returns ("", 0) when the symbols list is empty.
func deadCodeWorstFile(symbols []xmlDeadSymbol) (string, int) {
	counts := make(map[string]int, len(symbols))
	for _, s := range symbols {
		counts[s.File]++
	}
	var worst string
	var worstN int
	for f, n := range counts {
		if n > worstN || (n == worstN && f < worst) {
			worst = f
			worstN = n
		}
	}
	return worst, worstN
}
