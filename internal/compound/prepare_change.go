package compound

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/deadcode"
	"github.com/anatolykoptev/vaelor/internal/graphx"
	"github.com/anatolykoptev/vaelor/internal/impact"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	// defaultPrepareDepth is the traversal depth when MaxDepth is not set.
	defaultPrepareDepth = 5

	// topPageRankSampleSize is the number of top-ranked symbols fetched to
	// compute the repo-level decile threshold.
	topPageRankSampleSize = 20
	// decileDivisor is used to split the sample into deciles (top-10%).
	decileDivisor = 10

	// stringRefTimeout bounds the single ox-codes string-reference lookup.
	stringRefTimeout = 8 * time.Second

	deadWarning = "symbol appears to have no callers — consider removing instead of changing"
)

// PrepareChangeOpts configures pre-change analysis.
type PrepareChangeOpts struct {
	MaxDepth int // max impact traversal depth (default 5)

	// Graph optionally surfaces community and pagerank signals for the target
	// and its direct callers. When nil the new fields stay zero and are omitted.
	Graph graphx.Analytics

	// Repo is the user-supplied repo key (host-facing form).
	Repo string

	// Root is the container-resolved repo path used to key the persistent
	// graph. When set, takes precedence over Repo for graph lookups because
	// the graph is indexed under the resolved path, not the user-facing one.
	Root string

	// OxCodes optionally verifies that a statically dead target is not
	// referenced by name inside function bodies (callbacks, reflection,
	// globals()["x"]() dispatch). Needs Root. Nil keeps the static verdict.
	OxCodes *oxcodes.Client

	// Language overrides the resolved declaration language for scoped search.
	Language string

	// Target is the exact declaration from cg.Symbols to assess. Nil resolves
	// the symbol name to its first match.
	Target *parser.Symbol

	// TestCoverage is optional caller-supplied per-test execution evidence. It needs
	// Root to map profile paths to files.
	TestCoverage []TestCoverage
}

// PrepareChangeResult is the output of pre-change risk assessment.
type PrepareChangeResult struct {
	Found    bool             `json:"found"`
	Symbol   SymbolInfo       `json:"symbol,omitempty"`
	Impact   *impact.Result   `json:"impact,omitempty"`
	IsDead   bool             `json:"is_dead"`
	DeadCode *deadcode.Result `json:"dead_code_summary,omitempty"`
	Tier     string           `json:"tier"`
	Warnings []string         `json:"warnings,omitempty"`

	// CommunitiesCrossed is the count of distinct Louvain community IDs among
	// the target symbol and its direct callers. Zero when Graph is cold
	// (all Found=false) — omitted from JSON output in that case.
	CommunitiesCrossed int `json:"communities_crossed,omitempty"`

	// HighPRCallers names direct callers whose PageRank is in the repo-level
	// top decile (top 10% by TopPageRank). Nil when Graph is cold or no
	// caller qualifies — omitted from JSON output in that case.
	HighPRCallers []string `json:"high_pagerank_callers,omitempty"`

	// TestSelection lists tests to run for Go and Python production targets; nil otherwise.
	TestSelection *TestSelection `json:"test_selection,omitempty"`
}

// PrepareChange runs pre-change risk assessment for a named symbol.
// It aggregates impact analysis (blast radius) and dead code detection.
func PrepareChange(ctx context.Context, cg *callgraph.CallGraph, symbolName string, opts PrepareChangeOpts) *PrepareChangeResult {
	result := &PrepareChangeResult{Tier: cg.Tier}
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = defaultPrepareDepth
	}

	impactResult := impact.Analyze(ctx, cg, symbolName, impact.Options{MaxDepth: opts.MaxDepth, Target: opts.Target})
	result.Impact = impactResult
	result.Found = impactResult.Found

	if !result.Found {
		return result
	}

	// Take the target impact used (opts.Target, qualified "Receiver.Name" or
	// first bare-name match) and use that one symbol's identity below.
	target := impactResult.Target
	if target != nil {
		if opts.Language == "" {
			opts.Language = target.Language
		}
		result.Symbol = SymbolInfo{
			Name:       target.Name,
			Kind:       string(target.Kind),
			File:       target.File,
			StartLine:  target.StartLine,
			EndLine:    target.EndLine,
			Signature:  target.Signature,
			Complexity: target.Complexity,
			Receiver:   target.Receiver,
		}
		result.TestSelection = selectTests(cg, impactResult, opts)
	}

	// Run dead code analysis with exported symbols included so we can check our
	// target. The string-reference pass is deliberately not enabled here: it is
	// repo-wide and capped, while only the target matters (see verifyDead).
	dcResult := deadcode.Analyze(cg, deadcode.Options{
		IncludeExported: true,
		HookCallbacks:   cg.HookCallbacks,
		Relationships:   cg.TypeRels,
	})
	result.DeadCode = dcResult

	if target != nil {
		if slices.Contains(cg.ExternalMethods, target) {
			result.Warnings = append(result.Warnings, "possible callback through an external Go interface, even without a direct caller in this repository")
		}
		unresolved := unresolvedNamesakeCalls(cg, target)
		if unresolved > 0 {
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"%d call site(s) use this name but could not be tied to one of its declarations; callers may be incomplete", unresolved))
		}
		for i, ds := range dcResult.DeadSymbols {
			if ds.Name == target.Name && ds.File == target.File && ds.StartLine == int(target.StartLine) {
				switch {
				case result.TestSelection != nil && result.TestSelection.Reached > 0:
					result.Warnings = append(result.Warnings, "Supplied test evidence reports execution despite missing static callers. Verify the profile revision.")
					clearDead(result, i)
				case target.Language == "go" && target.Kind == parser.KindMethod && cg.Warm != callgraph.WarmNone:
					result.Warnings = append(result.Warnings, "Go type analysis is incomplete. Check interface registrations before removing this method.")
					clearDead(result, i)
				case unresolved > 0:
					clearDead(result, i)
				default:
					result.IsDead = true
					verifyDead(ctx, opts, result, i)
				}
				break
			}
		}
	}

	result.CommunitiesCrossed, result.HighPRCallers = enrichWithGraph(ctx, opts, result.Symbol, impactResult.DirectCallers)

	return result
}

