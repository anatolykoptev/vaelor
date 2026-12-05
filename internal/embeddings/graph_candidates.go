package embeddings

// graph_candidates.go — Graph-candidate arm for semantic_search (Phase 1 of the
// graph-first retrieval plan, 2026-06-02).
//
// GraphCandidates proposes candidates from three sub-generators:
//
//	(a) Query-seeded Personalized PageRank over the symbol CALLS graph — one AGE
//	    round-trip scans the compact adjacency, seeds symbols whose name OR file
//	    contains a query keyword, and ranks their weighted call neighbourhood.
//	(b) 2-hop CALLS neighbors of the strongest dense seeds — bounded by maxHops and
//	    fanOutCap to prevent combinatorial blow-up on dense call-hubs.
//	(c) Same-community members of the top dense seed — community is a vertex property
//	    stored by injectCommunities (codegraph/community.go) at index time.
//
// When RRF_WEIGHT_GRAPH == 0 (dark-launch default) the caller skips this function
// entirely — no latency cost. GraphCandidates is only called when weight > 0.

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anatolykoptev/vaelor/internal/graphx"
	"github.com/anatolykoptev/vaelor/internal/ranking"
	"github.com/anatolykoptev/vaelor/internal/strutil"
)

// graphRowColsExt is the number of columns returned by the extended graph arm
// queries that return (name, file, kind, community).
const graphRowColsExt = 4

// graphRowColsBase is the number of columns returned by basic graph arm
// queries that return (name, file, kind).
const graphRowColsBase = 3

const (
	// personalizedGraphIterations is in the 30-50 convergence range recommended
	// for Personalized PageRank on larger graphs (Aider/NetworkX use up to 100).
	personalizedGraphIterations = 40
	personalizedGraphDamping    = 0.85
	graphAdjacencyRowCols       = 6
)

// defaultGraphMaxHops is the hop depth for CALLS traversal (sub-arm b).
// Kept at 2 per the risk mitigation in the plan — increase only after measuring
// p99 latency at weight > 0.
const defaultGraphMaxHops = 2

// defaultGraphFanOutCap is the per-seed CALLS neighbor cap to bound the result
// set size from a dense call-hub.
const defaultGraphFanOutCap = 10

// defaultGraphTopSeeds is the number of top dense seeds used for sub-arms (b)
// and (c). Using only the top-3 bounds the number of Cypher queries.
const defaultGraphTopSeeds = 3

// defaultGraphTopK is the maximum total candidates returned from GraphCandidates
// when GraphCandidatesOpts.TopK is unset.
const defaultGraphTopK = 20

// GraphCandidatesOpts controls the graph-candidate generation.
// Zero values use the package defaults above.
type GraphCandidatesOpts struct {
	// MaxHops is the hop depth for the CALLS traversal (sub-arm b). Default 2.
	MaxHops int
	// FanOutCap is the per-seed CALLS result cap (sub-arm b). Default 10.
	FanOutCap int
	// TopSeeds is the number of dense seeds to use for sub-arms (b) and (c). Default 3.
	TopSeeds int
	// TopK is the maximum total candidates returned. Default 20.
	TopK int
}

func (o *GraphCandidatesOpts) hops() int {
	if o == nil || o.MaxHops <= 0 {
		return defaultGraphMaxHops
	}
	return o.MaxHops
}

func (o *GraphCandidatesOpts) fanOut() int {
	if o == nil || o.FanOutCap <= 0 {
		return defaultGraphFanOutCap
	}
	return o.FanOutCap
}

func (o *GraphCandidatesOpts) topSeeds() int {
	if o == nil || o.TopSeeds <= 0 {
		return defaultGraphTopSeeds
	}
	return o.TopSeeds
}

func (o *GraphCandidatesOpts) topK() int {
	if o == nil || o.TopK <= 0 {
		return defaultGraphTopK
	}
	return o.TopK
}

