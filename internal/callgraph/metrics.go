package callgraph

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/anatolykoptev/vaelor/internal/metricsns"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// vaelor_callees_emitted_total counts call-graph edges by language and kind.
//
//   - kind="call" — primary call (parent is call_expression / equivalent)
//   - kind="argref_kept" — heuristic arg/struct-literal reference that resolved
//     to a known function symbol; kept as an edge.
//   - kind="argref_dropped_unresolved" — heuristic argref dropped because no
//     function symbol matches its name (e.g. `ctx`, `opts.Slug`, `dirPerm`).
//   - kind="argref_kept_legacy" — heuristic argref kept despite no resolution
//     because the caller passed IncludeFieldAccess=true (MCP field_access=true).
//
// Useful for empirically observing the noise reduction of the callees filter
// post-deploy via :8897/metrics. A high argref_dropped_unresolved:call ratio
// at deploy time, dropping after rollout, confirms the fix landed.
var calleesEmittedTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "callees_emitted_total",
		Help: "Call graph edges emitted, labelled by language and kind " +
			"(call, argref_kept, argref_kept_legacy, argref_dropped_unresolved).",
	},
	[]string{"language", "kind"},
)

// vaelor_callgraph_gotypes_fallback_total counts each time go/types typed
// resolution did not produce typed call edges, by reason.
//
// Labels:
//   - reason: "deadline" — packages.Load context deadline exceeded;
//     "load_error" — any other packages.Load failure;
//     "no_edges" — packages.Load SUCCEEDED but goanalysis.Resolve produced
//     zero typed call edges (e.g. a Go module with only type declarations and
//     no function calls). This is NOT a fallback in the cold-cache sense —
//     the load already succeeded, so callers do NOT set Warming and DO run
//     ExtractGoImplements (issue #467) — but it was invisible before this
//     label (round 1's tryGoTypesResolution returned nil with no counter and
//     no log), so operators could not tell how often the typed-CALLS tier was
//     empty. The label name "no_edges" mirrors vaelor_scip_fallback_total's
//     same-named reason for "index read but contained 0 typed edges".
//
// A non-zero "deadline"/"load_error" rate means typed Go call edges are being
// dropped silently. A non-zero "no_edges" rate is informational — those repos
// still get IMPLEMENTS edges — but it tells operators how many repos land on
// the basic CALLS tier despite a successful load. Before this counter, the
// only signal was a WARN log (and for no_edges, not even that).
var callgraphGotypesFallbackTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "callgraph_gotypes_fallback_total",
		Help:      "Times go/types typed resolution produced no typed call edges, by reason (deadline, load_error, no_edges).",
	},
	[]string{"reason"},
)

// recordGotypesFallback bumps the go/types fallback counter with the appropriate reason.
func recordGotypesFallback(err error) {
	if isTypedLoadDegraded(err) {
		return // counted as vaelor_callgraph_gotypes_load_degraded_total{reason="budget_wait"|"prime_wait"}
	}
	reason := "load_error"
	if isDeadlineErr(err) {
		reason = "deadline"
	}
	callgraphGotypesFallbackTotal.WithLabelValues(reason).Inc()
}

// recordGotypesNoEdges bumps the go/types fallback counter with reason="no_edges"
// for the case where packages.Load succeeded but goanalysis.Resolve produced
// zero typed call edges. See callgraphGotypesFallbackTotal's doc for why this
// case gets its own label rather than staying invisible.
func recordGotypesNoEdges() {
	callgraphGotypesFallbackTotal.WithLabelValues("no_edges").Inc()
}

// vaelor_scip_fallback_total counts each time a SCIP indexer fails and the call
// graph stays at tree-sitter-only tier.
//
// Labels:
//   - indexer: the SCIP indexer binary name (e.g. "rust-analyzer", "scip-python").
//   - reason:  "killed" — indexer subprocess received SIGKILL (OOM or ctx deadline);
//     "indexer_error" — indexer exited with a non-zero status;
//     "read_error" — index file could not be parsed after indexer succeeded;
//     "no_edges" — index was read but contained 0 typed edges.
//
// A non-zero rate makes SCIP degradation visible, enabling operators to correlate
// kills with memory pressure or deadline budgets.
var scipFallbackTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "scip_fallback_total",
		Help:      "Times a SCIP indexer failed and the call graph stayed at tree-sitter tier, by indexer and reason (killed, indexer_error, read_error, no_edges).",
	},
	[]string{"indexer", "reason"},
)

