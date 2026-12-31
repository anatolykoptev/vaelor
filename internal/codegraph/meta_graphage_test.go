package codegraph

import (
	"context"
	"testing"
	"time"
)

func stubGraphAgeMeta(t *testing.T, fn func(context.Context, *Store, string) (*GraphMeta, error)) {
	t.Helper()
	orig := graphAgeGetMetaFn
	graphAgeGetMetaFn = fn
	ResetGraphAgeMemo()
	t.Cleanup(func() {
		graphAgeGetMetaFn = orig
		ResetGraphAgeMemo()
	})
}

// TestGraphAge_MetaFreshnessStates drives GraphAge itself through fresh,
// stale, missing, and exact-TTL-boundary metadata. Patching GraphAge to the
// always-fresh shape from #701 (`return 0, true, nil`) fails the stale,
// missing, and boundary cases.
func TestGraphAge_MetaFreshnessStates(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name      string
		meta      *GraphMeta
		wantFresh bool
		minAge    time.Duration
		maxAge    time.Duration
	}{
		{
			name:      "fresh",
			meta:      &GraphMeta{BuiltAt: now.Add(-2 * time.Second), TTLSeconds: 60},
			wantFresh: true,
			minAge:    time.Second,
			maxAge:    30 * time.Second,
		},
		{
			name:      "stale",
			meta:      &GraphMeta{BuiltAt: now.Add(-2 * time.Hour), TTLSeconds: 3600},
			wantFresh: false,
			minAge:    time.Hour,
			maxAge:    3 * time.Hour,
		},
		{
			name:      "ttl_boundary",
			meta:      &GraphMeta{BuiltAt: now.Add(-time.Hour), TTLSeconds: 3600},
			wantFresh: false,
			minAge:    time.Hour,
			maxAge:    time.Hour + time.Minute,
		},
		{
			name:      "missing",
			meta:      nil,
			wantFresh: false,
			minAge:    0,
			maxAge:    0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := "/graphage-test/" + tc.name
			stubGraphAgeMeta(t, func(context.Context, *Store, string) (*GraphMeta, error) {
				return tc.meta, nil
			})

			age, fresh, err := GraphAge(context.Background(), nil, root)
			if err != nil {
				t.Fatalf("GraphAge: %v", err)
			}
			if fresh != tc.wantFresh {
				t.Errorf("GraphAge fresh = %v, want %v", fresh, tc.wantFresh)
			}
			if tc.meta == nil {
				if age != 0 {
					t.Errorf("GraphAge missing-meta age = %v, want 0", age)
				}
				return
			}
			if age < tc.minAge || age > tc.maxAge {
				t.Errorf("GraphAge age = %v, want within [%v, %v]", age, tc.minAge, tc.maxAge)
			}
		})
	}
}

// TestGraphAge_ExpiredCacheRereadsMeta proves the 5s graphAge cache bounds how
// long a stale answer can be pinned: inside the window the cached stale row is
// reused, but once the entry is past graphAgeCacheTTL GraphAge re-reads metadata
// and observes the fresh row.
func TestGraphAge_ExpiredCacheRereadsMeta(t *testing.T) {
	root := "/graphage-test/cache-expiry"
	now := time.Now()
	staleMeta := &GraphMeta{BuiltAt: now.Add(-2 * time.Hour), TTLSeconds: 3600}
	freshMeta := &GraphMeta{BuiltAt: now, TTLSeconds: 3600}
	currentMeta := staleMeta
	calls := 0

	stubGraphAgeMeta(t, func(context.Context, *Store, string) (*GraphMeta, error) {
		calls++
		return currentMeta, nil
	})

	_, fresh, err := GraphAge(context.Background(), nil, root)
	if err != nil {
		t.Fatalf("GraphAge initial stale read: %v", err)
	}
	if fresh {
		t.Fatal("GraphAge initial read = fresh, want stale")
	}
	if calls != 1 {
		t.Fatalf("meta reads after initial call = %d, want 1", calls)
	}

	currentMeta = freshMeta
	_, fresh, err = GraphAge(context.Background(), nil, root)
	if err != nil {
		t.Fatalf("GraphAge in-window cached read: %v", err)
	}
	if fresh {
		t.Fatal("GraphAge inside cache window = fresh, want cached stale answer")
	}
	if calls != 1 {
		t.Fatalf("meta reads inside cache window = %d, want 1 (cached)", calls)
	}

	graphAgeMemo.mu.Lock()
	entry, ok := graphAgeMemo.entries[root]
	if !ok {
		graphAgeMemo.mu.Unlock()
		t.Fatalf("graphAgeMemo entry for %q missing", root)
	}
	entry.at = time.Now().Add(-graphAgeCacheTTL - time.Millisecond)
	graphAgeMemo.entries[root] = entry
	graphAgeMemo.mu.Unlock()

	age, fresh, err := GraphAge(context.Background(), nil, root)
	if err != nil {
		t.Fatalf("GraphAge expired-cache read: %v", err)
	}
	if !fresh {
		t.Fatal("GraphAge after cache expiry = stale, want re-read fresh metadata")
	}
	if calls != 2 {
		t.Fatalf("meta reads after cache expiry = %d, want 2", calls)
	}
	if age < 0 || age > 30*time.Second {
		t.Errorf("GraphAge fresh age = %v, want within [0, 30s]", age)
	}
}
