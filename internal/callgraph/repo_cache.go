package callgraph

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/gob"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	kitcache "github.com/anatolykoptev/go-kit/cache"

	"github.com/anatolykoptev/vaelor/internal/cache"
	"github.com/anatolykoptev/vaelor/internal/ingest"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

const (
	cgCacheTTL     = 5 * time.Minute
	cgCacheMaxSize = 5
)

// cgL2KeyVersion is embedded in the Redis key prefix so a wire-format or
// struct-shape change can invalidate stale L2 entries by bumping it.
//
//	v2: CallGraph.ExternalMethods
//	v3: CallGraph.Files
const cgL2KeyVersion = "v3"

// ResolverVersion identifies the call-edge semantics of this binary. Bump it in
// any change that alters which edges BuildCallGraph / the typed pass produce
// for unchanged source: persisted graphs (AGE meta fingerprint) and shared L2
// entries built by an older resolver are then ignored instead of serving the
// old edges until their TTL expires.
//
//	1: bare-name resolution for every language
//	2: Go call sites resolved under Go's scoping rules (graph_go.go)
//	3: Go `h.field.Method()` resolved through the field's declared type (graph_go_field.go)
//	4: Go methods promoted from an embedded interface field dispatch to its implementers (goanalysis/resolver_dispatch.go)
//	5: Merged graphs preserve distinct same-file method declarations.
//	6: Python qualified calls account for module and class receivers.
//	7: Flow JavaScript files are read with the Flow grammar.
//	8: Python import/local evidence constrains binding and heuristic edges are separated.
//	9: Python/TypeScript import evidence resolves packages, re-exports, classes and super; imported test helpers cross the boundary.
//	10: Python hierarchy resolution uses import-aware TypeRels; TypeScript imports precede directory namesakes.
//	11: Unresolved TypeScript imports degrade to heuristic edges; Python re-exported bases use repository module evidence.
//	12: Qualified Rust paths bind only their impl type or module; local bindings and reference-only callers no longer masquerade as calls.
const ResolverVersion = 12

// cgL2Prefix carries the resolver version so entries cached by an older resolver
// are never read back.
var cgL2Prefix = "gc:callgraph:" + cgL2KeyVersion + "r" + strconv.Itoa(ResolverVersion) + ":"

// cgCacheEntry holds a cached CallGraph and when it was computed.
type cgCacheEntry struct {
	cg *CallGraph
	at time.Time
}

// wireCGEntry is the gob-friendly on-wire format for an L2 entry.
type wireCGEntry struct {
	CG          *CallGraph
	At          time.Time
	ContentHash string
}

// callGraphCache is a small TTL+LRU cache for BuildFromRepo results.
// Parsing all repo files is expensive (15-60s); caching avoids re-parsing
// when multiple tools analyze the same repo in quick succession.
type callGraphCache struct {
	mu  sync.Mutex
	lru *cache.LRU[string, cgCacheEntry]
	l2  kitcache.L2
}

var cgCache = &callGraphCache{
	lru: cache.NewLRU[string, cgCacheEntry](cgCacheMaxSize),
}

// repoContentHashFn is the repo-freshness hash used to stamp and validate L2
// entries. A variable so tests can count the full-tree walks it costs.
var repoContentHashFn = ingest.RepoContentHash

// SetL2 wires the process-level callgraph cache to Redis. Passing an empty
// redisURL disables L2. Called once from cmd/go-code/register.go at startup.
func SetL2(redisURL string) {
	var l2 kitcache.L2
	if redisURL != "" {
		l2 = kitcache.NewRedisL2(redisURL, 0, cgL2Prefix)
	}
	cgCache.mu.Lock()
	defer cgCache.mu.Unlock()
	cgCache.l2 = l2
}

// getWithAt is the primary cache lookup: it returns the cached *CallGraph
// and the entry's at timestamp (when it was cached). BuildFromRepo's
// cache-hit path compares at against the per-root warm registry
// (goTypesWarm, warm_registry.go) to decide whether a pending/failed stamp
// is stale (cached before the root's warm completed) or fresh — the
// round-8 loop guard.
//
// The existing contract stands: c.mu is released before returning, so
// callers may read the graph but must never write it — the write-once rule
// (issue #746) holds: state corrections happen on shallow copies, never on
// the cached pointer. at is a time.Time value, not a pointer — callers
// cannot mutate the LRU entry through it.
func (c *callGraphCache) getWithAt(key, root string) (*CallGraph, time.Time, bool) {
	c.mu.Lock()
	l2 := c.l2
	e, ok := c.lru.Get(key)
	if ok {
		if time.Since(e.at) <= cgCacheTTL {
			at := e.at
			c.mu.Unlock()
			return e.cg, at, true
		}
		c.lru.Delete(key)
	}
	c.mu.Unlock()

	if l2 == nil {
		return nil, time.Time{}, false
	}

	data, err := l2.Get(context.Background(), key)
	if err != nil {
		return nil, time.Time{}, false
	}

	entry, err := decodeCGEntry(data)
	if err != nil {
		return nil, time.Time{}, false
	}

	// Validate content hash before trusting a cross-process L2 entry.
	if repoContentHashFn(root) != entry.ContentHash {
		// Stale L2 entry; delete it to avoid serving it again. A concurrent
		// set may write a fresh entry between the hash check and this Del, so
		// the delete can discard that fresh entry. That costs one rebuild but
		// can never serve stale data, which is acceptable for this best-effort
		// cache with a TTL backstop.
		_ = l2.Del(context.Background(), key)
		return nil, time.Time{}, false
	}

	c.mu.Lock()
	c.lru.Set(key, cgCacheEntry{cg: entry.CG, at: entry.At})
	cg := entry.CG
	at := entry.At
	c.mu.Unlock()
	return cg, at, true
}

