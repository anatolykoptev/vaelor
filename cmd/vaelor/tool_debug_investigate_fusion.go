// cmd/go-code/tool_debug_investigate_fusion.go
package main

import (
	"math"
	"sort"
	"time"

	"github.com/anatolykoptev/vaelor/internal/investigate"
	"github.com/anatolykoptev/vaelor/internal/ranking"
)

// fusionSignalNames lists the 5 signals used by runFusionRank.
// Preserved as constants for consistent key naming in SignalBreakdown.
const (
	fusionSigMetricAnomaly = "metric_anomaly"
	fusionSigRecency       = "recency"
	fusionSigComplexity    = "complexity"
	fusionSigImpact        = "impact"
	fusionSigHistorical    = "historical"
)

// runFusionRank applies multi-signal fusion (Phase γ.D) to a ranked
// hypothesis slice. It uses ranking.FusionRankWithBreakdown (min-max + weighted sum)
// with the following signal weights:
//
//	metric_anomaly  0.40  — AnomalyScore (already 0..1)
//	recency         0.20  — git commits in last 30d, capped at 30
//	complexity      0.15  — SymbolBody.ErrorExits (top-1 only), log-normalized
//	impact          0.15  — Impact.DirectCallers (top-3 only), log-normalized
//	historical      0.10  — binary 1.0 if Subject matches a historical incident
//
// Dead-code hypotheses are already dropped before this call (γ.B). No
// separate dead-code signal is needed.
//
// Key: h.Subject (stable identifier per hypothesis; empty file/line ok).
//
// Returns a new slice sorted by FusedScore descending. Each hypothesis has
// FusedScore and SignalBreakdown set. If len(hyps) == 0, returns nil.
//
// recentCommits: map[file]commitCount from gitutil.CommitsSince (may be nil).
// historicalSubjects: set of Subject strings from HistoricalIncidents (may be nil).
func runFusionRank(
	hyps []investigate.Hypothesis,
	recentCommits map[string]int,
	historicalSubjects map[string]bool,
) []investigate.Hypothesis {
	if len(hyps) == 0 {
		return nil
	}

	// Build per-signal score maps keyed by Subject.
	anomalyScores := make(map[string]float64, len(hyps))
	recencyScores := make(map[string]float64, len(hyps))
	complexityScores := make(map[string]float64, len(hyps))
	impactScores := make(map[string]float64, len(hyps))
	historicalScores := make(map[string]float64, len(hyps))

	for _, h := range hyps {
		key := h.Subject

		// metric_anomaly: AnomalyScore is already 0..1.
		anomalyScores[key] = h.AnomalyScore

		// recency: commits in last 30d for this file, capped at 30.
		if recentCommits != nil && h.File != "" {
			c := recentCommits[h.File]
			recencyScores[key] = math.Min(float64(c)/30.0, 1.0)
		} else {
			recencyScores[key] = 0.0
		}

		// complexity: log-normalized ErrorExits from SymbolBody (top-1 gets it set).
		if h.SymbolBody != nil && h.SymbolBody.ErrorExits > 0 {
			complexityScores[key] = math.Log1p(float64(h.SymbolBody.ErrorExits)) / math.Log1p(10)
		} else {
			complexityScores[key] = 0.0
		}

		// impact: log-normalized DirectCallers from Impact (top-3 get it set).
		if h.Impact != nil && h.Impact.DirectCallers > 0 {
			impactScores[key] = math.Log1p(float64(h.Impact.DirectCallers)) / math.Log1p(100)
		} else {
			impactScores[key] = 0.0
		}

		// historical: binary 1.0 if subject appears in historical incidents.
		if historicalSubjects != nil && historicalSubjects[key] {
			historicalScores[key] = 1.0
		} else {
			historicalScores[key] = 0.0
		}
	}

	signals := []ranking.Signal{
		{Name: fusionSigMetricAnomaly, Weight: 0.40, Scores: anomalyScores},
		{Name: fusionSigRecency, Weight: 0.20, Scores: recencyScores},
		{Name: fusionSigComplexity, Weight: 0.15, Scores: complexityScores},
		{Name: fusionSigImpact, Weight: 0.15, Scores: impactScores},
		{Name: fusionSigHistorical, Weight: 0.10, Scores: historicalScores},
	}

	fused, normalizedSignals := ranking.FusionRankWithBreakdown(signals)

	// Attach FusedScore and SignalBreakdown to each hypothesis.
	out := make([]investigate.Hypothesis, len(hyps))
	copy(out, hyps)
	for i := range out {
		key := out[i].Subject
		out[i].FusedScore = fused[key]
		out[i].SignalBreakdown = make(map[string]float64, len(signals))
		for j, sig := range signals {
			out[i].SignalBreakdown[sig.Name] = normalizedSignals[j][key]
		}
	}

	// Sort by FusedScore descending; ties broken by Subject lexicographically.
	// The secondary key ensures deterministic order when map-iteration produces
	// equal FusedScores -- without it, cache key drift occurs across calls.
	sort.Slice(out, func(i, j int) bool {
		if out[i].FusedScore != out[j].FusedScore {
			return out[i].FusedScore > out[j].FusedScore
		}
		return out[i].Subject < out[j].Subject
	})

	return out
}

// historicalSubjectsFromIncidents builds a lookup set of Subject strings
// from HistoricalIncidents. The Subject in the incident is the Symbol field
// (closest match to Hypothesis.Subject from the learnings store).
func historicalSubjectsFromIncidents(incidents []investigate.HistoricalIncident) map[string]bool {
	if len(incidents) == 0 {
		return nil
	}
	set := make(map[string]bool, len(incidents))
	for _, inc := range incidents {
		if inc.Symbol != "" {
			set[inc.Symbol] = true
		}
	}
	return set
}

// recentChangeForHypothesis builds a RecentChange for the top-1 hypothesis
// given the raw diff. Since is formatted as "YYYY-MM-DD" 30d ago.
func recentChangeForHypothesis(file, diff string) *investigate.RecentChange {
	if diff == "" {
		return nil
	}
	since := time.Now().AddDate(0, 0, -30).Format("2006-01-02")
	return &investigate.RecentChange{
		File:  file,
		Since: since,
		Diff:  diff,
	}
}
