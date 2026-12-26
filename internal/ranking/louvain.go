package ranking

const (
	maxLouvainPasses = 50
	maxLevels        = 10
)

// Louvain performs community detection on an undirected graph using the Louvain
// modularity optimization algorithm. Input is an adjacency list (same format as
// PageRank). Returns a map from node to community ID (0-indexed). Returns nil
// for empty input. Uses multi-level graph contraction for better cluster separation.
func Louvain(graph map[string][]string) map[string]int {
	return LouvainWithResolution(graph, 1.0)
}

// coreLouvainGamma is coreLouvain with a resolution parameter γ.
// γ > 1.0 → more smaller communities; γ < 1.0 → fewer larger communities.
func coreLouvainGamma(adj map[string][]string, nodes []string, gamma float64) map[string]int {
	if len(adj) == 0 {
		return map[string]int{}
	}

	degree := make(map[string]int, len(adj))
	twoM := 0
	for _, node := range nodes {
		degree[node] = len(adj[node])
		twoM += len(adj[node])
	}

	community := make(map[string]int, len(adj))
	for idx, node := range nodes {
		community[node] = idx
	}

	sigmaTot := make(map[int]int)
	for _, node := range nodes {
		sigmaTot[community[node]] += degree[node]
	}

	edgesToComm := make(map[int]int)

	for range maxLouvainPasses {
		improved := false

		for _, node := range nodes {
			currentComm := community[node]
			ki := degree[node]

			clear(edgesToComm)
			for _, nb := range adj[node] {
				edgesToComm[community[nb]]++
			}

			sigmaTotCurrent := sigmaTot[currentComm] - ki
			bestGain := float64(edgesToComm[currentComm]) - gamma*float64(ki)*float64(sigmaTotCurrent)/float64(twoM)
			bestComm := currentComm

			for comm, edgeCount := range edgesToComm {
				if comm == currentComm {
					continue
				}
				gain := float64(edgeCount) - gamma*float64(ki)*float64(sigmaTot[comm])/float64(twoM)
				if gain > bestGain {
					bestGain = gain
					bestComm = comm
				}
			}

			if bestComm != currentComm {
				sigmaTot[currentComm] -= ki
				community[node] = bestComm
				sigmaTot[bestComm] += ki
				improved = true
			}
		}

		if !improved {
			break
		}
	}

	return community
}
