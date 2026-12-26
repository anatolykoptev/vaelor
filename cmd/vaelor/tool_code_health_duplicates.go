package main

import (
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/anatolykoptev/vaelor/internal/compare"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/parser"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// exactDupFocus selects the exact duplicate report; "duplicates:<path>"
	// limits it to one directory or file.
	exactDupFocus = "duplicates"

	// exactDupMinCodeLines is the signature plus three lines of code. Anything
	// shorter is a getter or a thin wrapper, which is noise in this report.
	exactDupMinCodeLines = 4

	// exactDupMaxShownCopies keeps one widely copied function from using up the
	// whole response.
	exactDupMaxShownCopies = 10

	// exactDupReserve is the part of the response budget kept for the envelope
	// around the groups and the provenance footer addTool appends.
	exactDupReserve = 2048

	// exactDupNameMask replaces the declared name. It cannot occur in source.
	exactDupNameMask = "\x00"

	exactDupMatchNote = "Same language and identical source text (signature, body, literals, comments, whitespace); " +
		"only the declared name may differ, and only when it is not used again inside the function. " +
		"Identifiers are not resolved. Tests, vendored code and functions under 4 code lines are skipped."
)

type xmlExactDupResponse struct {
	XMLName xml.Name          `xml:"response"`
	Report  xmlExactDupReport `xml:"duplicates"`
}

type xmlExactDupReport struct {
	Offset          int                `xml:"offset,attr,omitempty"`
	NextOffset      int                `xml:"next_offset,attr,omitempty"`
	Oversized       int                `xml:"oversized,attr,omitempty"`
	Repo            string             `xml:"repo,attr"`
	Partial         bool               `xml:"partial,attr,omitempty"`
	Language        string             `xml:"language,attr,omitempty"`
	Files           int                `xml:"files,attr"`
	TotalGroups     int                `xml:"total_groups,attr"`
	OmittedGroups   int                `xml:"omitted_groups,attr"`
	SuppressedPairs int                `xml:"suppressed_pairs,attr,omitempty"` // focus=similar only, not in TotalGroups
	Match           string             `xml:"match"`
	Groups          []xmlExactDupGroup `xml:"group"`
}

type xmlExactDupGroup struct {
	XMLName       xml.Name       `xml:"group"`
	Lines         int            `xml:"lines,attr"`
	Similarity    int            `xml:"similarity_pct,attr,omitempty"` // focus=similar only
	Copies        int            `xml:"copies,attr,omitempty"`         // focus=duplicates only
	OmittedCopies int            `xml:"omitted_copies,attr,omitempty"`
	Symbols       []xmlDupSymbol `xml:"function"`
}

// exactDupKey groups functions by their full text, so the map lookup itself
// verifies equality; a hash collision cannot join two different functions.
type exactDupKey struct {
	language string
	text     string
}

// dupFocusResult handles focus=duplicates, families, priorities, similar and similar_all,
// the only modes that accept an offset. It returns nil when the request is for another mode.
func dupFocusResult(ctx context.Context, root string, input CodeHealthInput) *mcp.CallToolResult {
	mode, scope, _ := strings.Cut(input.Focus, ":")
	report, ok := map[string]func(context.Context, string, string, CodeHealthInput) *mcp.CallToolResult{
		exactDupFocus:   exactDuplicatesResult,
		familiesFocus:   similarFamiliesResult,
		prioritiesFocus: similarPrioritiesResult,
		similarFocus:    similarFunctionsResult,
		similarAllFocus: similarFunctionsResult,
	}[mode]
	switch {
	case !ok && input.Offset != 0:
		return errResult("offset requires focus=priorities, focus=families, focus=duplicates, focus=similar or focus=similar_all")
	case !ok:
		return nil
	case input.Offset < 0:
		return errResult("offset must be nonnegative")
	case input.Format == healthFormatSARIF:
		return errResult("format=sarif is not supported with focus=" + mode)
	}
	return report(ctx, root, scope, input)
}

// exactDuplicatesResult parses the requested files and reports exact duplicate
// functions. It uses no database or embeddings and writes nothing to disk.
func exactDuplicatesResult(ctx context.Context, root, scope string, input CodeHealthInput) *mcp.CallToolResult {
	report, files, err := loadDupFiles(ctx, root, scope, input)
	if err != nil {
		return errResult(err.Error())
	}
	report.Match = exactDupMatchNote
	if report, err = pageDupGroups(report, collectExactDups(files)); err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return dupXMLResult(xmlExactDupResponse{Report: report})
}

// loadDupFiles parses the non-test files in scope and returns them with a report
// that describes the scan.
func loadDupFiles(
	ctx context.Context, root, scope string, input CodeHealthInput,
) (xmlExactDupReport, []compare.SnapshotFile, error) {
	prefix := normalizePathPrefix(strings.TrimSpace(scope))
	snap, err := compare.BuildSnapshot(ctx, root, compare.SnapshotOpts{
		Focus:    strings.TrimSuffix(prefix, "/"),
		Language: input.Language,
	})
	if err != nil {
		return xmlExactDupReport{}, nil, fmt.Errorf("snapshot: %w", err)
	}
	reportSnapshotPartial(root, snap)

	files := exactDupFiles(snap.Files, prefix)
	if len(files) == 0 {
		return xmlExactDupReport{}, nil,
			fmt.Errorf("no non-test source files found for path %q, language %q", scope, input.Language)
	}
	return xmlExactDupReport{
		Offset:   input.Offset,
		Repo:     snap.Name,
		Partial:  snap.Partial,
		Language: snap.Language,
		Files:    len(files),
	}, files, nil
}