// verifyDead settles a statically dead target (DeadSymbols[idx]) with one
// ox-codes string-reference lookup for that name only, mirroring dead_code's
// second pass for callbacks, reflection and globals()["name"]() dispatch.
//   - no OxCodes configured: the static verdict stands (previous behaviour);
//   - referenced: not dead, and removed from the dead summary;
//   - lookup failed: the verdict is unknown, so is_dead is cleared and the
//     warning does not recommend removal.
func verifyDead(ctx context.Context, opts PrepareChangeOpts, result *PrepareChangeResult, idx int) {
	if opts.OxCodes == nil || opts.Root == "" {
		result.Warnings = append(result.Warnings,
			"no static callers found; check dynamic references before treating this symbol as unused")
		return
	}
	sctx, cancel := context.WithTimeout(ctx, stringRefTimeout)
	defer cancel()
	found, err := deadcode.HasStringRef(sctx, opts.OxCodes, opts.Root, opts.Language, result.Symbol.Name)
	if err == nil && !found {
		result.Warnings = append(result.Warnings, deadWarning)
		return
	}
	if err != nil {
		slog.Debug("prepare_change: string-reference check failed", "symbol", result.Symbol.Name, "err", err)
		result.Warnings = append(result.Warnings,
			"symbol has no static callers, but the string-reference check failed — do not remove it without verifying dynamic use")
	}

	clearDead(result, idx)
}

// unresolvedNamesakeCalls counts same-language calls to target's name that the
// graph left unbound because several declarations share it (resolveCall binds
// a call across directories only when the name is unique). Any of them may be a
// caller of target. Zero when the name is unique.
func unresolvedNamesakeCalls(cg *callgraph.CallGraph, target *parser.Symbol) int {
	if len(callgraph.FindSymbols(cg.Symbols, target.Name)) < 2 {
		return 0
	}
	n := 0
	for _, e := range cg.Edges {
		if e.Callee == nil && e.CalleeName == target.Name && (e.Caller == nil || e.Caller.Language == target.Language) {
			n++
		}
	}
	return n
}

// clearDead removes DeadSymbols[idx], a referenced or unverified target, from
// the reported dead set. The matched entry guarantees at least one function in
// the denominator.
func clearDead(result *PrepareChangeResult, idx int) {
	result.IsDead = false
	dc := result.DeadCode
	dc.DeadSymbols = slices.Delete(dc.DeadSymbols, idx, idx+1)
	dc.DeadCount = len(dc.DeadSymbols)
	dc.DeadRatio = float64(dc.DeadCount) / float64(dc.TotalFunctions)
}

// enrichWithGraph resolves community spread and high-pagerank callers using the
// persistent graph. Returns (0, nil) when Graph is nil, Repo is empty, or all
// signals are cold (Found=false). Errors are swallowed with slog.Debug so the
// tool stays functional when the graph is offline.
func enrichWithGraph(ctx context.Context, opts PrepareChangeOpts, target SymbolInfo, callers []impact.AffectedSymbol) (communitiesCrossed int, highPR []string) {
	if opts.Graph == nil {
		return 0, nil
	}
	// Graph is keyed by the container-resolved Root, not the user-facing Repo.
	repoKey := opts.Root
	if repoKey == "" {
		repoKey = opts.Repo
	}
	if repoKey == "" {
		return 0, nil
	}

	// Collect community IDs for target + direct callers.
	communitySet := make(map[string]struct{})
	anyFound := false

	targetSig, err := opts.Graph.Symbol(ctx, repoKey, target.Name, target.File)
	if err != nil {
		slog.Debug("graph signals unavailable for target", "symbol", target.Name, "err", err)
	} else if targetSig.Found {
		anyFound = true
		if targetSig.Community != "" {
			communitySet[targetSig.Community] = struct{}{}
		}
	}

	// Fetch pagerank top-decile threshold once.
	topList, err := opts.Graph.TopPageRank(ctx, repoKey, topPageRankSampleSize)
	if err != nil {
		slog.Debug("TopPageRank unavailable", "repo", repoKey, "err", err)
		topList = nil
	}
	var prThreshold float64
	if len(topList) > 0 {
		idx := len(topList)/decileDivisor - 1
		if idx < 0 {
			idx = len(topList) - 1
		}
		prThreshold = topList[idx].PageRank
	}

	// Resolve each direct caller.
	for _, c := range callers {
		sig, err := opts.Graph.Symbol(ctx, repoKey, c.Name, c.File)
		if err != nil {
			slog.Debug("graph signals unavailable for caller", "symbol", c.Name, "err", err)
			continue
		}
		if !sig.Found {
			continue
		}
		anyFound = true
		if sig.Community != "" {
			communitySet[sig.Community] = struct{}{}
		}
		if len(topList) > 0 && sig.PageRank >= prThreshold {
			highPR = append(highPR, c.Name)
		}
	}

	if !anyFound {
		return 0, nil
	}
	return len(communitySet), highPR
}
