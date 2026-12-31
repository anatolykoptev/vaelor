package ranking

import (
	"math"
	"strings"
)

const (
	// QuerySeedPersonalizationWeight is the personalization weight assigned to
	// each query-matched candidate symbol (Aider's chat-file multiplier ~50).
	QuerySeedPersonalizationWeight = 50.0

	symbolKeyDelim          = "\x00"
	commonSymbolThreshold   = 5
	privateSymbolMultiplier = 0.1
	commonSymbolMultiplier  = 0.1
	seedMatchMultiplier     = 10.0
)

// SymbolNode is a graph node for symbol-level PageRank.
type SymbolNode struct {
	Name string
	File string
}

// SymbolCallEdge is a directed symbol-level CALLS edge.
type SymbolCallEdge struct {
	CallerName string
	CallerFile string
	CalleeName string
	CalleeFile string
}

// SymbolKey returns the canonical identity key for a symbol in a repository.
func SymbolKey(name, file string) string {
	return name + symbolKeyDelim + file
}

// SplitSymbolKey splits a key produced by SymbolKey.
func SplitSymbolKey(key string) (name, file string) {
	parts := strings.SplitN(key, symbolKeyDelim, 2)
	if len(parts) != 2 {
		return key, ""
	}
	return parts[0], parts[1]
}

// BuildWeightedSymbolGraph builds a directed caller→callee graph with the
// Aider repomap.py edge-weight heuristics: sqrt(num_refs) damping, private
// (_prefix) discount, common-name (>5 definitions) discount, and a x10 boost
// for edges into query-seeded symbols. Every node is present in the adjacency
// map, including nodes with no outgoing edges.
func BuildWeightedSymbolGraph(
	nodes []SymbolNode,
	edges []SymbolCallEdge,
	seeds map[string]float64,
) map[string]map[string]float64 {
	numRefs := countInboundSymbolRefs(edges)
	defCount := countSymbolDefinitions(nodes)
	weighted := emptySymbolAdjacency(nodes)

	for _, edge := range edges {
		if !validSymbolEdge(edge) {
			continue
		}
		callerKey := SymbolKey(edge.CallerName, edge.CallerFile)
		calleeKey := SymbolKey(edge.CalleeName, edge.CalleeFile)
		if weighted[callerKey] == nil {
			weighted[callerKey] = make(map[string]float64)
		}
		weighted[callerKey][calleeKey] += symbolEdgeWeight(edge, calleeKey, numRefs, defCount, seeds)
	}
	return weighted
}

// countInboundSymbolRefs counts inbound references per callee key. Aider's
// num_refs is per referring file; vaelor's persistent symbol graph stores one
// CALLS edge per caller, so the inbound edge count is the available analogue
// at query time.
func countInboundSymbolRefs(edges []SymbolCallEdge) map[string]int {
	numRefs := make(map[string]int)
	for _, edge := range edges {
		if edge.CalleeName == "" || edge.CalleeFile == "" {
			continue
		}
		numRefs[SymbolKey(edge.CalleeName, edge.CalleeFile)]++
	}
	return numRefs
}

func countSymbolDefinitions(nodes []SymbolNode) map[string]int {
	filesByName := make(map[string]map[string]struct{})
	defCount := make(map[string]int)
	for _, node := range nodes {
		files := filesByName[node.Name]
		if files == nil {
			files = make(map[string]struct{})
			filesByName[node.Name] = files
		}
		if _, ok := files[node.File]; ok {
			continue
		}
		files[node.File] = struct{}{}
		defCount[node.Name]++
	}
	return defCount
}

func emptySymbolAdjacency(nodes []SymbolNode) map[string]map[string]float64 {
	weighted := make(map[string]map[string]float64, len(nodes))
	for _, node := range nodes {
		key := SymbolKey(node.Name, node.File)
		if _, ok := weighted[key]; !ok {
			weighted[key] = make(map[string]float64)
		}
	}
	return weighted
}

func validSymbolEdge(edge SymbolCallEdge) bool {
	return edge.CallerName != "" && edge.CallerFile != "" && edge.CalleeName != "" && edge.CalleeFile != ""
}

func symbolEdgeWeight(
	edge SymbolCallEdge,
	calleeKey string,
	numRefs map[string]int,
	defCount map[string]int,
	seeds map[string]float64,
) float64 {
	refs := max(numRefs[calleeKey], 1)
	weight := math.Sqrt(float64(refs))
	if strings.HasPrefix(edge.CalleeName, "_") {
		weight *= privateSymbolMultiplier
	}
	if defCount[edge.CalleeName] > commonSymbolThreshold {
		weight *= commonSymbolMultiplier
	}
	if _, ok := seeds[calleeKey]; ok {
		weight *= seedMatchMultiplier
	}
	return weight
}