// GraphCandidates generates graph-arm candidates from three sub-generators and
// returns them as []GraphHit ready for MergeRRF's graph arm.
//
// graphName is the AGE graph name (codegraph.GraphNameFor(repoKey)).
// queryTerms is the list of keywords extracted from the user query.
// seeds is the ordered dense search results (top-N used for sub-arms b+c).
// prSignals is retained in the call signature for the existing caller/test
// seam, but is not consumed here: sub-arm (a) computes query-time PPR from the
// adjacency scan instead of ordering the pre-fetched static PageRank batch.
// opts controls hop depth, fan-out, seed count, and topK.
//
// Returns nil on any AGE error — the caller falls back to 3-arm behavior.
// Performance contract: 3 Cypher round-trips maximum (sub-arms a, b, and c).
// Sub-arm (a) scans the compact symbol/CALLS adjacency in its one round-trip.
func (e *Expander) GraphCandidates(
	ctx context.Context,
	graphName string,
	queryTerms []string,
	seeds []SearchResult,
	prSignals []graphx.Signal,
	opts *GraphCandidatesOpts,
) []GraphHit {
	t0 := time.Now()
	seen := buildSeedSet(seeds)

	var (
		hitsPR   []GraphHit
		hitsHop  []GraphHit
		hitsComm []GraphHit
	)

	hitsPR = e.graphSubArmPageRank(ctx, graphName, queryTerms, seen, opts.topK())
	hitsHop = e.graphSubArmCalls(ctx, graphName, seeds, seen, opts)
	hitsComm = e.graphSubArmCommunity(ctx, graphName, seeds, seen, opts.topK())

	all := mergeGraphHits(hitsPR, hitsHop, hitsComm, opts.topK())

	RecordGraphCandidates(len(hitsPR), len(hitsHop), len(hitsComm), len(all), time.Since(t0).Seconds())
	return all
}

// buildSeedSet builds a dedup set keyed by "file:name" from the dense seeds.
func buildSeedSet(seeds []SearchResult) map[string]bool {
	seen := make(map[string]bool, len(seeds))
	for _, s := range seeds {
		seen[s.FilePath+":"+s.SymbolName] = true
	}
	return seen
}

// graphSubArmPageRank computes query-seeded Personalized PageRank over the
// symbol CALLS graph and returns the highest-ranked symbols. One AGE round-trip
// scans every Symbol with its outgoing CALLS edges; seeds are the symbols whose
// name OR file contains a query keyword. This replaces ordering query-matched
// symbols by the index-time unpersonalized s.pagerank value: ranking is now
// local to the query while still propagating mass to high-centrality callees
// (Aider's repomap.py pattern).
//
// The full-graph scan is deliberately bounded by the graph-arm dark launch:
// GraphCandidates is only called when RRF_WEIGHT_GRAPH > 0. Row count is
// O(symbols + outgoing CALLS edges), not the Cartesian product.
func (e *Expander) graphSubArmPageRank(
	ctx context.Context,
	graphName string,
	queryTerms []string,
	seen map[string]bool,
	limit int,
) []GraphHit {
	if len(queryTerms) == 0 || limit <= 0 {
		return nil
	}

	const cols = "name agtype, file agtype, kind agtype, callee_name agtype, callee_file agtype, pagerank agtype"
	rows := e.execCypherN(ctx, graphName,
		`MATCH (s:Symbol) OPTIONAL MATCH (s)-[:CALLS]->(b:Symbol) `+
			`RETURN s.name, s.file, s.kind, b.name, b.file, s.pagerank`,
		cols,
	)
	if len(rows) == 0 {
		return nil
	}

	adj := parseGraphAdjacencyRows(rows)
	seeds := symbolQuerySeeds(adj.nodes, queryTerms)
	if len(seeds) == 0 {
		return nil
	}

	weighted := ranking.BuildWeightedSymbolGraph(adj.nodes, adj.edges, seeds)
	scores := ranking.WeightedPersonalizedPageRank(
		weighted, seeds, personalizedGraphIterations, personalizedGraphDamping,
	)
	return rankedGraphHits(scores, adj, seen, limit)
}

// symbolAdjacency is the in-memory caller→callee adjacency reconstructed from
// the one AGE scan, plus per-symbol display/tie-break metadata.
type symbolAdjacency struct {
	nodes    []ranking.SymbolNode
	edges    []ranking.SymbolCallEdge
	kinds    map[string]string
	staticPR map[string]float64
}

func parseGraphAdjacencyRows(rows [][]string) symbolAdjacency {
	nodesByKey := make(map[string]ranking.SymbolNode)
	kinds := make(map[string]string)
	staticPR := make(map[string]float64)
	edges := make([]ranking.SymbolCallEdge, 0, len(rows))

	for _, row := range rows {
		if len(row) < graphAdjacencyRowCols {
			continue
		}
		name := strutil.UnquoteAgtype(row[0])
		file := strutil.UnquoteAgtype(row[1])
		kind := strutil.UnquoteAgtype(row[2])
		if isNullAgtype(kind) {
			kind = ""
		}
		if isNullAgtype(name) || isNullAgtype(file) {
			continue
		}

		key := ranking.SymbolKey(name, file)
		nodesByKey[key] = ranking.SymbolNode{Name: name, File: file}
		kinds[key] = kind
		staticPR[key] = parseAgtypeFloat(row[5])

		calleeName := strutil.UnquoteAgtype(row[3])
		calleeFile := strutil.UnquoteAgtype(row[4])
		if isNullAgtype(calleeName) || isNullAgtype(calleeFile) {
			continue
		}
		edges = append(edges, ranking.SymbolCallEdge{
			CallerName: name, CallerFile: file,
			CalleeName: calleeName, CalleeFile: calleeFile,
		})
		calleeKey := ranking.SymbolKey(calleeName, calleeFile)
		if _, ok := nodesByKey[calleeKey]; !ok {
			nodesByKey[calleeKey] = ranking.SymbolNode{Name: calleeName, File: calleeFile}
		}
	}

	nodes := make([]ranking.SymbolNode, 0, len(nodesByKey))
	for _, node := range nodesByKey {
		nodes = append(nodes, node)
	}
	return symbolAdjacency{nodes: nodes, edges: edges, kinds: kinds, staticPR: staticPR}
}

