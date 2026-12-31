// Package research implements code-research: multi-signal retrieval that combines
// keyword (BM25F), semantic (vector embeddings), import-DAG graph expansion, and
// token-budget pruning to produce a compact, LLM-ready context from a repository.
//
// Pipeline: seeds(BM25F+embed+RRF) → DAG expand → prune → Aider-style map
package research

import (
	"context"

	"github.com/anatolykoptev/vaelor/internal/embeddings"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// EmbedClient is the minimal interface the research package needs from an
// embedding provider. Satisfied by *embed.Client (go-kit/embed) via structural
// typing.
type EmbedClient interface {
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

// EmbedStore is the minimal interface the research package needs from a
// vector store. Satisfied by *embeddings.Store.
type EmbedStore interface {
	Search(ctx context.Context, vec []float32, opts embeddings.SearchOpts) ([]embeddings.SearchResult, error)
}

// SymbolSearcher finds indexed symbols whose names match query keywords.
// Enables pg_trgm symbol name augmentation — catches functions with abbreviated
// names that vector search misses (e.g. "init" -> "initializes"). Optional.
// Satisfied by *embeddings.Store (structural typing).
type SymbolSearcher interface {
	SearchBySymbolName(ctx context.Context, repoKey string, keywords []string, language string, limit int) ([]embeddings.SearchResult, error)
}

// LocalReadLimits contains only the process's numeric local read limits.
// Public comparison never needs configured forge, model or authentication clients.
type LocalReadLimits struct {
	MaxFileBytes int64
	MaxRepoBytes int64
}

// Input holds parameters for a code-research request.
type Input struct {
	// Root is the local path to the (already-cloned) repository.
	Root string

	// LocalReadLimits applies to the isolated static comparison. Zero uses its defaults.
	LocalReadLimits LocalReadLimits

	// Query is the natural-language or keyword query.
	Query string

	// Language limits analysis to files of this language. Optional.
	Language string

	// MaxTokens is the approximate token budget for the output map.
	// 0 uses DefaultMaxTokens.
	MaxTokens int

	// ExpandHops is the number of import-graph hops from seed files.
	// 0 uses DefaultExpandHops.
	ExpandHops int

	// IncludeBody includes full symbol bodies in the output map.
	IncludeBody bool

	// FileGlob restricts analysis to files matching this glob (e.g.
	// "internal/**", "pkg/foo/*.go"). Empty = no filter.
	FileGlob string

	// IncludeTests controls whether *_test.go / test files are indexed.
	// Default false — test files are usually noise for "how does X work"
	// queries. Set true to include them.
	IncludeTests bool

	// IncludeCallGraph enables a second BFS expansion pass using call edges
	// (callers + callees) in addition to import-DAG edges. Slower but higher
	// precision for "what calls X" queries. Results are merged with the import
	// expansion, keeping the shorter distance when both reach the same file.
	IncludeCallGraph bool

	// FindReuse fills Result.Reuse with existing implementations to check
	// before writing a new one. Shared helpers and caller sites also need
	// IncludeCallGraph; without a graph only direct matches are returned and
	// Result.Warnings says so.
	FindReuse bool

	// StaticCalls, with FindReuse, resolves callers from the call sites of the
	// request's own parse. It replaces Deps.BuildCallGraph: no second parse, no
	// type information, no background work. Result.Warnings states the limits.
	StaticCalls bool

	// Local comparisons need literal declarations before ranking and
	// cite calls only. General reuse also finds callbacks.
	localComparison bool

	// Only the public comparison may complete local terms from direct calls.
	// History selectors and ordinary reuse queries keep their own semantics.
	githubComparison bool

	// FromFile is an optional, in-scope source path for dependency hints.
	FromFile string
}

// DefaultMaxTokens is the default token budget (~8k tokens ≈ comfortable context).
const DefaultMaxTokens = 8000

// DefaultExpandHops is the default number of import-graph hops.
const DefaultExpandHops = 2

// Result is the output of a code-research request.
type Result struct {
	// Seeds are symbols directly matching the query (from BM25F / embed).
	Seeds []SeedSymbol

	// Graph is the DAG-expanded set of related files, ordered by relevance.
	Graph []LinkedFile

	// Map is the Aider-style compact text representation for LLM consumption.
	Map string

	// EstimatedTokens is the estimated token count of Map.
	EstimatedTokens int

	// PrunedFiles is the number of files dropped by the token-budget pruner.
	PrunedFiles int

	// Mode describes which signals were active: "full", "no-embed", "keyword-only".
	Mode string

	// Warnings carries meta-signals about the analysis tier, e.g. a
	// go/types warming note when the call-graph was built on a cold cache.
	// Surfaced in the XML response so the agent knows to retry for the
	// enhanced tier. Does not affect what is computed — purely informational.
	Warnings []string

	// Reuse lists existing implementations of the queried behaviour, direct
	// matches first, then shared helpers. Only set when Input.FindReuse is true;
	// empty when nothing matched well enough.
	Reuse []ReuseCandidate
}

// Values of ReuseCandidate.Relation.
const (
	// ReuseDirect marks a symbol that matches the query itself.
	ReuseDirect = "direct"
	// ReuseShared marks a helper reached through call edges from direct matches.
	ReuseShared = "shared"
)

// ReuseCandidate is an existing symbol worth reading before writing a new one.
// It is a lead, not proof of equivalence, and never a reason to delete code.
type ReuseCandidate struct {
	// Symbol is the source declaration, retained only for local overlap checks.
	Symbol    *parser.Symbol `json:"-" xml:"-"`
	Placement string         // directory/import relationship to FromFile
	File      string         // path relative to repo root
	Name      string
	Kind      string
	Receiver  string
	Line      int    // declaration line
	Relation  string // ReuseDirect or ReuseShared
	Reason    string // the evidence, in words
	// Callers are sample call sites, direct matches first.
	Callers []ReuseRef
	// CallerCount is the number of distinct callers within the request's scope.
	CallerCount int
}

// ReuseRef is a place where a ReuseCandidate is referenced.
type ReuseRef struct {
	File     string // path relative to repo root
	Name     string // enclosing function
	Receiver string
	Line     int // call site line
}

// SeedSymbol is a symbol that directly matched the query.
type SeedSymbol struct {
	File   string
	Name   string
	Kind   string
	Line   int
	Score  float64 // RRF or BM25F score
	Source string  // "semantic", "keyword", or "hybrid"
}

// LinkedFile is a file reached via import-DAG expansion from a seed.
type LinkedFile struct {
	RelPath   string           // path relative to repo root
	Distance  int              // hop distance from nearest seed (0 = seed file itself)
	WhyLinked string           // human-readable explanation, e.g. "imports seed internal/parser"
	Symbols   []*parser.Symbol // symbols in this file relevant to the query
	Score     float64          // combined relevance score after decay
}
