package main

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/embeddings"
	"github.com/anatolykoptev/vaelor/internal/research"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// codeResearchBuildFromRepo is the production seam for callgraph.BuildFromRepo;
// handler-level tests can override it to avoid heavy parsing.
var codeResearchBuildFromRepo = callgraph.BuildFromRepo

const codeResearchTool = "code_research"

// CodeResearchInput is the input schema for the code_research tool.
type CodeResearchInput struct {
	GitHubQuery       string   `json:"github_query,omitempty" jsonschema:"Explicit public GitHub research opt-in. A public task description is sufficient. Optionally supply an absolute local repo for comparison. No local terms are sent. Results from configured private owners are in private_examples."`
	GitHubRepos       []string `json:"github_repos,omitempty" jsonschema:"With github_query, restrict to up to three public owner/repo or owner/repo@commit entries instead of searching."`
	GitHubLanguage    string   `json:"github_language,omitempty" jsonschema:"Filter external implementations only, e.g. go or java."`
	GitHubPath        string   `json:"github_path,omitempty" jsonschema:"Exact path to an eligible source file in one named GitHub repository. No fallback to another file."`
	GitHubSymbol      string   `json:"github_symbol,omitempty" jsonschema:"Require this exact external symbol in the sampled files."`
	GitHubLimit       int      `json:"github_limit,omitempty" jsonschema:"Maximum public example count (1 to 3, default 3)."`
	GitHubSkipPrivate bool     `json:"github_skip_private,omitempty" jsonschema:"With github_query, leave the configured private owners out of this request (default false)."`
	FindReuse         bool     `json:"find_reuse,omitempty" jsonschema:"Before writing new code, return a ranked implementation shortlist with caller paths and candidate overlaps instead of the general code map. Local static evidence only. Includes call graph lookup."`
	FromFile          string   `json:"from_file,omitempty" jsonschema:"With find_reuse, existing repo-relative source path of the planned change. Shows directory and import relationships to each candidate."`
	Repo              string   `json:"repo,omitempty" jsonschema:"GitHub repo (owner/repo) or local path. Required except for standalone github_query. A public comparison accepts only an absolute local path."`
	Query             string   `json:"query,omitempty" jsonschema:"Local search phrase. Required except with github_query, which doubles as the local phrase if a repo is supplied."`
	Language          string   `json:"language,omitempty" jsonschema:"Filter by language (e.g. go, python, typescript). Optional."`
	MaxTokens         int      `json:"max_tokens,omitempty" jsonschema:"Token budget for the output map (default 8000). Higher = more context, more tokens."`
	ExpandHops        int      `json:"expand_hops,omitempty" jsonschema:"Import-graph expansion hops from seed files (default 2). Higher = wider context."`
	IncludeBody       bool     `json:"include_body,omitempty" jsonschema:"Include full function bodies in the output (default false). Significantly increases token usage."`
	FileGlob          string   `json:"file_glob,omitempty" jsonschema:"Restrict analysis to files matching this glob (e.g. 'internal/**', 'pkg/foo/*.go'). Optional."`
	IncludeTests      bool     `json:"include_tests,omitempty" jsonschema:"Include *_test.go / test files in retrieval (default false). Useful for 'how is X tested' queries."`
	IncludeCallGraph  bool     `json:"include_call_graph,omitempty" jsonschema:"Expand retrieval via call-graph edges (callers + callees) in addition to imports. Slower but higher precision for 'what calls X' queries."`
	Compact           bool     `json:"compact,omitempty" jsonschema:"If true, return only the stats header and rendered map (skip <seeds>/<graph>). ~20% token savings."`
}

// registerCodeResearch registers the code_research MCP tool.
func registerCodeResearch(server *mcp.Server, _ Config, deps analyze.Deps, semDeps *SemanticDeps) {
	addTool(server, &mcp.Tool{
		Name: codeResearchTool,
		Description: "Deep code research for large repositories. Use find_reuse=true before adding code to see existing implementations, how they are called and where duplication is likely. " +
			"Use github_query alone for requested public research or add a local repo for comparison. Returns JSON with local reuse candidates, pinned external examples, possible callers and tests. No clone. An LLM is used only if the server configures RESEARCH_LLM_BASE, and it sees only github_query. Repositories of configured private owners appear apart in private_examples. " +
			"Combines keyword (BM25F with doc-comment indexing), semantic (embeddings), " +
			"import-graph DAG expansion, and optional call-graph BFS (callers+callees) " +
			"to find relevant code and produce a compact, LLM-ready map. " +
			"Features: file_glob scoping, include_tests/include_call_graph opt-ins, " +
			"compact output mode. " +
			"Better than repo_analyze for targeted questions: 'how does X work?', " +
			"'find the implementation of Y', 'what calls Z'. " +
			"Returns seed symbols (direct matches) + linked files (import/call-graph neighbours) " +
			"+ Aider-style compact map within a token budget.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, input CodeResearchInput) (*mcp.CallToolResult, error) {
		return handleCodeResearch(ctx, input, deps, semDeps)
	})
}

