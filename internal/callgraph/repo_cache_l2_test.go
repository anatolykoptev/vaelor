package callgraph

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	kitcache "github.com/anatolykoptev/go-kit/cache"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

// fakeL2 is an in-memory implementation of kitcache.L2 for tests.
type fakeL2 struct {
	mu   sync.Mutex
	data map[string][]byte
	gets int
	sets int
	dels int
}

func newFakeL2() *fakeL2 {
	return &fakeL2{data: make(map[string][]byte)}
}

func (f *fakeL2) Get(ctx context.Context, key string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if v, ok := f.data[key]; ok {
		return bytes.Clone(v), nil
	}
	return nil, kitcache.ErrCacheMiss
}

func (f *fakeL2) Set(ctx context.Context, key string, data []byte, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets++
	f.data[key] = bytes.Clone(data)
	return nil
}

func (f *fakeL2) Del(ctx context.Context, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dels++
	delete(f.data, key)
	return nil
}

func (f *fakeL2) Close() error { return nil }

func installFakeCGL2(t *testing.T) *fakeL2 {
	t.Helper()
	InvalidateBuildCache()
	old := cgCache.l2
	fake := newFakeL2()
	cgCache.l2 = fake
	t.Cleanup(func() {
		InvalidateBuildCache()
		cgCache.l2 = old
	})
	return fake
}

// TestCallGraphCache_SetL2Empty leaves L2 nil when RedisURL is empty.
func TestCallGraphCache_SetL2Empty(t *testing.T) {
	InvalidateBuildCache()
	cgCache.l2 = &fakeL2{}
	SetL2("")
	if cgCache.l2 != nil {
		t.Fatalf("SetL2(\"\") must leave L2 nil, got %T", cgCache.l2)
	}
}

// TestCallGraphCache_L1HitDoesNotTouchL2 verifies a cached entry is served
// from L1 without querying L2.
func TestCallGraphCache_L1HitDoesNotTouchL2(t *testing.T) {
	fake := installFakeCGL2(t)

	cg := &CallGraph{Tier: "basic", Backend: BackendTreeSitter}
	cgCache.set("repo", cg, "")
	if fake.sets != 1 {
		t.Fatalf("set should write to L2 exactly once, got sets=%d", fake.sets)
	}

	getsBefore := fake.gets
	got, ok := cgCache.get("repo", "")
	if !ok {
		t.Fatalf("expected L1 hit")
	}
	if got != cg {
		t.Fatalf("L1 hit returned wrong pointer")
	}
	if fake.gets != getsBefore {
		t.Fatalf("L1 hit should not query L2: got %d extra L2.Get calls", fake.gets-getsBefore)
	}
}

// TestCallGraphCache_L2HitRepopulatesL1 verifies that an L2 hit deserializes
// the entry and repopulates L1.
func TestCallGraphCache_L2HitRepopulatesL1(t *testing.T) {
	fake := installFakeCGL2(t)

	cg := &CallGraph{
		Tier:    "enhanced",
		Backend: BackendGoTypes,
		Edges: []CallEdge{
			{Caller: parserSymbol("main"), Callee: parserSymbol("util"), CalleeName: "util", Line: 10},
		},
		UsesIndex: map[string][]string{"foo.astro": {"bar.astro"}},
	}
	key := "repo::go:::fa=false"
	cgCache.set(key, cg, "")
	if fake.sets != 1 {
		t.Fatalf("set should write to L2 exactly once, got sets=%d", fake.sets)
	}

	// Clear L1 to force an L2 hit.
	InvalidateBuildCache()

	getsBefore := fake.gets
	got, ok := cgCache.get(key, "")
	if !ok {
		t.Fatalf("expected L2 hit")
	}
	if got.Tier != cg.Tier || got.Backend != cg.Backend || len(got.Edges) != len(cg.Edges) {
		t.Fatalf("L2 hit returned wrong data: %+v", got)
	}
	if len(got.UsesIndex["foo.astro"]) != 1 {
		t.Fatalf("UsesIndex not round-tripped")
	}

	// L1 should now be repopulated: a second get should not query L2.
	getsBefore = fake.gets
	_, ok = cgCache.get(key, "")
	if !ok {
		t.Fatalf("expected L1 hit after repopulation")
	}
	if fake.gets != getsBefore {
		t.Fatalf("L1 repopulated; expected no L2.Get, got %d", fake.gets-getsBefore)
	}
}