type scoredGraphHit struct {
	hit      GraphHit
	score    float64
	staticPR float64
}

func rankedGraphHits(
	scores map[string]float64,
	adj symbolAdjacency,
	seen map[string]bool,
	limit int,
) []GraphHit {
	scored := make([]scoredGraphHit, 0, len(scores))
	for key, score := range scores {
		if score <= 0 {
			continue
		}
		name, file := ranking.SplitSymbolKey(key)
		if name == "" || file == "" {
			continue
		}
		dedupKey := file + ":" + name
		if seen[dedupKey] {
			continue
		}
		scored = append(scored, scoredGraphHit{
			hit: GraphHit{
				FilePath:   file,
				SymbolName: name,
				SymbolKind: adj.kinds[key],
			},
			score:    score,
			staticPR: adj.staticPR[key],
		})
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		if scored[i].staticPR != scored[j].staticPR {
			return scored[i].staticPR > scored[j].staticPR
		}
		if scored[i].hit.FilePath != scored[j].hit.FilePath {
			return scored[i].hit.FilePath < scored[j].hit.FilePath
		}
		return scored[i].hit.SymbolName < scored[j].hit.SymbolName
	})

	hits := make([]GraphHit, 0, min(limit, len(scored)))
	for _, item := range scored {
		if len(hits) >= limit {
			break
		}
		key := item.hit.FilePath + ":" + item.hit.SymbolName
		seen[key] = true
		hits = append(hits, item.hit)
	}
	return hits
}

// symbolQuerySeeds marks symbols whose name or file contains any query term.
// The matching rule intentionally mirrors the previous Cypher keyword filter;
// unlike that filter, these symbols are personalization seeds rather than the
// only symbols allowed in the result.
func symbolQuerySeeds(nodes []ranking.SymbolNode, queryTerms []string) map[string]float64 {
	terms := make([]string, 0, len(queryTerms))
	for _, term := range queryTerms {
		if term = strings.ToLower(term); term != "" {
			terms = append(terms, term)
		}
	}
	if len(terms) == 0 {
		return nil
	}

	seeds := make(map[string]float64)
	for _, node := range nodes {
		lowerName := strings.ToLower(node.Name)
		lowerFile := strings.ToLower(node.File)
		for _, term := range terms {
			if strings.Contains(lowerName, term) || strings.Contains(lowerFile, term) {
				seeds[ranking.SymbolKey(node.Name, node.File)] = ranking.QuerySeedPersonalizationWeight
				break
			}
		}
	}
	return seeds
}

// isNullAgtype reports empty, openCypher-null, and SQL-stringified NULL forms.
func isNullAgtype(v string) bool {
	return v == "" || v == "null" || v == "<nil>"
}

// parseAgtypeFloat parses a numeric agtype value; null and malformed values
// are zero so they only lose tie-breaks.
func parseAgtypeFloat(raw string) float64 {
	v := strutil.UnquoteAgtype(raw)
	if isNullAgtype(v) {
		return 0
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return 0
	}
	return f
}