// recordSCIPFallback bumps the SCIP fallback counter for a given indexer and reason.
func recordSCIPFallback(indexer, reason string) {
	scipFallbackTotal.WithLabelValues(indexer, reason).Inc()
}

// vaelor_callgraph_gotypes_load_peak_heap_bytes is the peak process heap
// (live objects, sampled every 50 ms) while one shared typed go/packages load
// ran. It includes whatever else the process held at the time, so read it as
// "heap the server needed to serve a typed load", the number to compare with
// the container limit and typedBudget.
var gotypesLoadPeakHeapBytes = promauto.NewHistogram(prometheus.HistogramOpts{
	Namespace: metricsns.Namespace,
	Name:      "callgraph_gotypes_load_peak_heap_bytes",
	Help:      "Peak process heap in bytes during one shared typed go/packages load.",
	Buckets:   prometheus.ExponentialBuckets(64<<20, 2, 8), // 64 MiB .. 8 GiB
})

func observeTypedLoadPeak(peak uint64) { gotypesLoadPeakHeapBytes.Observe(float64(peak)) }

// vaelor_callgraph_gotypes_load_degraded_total counts typed loads a request
// gave up on instead of adding to memory pressure.
//
// Labels:
//   - reason: "budget_wait" — the memory budget was exhausted for the whole
//     wait, so the request stayed on the tree-sitter tier (the background load
//     keeps waiting its turn and upgrades the cache entry);
//     "prime_wait" — the request gave up while the module's export-data build
//     (cold cache) was still queued for the build gate or running.
var gotypesLoadDegradedTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "callgraph_gotypes_load_degraded_total",
		Help:      "Typed go/packages loads not run for a request because of the memory budget, by reason (budget_wait, prime_wait).",
	},
	[]string{"reason"},
)

// vaelor_callgraph_gotypes_budget_in_use_bytes is the typed-load budget currently
// held (loads running or still read, plus cold export builds), and
// vaelor_callgraph_gotypes_loads_queued the loads waiting for budget. A leak —
// a holder that never releases — shows up as in_use stuck at the capacity with
// queued growing, long before requests start degrading.
var (
	budgetInUse = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: metricsns.Namespace,
		Name:      "callgraph_gotypes_budget_in_use_bytes",
		Help:      "Typed-load memory budget currently held, in bytes.",
	})
	loadsQueued = promauto.NewGauge(prometheus.GaugeOpts{
		Namespace: metricsns.Namespace,
		Name:      "callgraph_gotypes_loads_queued",
		Help:      "Typed loads waiting for memory budget.",
	})
)

func recordTypedLoadDegraded(reason string) { gotypesLoadDegradedTotal.WithLabelValues(reason).Inc() }

// isDeadlineErr reports whether err wraps context.DeadlineExceeded.
// context.Canceled is NOT a deadline — it is a deliberate cancellation
// (e.g. caller disconnect) and should not be reported as a deadline miss.
func isDeadlineErr(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

// isKilledErr reports whether err indicates a subprocess received SIGKILL.
// This covers both cgroup OOM kills of child processes and exec.CommandContext
// kills on ctx-deadline expiry — both arrive as "signal: killed".
func isKilledErr(err error) bool {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok {
			return status.Signaled() && status.Signal() == syscall.SIGKILL
		}
	}
	return false
}