func handleCodeResearch(
	ctx context.Context, input CodeResearchInput,
	analyzeDeps analyze.Deps, semDeps *SemanticDeps,
) (*mcp.CallToolResult, error) {
	if input.githubMode() {
		return githubResearchResult(ctx, input, analyzeDeps, researchGitHub(ctx, input)), nil
	}
	if input.Repo == "" {
		return errResult(shortMissingRepoMsg(ctx, semStore(semDeps), analyzeDeps.LocalRepoDirs)), nil
	}
	if input.Query == "" {
		return errResult("query is required"), nil
	}

	if input.FromFile != "" && !input.FindReuse {
		return errResult("from_file requires find_reuse=true"), nil
	}
	root, cleanup, err := resolveRoot(ctx, input.Repo, "", analyzeDeps)
	if err != nil {
		return errResult(fmt.Sprintf("resolve repo: %s", err)), nil
	}
	defer cleanup()

	resDeps := research.Deps{
		AnalyzeDeps: analyzeDeps,
		// Jeff topicality arbitration for hub demotion (issue #834) — nil
		// when JEFF_URL is unset; the pipeline degrades to structural order.
		JeffScorer: researchJeffScorer(),
		BuildCallGraph: func(ctx context.Context, root string) (*callgraph.CallGraph, error) {
			cgCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			return codeResearchBuildFromRepo(cgCtx, callgraph.TraceRepoInput{Root: root})
		},
	}
	if !input.FindReuse && semDeps != nil && semDeps.Client != nil && semDeps.QueryClient != nil && semDeps.Store != nil {
		// Use QueryClient (not Client) so model-specific prefixes are applied
		// on the query path. The research package's EmbedClient interface only
		// calls EmbedQuery, never Embed, so QueryEmbedder satisfies it.
		resDeps.EmbedClient = semDeps.QueryClient
		resDeps.EmbedStore = semDeps.Store
		if semDeps.Pipeline != nil {
			// newSemanticDeps builds Store+Pipeline atomically, so a nil
			// Pipeline here is a test-seam SemanticDeps — leave EmbedModel ""
			// (unfiltered, matches the legacy/test contract).
			resDeps.EmbedModel = semDeps.Pipeline.EmbedModel()
		}
		resDeps.RepoKey = codegraph.GraphNameFor(root)
		// Wire pg_trgm symbol search for Step 3.5 augmentation.
		resDeps.SymbolSearcher = semDeps.Store
		// Trigger background re-index for freshness — skipped when the repo is
		// already indexed at the current main tip (#723).
		scheduleIndexUnlessCurrent(ctx, *semDeps, codeResearchTool, resDeps.RepoKey, root)
	}
	if !input.FindReuse && analyzeDeps.Graph != nil {
		resDeps.Graph = analyzeDeps.Graph
		resDeps.GraphRepoKey = root
	}

	result, err := research.Run(ctx, research.Input{
		FindReuse:        input.FindReuse,
		FromFile:         input.FromFile,
		Root:             root,
		Query:            input.Query,
		Language:         input.Language,
		MaxTokens:        input.MaxTokens,
		ExpandHops:       input.ExpandHops,
		IncludeBody:      input.IncludeBody,
		FileGlob:         input.FileGlob,
		IncludeTests:     input.IncludeTests,
		IncludeCallGraph: input.IncludeCallGraph || input.FindReuse,
	}, resDeps)
	if err != nil {
		return errResult(fmt.Sprintf("code_research: %s", err)), nil
	}

	if input.FindReuse {
		return textResult(formatReuse(ctx, input, result)), nil
	}
	return textResult(formatResearchResult(input, root, result)), nil
}

const (
	// maxSeedsOutput caps the number of seed files in the XML output.
	maxSeedsOutput = 30
	// maxGraphOutput caps the number of graph files in the XML output.
	maxGraphOutput = 50
)

func formatResearchResult(input CodeResearchInput, root string, r *research.Result) string {
	// Strip workspace prefix from paths for cleaner output.
	stripRoot := root + "/"

	resp := researchRespXML{
		Tool:  codeResearchTool,
		Query: input.Query,
		Repo:  input.Repo,
		Mode:  r.Mode,
		Stats: researchStatsXML{
			Seeds:           len(r.Seeds),
			GraphFiles:      len(r.Graph),
			Pruned:          r.PrunedFiles,
			EstimatedTokens: r.EstimatedTokens,
		},
	}

	// Compact map — the primary LLM-consumable output, carried verbatim in a
	// CDATA section (byte-neutral vs entity-escaping every <-chan / Vec<T> / &x).
	// A nil pointer omits the element, matching the prior `if r.Map != ""` guard.
	//
	// Emitted BEFORE Seeds/Graph (#571): the map is the verdict/summary the
	// agent needs most; Seeds and Graph are detail sections that get cut off
	// first when the response hits the client truncation ceiling. Putting the
	// map first ensures it survives budget shaping.
	if r.Map != "" {
		resp.Map = &xmlCDATA{Inner: wrapCDATA(r.Map)}
	}

	if len(r.Warnings) > 0 {
		resp.Warnings = &researchWarningsXML{Items: r.Warnings}
	}

	if !input.Compact {
		// Seeds section — top N by score.
		if seeds := sortedSeeds(r.Seeds, maxSeedsOutput); len(seeds) > 0 {
			resp.Seeds = buildResearchSeeds(seeds, stripRoot)
		}
		// Graph section — top N by score, skip files with no symbols.
		if graph := sortedGraph(r.Graph, maxGraphOutput); len(graph) > 0 {
			resp.Graph = buildResearchGraph(graph, stripRoot)
		}
	}

	return xmlMarshalFragment(resp)
}

func sortedSeeds(seeds []research.SeedSymbol, limit int) []research.SeedSymbol {
	if len(seeds) <= limit {
		out := make([]research.SeedSymbol, len(seeds))
		copy(out, seeds)
		sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
		return out
	}
	out := make([]research.SeedSymbol, len(seeds))
	copy(out, seeds)
	sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out[:limit]
}

func sortedGraph(graph []research.LinkedFile, limit int) []research.LinkedFile {
	if len(graph) <= limit {
		return graph
	}
	out := make([]research.LinkedFile, len(graph))
	copy(out, graph)
	sort.Slice(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out[:limit]
}

// embeddings.SearchOpts needs to be accessible — re-export via alias is not needed
// since we use it only through semDeps which is already typed.
var _ = embeddings.SearchOpts{}