// graphSubArmCalls runs a CALLS*1..N Cypher query for the top-N dense seeds,
// collecting up to fanOutCap neighbors per seed.
func (e *Expander) graphSubArmCalls(
	ctx context.Context,
	graphName string,
	seeds []SearchResult,
	seen map[string]bool,
	opts *GraphCandidatesOpts,
) []GraphHit {
	topN := opts.topSeeds()
	if topN > len(seeds) {
		topN = len(seeds)
	}
	if topN == 0 {
		return nil
	}

	hops := opts.hops()
	fanOut := opts.fanOut()
	maxN := opts.topK()

	var hits []GraphHit
	for i := 0; i < topN && len(hits) < maxN; i++ {
		seed := seeds[i]
		seedName := escapeCypherName(seed.SymbolName)
		cypher := fmt.Sprintf(
			`MATCH (a)-[:CALLS*1..%d]->(b) WHERE a.name = '%s' RETURN b.name, b.file, b.kind LIMIT %d`,
			hops, seedName, fanOut,
		)
		rows := e.execCypher(ctx, graphName, cypher)
		for _, row := range rows {
			if len(hits) >= maxN {
				break
			}
			if len(row) < graphRowColsBase {
				continue
			}
			name := strutil.UnquoteAgtype(row[0])
			file := strutil.UnquoteAgtype(row[1])
			kind := strutil.UnquoteAgtype(row[2])
			if name == "" || file == "" {
				continue
			}
			key := file + ":" + name
			if seen[key] {
				continue
			}
			seen[key] = true
			hits = append(hits, GraphHit{
				FilePath:   file,
				SymbolName: name,
				SymbolKind: kind,
			})
		}
	}
	return hits
}

// graphSubArmCommunity fetches same-community members for the top seed's community.
// The community is embedded as `s.community` vertex property by injectCommunities
// (codegraph/community.go) at index time.
//
// Two AGE round-trips:
//  1. A 4-column lookup (name, file, kind, community) to resolve the top seed's
//     community ID. Uses execCypherN with a matching 4-column AS-clause — AGE
//     requires RETURN arity == AS-clause arity exactly.
//  2. A 3-column member fetch (name, file, kind) for all symbols in that community.
func (e *Expander) graphSubArmCommunity(
	ctx context.Context,
	graphName string,
	seeds []SearchResult,
	seen map[string]bool,
	limit int,
) []GraphHit {
	if len(seeds) == 0 {
		return nil
	}

	// Fetch the community of the top seed from the graph.
	// RETURN has 4 columns → AS-clause must also declare 4 columns.
	topSeedName := escapeCypherName(seeds[0].SymbolName)
	commQuery := fmt.Sprintf(
		`MATCH (s:Symbol) WHERE s.name = '%s' RETURN s.name, s.file, s.kind, s.community LIMIT 1`,
		topSeedName,
	)
	rows := e.execCypherN(ctx, graphName, commQuery,
		"name agtype, file agtype, kind agtype, community agtype")
	if len(rows) == 0 || len(rows[0]) < graphRowColsExt {
		return nil
	}
	community := strutil.UnquoteAgtype(rows[0][3])
	if community == "" || community == "null" {
		return nil
	}

	// Fetch up to limit symbols in the same community (3-column query).
	memberQuery := fmt.Sprintf(
		`MATCH (s:Symbol) WHERE s.community = '%s' RETURN s.name, s.file, s.kind LIMIT %d`,
		escapeCypherName(community), limit,
	)
	memberRows := e.execCypher(ctx, graphName, memberQuery)

	var hits []GraphHit
	for _, row := range memberRows {
		if len(hits) >= limit {
			break
		}
		if len(row) < graphRowColsBase {
			continue
		}
		name := strutil.UnquoteAgtype(row[0])
		file := strutil.UnquoteAgtype(row[1])
		kind := strutil.UnquoteAgtype(row[2])
		if name == "" || file == "" {
			continue
		}
		key := file + ":" + name
		if seen[key] {
			continue
		}
		seen[key] = true
		hits = append(hits, GraphHit{
			FilePath:   file,
			SymbolName: name,
			SymbolKind: kind,
		})
	}
	return hits
}

// mergeGraphHits concatenates the three sub-arm slices, deduplicating by
// "file:name" key. The order is: pagerank hits first (highest signal fidelity),
// then calls2hop, then community. Bounded by limit.
func mergeGraphHits(pr, calls, comm []GraphHit, limit int) []GraphHit {
	seen := make(map[string]bool, len(pr)+len(calls)+len(comm))
	out := make([]GraphHit, 0, limit)
	for _, group := range [][]GraphHit{pr, calls, comm} {
		for _, h := range group {
			if len(out) >= limit {
				return out
			}
			key := h.FilePath + ":" + h.SymbolName
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, h)
		}
	}
	return out
}

// escapeCypherName escapes a string for safe inline use as a Cypher string
// literal (single-quoted context). This is defense-in-depth: the primary guard
// is that callers feed keywords through lextoken.KeywordTokenize, which reduces
// input to [a-z0-9]+ before they reach here. escapeCypherName therefore only
// covers the literal-quote/backslash class for direct symbol-name insertions.
//
// Delegate of strutil.EscapeCypher — the single implementation shared with
// codegraph (#808). Dollar-quote breakout needs no handling here:
// wrapCypherSQL derives a tag absent from the assembled body (#802).
func escapeCypherName(name string) string { return strutil.EscapeCypher(name) }