// exactDupFiles keeps non-test files under prefix. The snapshot focus alone is
// a plain string prefix (internal/auth also matches internal/authz) and falls
// back to a content search when no path matches.
func exactDupFiles(files []compare.SnapshotFile, prefix string) []compare.SnapshotFile {
	var kept []compare.SnapshotFile
	for _, f := range files {
		// The leading slash lets a top-level tests/ directory match.
		if isTestFilePath("/" + f.RelPath) {
			continue
		}
		if prefix == "" || pathHasPrefix(f.RelPath, prefix) {
			kept = append(kept, f)
		}
	}
	return kept
}

// collectExactDups returns every duplicate group, largest saving first.
func collectExactDups(files []compare.SnapshotFile) []xmlExactDupGroup {
	byText := make(map[exactDupKey][]xmlDupSymbol)
	for _, f := range files {
		// A parser query can capture one declaration twice, for example as a
		// function and as a method. Only the first capture counts.
		seen := make(map[xmlDupSymbol]bool)
		for _, sym := range f.Symbols {
			decl := xmlDupSymbol{Name: sym.Name, File: f.RelPath, Line: int(sym.StartLine)}
			if seen[decl] || !isExactDupCandidate(sym, f.Language) {
				continue
			}
			seen[decl] = true
			key := exactDupKey{language: f.Language, text: maskDeclaredName(sym.Body, sym.Name)}
			decl.Kind = string(sym.Kind)
			byText[key] = append(byText[key], decl)
		}
	}

	var groups []xmlExactDupGroup
	for key, symbols := range byText {
		if len(symbols) < 2 { //nolint:mnd // a duplicate needs a pair
			continue
		}
		slices.SortFunc(symbols, compareDupSymbols)
		groups = append(groups, xmlExactDupGroup{
			Lines: countCodeLines(key.text), Copies: len(symbols), Symbols: symbols,
		})
	}
	slices.SortFunc(groups, func(a, b xmlExactDupGroup) int {
		return cmp.Or(
			cmp.Compare(b.Lines*(b.Copies-1), a.Lines*(a.Copies-1)),
			compareDupSymbols(a.Symbols[0], b.Symbols[0]),
		)
	})
	return groups
}

func compareDupSymbols(a, b xmlDupSymbol) int {
	return cmp.Or(cmp.Compare(a.File, b.File), cmp.Compare(a.Line, b.Line), cmp.Compare(a.Name, b.Name))
}

// isExactDupCandidate reports whether sym is a function with an implementation
// long enough to be worth reporting.
func isExactDupCandidate(sym *parser.Symbol, language string) bool {
	if sym.Kind != parser.KindFunction && sym.Kind != parser.KindMethod {
		return false
	}
	// Without a block this is an interface method, prototype or overload.
	if isBracedLanguage(language) && !strings.Contains(sym.Body, "{") {
		return false
	}
	return countCodeLines(sym.Body) >= exactDupMinCodeLines
}

// countCodeLines counts lines with at least one letter or digit, which leaves
// out blank lines, lone braces and line comments.
func countCodeLines(text string) int {
	n := 0
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "//") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.ContainsFunc(line, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
			n++
		}
	}
	return n
}

// maskDeclaredName hides the declared name so renamed copies compare equal.
// Parser symbols include their declaration, so a name used exactly once is the
// declaration. A name used again (recursion, a literal, a receiver) is kept:
// masking it could equate functions that behave differently.
func maskDeclaredName(body, name string) string {
	pattern, err := regexp.Compile(`\b` + regexp.QuoteMeta(name) + `\b`)
	if err != nil { // a name from a file that is not valid UTF-8
		return body
	}
	uses := pattern.FindAllStringIndex(body, 2)
	if len(uses) != 1 {
		return body
	}
	return body[:uses[0][0]] + exactDupNameMask + body[uses[0][1]:]
}

// pageDupGroups adds groups in rank order while they fit the response budget
// and counts the rest as omitted.
func pageDupGroups(report xmlExactDupReport, groups []xmlExactDupGroup) (xmlExactDupReport, error) {
	remaining := mcpmeta.DefaultBudget - exactDupReserve
	report.Offset = min(report.Offset, len(groups))
	for _, g := range groups[report.Offset:] {
		if g.Copies > exactDupMaxShownCopies {
			g.Symbols = g.Symbols[:exactDupMaxShownCopies]
			g.OmittedCopies = g.Copies - exactDupMaxShownCopies
		}
		data, err := xml.Marshal(g)
		if err != nil {
			return report, err
		}
		if len(data) > remaining {
			// Keep pages contiguous. Skip only a group too large for an empty page.
			if len(report.Groups) == 0 {
				report.Oversized = 1
			}
			break
		}
		remaining -= len(data)
		report.Groups = append(report.Groups, g)
	}
	if next := report.Offset + len(report.Groups) + report.Oversized; next < len(groups) {
		report.NextOffset = next
	}
	report.TotalGroups = len(groups)
	report.OmittedGroups = len(groups) - len(report.Groups)
	return report, nil
}

// dupXMLResult renders a response that pageDupGroups already fitted to the budget.
func dupXMLResult(response any) *mcp.CallToolResult {
	data, err := xml.Marshal(response)
	if err != nil {
		return errResult(fmt.Sprintf("marshal: %s", err))
	}
	return textResult(xml.Header + string(data))
}