// vaelor_callgraph_eager_warm_total counts startup GOCACHE pre-warm outcomes.
// Eager warming is performed once per Go repo discovered under AUTO_INDEX_DIRS
// at process start. The first user request lands on a warm cache and returns
// tier=enhanced from request #1 (instead of tier=basic on cold-cache miss).
//
// Outcomes (cardinality 4, no repo label to keep cardinality bounded):
//   - started   — goroutine kicked off `go list -e -export -deps`
//   - completed — every package produced export data
//   - partial   — the run tolerated per-package failures (-e): cgo packages
//     under CGO_ENABLED=0 or broken deps left no export data for some
//     packages; the rest warmed (issue #736)
//   - failed    — the go command itself failed, OR vendor/ stat returned a
//     non-ENOENT IO error (broken symlink, EPERM, etc.)
//
// Non-vendored repos are warmed via -mod=mod (module proxy) since the
// redesign — the former skipped_no_vendor outcome no longer exists.
var eagerWarmTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "callgraph_eager_warm_total",
		Help:      "Eager startup GOCACHE pre-warm outcomes per repo, labelled by outcome (started, completed, partial, failed).",
	},
	[]string{"outcome"},
)

// recordEagerWarm bumps the eager-warm counter for one outcome.
func recordEagerWarm(outcome string) {
	eagerWarmTotal.WithLabelValues(outcome).Inc()
}

// vaelor_callgraph_background_warm_total counts on-demand background go/types
// warm outcomes (warmGoTypesCache in repo.go). This is the warm path that
// upgrades a cold tree-sitter-only CallGraph to the enhanced tier after the
// request has already returned the degraded result.
//
// Outcomes (cardinality 4, no repo label to keep cardinality bounded):
//   - completed — packages.Load succeeded AND the cache entry was upgraded
//     to the enhanced tier (recorded only at the point the upgrade lands —
//     issue #738.2)
//   - evicted   — the load succeeded but the LRU had already dropped the
//     entry; the root is still warm, the next cold call rebuilds enhanced
//   - failed    — packages.Load failed durably (unbuildable deps, no
//     network, timeout) OR the goroutine panicked; the per-root registry
//     records WarmFailed until backoff expiry (issue #738.1)
//   - skipped   — already warming or still in failure backoff (duplicate
//     goroutine suppressed by claimWarm)
//
// Operators should alert on a sustained non-zero `failed` rate: it means the
// background warm never succeeds for a repo, so every cold request returns
// tree-sitter-only and the enhanced tier is never reached.
var backgroundWarmTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "callgraph_background_warm_total",
		Help:      "On-demand background go/types warm outcomes, labelled by outcome (completed, evicted, failed, skipped).",
	},
	[]string{"outcome"},
)

// recordBackgroundWarm bumps the background-warm counter for one outcome.
func recordBackgroundWarm(outcome string) {
	backgroundWarmTotal.WithLabelValues(outcome).Inc()
}

// vaelor_parser_unresolved_alias_total counts import paths in Astro frontmatter
// that contain a path alias (~/…, @/…, or any non-relative prefix) and could
// not be resolved to a repo-relative file path after all resolution attempts.
//
// A non-zero rate signals that a tsconfig/astro.config alias map was present
// but the alias could not be matched — either the alias prefix is not in the
// map, or the target path does not exist. Operators can use this to discover
// which repos have alias-heavy imports that need tsconfig entries.
var parserUnresolvedAliasTotal = promauto.NewCounter(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "parser_unresolved_alias_total",
		Help:      "Alias import paths (~/…, @/…, non-relative) in Astro frontmatter that could not be resolved to a repo-relative file, after consulting tsconfig paths and astro.config aliases.",
	},
)

// recordCallee bumps the counter for one parser.CallSite outcome.
func recordCallee(file, kind string) {
	calleesEmittedTotal.WithLabelValues(languageFromExt(file), kind).Inc()
}

// languageFromExt maps a file path to a coarse language label for metrics.
// Unknown extensions report "other" — callers should not introduce a new
// label without bounding cardinality.
func languageFromExt(file string) string { //nolint:cyclop // dispatch switch — complexity is inherent
	ext := strings.ToLower(filepath.Ext(file))
	switch ext {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx", ".cjs", ".mjs":
		return "javascript"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".cxx", ".hpp", ".hh":
		return "cpp"
	case ".rb":
		return "ruby"
	case ".cs":
		return "csharp"
	case ".php":
		return "php"
	case ".svelte":
		return "svelte"
	case ".astro":
		return "astro"
	case ".vue":
		return "vue"
	default:
		return "other"
	}
}