// get is the legacy wrapper for callers that do not need the entry's
// timestamp (warmGoTypesCache, tests). Delegates to getWithAt.
func (c *callGraphCache) get(key, root string) (*CallGraph, bool) {
	cg, _, ok := c.getWithAt(key, root)
	return cg, ok
}

func (c *callGraphCache) set(key string, cg *CallGraph, root string) {
	at := time.Now()

	c.mu.Lock()
	c.lru.Set(key, cgCacheEntry{cg: cg, at: at})
	l2 := c.l2
	c.mu.Unlock()

	if l2 != nil {
		// The content hash walks the whole repo and is read only by the L2
		// wire entry; an L1-only process must not pay for it.
		hash := repoContentHashFn(root)
		if data, err := encodeCGEntry(cg, at, hash); err == nil {
			_ = l2.Set(context.Background(), key, data, cgCacheTTL)
		}
	}
}

// liveCacheKey takes the stamp before parsing so a concurrent save cannot
// label an old graph with the next revision. Include the entire source tree
// because typed dispatch can cross the requested language or focus.
func liveCacheKey(ctx context.Context, input TraceRepoInput) (string, error) {
	key := cgCacheKey(input)
	if !ingest.LiveWorktree() {
		return key, nil
	}
	tree, err := ingest.IngestRepo(ctx, ingest.IngestOpts{Root: input.Root})
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, file := range tree.Files {
		fmt.Fprintf(h, "%q:%d:%d\n", file.RelPath, file.Size, file.ModTime.UnixNano())
	}
	for _, name := range []string{"go.mod", "go.sum", "go.work", "go.work.sum"} {
		if info, err := os.Lstat(filepath.Join(input.Root, name)); err == nil {
			fmt.Fprintf(h, "%q:%d:%d\n", name, info.Size(), info.ModTime().UnixNano())
		}
	}
	return fmt.Sprintf("%s::live=%x", key, h.Sum(nil)), nil
}

// cgCacheKey produces a stable cache key from TraceRepoInput fields
// that affect the result: root path, language filter, focus path, and
// the field-access opt-in (changes which edges land in the graph).
func cgCacheKey(input TraceRepoInput) string {
	return fmt.Sprintf("%s::%s::%s::fa=%t", input.Root, input.Language, input.Focus, input.IncludeFieldAccess)
}

// InvalidateBuildCache clears the entire BuildFromRepo cache.
// Used in tests and when a rebuild is explicitly requested.
func InvalidateBuildCache() {
	cgCache.mu.Lock()
	defer cgCache.mu.Unlock()
	cgCache.lru = cache.NewLRU[string, cgCacheEntry](cgCacheMaxSize)
}

// encodeCGEntry serializes a CallGraph, timestamp and content hash to []byte using gob.
func encodeCGEntry(cg *CallGraph, at time.Time, contentHash string) ([]byte, error) {
	var buf bytes.Buffer
	w := wireCGEntry{CG: cg, At: at, ContentHash: contentHash}
	if err := gob.NewEncoder(&buf).Encode(w); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeCGEntry inverts encodeCGEntry.
func decodeCGEntry(data []byte) (*wireCGEntry, error) {
	var w wireCGEntry
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&w); err != nil {
		return nil, err
	}
	relinkCallGraphSymbols(w.CG)
	return &w, nil
}

// symbolKey is the stable identifier BuildCallGraphWithOpts uses indirectly
// to locate a symbol (name, file, and line range). We use it after gob decode
// to collapse separate Caller/Callee pointer copies back into the canonical
// *parser.Symbol values from the decoded Symbols slice.
type symbolKey struct {
	Language  string
	File      string
	StartLine uint32
	EndLine   uint32
	Name      string
	Kind      parser.NodeKind
	Receiver  string
}

func makeSymbolKey(s *parser.Symbol) symbolKey {
	return symbolKey{
		Language:  s.Language,
		File:      s.File,
		StartLine: s.StartLine,
		EndLine:   s.EndLine,
		Name:      s.Name,
		Kind:      s.Kind,
		Receiver:  s.Receiver,
	}
}

// relinkCallGraphSymbols rewrites every Edge.Caller, Edge.Callee and
// ExternalMethods entry to point at the matching *parser.Symbol from cg.Symbols. gob decodes each pointer
// separately, so without this step map[ *parser.Symbol ] consumers see the
// cached graph as childless / everything-dead.
func relinkCallGraphSymbols(cg *CallGraph) {
	if cg == nil || len(cg.Symbols) == 0 {
		return
	}

	idx := make(map[symbolKey]*parser.Symbol, len(cg.Symbols))
	for _, sym := range cg.Symbols {
		k := makeSymbolKey(sym)
		if _, ok := idx[k]; !ok {
			idx[k] = sym
		}
	}

	for i, m := range cg.ExternalMethods {
		if sym, ok := idx[makeSymbolKey(m)]; ok {
			cg.ExternalMethods[i] = sym
		}
	}
	for i := range cg.Edges {
		e := &cg.Edges[i]
		if e.Caller != nil {
			if sym, ok := idx[makeSymbolKey(e.Caller)]; ok {
				e.Caller = sym
			}
		}
		if e.Callee != nil {
			if sym, ok := idx[makeSymbolKey(e.Callee)]; ok {
				e.Callee = sym
			}
		}
	}
}