// TestCallGraphCache_RoundTrip verifies encode/decode of CallGraph.
func TestCallGraphCache_RoundTrip(t *testing.T) {
	cg := &CallGraph{
		Tier:          "enhanced",
		Backend:       BackendGoTypes,
		HookCallbacks: []string{"hook1", "hook2"},
		Symbols: []*parser.Symbol{
			{Name: "main", Kind: "function", Language: "go", File: "/repo/main.go", StartLine: 1, EndLine: 5},
		},
		Edges: []CallEdge{
			{Caller: parserSymbol("main"), Callee: parserSymbol("util"), CalleeName: "util", Line: 3},
		},
		TypeRels: []parser.TypeRelationship{
			{Subject: "Foo", Target: "Bar", Kind: parser.RelImplements, Line: 7, File: "/repo/foo.go"},
		},
		UsesIndex: map[string][]string{"a.astro": {"b.astro"}},
	}
	at := time.Unix(1234567890, 0).UTC()

	contentHash := "expected-hash"
	data, err := encodeCGEntry(cg, at, contentHash)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := decodeCGEntry(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !decoded.At.Equal(at) {
		t.Errorf("timestamp mismatch: %v vs %v", decoded.At, at)
	}
	if decoded.ContentHash != contentHash {
		t.Errorf("content hash mismatch: %q vs %q", decoded.ContentHash, contentHash)
	}
	got := decoded.CG
	if got.Tier != cg.Tier || got.Backend != cg.Backend {
		t.Fatalf("metadata mismatch: %+v", got)
	}
	if len(got.HookCallbacks) != len(cg.HookCallbacks) || got.HookCallbacks[0] != cg.HookCallbacks[0] {
		t.Fatalf("HookCallbacks mismatch: %v", got.HookCallbacks)
	}
	if len(got.Symbols) != 1 || got.Symbols[0].Name != "main" {
		t.Fatalf("Symbols mismatch: %+v", got.Symbols)
	}
	if len(got.Edges) != 1 || got.Edges[0].CalleeName != "util" {
		t.Fatalf("Edges mismatch: %+v", got.Edges)
	}
	if len(got.TypeRels) != 1 || got.TypeRels[0].Target != "Bar" {
		t.Fatalf("TypeRels mismatch: %+v", got.TypeRels)
	}
	if len(got.UsesIndex["a.astro"]) != 1 {
		t.Fatalf("UsesIndex mismatch: %+v", got.UsesIndex)
	}
}

// TestCallGraphCache_L2PointerIdentity verifies that gob-decoding a CallGraph
// restores pointer identity between Edges and the Symbols slice. gob inlines
// each pointee separately, so without a re-link step the endpoints decoded
// from Edges are distinct allocations from those in Symbols, breaking every
// consumer that keys maps by *parser.Symbol identity (trace, deadcode, etc.).
func TestCallGraphCache_L2PointerIdentity(t *testing.T) {
	main := &parser.Symbol{
		Name: "main", Kind: parser.KindFunction, Language: "go",
		File: "/repo/main.go", StartLine: 1, EndLine: 10,
	}
	util := &parser.Symbol{
		Name: "util", Kind: parser.KindFunction, Language: "go",
		File: "/repo/main.go", StartLine: 12, EndLine: 15,
	}
	cg := &CallGraph{
		Symbols: []*parser.Symbol{main, util},
		Edges: []CallEdge{
			{Caller: main, Callee: util, CalleeName: "util", Line: 5},
		},
		ExternalMethods: []*parser.Symbol{util},
	}

	data, err := encodeCGEntry(cg, time.Now(), "")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	decoded, err := decodeCGEntry(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	got := decoded.CG
	if len(got.ExternalMethods) != 1 || !slices.Contains(got.Symbols, got.ExternalMethods[0]) {
		t.Errorf("ExternalMethods pointer identity lost: %v", got.ExternalMethods)
	}
	if len(got.Symbols) != 2 {
		t.Fatalf("expected 2 symbols, got %d", len(got.Symbols))
	}
	if len(got.Edges) != 1 {
		t.Fatalf("expected 1 edge, got %d", len(got.Edges))
	}

	mainIdx, utilIdx := -1, -1
	for i, s := range got.Symbols {
		if s.Name == "main" && s.StartLine == 1 {
			mainIdx = i
		}
		if s.Name == "util" && s.StartLine == 12 {
			utilIdx = i
		}
	}
	if mainIdx == -1 || utilIdx == -1 {
		t.Fatalf("could not locate decoded symbols: main=%d util=%d", mainIdx, utilIdx)
	}

	if got.Edges[0].Caller != got.Symbols[mainIdx] {
		t.Errorf("Caller pointer identity lost: %p != %p", got.Edges[0].Caller, got.Symbols[mainIdx])
	}
	if got.Edges[0].Callee != got.Symbols[utilIdx] {
		t.Errorf("Callee pointer identity lost: %p != %p", got.Edges[0].Callee, got.Symbols[utilIdx])
	}

	// Consumers build adjacency keyed by *parser.Symbol identity; the decoded
	// graph must produce a non-empty callee list for the caller symbol.
	adj := buildCalleeIndex(got.Edges)
	if len(adj[got.Symbols[mainIdx]]) == 0 {
		t.Errorf("buildCalleeIndex empty for caller symbol after L2 decode")
	}
}

// TestCallGraphCache_L2SkipsStaleEntry verifies that an L2 entry whose
// content hash no longer matches is rejected and removed from L2.
func TestCallGraphCache_L2SkipsStaleEntry(t *testing.T) {
	fake := installFakeCGL2(t)

	dir := t.TempDir()
	mainPath := filepath.Join(dir, "main.go")
	if err := os.WriteFile(mainPath, []byte("package main\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	cg := &CallGraph{Tier: "basic", Backend: BackendTreeSitter}
	key := "repo::go:::fa=false"
	cgCache.set(key, cg, dir)
	if fake.sets != 1 {
		t.Fatalf("set should write to L2 exactly once, got sets=%d", fake.sets)
	}

	// Clear L1 and mutate the repo so the cached content hash is stale.
	InvalidateBuildCache()

	if err := os.WriteFile(filepath.Join(dir, "util.go"), []byte("package main\nfunc util() {}\n"), 0o644); err != nil {
		t.Fatalf("write util.go: %v", err)
	}

	got, ok := cgCache.get(key, dir)
	if ok {
		t.Fatalf("expected stale L2 entry to be rejected, got cg=%+v", got)
	}
	if fake.dels != 1 {
		t.Fatalf("expected stale L2 entry to be deleted, got dels=%d", fake.dels)
	}
}

// TestCallGraphCache_GetL2AccessSynchronizedWithWriter exercises the c.l2
// read/write pair under the race detector. The writer mirrors SetL2's
// mutex-protected update with a test double; get must snapshot c.l2 while
// holding c.mu rather than reading it lock-free.
func TestCallGraphCache_GetL2AccessSynchronizedWithWriter(t *testing.T) {
	InvalidateBuildCache()
	cgCache.mu.Lock()
	old := cgCache.l2
	cgCache.l2 = nil
	cgCache.mu.Unlock()
	t.Cleanup(func() {
		InvalidateBuildCache()
		cgCache.mu.Lock()
		cgCache.l2 = old
		cgCache.mu.Unlock()
	})

	const iterations = 2000
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for range iterations {
			_, _ = cgCache.get("missing", "")
			runtime.Gosched()
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		fake := newFakeL2()
		for i := range iterations {
			cgCache.mu.Lock()
			if i%2 == 0 {
				cgCache.l2 = fake
			} else {
				cgCache.l2 = nil
			}
			cgCache.mu.Unlock()
			runtime.Gosched()
		}
	}()
	close(start)
	wg.Wait()
}

// parserSymbol returns a minimal parser.Symbol for test construction.
func parserSymbol(name string) *parser.Symbol {
	return &parser.Symbol{Name: name, Kind: "function", Language: "go", File: "/repo/main.go", StartLine: 1, EndLine: 2}
}

// compile-time guard: fakeL2 implements kitcache.L2.
var _ kitcache.L2 = (*fakeL2)(nil)

// TestCallGraphCache_SetHashesRepoOnlyForL2 pins that a cache write walks and
// hashes the whole repository only when an L2 entry will carry the hash. The
// hash is read only by the L2 wire entry (validated on a cross-process hit); a
// process without Redis used to pay a full-tree walk, one open per file, on
// every cold build for a value it threw away.
func TestCallGraphCache_SetHashesRepoOnlyForL2(t *testing.T) {
	calls := 0
	old := repoContentHashFn
	repoContentHashFn = func(root string) string {
		calls++
		return "hash-of-" + root
	}
	t.Cleanup(func() { repoContentHashFn = old })

	cg := &CallGraph{Tier: "basic", Backend: BackendTreeSitter}

	InvalidateBuildCache()
	oldL2 := cgCache.l2
	cgCache.l2 = nil
	t.Cleanup(func() { InvalidateBuildCache(); cgCache.l2 = oldL2 })
	cgCache.set("repo-no-l2", cg, "/r")
	if calls != 0 {
		t.Fatalf("set without L2 hashed the repo %d time(s); the hash has no reader", calls)
	}
	if _, ok := cgCache.get("repo-no-l2", "/r"); !ok {
		t.Fatalf("L1 entry must still be written without L2")
	}

	fake := installFakeCGL2(t)
	cgCache.set("repo-l2", cg, "/r")
	if calls != 1 {
		t.Fatalf("set with L2 hashed the repo %d time(s), want exactly 1", calls)
	}
	data, err := fake.Get(context.Background(), "repo-l2")
	if err != nil {
		t.Fatalf("L2 entry missing: %v", err)
	}
	entry, err := decodeCGEntry(data)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if entry.ContentHash != "hash-of-/r" {
		t.Fatalf("L2 entry carries hash %q, want %q", entry.ContentHash, "hash-of-/r")
	}
}
