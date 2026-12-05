package federate

import (
	"math"
	"strconv"
	"strings"

	"github.com/anatolykoptev/go-kit/env"
	"github.com/anatolykoptev/vaelor/internal/metricsns"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// wilsonZ is the z-score for a 95% Wilson confidence interval (hard-coded).
const wilsonZ = 1.96

const (
	// ubiquityPctEnv tunes the window-fraction (percent) above which a file is
	// treated as a "stop-word" carrying no coupling signal.
	ubiquityPctEnv = "FEDERATED_COCHANGE_UBIQUITY_PCT"
	// defaultUbiquityPct is high on purpose: genuine couplings are often
	// between ACTIVE files touched in 60-70% of windows, so a lower threshold
	// (e.g. 50%) would wrongly drop real signal. Only near-universal files filter.
	defaultUbiquityPct = 85
)

// vaelor_federated_cochange_ubiquity_pct publishes the effective stop-word
// threshold so operators can confirm the deployed env tuning from /metrics.
var federatedCoChangeUbiquityPct = promauto.NewGauge(
	prometheus.GaugeOpts{
		Namespace: metricsns.Namespace,
		Name:      "federated_cochange_ubiquity_pct",
		Help:      "Effective ubiquity threshold (percent of windows) used by federated co-change stop-word filtering.",
	},
)

func init() {
	publishUbiquityPct(configuredUbiquityPct())
}

// configuredUbiquityPct resolves FEDERATED_COCHANGE_UBIQUITY_PCT. Values must
// be whole percents in 1-100; unset, unparsable, or out-of-range values fall
// back to the conservative default rather than disabling the noise filter.
func configuredUbiquityPct() int {
	rawEnv, ok := env.Lookup(ubiquityPctEnv)
	raw := strings.TrimSpace(rawEnv)
	if !ok || raw == "" {
		return defaultUbiquityPct
	}
	pct, err := strconv.Atoi(raw)
	if err != nil || pct < 1 || pct > 100 {
		return defaultUbiquityPct
	}
	return pct
}

func publishUbiquityPct(pct int) {
	federatedCoChangeUbiquityPct.Set(float64(pct))
}

// wilsonLowerBound returns the lower bound of the Wilson score interval for a
// binomial proportion pos/n at confidence z. It balances the observed
// proportion against how few observations support it, so a thin co=2/n=2
// (p̂=1.0) is demoted far below a well-supported co=40/n=45.
// Evan Miller, "How Not To Sort By Average Rating" (2009). Returns 0 for n<=0.
func wilsonLowerBound(pos, n int, z float64) float64 {
	if n <= 0 {
		return 0
	}
	phat := float64(pos) / float64(n)
	nf := float64(n)
	z2 := z * z
	num := phat + z2/(2*nf) - z*math.Sqrt((phat*(1-phat)+z2/(4*nf))/nf)
	den := 1 + z2/nf
	lb := num / den
	if lb < 0 || math.IsNaN(lb) {
		return 0
	}
	return lb
}

// isUbiquitous reports whether a file touched in winCount of n windows is too
// common to carry coupling signal (changes in > thresholdPct% of windows). Used
// as a binary pre-filter to drop CHANGELOG/lockfile noise without penalizing
// the merely-active files that genuine couplings involve.
func isUbiquitous(winCount, n, thresholdPct int) bool {
	if n <= 0 {
		return false
	}
	return winCount*100 > n*thresholdPct
}
