package main

import (
	"context"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/anatolykoptev/vaelor/internal/review"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// reviewDeltaBuildFromRepo is the production seam for callgraph.BuildFromRepo;
// handler-level tests can override it to avoid heavy parsing.
var reviewDeltaBuildFromRepo = callgraph.BuildFromRepo

type ReviewDeltaInput struct {
	Repo            string `json:"repo" jsonschema:"Repository: GitHub slug (owner/repo), full URL, or absolute local host path"`
	Base            string `json:"base,omitempty" jsonschema:"Base ref to diff against (commit SHA, branch, tag, HEAD~N). Default: HEAD~1"`
	Head            string `json:"head,omitempty" jsonschema:"Head ref for the diff (commit SHA, branch, tag). Default: HEAD. The DIFF is computed base..head; when head differs from the current checkout, impacted-symbol analysis runs against an isolated worktree at head so it reflects head tree (falls back to the working tree with a note if the worktree cannot be created)."`
	Depth           int    `json:"depth,omitempty" jsonschema:"Impact traversal depth (default 2, max 5)"`
	Language        string `json:"language,omitempty" jsonschema:"Limit to files of this language (e.g. go, python)"`
	ExcludeSnippets bool   `json:"exclude_snippets,omitempty" jsonschema:"Set true to omit source code snippets (included by default)"`
	FullImpact      bool   `json:"full_impact,omitempty" jsonschema:"Set true to return the COMPLETE impacted_symbols list, uncapped. Default caps to the top maxReviewImpacted entries (ranked by impact distance ascending, then confidence descending) and marks the response truncated=true with the true total when more exist."`
	OxRedReport     string `json:"oxred_report,omitempty" jsonschema:"Optional OxRed JSON report as inline text (not a path), max 4 MiB, for the same local checkout and commits. Shown as unverified in a separate oxred section; a stale or malformed report is marked unavailable. No tests are run."`
}

const (
	deltaToolName      = "review_delta"
	oxRedSourceLocal   = "local"
	defaultReviewDepth = 2
	maxReviewDepth     = 5
	maxReviewImpacted  = 50 // default cap on impacted_symbols entries (see capImpactedSymbols)

	// Limits of the condensed renderings (see renderDelta).
	condensedReviewImpacted = 10
	maxCondensedTexts       = 3
	maxCondensedTextRunes   = 160
)

func registerReviewDelta(server *mcp.Server, cfg Config, deps analyze.Deps, graphStore *codegraph.Store) {
	addTool(server, &mcp.Tool{
		Name: deltaToolName,
		Description: "Analyze changes between two git refs and compute differential impact. " +
			"Returns changed files, changed symbols, impacted downstream symbols, " +
			"untested changes, and risk guidance. " +
			"Use suggest_reviewers to rank reviewers for changed files. " +
			"Ideal for pre-merge review: shows blast radius of a branch's changes. " +
			"Set head= to shape the DIFF as base..head; when head differs from the " +
			"current checkout, impacted-symbol analysis runs against an isolated " +
			"worktree at head so it reflects head's tree (falls back to the working " +
			"tree with a note if the worktree can't be created). " +
			"impacted_symbols is capped to the top " + fmt.Sprint(maxReviewImpacted) +
			" entries by default (ranked by impact distance then confidence); " +
			"set full_impact=true for the complete list. " +
			"Pass oxred_report= (inline JSON) to show an existing OxRed run's test " +
			"evidence next to the static review; no tests are run.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input ReviewDeltaInput) (*mcp.CallToolResult, error) {
		return handleReviewDelta(ctx, input, deps, graphStore, cfg.OutputDir)
	})
}

type xmlDeltaResponse struct {
	XMLName xml.Name `xml:"response"`
	Tool    string   `xml:"tool,attr"`
	Tier    string   `xml:"tier,attr,omitempty"`

	// Summary is set only when sections were dropped to fit the budget.
	Summary *xmlDeltaSummary `xml:"summary,omitempty"`

	ChangedFiles   []xmlChangedFile   `xml:"changed_files>file"`
	ChangedSymbols []xmlChangedSymbol `xml:"changed_symbols>symbol"`
	// Untested and Risk are emitted BEFORE impacted_symbols: they are the
	// most decision-relevant sections and the smallest, so if a response is
	// truncated the budget is spent on them rather than on the least
	// discriminating section (#765).
	Untested []string `xml:"untested>symbol,omitempty"`
	Risk     xmlRisk  `xml:"risk"`
	// OxRed is set only by review_delta, when the caller supplied a report.
	OxRed *xmlOxRed `xml:"oxred,omitempty"`
	// ImpactedSymbols is deliberately the last large section: it is the most
	// numerous and least discriminating, so a mid-response truncation drops
	// its tail instead of evicting untested/risk.
	ImpactedSymbols xmlImpactedList    `xml:"impacted_symbols"`
	Snippets        []xmlSnippet       `xml:"snippets>snippet,omitempty"`
	Quality         *xmlQualitySignals `xml:"quality,omitempty"`
	Warnings        *xmlWarnings       `xml:"warnings,omitempty"`
	// Verdict is populated only by review_pr (via deriveVerdict); review_delta
	// leaves it nil so omitempty suppresses the element for that tool.
	Verdict *xmlVerdict `xml:"verdict,omitempty"`
}

// xmlDeltaSummary carries the true counts behind a condensed review.
type xmlDeltaSummary struct {
	Files     int `xml:"files,attr"`
	Added     int `xml:"symbols_added,attr"`
	Modified  int `xml:"symbols_modified,attr"`
	Removed   int `xml:"symbols_removed,attr"`
	Impacted  int `xml:"impacted,attr"`
	Untested  int `xml:"untested,attr"`
	Snippets  int `xml:"snippets,attr"`
	RiskFlags int `xml:"risk_flags,attr"`
}

type xmlWarnings struct {
	Items []string `xml:"warning"`
}

type xmlChangedFile struct {
	Path    string `xml:"path,attr"`
	Added   int    `xml:"added,attr"`
	Removed int    `xml:"removed,attr"`
}

type xmlChangedSymbol struct {
	Name          string       `xml:"name,attr"`
	Kind          string       `xml:"kind,attr"`
	File          string       `xml:"file,attr"`
	ChangeType    string       `xml:"change,attr"`
	Flag          *xmlFlagHint `xml:"flag,omitempty"`
	DeadCodeScore float32      `xml:"deadCodeScore,attr,omitempty"`
	DeadCodeNote  string       `xml:"deadCodeNote,attr,omitempty"`
}

type xmlImpacted struct {
	Name       string  `xml:"name,attr"`
	File       string  `xml:"file,attr"`
	Distance   int     `xml:"distance,attr"`
	ChangedBy  string  `xml:"changed_by,attr"`
	Confidence float64 `xml:"confidence,attr"`
}

// xmlImpactedList wraps the impacted_symbols entries with an explicit count so
// a capped default can never be mistaken for a complete list. Total is the
// true number of impacted symbols the analysis found; Shown is how many are
// serialized below; Truncated is set only when Shown < Total. See
// capImpactedSymbols for how the default cap is applied.
type xmlImpactedList struct {
	Total     int           `xml:"total,attr"`
	Shown     int           `xml:"shown,attr"`
	Truncated bool          `xml:"truncated,attr,omitempty"`
	Symbols   []xmlImpacted `xml:"symbol"`
}

type xmlRisk struct {
	Level       string   `xml:"level,attr"`
	Score       float64  `xml:"score,attr"`
	Flags       []string `xml:"flag,omitempty"`
	Suggestions []string `xml:"suggestion,omitempty"`
}

type xmlSnippet struct {
	File   string   `xml:"file,attr"`
	Symbol string   `xml:"symbol,attr"`
	Start  int      `xml:"start,attr"`
	End    int      `xml:"end,attr"`
	Code   xmlCDATA `xml:"code"`
}

func handleReviewDelta(ctx context.Context, input ReviewDeltaInput, deps analyze.Deps, graphStore *codegraph.Store, outputDir string) (*mcp.CallToolResult, error) {
	return runReviewDelta(ctx, input, deps, graphStore, outputDir, deltaMCP)
}

type deltaMode uint8

const (
	deltaMCP deltaMode = iota
	deltaCLI
	deltaOxRedCLI
)

// A one-shot CLI request builds synchronously and keeps dependency metadata
// local. MCP retains its background graph gate and can only import reports.
func runReviewDelta(ctx context.Context, input ReviewDeltaInput, deps analyze.Deps, graphStore *codegraph.Store, outputDir string, mode deltaMode) (*mcp.CallToolResult, error) {
	localOnly := mode != deltaMCP || ingest.LiveWorktree()
	if localOnly {
		outputDir = ""
		if !filepath.IsAbs(input.Repo) {
			return errResult("review_delta requires a local absolute path in live mode"), nil
		}
	}
	if input.Repo == "" {
		return errResult("repo is required"), nil
	}

	root, cleanup, err := resolveRoot(ctx, input.Repo, "", deps)
	if err != nil {
		return errResult(fmt.Sprintf("resolve repo: %s", err)), nil
	}
	defer cleanup()

	input, oxred, err := prepareDeltaRange(ctx, input, root, deps.PathMappings, mode, localOnly)
	if err != nil {
		return errResult(err.Error()), nil
	}

	depth := input.Depth
	if depth <= 0 {
		depth = defaultReviewDepth
	}
	depth = min(depth, maxReviewDepth)

	analysisRoot, fallbackNote, cleanupAnalysis := deltaAnalysisRoot(ctx, root, input.Head)
	defer cleanupAnalysis()

	if mode == deltaMCP {
		if status := gateDeltaCallGraph(deltaToolName, input.Repo, root, analysisRoot, input.Language); status != nil {
			return status, nil
		}
	}

	// Without a tree at head on disk, head line numbers would cut the wrong code.
	includeSnippets := !input.ExcludeSnippets && fallbackNote == ""
	result, err := review.DeltaReview(ctx, review.DeltaInput{
		Root:             root,
		AnalysisRoot:     analysisRoot,
		TempAnalysisRoot: analysisRoot != root,
		Base:             input.Base,
		Head:             input.Head,
		Depth:            depth,
		Language:         input.Language,
		IncludeSnippets:  includeSnippets,
		OxCodes:          deps.OxCodes,
		PathRewrite:      makePathRewrite(deps.PathMappings),
		BuildCallGraph:   reviewDeltaBuildFromRepo,
		Executions:       oxred.executions(),
		ExecutionGaps:    oxred.executionGaps(),
	})
	if err != nil {
		return errResult(fmt.Sprintf("delta review: %s", err)), nil
	}

	// Policy files and quality probes must see the same revision as the graph.
	findings := applyPolicy(ctx, analysisRoot, result)
	for _, f := range findings {
		result.Risk.Flags = append(result.Risk.Flags, fmt.Sprintf("policy:%s %s:%d %s", f.Rule, f.Path, f.Line, f.Message))
	}

	annotateDeltaRemovals(ctx, root, graphStore, result)

	resp := buildDeltaXML(result)
	resp.Quality = collectQualitySignals(ctx, analysisRoot, input.Language, deps.OxCodes, localOnly)
	oxred.linkExecutions(result.ExecutionMatches)
	resp.OxRed = oxred

	// Compact-by-default: cap impacted_symbols to the top maxReviewImpacted
	// entries (ranked, not a source-order prefix) unless the caller explicitly
	// asked for the full list. This is the primary size lever — a large multi-
	// day delta's response is dominated by hundreds of impacted_symbols
	// entries, not by risk/summary data (#391).
	resp.ImpactedSymbols = capImpactedSymbols(resp.ImpactedSymbols.Symbols, maxReviewImpacted, input.FullImpact)

	// When head differed from the checkout AND we could not build a worktree
	// at head, impacted symbols reflect the live working tree (not head's).
	// Surface that honestly so an agent never mistakes the blast radius for
	// head's tree. When the worktree succeeded (or head equals the checkout,
	// or head was unset), no note is needed — the impact stage already
	// reflects head's tree.
	if fallbackNote != "" {
		if resp.Warnings == nil {
			resp.Warnings = &xmlWarnings{}
		}
		resp.Warnings.Items = append(resp.Warnings.Items, fallbackNote)
	}

	return textResult(renderDelta(resp, outputDir)), nil
}

func prepareDeltaRange(ctx context.Context, input ReviewDeltaInput, root string, mappings []analyze.PathMapping, mode deltaMode, localOnly bool) (ReviewDeltaInput, *xmlOxRed, error) {
	var err error
	// Must precede every use of input.Base and input.Head: it pins them.
	input, oxred := adaptOxRedReport(ctx, input, root, mappings)
	if mode == deltaOxRedCLI && oxred != nil && oxred.Status == "available" {
		oxred.Source, oxred.Trust = oxRedSourceLocal, "process"
	}
	// Never fetch missing refs as a side effect of a local review.
	if input.Head == "" {
		input.Head = "HEAD"
	}
	if localOnly {
		input.Head, err = localCommit(ctx, root, input.Head)
		if err != nil {
			return input, nil, fmt.Errorf("resolve local head: %w", err)
		}
	}

	return input, oxred, nil
}

// Compare refs in the original checkout, but walk the tree at head for
// impact. If checkout fails, keep the static diff and report the fallback.
func deltaAnalysisRoot(ctx context.Context, root, head string) (string, string, func()) {
	noop := func() {}
	if head == "" {
		head = "HEAD"
	}
	wt, ok, note := tryHeadWorktree(ctx, root, head)
	if !ok {
		return root, note, noop
	}
	return wt.Path, "", func() { wt.Cleanup() }
}

func annotateDeltaRemovals(ctx context.Context, root string, graphStore *codegraph.Store, result *review.DeltaResult) {
	if graphStore == nil {
		return
	}
	for i := range result.ChangedSymbols {
		s := &result.ChangedSymbols[i]
		if s.ChangeType != review.ChangeRemoved || s.Symbol == nil {
			continue
		}
		// The graph stores repo-relative files.
		score, ok := graphStore.LoadDeadCodeScore(ctx, root, s.Symbol.Name, s.FileDiff.Path)
		if ok && score > 0.25 {
			s.DeadCodeScore = score
			s.DeadCodeNote = fmt.Sprintf("CE dead-code probability %.0f%%", float64(score)*100)
		}
	}
}

// renderDelta fits the review into the response budget. Each rung is a complete
// XML document that drops the least decision-relevant sections first and states
// the true counts in <summary>; a condensed review is saved in full to
// outputDir, with a read_output pointer after the document.
func renderDelta(resp xmlDeltaResponse, outputDir string) string {
	summary := summarizeDelta(resp)
	condensed := func(name string, shape func(*xmlDeltaResponse)) mcpmeta.Rung {
		return mcpmeta.Rung{Name: name, Render: func() string {
			d := resp
			d.Summary = summary
			d.Snippets = nil
			shape(&d)
			return xmlMarshalFragment(d)
		}}
	}
	impact := func(limit int) func(*xmlDeltaResponse) {
		return func(d *xmlDeltaResponse) {
			d.Quality = nil
			d.OxRed = trimOxRed(d.OxRed, condensedOxRedTests, condensedOxRedFiles)
			d.ImpactedSymbols = trimImpacted(d.ImpactedSymbols, limit)
		}
	}
	outline := func(d *xmlDeltaResponse) {
		impact(0)(d)
		d.ChangedSymbols, d.Untested = nil, nil
		d.Risk.Flags = boundTexts(d.Risk.Flags)
		d.Risk.Suggestions = nil
		if d.Warnings != nil {
			d.Warnings = &xmlWarnings{Items: boundTexts(d.Warnings.Items)}
		}
	}
	counts := func(d *xmlDeltaResponse) {
		outline(d)
		d.ChangedFiles = nil
	}
	ladder := mcpmeta.Ladder{
		{Name: rungFull, Render: func() string { return xmlMarshalFragment(resp) }},
		condensed("without snippets", func(*xmlDeltaResponse) {}),
	}
	if resp.OxRed != nil && resp.OxRed.PerTest != nil && len(resp.OxRed.PerTest.Hits) > condensedOxRedTests {
		// A single test can reach many changed functions. Try keeping all
		// execution links before applying the shorter test-name limit.
		ladder = append(ladder, condensed("test executions", func(d *xmlDeltaResponse) {
			impact(condensedReviewImpacted)(d)
			d.OxRed.PerTest = resp.OxRed.PerTest
		}))
	}
	ladder = append(ladder,
		condensed("closest impact", impact(condensedReviewImpacted)),
		condensed("changes and risk", impact(0)),
		condensed("changed files", outline),
		condensed(rungCounts, counts),
	)
	if resp.OxRed != nil {
		// Long test names must not push the document into a mid-XML cut.
		ladder = append(ladder, condensed("counts without test names", func(d *xmlDeltaResponse) {
			counts(d)
			d.OxRed = trimOxRed(d.OxRed, 0, 0)
		}))
	}
	return renderLadder(ladder, resp.Tool, outputDir, mcpmeta.DefaultBudget)
}

// summarizeDelta counts what the full review holds.
func summarizeDelta(resp xmlDeltaResponse) *xmlDeltaSummary {
	s := &xmlDeltaSummary{
		Files: len(resp.ChangedFiles), Impacted: resp.ImpactedSymbols.Total,
		Untested: len(resp.Untested), Snippets: len(resp.Snippets), RiskFlags: len(resp.Risk.Flags),
	}
	for _, c := range resp.ChangedSymbols {
		switch review.ChangeType(c.ChangeType) {
		case review.ChangeAdded:
			s.Added++
		case review.ChangeModified:
			s.Modified++
		case review.ChangeRemoved:
			s.Removed++
		}
	}
	return s
}

// trimImpacted shortens an already ranked list, keeping its true Total.
func trimImpacted(l xmlImpactedList, limit int) xmlImpactedList {
	if l.Shown > limit {
		l.Symbols, l.Shown, l.Truncated = l.Symbols[:limit], limit, true
	}
	return l
}

// boundTexts keeps the first few free-text items, each cut to a short line.
func boundTexts(items []string) []string {
	out := make([]string, 0, maxCondensedTexts)
	for _, item := range items[:min(len(items), maxCondensedTexts)] {
		out = append(out, truncateRunes(item, maxCondensedTextRunes))
	}
	return out
}

// tryHeadWorktree resolves headRef to a SHA, compares it to the current
// checkout HEAD, and unless the checkout is clean and identical, creates an isolated worktree at
// headRef (mirroring review_pr's CreatePRWorktree) so tree-walking analysis
// sees head's tree instead of the warm checkout.
//
// Returns:
//   - (wt, true, "")  on success — caller MUST defer wt.Cleanup().
//   - (nil, false, "")  when head equals the clean checkout (fast path: no worktree
//     needed, impacted symbols reflect head's tree via the live checkout).
//   - (nil, false, note)  when the worktree could not be created (unknown ref,
//     fetch failed, worktree add failed) — caller appends `note` to the
//     response; impacted symbols fall back to the working tree.
func tryHeadWorktree(ctx context.Context, root, headRef string) (wt *review.PRWorktree, ok bool, note string) {
	headSHA, err := resolveRef(ctx, root, headRef)
	if err != nil {
		return nil, false, "note: could not resolve head=" + headRef + " for worktree (" + err.Error() +
			"); impact, static test links, policy and quality reflect the current working tree — use review_pr for a full no-checkout branch review"
	}
	curSHA, err := review.GitExec(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return nil, false, "note: could not resolve checkout HEAD (" + err.Error() +
			"); impact, static test links, policy and quality reflect the current working tree — use review_pr for a full no-checkout branch review"
	}
	if strings.TrimSpace(headSHA) == strings.TrimSpace(curSHA) && reviewCheckoutClean(ctx, root) {
		return nil, false, ""
	}
	wt, err = review.CreatePRWorktree(ctx, root, strings.TrimSpace(headSHA))
	if err != nil {
		return nil, false, "note: head=" + headRef + " worktree creation failed (" + err.Error() +
			"); impact, static test links, policy and quality reflect the current working tree — use review_pr for a full no-checkout branch review"
	}
	return wt, true, ""
}

// A matching SHA alone cannot exclude generated tests or local policy.
// Ask Git to collapse ignored directories. Never walk them to prove safety.
func reviewCheckoutClean(ctx context.Context, root string) bool {
	status, err := review.GitExec(ctx, root, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignored=matching")
	if err != nil {
		return false
	}
	for status != "" {
		entry, rest, ok := strings.Cut(status, "\x00")
		if !ok || (!strings.HasPrefix(entry, "!! ") && !strings.HasPrefix(entry, "?? ")) {
			return false
		}
		file := entry[3:]
		if !filepath.IsLocal(file) || strings.HasSuffix(file, "/") || !ingest.IsInertArtifact(filepath.Base(file)) {
			return false
		}
		info, err := os.Lstat(filepath.Join(root, file))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
		status = rest
	}
	return true
}

// resolveRef resolves a git ref to a SHA, fetching it from origin first if it
// is unknown locally (e.g. a remote branch that has not been fetched yet).
func resolveRef(ctx context.Context, root, ref string) (string, error) {
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	out, err := review.GitExec(ctx, root, "rev-parse", ref)
	if err == nil {
		return out, nil
	}
	// Ref unknown locally — try fetching it from origin, then resolve again.
	if _, ferr := review.GitExec(ctx, root, "fetch", "origin", ref); ferr != nil {
		return "", fmt.Errorf("rev-parse %q: %w (fetch: %v)", ref, err, ferr)
	}
	out, err = review.GitExec(ctx, root, "rev-parse", ref)
	if err != nil {
		return "", fmt.Errorf("rev-parse %q after fetch: %w", ref, err)
	}
	return out, nil
}

// capImpactedSymbols bounds the impacted_symbols list returned to the caller.
// Entries are ranked by impact distance ascending (closer callers are more
// actionable) then confidence descending, so a capped default keeps the most
// meaningful entries rather than an arbitrary source-order prefix. full
// disables capping entirely — the caller explicitly asked for the complete
// list. The result always reports the true Total and Symbols/Shown length, and
// Truncated is set whenever Shown < Total, so a caller can never mistake a
// capped response for a complete one.
func capImpactedSymbols(all []xmlImpacted, limit int, full bool) xmlImpactedList {
	ranked := make([]xmlImpacted, len(all))
	copy(ranked, all)
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].Distance != ranked[j].Distance {
			return ranked[i].Distance < ranked[j].Distance
		}
		return ranked[i].Confidence > ranked[j].Confidence
	})

	total := len(ranked)
	if full || total <= limit {
		return xmlImpactedList{Total: total, Shown: total, Symbols: ranked}
	}
	return xmlImpactedList{
		Total:     total,
		Shown:     limit,
		Truncated: true,
		Symbols:   ranked[:limit],
	}
}

