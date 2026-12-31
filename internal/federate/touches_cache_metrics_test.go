package federate

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// federatedCoChangeCacheSizeValue reads the current value of the
// vaelor_federated_cochange_cache_size gauge from the default registry.
func federatedCoChangeCacheSizeValue(t *testing.T) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "vaelor_federated_cochange_cache_size" {
			continue
		}
		for _, m := range mf.GetMetric() {
			_ = dto.Metric{}
			return m.GetGauge().GetValue()
		}
	}
	return 0
}

// TestTouchesCacheSizeGauge_CountsLiveEntries confirms the
// vaelor_federated_cochange_cache_size gauge counts only non-expired entries
// in the process-global touchesCache. An expired entry must leave the gauge as
// soon as its TTL passes, even when no get happens to evict it.
// Falsification: revert the GaugeFunc/liveLen computation to mutation-time Set
// calls and the direct expired-timestamp overwrite below leaves the gauge high
// until a later get, so afterExpire stays above before.
func TestTouchesCacheSizeGauge_CountsLiveEntries(t *testing.T) {
	// Not parallel: mutates the process-global touchesCache + gauge.
	key := "touches::gauge_test_unique_" + time.Now().Format("150405.000000")

	// Ensure the key is absent to start (deterministic baseline).
	globalTouchesCache.mu.Lock()
	globalTouchesCache.lru.Delete(key)
	globalTouchesCache.mu.Unlock()
	before := federatedCoChangeCacheSizeValue(t)

	// set → gauge must increase by 1.
	globalTouchesCache.set(key, []RepoTouch{})
	afterSet := federatedCoChangeCacheSizeValue(t)
	if afterSet-before != 1 {
		t.Errorf("gauge delta after set = %v, want 1", afterSet-before)
	}

	// Force TTL expiry without a get. The lazy gauge must exclude the entry
	// immediately even though it is still physically present in the LRU.
	globalTouchesCache.mu.Lock()
	globalTouchesCache.lru.Set(key, touchesCacheEntry{
		data: []RepoTouch{},
		at:   time.Now().Add(-touchesCacheTTL - time.Second),
	})
	globalTouchesCache.mu.Unlock()

	afterExpire := federatedCoChangeCacheSizeValue(t)
	if afterExpire != before {
		t.Errorf("gauge after TTL expiry without get = %v, want baseline %v", afterExpire, before)
	}

	// The expired entry is still physically evicted on the next get.
	if _, ok := globalTouchesCache.get(key); ok {
		t.Error("expired entry returned as a cache hit")
	}
}
