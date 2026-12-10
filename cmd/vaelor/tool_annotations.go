package main

import "github.com/modelcontextprotocol/go-sdk/mcp"

// toolEffect is the one decision every registered tool must carry: does it
// change anything an operator or a later caller can observe? It is the single
// source of the MCP tool annotations (readOnlyHint / destructiveHint /
// idempotentHint) that addTool puts on the wire. A client mount with a
// read-only filter (oxmcp --read-only-tools, mcpfs) trusts these hints, so a
// tool is marked read-only only if the code behind it never mutates anything
// but its own derived state.
//
// What counts as "derived state" and does NOT make a tool a writer: caches and
// indexes the server rebuilds from the source repo on demand (embeddings, the
// code graph, parse/health caches, a cloned checkout, the OUTPUT_DIR spill file
// of an oversized response read back through read_output, a site's extracted
// source tree under WORKSPACE_DIR/sites). Some of these are reachable by an
// argument (code_graph refresh=true, site_analyze mode=full) or by maintenance
// (semantic_search / code_research after an embedding-model change): each is
// named in its Why. What DOES make a tool a writer: the learnings store (review_learnings), files in the analysed repo,
// rows deleted from the index, anything posted to a forge.
//
// TestToolAnnotationsMatchTable fails when a registered tool has no entry here
// and when an entry names a tool that is not registered.
type toolEffect struct {
	// ReadOnly: the tool performs no mutation beyond derived state.
	ReadOnly bool
	// Destructive and Idempotent describe a writer and are ignored for a
	// read-only tool (the MCP spec makes them meaningful only when ReadOnly is
	// false). Destructive: it can delete or overwrite existing data. Idempotent:
	// repeating the same call has no further effect.
	Destructive bool
	Idempotent  bool
	// Why is the one-line reason for the decision, read by the next person who
	// adds a tool next to it.
	Why string
}

var toolEffects = map[string]toolEffect{
	// --- readers: analysis, search, retrieval -------------------------------
	"call_trace":         {ReadOnly: true, Why: "call-graph read"},
	"code_compare":       {ReadOnly: true, Why: "structural diff of two repos"},
	"code_graph":         {ReadOnly: true, Why: "read-only Cypher (lexical gate + read-only tx); refresh=true drops and rebuilds the derived graph"},
	"code_health":        {ReadOnly: true, Why: "scores a repo; the health cache is derived state"},
	"code_research":      {ReadOnly: true, Why: "AST traversal + LLM narrative; shares semantic_search's on-demand indexing (derived state)"},
	"code_search":        {ReadOnly: true, Why: "grep-like search"},
	"dataflow_analyze":   {ReadOnly: true, Why: "analysis via ox-codes; no apply path"},
	"dead_code":          {ReadOnly: true, Why: "reports unused symbols, deletes nothing"},
	"dep_graph":          {ReadOnly: true, Why: "renders a dependency graph"},
	"design_search":      {ReadOnly: true, Why: "semantic search over indexed design docs"},
	"explore":            {ReadOnly: true, Why: "repo overview"},
	"federated_cochange": {ReadOnly: true, Why: "git-history co-change statistics"},
	"file_parse":         {ReadOnly: true, Why: "parses one file"},
	"find_duplicates":    {ReadOnly: true, Why: "near-duplicate symbol pairs from the index"},
	"fleet_versions":     {ReadOnly: true, Why: "compares pinned image tags with docker ps/inspect output; mutates nothing"},
	"get_file_health":    {ReadOnly: true, Why: "per-file biomarker score"},
	"github_code_search": {ReadOnly: true, Why: "GitHub / Sourcegraph code search"},
	"impact_analysis":    {ReadOnly: true, Why: "blast radius of a change"},
	"list_flows":         {ReadOnly: true, Why: "precomputed flows"},
	"prepare_change":     {ReadOnly: true, Why: "impact + dead-code aggregate"},
	"read_output":        {ReadOnly: true, Why: "pages a spilled response; confined to OUTPUT_DIR basenames"},
	"repo_analyze":       {ReadOnly: true, Why: "analysis; an oversized answer spills to OUTPUT_DIR for read_output, never into the repo"},
	"repo_search":        {ReadOnly: true, Why: "repo discovery across forges"},
	"resolve_frame":      {ReadOnly: true, Why: "fetches a source map and resolves a frame"},
	"review_delta":       {ReadOnly: true, Why: "differential impact between two refs; adds a temporary git worktree (removed after) and may leave fetched objects and FETCH_HEAD in the resolved checkout's git dir"},
	"semantic_search":    {ReadOnly: true, Why: "vector search; indexing on demand, and a purge+rebuild after an embedding-model change, are derived state"},
	"site_analyze":       {ReadOnly: true, Why: "fetches and fingerprints a site; mode=full caches extracted source maps under WORKSPACE_DIR/sites (derived from the public site)"},
	"site_crawl":         {ReadOnly: true, Why: "BFS crawl of a site"},
	"suggest_reviewers":  {ReadOnly: true, Why: "git-history reviewer ranking"},
	"symbol_search":      {ReadOnly: true, Why: "AST symbol lookup"},
	"understand":         {ReadOnly: true, Why: "symbol deep-dive; reads prior learnings, writes none"},
	"wp_plugin_search":   {ReadOnly: true, Why: "WordPress.org plugin directory search"},

	// --- writers ------------------------------------------------------------
	"debug_investigate":       {Why: "persists the investigation outcome to the learnings store (appends a row)"},
	"orphan_sweep":            {Destructive: true, Idempotent: true, Why: "deletes orphaned embedding/state rows; dry-run by default"},
	"reconcile_paths":         {Destructive: true, Idempotent: true, Why: "deletes stale-path embedding rows; dry-run by default"},
	"remember_graph_insights": {Why: "writes graph findings into the learnings store (appends rows)"},
	"review_pr":               {Why: "records learnings even on dry_run; dry_run=false also posts a review to the forge"},
	"rewrite":                 {Destructive: true, Why: "apply=true rewrites files in the repo"},
	"sparse_backfill":         {Idempotent: true, Why: "fills sparse_embedding only where NULL; additive"},
}

// annotationsFor returns the MCP annotations for a tool, derived from
// toolEffects, and false when the tool has no entry.
func annotationsFor(name string) (*mcp.ToolAnnotations, bool) {
	e, ok := toolEffects[name]
	if !ok {
		return nil, false
	}
	if e.ReadOnly {
		return &mcp.ToolAnnotations{ReadOnlyHint: true}, true
	}
	destructive := e.Destructive
	return &mcp.ToolAnnotations{DestructiveHint: &destructive, IdempotentHint: e.Idempotent}, true
}
