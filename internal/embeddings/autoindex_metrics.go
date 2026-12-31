package embeddings

import (
	"time"

	"github.com/anatolykoptev/vaelor/internal/metricsns"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// vaelor_autoindex_retry_total counts retry attempts during autoindex by
// repo and classification reason (deadline_exceeded | connection_refused |
// embed_5xx | non_retryable). Useful for alerting on systematic failures
// (e.g. non_retryable rate >0.1/min = embed-server schema break).
var autoindexRetryTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "autoindex_retry_total",
		Help:      "Total autoindex retry attempts by repo and reason.",
	},
	[]string{"repo", "reason"},
)

// vaelor_autoindex_duration_seconds tracks per-repo indexing wall-clock time
// across all attempts, labelled by final outcome (success | failed |
// non_retryable | cancelled). Buckets cover the observed range
// (sub-second to multi-minute) for the 48-repo cold-start case.
var autoindexDurationSeconds = promauto.NewHistogramVec(
	prometheus.HistogramOpts{
		Namespace: metricsns.Namespace,
		Name:      "autoindex_duration_seconds",
		Help:      "Per-repo autoindex duration including retries, by outcome.",
		Buckets:   []float64{0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600},
	},
	[]string{"repo", "outcome"},
)

// vaelor_autoindex_in_flight is a gauge of autoindex goroutines currently
// holding a semaphore slot (i.e. actively indexing). With concurrency=1
// this is 0 or 1; raising it to 2 makes overload visible immediately.
var autoindexInFlight = promauto.NewGauge(prometheus.GaugeOpts{
	Namespace: metricsns.Namespace,
	Name:      "autoindex_in_flight",
	Help:      "Number of autoindex goroutines currently holding a concurrency slot.",
})

// vaelor_autoindex_deferred_total counts repos that had to BLOCK waiting for a
// semaphore slot (true queue pressure). Repos that acquire a slot immediately
// via TryAcquire are NOT counted. High values with concurrency=1 confirm the
// embed backend is the bottleneck; raise concurrency only when the embed
// backend is confirmed multi-worker.
var autoindexDeferredTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "autoindex_deferred_total",
		Help:      "Autoindex repos that had to wait for a concurrency slot (true queue pressure), by repo.",
	},
	[]string{"repo"},
)

func recordAutoIndexRetry(repo, reason string) {
	autoindexRetryTotal.WithLabelValues(repo, reason).Inc()
}

func recordAutoIndexDuration(repo, outcome string, d time.Duration) {
	autoindexDurationSeconds.WithLabelValues(repo, outcome).Observe(d.Seconds())
}

func recordAutoIndexDeferred(repo string) {
	autoindexDeferredTotal.WithLabelValues(repo).Inc()
}

// vaelor_autoindex_skipped_busy_total counts repos a pass skipped because a
// full index of that repo was already running. A rejection path with no
// counter reads as "never happens".
var autoindexSkippedBusyTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "autoindex_skipped_busy_total",
		Help:      "Autoindex repos skipped because an index of the same repo was already in flight, by repo.",
	},
	[]string{"repo"},
)

// vaelor_autoindex_last_pass_timestamp_seconds is the unix time the most recent
// autoindex pass (boot or periodic) RAN TO COMPLETION. A pass cut short by
// shutdown or by its time budget does not stamp it, and a pass that finds no
// repos at all does (the loop is alive). It reads 0 until the first pass ends,
// so a rule on it needs `and vaelor_autoindex_last_pass_timestamp_seconds > 0`
// or a grace period after boot.
var autoindexLastPassTimestamp = promauto.NewGauge(prometheus.GaugeOpts{
	Namespace: metricsns.Namespace,
	Name:      "autoindex_last_pass_timestamp_seconds",
	Help:      "Unix time the last autoindex pass (boot or periodic) completed.",
})

func recordAutoIndexSkippedBusy(repo string) {
	autoindexSkippedBusyTotal.WithLabelValues(repo).Inc()
}

func recordAutoIndexPassDone() {
	autoindexLastPassTimestamp.SetToCurrentTime()
}

var autoindexLoopSkippedTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "autoindex_loop_skipped_total",
		Help:      "Repos the periodic autoindex pass did not sync, by reason (no_git | bootstrap | no_embeddings).",
	},
	[]string{"reason"},
)

var autoindexPanicsTotal = promauto.NewCounter(prometheus.CounterOpts{
	Namespace: metricsns.Namespace,
	Name:      "autoindex_panics_total",
	Help:      "Panics recovered inside an autoindex pass (per-repo sync or the pass itself).",
})

var autoindexPassFailuresTotal = promauto.NewCounter(prometheus.CounterOpts{
	Namespace: metricsns.Namespace,
	Name:      "autoindex_pass_failures_total",
	Help:      "Autoindex passes in which every repo that was attempted failed.",
})

var autoindexPassBudgetExceededTotal = promauto.NewCounter(prometheus.CounterOpts{
	Namespace: metricsns.Namespace,
	Name:      "autoindex_pass_budget_exceeded_total",
	Help:      "Periodic autoindex passes cut off by their time budget (work continues next tick).",
})

var autoindexTruncatedTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Namespace: metricsns.Namespace,
		Name:      "autoindex_truncated_total",
		Help:      "Incremental syncs that stopped at the per-pass file cap with files left for the next tick, by repo.",
	},
	[]string{"repo"},
)

func recordAutoIndexLoopSkipped(reason string) {
	autoindexLoopSkippedTotal.WithLabelValues(reason).Inc()
}
func recordAutoIndexPanic()                { autoindexPanicsTotal.Inc() }
func recordAutoIndexPassFailure()          { autoindexPassFailuresTotal.Inc() }
func recordAutoIndexPassBudgetExceeded()   { autoindexPassBudgetExceededTotal.Inc() }
func recordAutoIndexTruncated(repo string) { autoindexTruncatedTotal.WithLabelValues(repo).Inc() }