// xmlRune replaces characters XML 1.0 forbids: CDATA is written verbatim, so
// the encoder does not do it.
func xmlRune(r rune) rune {
	if r < ' ' && r != '\t' && r != '\n' && r != '\r' || r == '\uFFFE' || r == '\uFFFF' {
		return unicode.ReplacementChar
	}
	return r
}

func buildDeltaXML(r *review.DeltaResult) xmlDeltaResponse {
	resp := xmlDeltaResponse{
		Tool: deltaToolName,
		Tier: r.Tier,
	}
	if len(r.Warnings) > 0 {
		resp.Warnings = &xmlWarnings{Items: append([]string(nil), r.Warnings...)}
	}

	for _, f := range r.ChangedFiles {
		resp.ChangedFiles = append(resp.ChangedFiles, xmlChangedFile{
			Path: f.Path, Added: f.Added, Removed: f.Removed,
		})
	}
	for _, cs := range r.ChangedSymbols {
		xcs := xmlChangedSymbol{
			Name: cs.Symbol.Name, Kind: string(cs.Symbol.Kind),
			File: cs.FileDiff.Path, ChangeType: string(cs.ChangeType),
		}
		if cs.Flag != "" {
			xcs.Flag = &xmlFlagHint{Kind: cs.Flag, Note: cs.Note}
		}
		if cs.DeadCodeScore > 0 {
			xcs.DeadCodeScore = cs.DeadCodeScore
			xcs.DeadCodeNote = cs.DeadCodeNote
		}
		resp.ChangedSymbols = append(resp.ChangedSymbols, xcs)
	}
	var impacted []xmlImpacted
	for _, is := range r.ImpactedSymbols {
		impacted = append(impacted, xmlImpacted{
			Name: is.Name, File: is.File, Distance: is.Distance,
			ChangedBy: is.ChangedBy, Confidence: is.Confidence,
		})
	}
	// Full, unranked, uncapped baseline — both review_delta and review_pr
	// re-cap it via capImpactedSymbols before marshaling their responses
	// (#391, #765). The uncapped baseline carries the true Total so callers
	// always see the real count alongside Shown/Truncated.
	resp.ImpactedSymbols = xmlImpactedList{
		Total:   len(impacted),
		Shown:   len(impacted),
		Symbols: impacted,
	}
	for _, s := range r.Snippets {
		resp.Snippets = append(resp.Snippets, xmlSnippet{
			File: s.File, Symbol: s.Symbol,
			Start: s.StartLine, End: s.EndLine,
			Code: xmlCDATA{Inner: wrapCDATA(strings.Map(xmlRune, s.Code))},
		})
	}
	resp.Untested = r.UntestedSymbols
	resp.Risk = xmlRisk{
		Level: r.Risk.RiskLevel, Score: r.Risk.RiskScore,
		Flags: r.Risk.Flags, Suggestions: r.Risk.Suggestions,
	}

	return resp
}
