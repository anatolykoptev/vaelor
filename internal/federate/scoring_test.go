package federate

import (
	"math"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestWilsonLowerBound_PenalizesThinSupport(t *testing.T) {
	t.Parallel()
	thin := wilsonLowerBound(2, 2, wilsonZ)
	loose := wilsonLowerBound(8, 10, wilsonZ)
	strong := wilsonLowerBound(40, 45, wilsonZ)
	if !(thin < loose && loose < strong) {
		t.Fatalf("Wilson-LB must order thin<loose<strong: thin=%.3f loose=%.3f strong=%.3f", thin, loose, strong)
	}
	if math.Abs(thin-0.34) > 0.05 {
		t.Fatalf("wilsonLowerBound(2,2) = %.3f, want ≈0.34", thin)
	}
	if math.Abs(strong-0.77) > 0.05 {
		t.Fatalf("wilsonLowerBound(40,45) = %.3f, want ≈0.77", strong)
	}
}

func TestWilsonLowerBound_Degenerate(t *testing.T) {
	t.Parallel()
	if got := wilsonLowerBound(0, 0, wilsonZ); got != 0 {
		t.Fatalf("wilsonLowerBound(0,0) must be 0, got %.3f", got)
	}
	if got := wilsonLowerBound(5, 3, wilsonZ); math.IsNaN(got) {
		t.Fatalf("wilsonLowerBound(5,3) must be finite, got NaN")
	}
}

func TestIsUbiquitous(t *testing.T) {
	t.Parallel()
	// CHANGELOG in every window → ubiquitous.
	if !isUbiquitous(15, 15, defaultUbiquityPct) {
		t.Fatal("file in 100% of windows must be ubiquitous")
	}
	if !isUbiquitous(18, 20, defaultUbiquityPct) { // 90%
		t.Fatal("file in 90% of windows must be ubiquitous")
	}
	// An active genuine file (60-70%) must NOT be filtered.
	if isUbiquitous(10, 15, defaultUbiquityPct) { // 67%
		t.Fatal("file in 67% of windows must NOT be ubiquitous (active genuine file)")
	}
	if isUbiquitous(2, 15, defaultUbiquityPct) { // rare
		t.Fatal("rare file must not be ubiquitous")
	}
	if isUbiquitous(5, 0, defaultUbiquityPct) {
		t.Fatal("n=0 guard")
	}
}

func ubiquityTestInput(win int) (map[pairKey]int, map[fileKey]int) {
	key := pairKey{repoA: "chat", fileA: "api.rs", repoB: "edge", fileB: "handler.go"}
	counts := map[pairKey]int{key: 3}
	winCount := map[fileKey]int{
		{repo: "chat", file: "api.rs"}:     win,
		{repo: "edge", file: "handler.go"}: win,
	}
	return counts, winCount
}

func TestScorePairs_UbiquityThresholdFromEnv(t *testing.T) {
	// Not parallel: mutates process env. 15/20 = 75%, so it is active signal at
	// the default 85% threshold but stop-word noise at a configured 70%.
	t.Setenv("FEDERATED_COCHANGE_UBIQUITY_PCT", "70")

	counts, winCount := ubiquityTestInput(15)
	if out := scorePairs(counts, winCount, 20, 1, 0); len(out) != 0 {
		t.Fatalf("75%% files must be filtered at configured 70%% threshold, got %d pairs", len(out))
	}

	counts, winCount = ubiquityTestInput(13)
	if out := scorePairs(counts, winCount, 20, 1, 0); len(out) != 1 {
		t.Fatalf("65%% files must remain below the configured 70%% threshold, got %d pairs", len(out))
	}
}

func TestScorePairs_InvalidUbiquityThresholdFallsBack(t *testing.T) {
	// Not parallel: mutates process env. At the default 85%, 15/20 = 75% is
	// still signal; values outside 1-100 or unparsable must not disable filtering.
	for _, raw := range []string{"not-a-number", "0", "101"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("FEDERATED_COCHANGE_UBIQUITY_PCT", raw)
			counts, winCount := ubiquityTestInput(15)
			if out := scorePairs(counts, winCount, 20, 1, 0); len(out) != 1 {
				t.Fatalf("invalid threshold %q must fall back to default and keep 75%% files, got %d pairs", raw, len(out))
			}
		})
	}
}

func gatheredGaugeValue(t *testing.T, name string) (float64, bool) {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if m.GetGauge() != nil {
				return m.GetGauge().GetValue(), true
			}
		}
	}
	return 0, false
}

func TestScorePairs_UbiquityMetricReflectsConfiguredThreshold(t *testing.T) {
	// Not parallel: mutates process env and the process-global gauge.
	t.Setenv("FEDERATED_COCHANGE_UBIQUITY_PCT", "70")
	counts, winCount := ubiquityTestInput(13)
	_ = scorePairs(counts, winCount, 20, 1, 0)

	got, ok := gatheredGaugeValue(t, "gocode_federated_cochange_ubiquity_pct")
	if !ok {
		t.Fatal("gocode_federated_cochange_ubiquity_pct gauge missing")
	}
	if got != 70 {
		t.Fatalf("ubiquity gauge = %v, want configured 70", got)
	}
}
