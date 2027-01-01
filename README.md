# Vaelor

**Give your coding agent a memory of the codebase it can't get from grep.**

<p align="center">
  <img src="docs/hero-demo.gif" width="820" alt="Vaelor impact on ParseFile: before an agent edits a hot function it sees the real blast radius — HIGH risk, 133 symbols across five packages, the transitive callers, the string references the call graph misses, and the four tests that guard it. Known before the edit, not after CI.">
</p>

Vaelor is an open-source, self-hosted [MCP](https://modelcontextprotocol.io/) server that parses, graphs, and watches a codebase so an AI agent doesn't have to re-discover it every session. Tree-sitter AST parsing across 16 languages feeds a call graph with type-aware Go resolution (`go/types`), a persistent Apache AGE knowledge graph, and hybrid semantic search. `review_pr` remembers what broke last time a symbol was reviewed. `debug_investigate` correlates a Prometheus alert and a Jaeger trace back to the function that caused it.

[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE) [![Go](https://img.shields.io/badge/go-1.24%2B-00ADD8.svg)](go.mod)

[Quick Start](#quick-start) in three commands. If it's useful, a star helps the next person find it.

## Why not just grep, or a code index?

Every code-search tool finds the function. Fewer tell an agent what else breaks when it changes, and fewer still remember your last review or your last production incident.

| | Org-wide code search | Session-scoped agent tools | Hosted PR-review bots | Vaelor |
|---|---|---|---|---|
| What it's for | full-text and symbol search across an indexed org, surfaced to agents as context | navigation and editing inside one agent session | automated review comments on a PR, as a hosted service | search, call graph, blast radius, and live incidents behind one MCP endpoint you run yourself |

Vaelor's Apache AGE graph carries PageRank, community, and surprise scores computed from your actual call graph, and those scores feed `understand`, `prepare_change`, and `review_pr` directly. `review_pr` also persists a verdict per symbol from the real GitHub review outcome, and `understand` surfaces it automatically the next time anyone touches that symbol, so a "this broke in review" fact travels with the code instead of living in someone's memory. `debug_investigate` goes further: it fuses a live Prometheus alert and a Jaeger trace with the same call graph into a ranked `file:function` hypothesis, so an incident resolves to code, not just a dashboard alert. An agent's sense of which change is risky comes from the shape of your actual codebase, recomputed on every graph update.

## Quick Start

### Docker (recommended)

```bash
docker build -t vaelor .
docker run -p 8897:8897 \
  -e LLM_API_BASE=http://host.docker.internal:8317/v1 \
  -e LLM_API_KEY=your-key \
  vaelor
```

### From source

Requires Go 1.24+ and a C compiler (CGO for tree-sitter grammars).

```bash
make build    # → bin/vaelor
./bin/vaelor
```

### Register as an MCP server

```bash
claude mcp add -s user -t http vaelor http://127.0.0.1:8897/mcp
```

### Try it

No local clone needed: `understand` and `call_trace` take a GitHub repo directly and fetch it on the first call. That first call indexes the repo, so give it a few seconds; after that it's cached. Start with a small repo:

```json
{
  "tool": "call_trace",
  "arguments": {
    "repo": "gorilla/mux",
    "symbol": "ServeHTTP",
    "direction": "callees",
    "depth": 2
  }
}
```

Walks `Router.ServeHTTP` through the routing path with cycle detection — no Docker volume mount and no `DATABASE_URL` required.

No `LLM_API_KEY` yet? Most tools still run: they skip only the narrative and ranking layer. See [LLM dependency](#llm-dependency) for exactly what degrades and what doesn't.

### Research public code before writing your own

`vaelor research` and the `code_research` MCP tool find public GitHub implementations for a task description, pin them to a commit and, on request, compare them with your checkout. Only the explicit `--github-*` options leave your machine.

```sh
vaelor research --github-query 'How do I retry failed requests with exponential backoff?'
```

See [Research public implementations](docs/research.md) for repository filters, local comparison and how to read the evidence.

## What it does

### Understand a codebase
`explore`: fast, no-clone overview for remote repos. `understand`: symbol deep-dive covering callers, callees, complexity, dead-code score, and any prior review verdicts on that symbol. `code_research`: BM25F plus embeddings plus graph expansion for 10k+ file monorepos.

### Check for existing implementations before writing code

Call `code_research` with `find_reuse=true` and a description or identifier. Add `from_file` to see how the candidates relate to a file you plan to edit.

```json
{"repo":"/path/to/checkout","query":"parse retry policy","find_reuse":true,"from_file":"client/request.go"}
```

The shortlist includes direct matches, shared helpers and sample static call sites. It uses parsed source and the call graph without embeddings. Import hints approximate dependency direction. Check package boundaries before moving code. A `compare_with` link marks identical text after name masking or strong Go token overlap among the candidates. Review behavior before consolidating. An empty result can mean that the vocabulary or file scope was too narrow.

### Know what a change will break
`impact_analysis`: configurable blast-radius depth (default 5), hotspots reordered by churn, direct callers paged via `max_callers`+`offset` (default 100) with optional `include_snippets` call-site lines. `prepare_change`: impact analysis and dead-code check in one call. `call_trace`: bidirectional call chains with cycle detection and an LLM narrative.

### Which tests reach the code?

For Go and Python, `prepare_change` ranks top-level Go tests and pytest functions by the shortest known call path. A static candidate has `execution: "unknown"`. With `test_coverage`, runs that reached the target come first. The tool never executes tests. Treat execution and detection of a regression as separate questions.

Supply one entry per isolated run against the same source revision. Use exact repository-relative test paths. For Go, pass the text of a coverprofile with its header and all records for the target. Use the owning module path or a repository-relative path. If a different package owns the test, instrument the target package with `-coverpkg`. Setup code can contribute hits.

```json
{"test":"TestParse","file":"pkg/parser_test.go","profile":"mode: set\npkg/parser.go:9.20,11.2 1 1\n"}
```

For Python, trace line events in the target's code object during the individual test. Pass the declaration line from the resolved symbol and distinct executed lines. An explicit empty array means a complete trace observed no execution. Omit the entry if instrumentation was missing.

```json
{"test":"test_parse","file":"tests/test_parser.py","target_file":"pkg/parser.py","target_start":9,"executed_lines":[10,11]}
```

Use `dataflow_analyze` with `focus="variables"` to inspect reads across files in a Go package or through explicit Python imports. Each example gives a file and line. Check `restricted`, `truncated` and `nextOffset` before drawing conclusions. An unobserved binding can still have external or dynamic consumers.

### Search by meaning, not keyword
`semantic_search`: pgvector plus hybrid RRF plus 1-hop graph expansion. `symbol_search`, `code_search`, `github_code_search` (no clone required).

### Review and remember
`review_pr` / `review_delta`: differential blast radius between git refs, posting to GitHub and persisting a per-symbol learning on approval or rejection. `code_compare`: structural diff between two repos covering architecture, API design, quality. `rewrite`: structural AST search-replace across 16 languages, dry-run first.

### Check a local change with OxRed

Run an isolated check only when you want test evidence. The CLI uses the `oxred` executable on PATH with its default sandbox settings. This invocation does not write OxRed history. Use a trusted local Git checkout. The report covers commits and excludes uncommitted changes.

```sh
vaelor review-delta --repo . --base HEAD~1 --head HEAD --oxred
```

To reuse a run, add `--save-oxred /path/to/new-report.json`. Choose a new file outside the source tree. Raw reports may contain test output. The CLI creates the file with owner-only permissions and refuses to overwrite it. Pass `--oxred-report /path/to/new-report.json` instead of `--oxred` to read it later. Both flags operate on the specified local checkout. Without either flag the CLI performs only the static review.

The read-only MCP tool `review_delta` accepts the contents of a report as the optional string `oxred_report` (up to 4 MiB). It never starts OxRed or opens a report path. Supply a local repository path and the same base and head. Supplied evidence is unverified. The tool checks the checkout, both commit IDs and merge base. A stale or malformed report is marked unavailable. When branches diverge, use the merge base as the static base for a like-for-like comparison.

For Go, `--oxred` requests individual coverage for up to eight tests. The `<per_test>` section counts eligible and measured tests. Each `<hit>` links a test and its package to the changed lines it executed in a function or method. The `static` attribute records whether static analysis already found a test for that symbol. A local sandboxed RED test with gates enabled can supply a missing link before Vaelor computes risk (`applied="true"`). An imported report can show the same hits but cannot lower risk. The report and review must cover the same commit range.

Execution does not prove that the test asserted the function's behavior. When a hit supplies a missing link, Vaelor retains risk guidance for uncovered lines and unresolved surviving mutations in the same declaration. Only a proven equivalent mutation is excluded from this guidance. Missing measurements and older reports leave static guidance unchanged.

A completed CLI review can have a `PARTIAL`, `NOT_RED` or inconclusive verdict. Check `reason_class` for environment and build failures. Inspect individual test outcomes, the deciding variant, uncovered lines and surviving mutant locations. A survivor marked `candidate` needs review. The `equivalent` label records a static equivalence check by OxRed. Both remain in the raw survivor count. Coverage and line mutation totals apply to the range. They do not establish which test asserted a specific behavior. A cold MCP request can return `building`. Retry with the same report.

### Debug what's actually running, not just what's in the diff
`debug_investigate`: 7-phase incident root cause, from metric spikes and failed traces through symbol resolution, callgraph walks, LLM fusion, and runtime binary drift, ranked to a `file:function`. `fleet_versions`: diffs the image tags pinned in source against what's actually deployed. `dataflow`: taint tracking, dead stores, SQL/command-injection sinks. `dead_code` and `code_health`: an A-F grade covering complexity, test coverage, dependency freshness, OSV vulnerabilities.

### Also worth knowing about
`find_duplicates`: finds near-duplicate symbols in a repo via semantic similarity (needs `EMBED_URL` + `DATABASE_URL`). `suggest_reviewers`: ranks reviewer candidates for a PR's file paths from authorship, co-change coupling, and recency.

That's the headline set, not the whole one. The table below documents what's stable; call `tools/list` on a running server for the complete, current one.

## Tool Reference

The stable, documented set. The server exposes a few more; `tools/list` on a running instance is the authoritative, current list.

| Tool | Description |
|------|-------------|
| `repo_analyze` | Analyze a repository. Deep mode (AST + LLM), quick mode (GitHub Code Search), or issue/PR search |
| `repo_search` | Discover repos across forges via parallel web search + GitHub/GitLab API, LLM-ranked |
| `github_code_search` | Search code on GitHub via the Code Search API. Returns file paths and matching fragments |
| `file_parse` | Parse a single file with tree-sitter. Returns symbol table or raw AST |
| `code_compare` | Compare two repositories structurally: architecture, API design, code quality |
| `dep_graph` | Build a dependency graph. Output as Mermaid, Graphviz DOT, or JSON |
| `symbol_search` | Search symbols (functions, types, consts) by name pattern across a repo |
| `code_search` | Grep-like search with regex and path-glob filtering, context lines included |
| `call_trace` | Trace call chains: callees (forward) or callers (reverse), with depth control |
| `code_graph` | Query the persistent code knowledge graph in Apache AGE via natural language |
| `debug_investigate` | 7-phase prod incident root cause: Prom spikes + Jaeger failed traces + symbol resolution + callgraph walks + LLM fusion + runtime binary drift, ranked to `file:function` |
| `semantic_search` | Hybrid RRF: BM25F + pgvector + 1-hop AGE graph expansion. Find by concept, not keyword |
| `understand` | Type-aware symbol deep-dive. Aggregates call_trace + symbol_search + complexity + tested_by + dead_code_score + prior learnings |
| `impact_analysis` | Configurable blast-radius depth (default 5). Direct callers, transitive callers, hotspot reordering by churn. `max_callers` (default 100, max 1000) + `offset` page the direct-caller list in a stable order; `include_snippets` attaches numbered call-site source lines to listed direct callers (when the response does not fit, the full result is saved to `OUTPUT_DIR` if set; inline, the narrative goes first, then snippets; if the caller lists still overflow, the unpaged transitive and hidden lists are dropped and the direct-caller page keeps its snippets; the page itself goes last) |
| `prepare_change` | Impact, dead code and ranked Go or Python tests with optional execution evidence |
| `dead_code` | Confidence-scored unused-symbol detection, not a flat list |
| `dataflow` | IL/CFG taint tracking, dead stores, SQL/command-injection sinks |
| `rewrite` | Structural AST search-replace with `$WILDCARDS` across 16 languages, dry-run and apply |
| `review_pr` | Differential blast radius between git refs; persists per-symbol learnings |
| `review_delta` | Differential blast radius and optional OxRed test evidence between two Git refs |
| `code_research` | BM25F + embeddings + DAG expansion for 10k+ file monorepos |
| `design_search` | Find `DESIGN.md` systems by UI description (multilingual-e5-large, 1024-dim) |
| `resolve_frame` | Unminify a JS stack frame via source maps |
| `site_analyze` | Tech-stack and SEO audit, BFS crawler |
| `site_crawl` | BFS web crawler |
| `code_health` | Repo grade A-F: complexity, test coverage, dependency freshness, OSV vulnerabilities |
| `explore` | Fast repo overview, no LLM, no clone for remote repos |
| `fleet_versions` | Diff pinned container-image references in source against deployed runtime containers. Catches the "config aligned, source looks right, behavior wrong" bug class |
| `find_duplicates` | Find near-duplicate symbols in one repo via semantic similarity. Requires `EMBED_URL` + `DATABASE_URL` |
| `suggest_reviewers` | Rank reviewer candidates for a PR's file paths from authorship, co-change coupling, and recency |
| `remember_graph_insights` | Persist a learning so it surfaces in future `understand` calls |
| `wp_plugin_search` | Search the WordPress.org plugin directory |

> **Optional sidecars.** `dead_code` and `code_health` sharpen from AST-only heuristics to confidence-scored results when [ox-codes](https://github.com/anatolykoptev/ox-codes) (Rust) is running alongside. `semantic_search` needs an embedding endpoint; [ox-embed-server](https://github.com/anatolykoptev/ox-embed-server) (ONNX embeddings, cross-encoder rerank, SPLADE) is the reference one. Neither is required to run Vaelor, and every tool without them still returns a real result, just a coarser one.

## Learnings loop

`review_pr` (with `dry_run=false`) writes one learning per changed symbol on a completed GitHub review: `APPROVE` maps to `good`, `REQUEST_CHANGES` maps to `bad`, everything else is `neutral`. The dry-run path writes a `risk_level` on the same record. The next time anyone calls `understand` on that symbol, `Store.Nearest` looks up the closest prior learnings and attaches them as `prior_learnings` on the result, no extra call needed. The loop is gated on `LEARNINGS_DATABASE_URL` (falls back to `DATABASE_URL`); with neither set, it silently no-ops instead of erroring.

## Graph signal ecosystem

Two graph representations cooperate through `internal/graphx` without either package knowing about the other, so every consumer below degrades to byte-identical output when there's no graph snapshot yet.

| Signal (AGE-computed) | Consumed by |
|---|---|
| PageRank, community | `understand` (`graph_analytics`), `prepare_change` (`communities_crossed`, `high_pagerank_callers`) |
| Surprise score | `review_pr` (`high_surprise` flag at ≥0.5) |
| Handles / fetches (cross-language routes) | `call_trace` (fetch nodes at +1 depth across service boundaries) |
| Tested-by | `impact_analysis` (`tests_covering`) |

## Runtime version awareness

When a production bug lives at the deployed-binary level rather than in source (pinned tag drift, sibling-host divergence, a silent auto-update), Vaelor can probe running containers and diff them against what the indexed repo pins.

- `fleet_versions`: the explicit tool. Pass `host` (defaults to the local Docker socket) and an optional `service` filter. Returns a per-target diff: `Match` / `TagDrift` / `DigestDrift` / `OnlySource` / `OnlyRuntime` / `Unresolved`.
- `debug_investigate` Phase 7: runs automatically when an investigation starts with `host` set. Drift enters the LLM prompt priority-capped at the top 20 non-`Match` diffs, sorted `TagDrift` > `DigestDrift` > `Unresolved` > `OnlyRuntime` > `OnlySource`.

### SSH probe

Reaching a remote host uses the system `ssh` binary directly; Vaelor doesn't maintain its own SSH stack, so `~/.ssh/config` (ProxyJump, agent, identities, port, known_hosts) is the single source of truth. The driver is off by default: enable with `GOCODE_FLEET_SSH_ENABLE=true`. Commands on the remote host are limited to an internal allowlist, exactly `docker ps --no-trunc --format={{json .}}`, with filter values regex-validated before any exec call.

| Env | Default | Purpose |
|---|---|---|
| `GOCODE_FLEET_DEFAULT_HOST` | `""` | Fallback host for `debug_investigate` Phase 7. Empty = skip |
| `GOCODE_FLEET_DOCKER_SOCKET` | `/var/run/docker.sock` | Local Docker engine socket path |
| `GOCODE_FLEET_SSH_ENABLE` | `false` | Must be `true` to use `ssh://` targets |
| `GOCODE_FLEET_SSH_BINARY` | `ssh` | System ssh binary, PATH-resolved by default |
| `GOCODE_FLEET_TIMEOUT` | `10s` | Per-probe timeout |

## Configuration

| Variable | Default | Description |
|----------|---------|-------------|
| `MCP_PORT` | `8897` | HTTP server port |
| `LLM_API_BASE` | `http://127.0.0.1:8317/v1` | OpenAI-compatible LLM endpoint |
| `LLM_API_KEY` | *(optional)* | See [LLM dependency](#llm-dependency) below |
| `LLM_MODEL` | `cerebras-gpt-oss-120b` | Model name (fresh-deploy fallback; override per deployment) |
| `RESEARCH_LLM_BASE` | *(off)* | OpenAI-compatible base URL that suggests extra repository searches, see [Model search phrases](#model-search-phrases) |
| `RESEARCH_LLM_MODEL` | *(off)* | Model name on that endpoint. Both this and the base URL are required |
| `RESEARCH_LLM_API_KEY` | *(optional)* | Key for that endpoint, not needed for a local server |
| `RESEARCH_GITHUB_TOKEN` | *(off)* | Token for GitHub research only, see [Research token](#research-token) |
| `RESEARCH_GITHUB_PRIVATE_OWNERS` | *(off)* | Owners whose private repositories research may read, `owner` or `owner=token` |
| `RESEARCH_GITHUB_HELPER` | *(off)* | Executable that prints the two settings above for each research request |
| `GITHUB_TOKEN` | *(optional)* | Higher API rate limits, private repos |
| `WORKSPACE_DIR` | `/tmp/go-code-workspace` | Temp directory for cloned repos |
| `MAX_FILE_KB` | `512` | Max file size to parse (KB) |
| `MAX_REPO_MB` | `200` | Max repo size to accept (MB) |
| `MAX_WALK_FILES` | `10000` | Max files collected per repo walk; raise for large monorepos |
| `REDIS_URL` | *(optional)* | Redis URL for the L2 parse/LLM cache |
| `DATABASE_URL` | *(optional)* | PostgreSQL DSN for the Apache AGE code graph (required for `code_graph`, the learnings loop, and the graph signals above) |
| `EMBED_URL` | *(optional)* | Embedding server endpoint (required for `semantic_search`) |
| `GITHUB_WEBHOOK_SECRET` | *(optional)* | Set to enable the `/webhook/github` PR-review receiver |

Full environment reference (SearXNG, GitLab, fallback-model chains, fleet SSH, indexing tuning): [CLAUDE.md](CLAUDE.md).

### LLM dependency

`LLM_API_KEY` is optional. The server starts and most tools operate without it:

| Category | Tools | Behavior without `LLM_API_KEY` |
|----------|-------|-------------------------------|
| **Hard** | `code_graph` (NL query), `repo_search` | Returns an MCP error: *"requires LLM_API_KEY to be set"* |
| **Soft** | `repo_analyze` (quick/raw modes), issue/PR search | Returns deterministic results plus an `(LLM unavailable)` marker |
| **Augment** | `call_trace`, `dead_code`, `impact_analysis` | Full core output; narrative/augmentation fields are empty |
| **Debug** | `debug_investigate` | Runs the deterministic phases (trace analysis, metric spikes, alert violations); LLM hypothesis ranking is skipped with `LLMSkippedReason` set |

Set `LLM_API_BASE` + `LLM_API_KEY` + `LLM_MODEL` to run every tool at full capability. Any OpenAI-compatible endpoint works: OpenAI, Anthropic via proxy, a local Ollama instance.

### Model search phrases

GitHub research (`vaelor research --github-query`, or `code_research` with `github_query`) builds repository searches from the words of the description. A plain description can miss the technical term, so an optional small model can name it. It is off until both settings are present, and it does not use the `LLM_*` settings. Any OpenAI-compatible server can serve it:

```bash
export RESEARCH_LLM_BASE=http://127.0.0.1:8000/v1   # your server
export RESEARCH_LLM_MODEL=your-small-model
vaelor research --github-query "limit how many requests each client can make per minute" --github-language go
```

- Only the `--github-query` text is sent, never the local query, path, symbol or code.
- The existing searches run first and unchanged. At most two model phrases are added, listed in `queries` and again in `model_queries`.
- The wait is capped at 5 seconds. A slow, unavailable or unusable model leaves the search as it was, with one warning.
- No model is asked when `--github-repo` names the repositories.
- Use a model with reasoning turned off: the answer is limited to 120 tokens, and no setting here turns reasoning off. The tested setup is LFM3-1.7B 8-bit on a local OpenAI-compatible server with thinking disabled.
- A run can then use four repository searches instead of two, so GitHub's anonymous limit of 10 searches a minute is reached sooner.

### Research token

GitHub research is anonymous by default: 60 requests an hour and 10 searches a minute. It never uses `GITHUB_TOKEN`, `GH_TOKEN` or the GitHub App. Set `RESEARCH_GITHUB_TOKEN` to raise the limit. For public research a fine-grained token with "Public repositories (read-only)" access and no other permission is enough.

The token is sent only to `https://api.github.com`, redirects are not followed, and a rejected token is reported without falling back to anonymous access. Only public repositories are read, even if the token can see more.

Each project reports `files_read` and `eligible`. A miss says "not found in N of M eligible files": the rest were not read, so it is not evidence of absence. `found_by` lists the searches that returned a project, with `model` on a model phrase and `code` on a code search.

Candidates and independent searches run at the same time, with at most four requests in flight for public repositories and four for private ones. The report keeps its order, and lists a project that the time budget ended before, saying so.

With a token, research also runs GitHub code search inside the public repositories it inspects, to choose more files to read on top of the ones their paths suggest. It sends pairs of words from the `--github-query` text (and the first model phrase), at most three searches a request under one 8 second limit. Code search covers the default branch only.

To also search and read private repositories, list their owners:

```bash
# owner uses RESEARCH_GITHUB_TOKEN. owner=token uses its own token, for that owner only.
export RESEARCH_GITHUB_PRIVATE_OWNERS="my-user,my-org=$MY_ORG_TOKEN"
```

- Such a token needs read-only access to Contents and Metadata of those repositories. A GitHub App installation token covers one owner, so give each its own entry.
- At most five owners are used. Each distinct token adds one repository search and up to two code searches: one for the description and one for the first model phrase. Tokens are searched at the same time, and a repository search that takes over 6 seconds is dropped with a warning. GitHub code search sees the default branch only and files under 384 KB (research reads files up to 256 KB), and allows 10 searches a minute for each token. A failed code search leaves the repository search results and a warning. A `user:OWNER` code search also returns that owner's public files and only one page of 100 hits is read, so an owner with much public code can hide private matches, and GitHub searches the code only of repositories active in the last year.
- A `github_query` with anything other than letters, digits, spaces and `- _ . , + # / ' ?` (search syntax such as `:` or `@`, quotes, parentheses) is searched anonymously and without private repositories. The report then warns that they were not searched.
- `--github-skip-private` (MCP `github_skip_private`) leaves the private owners out of one request.
- Private results are ranked apart from public ones, appear in `private_examples`, and carry `"private": true`. Do not copy them into public work.
- Private repositories of any other owner are reported like missing ones, except that an SSO 403 can reveal a repository named explicitly.
- On a shared MCP server, **every client that can call the tool can read those private repositories.**

A token that expires, such as a GitHub App installation token, goes stale in a running server. Set `RESEARCH_GITHUB_HELPER` to the absolute path of an executable instead. Vaelor runs it at the start of each GitHub research request, never at server start and never for local research. It gets no arguments and an empty stdin, and no shell is involved. It prints at most these two lines, both optional:

```
RESEARCH_GITHUB_TOKEN=<token or empty>
RESEARCH_GITHUB_PRIVATE_OWNERS=<same format as the variable>
```

- If either of the two variables is set in the environment, even to an empty value, the helper is not run.
- The helper must put a time limit on its own calls: on timeout only the helper process itself is stopped, not the processes it started.
- If the helper fails, research runs anonymously and the report carries a warning with a short reason, never the helper's output. It fails if the path is not absolute, it cannot be run, it exits with an error, takes over 10 seconds, leaves its output open, prints over 64 KiB, prints any other line or a malformed owner list.

## Architecture

```
cmd/vaelor/     : MCP server, tool handlers (one file per tool)
internal/
  parser/        : tree-sitter AST parsing, 16 language handlers
  ingest/        : repo cloning, file walking, gitignore filtering
  clean/         : code cleaning for LLM context
  render/        : rendering modes (signatures, skeleton, focused)
  analyze/       : analysis orchestration
  compare/       : structural diff engine
  callgraph/     : call chain tracing (BFS/DFS, bidirectional), type-aware for Go
  codegraph/     : Apache AGE knowledge graph
  embeddings/    : semantic search: pgvector store, embed pipeline, hybrid RRF, graph expansion
  learnings/     : pgvector-backed store for prior review findings
  investigate/   : Prometheus + Jaeger correlation for debug_investigate
  fleet/         : deployed-vs-source container image drift
  github/        : GitHub API (search code/issues/repos, metadata)
  llm/           : LLM client with retry and fallback keys
  cache/         : generic LRU cache with Redis L2
```

## Analysis Modes

**Deep mode (default).** Clones the repo, walks the file tree, parses ASTs with tree-sitter, builds a symbol table, and answers questions via LLM. `depth` controls context size (overview/module/deep), `mode` controls rendering (signatures/skeleton/focused).

**Quick mode (`mode=quick`).** GitHub Code Search API, no cloning. Returns matching code fragments, optionally LLM-summarized. `mode=raw` skips the LLM step entirely.

**Issues/PRs mode (`type=issue` or `type=pr`).** Searches GitHub Issues/Pull Requests. Structured results with state, labels, author, and an LLM read on trends.

## Webhook

`POST /webhook/github` on the MCP port (`:8897`) handles `pull_request` events (opened/synchronize/reopened). Requires `X-GitHub-Event` and `X-Hub-Signature-256` headers and `GITHUB_WEBHOOK_SECRET` set. `REVIEW_POST_ENABLED=true` posts the review to GitHub; otherwise it dry-logs. Expose it through your existing tunnel and register it in the repo's webhook settings.

## Transport

- **HTTP** (default): streamable HTTP on `MCP_PORT`
- **Stdio**: `./vaelor --stdio` for pipe/SSH access

## Build

```bash
make build      # Build binary (CGO required)
make lint       # Run golangci-lint
make test       # Run tests
make deploy     # Docker build + deploy
```

## License

[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE) Apache 2.0, Copyright 2026 Anatoly Koptev.

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) for adding a new tool or a new language.

For security vulnerabilities, see [SECURITY.md](SECURITY.md). Please don't open a public issue for those.

---

If Vaelor saves your agent from re-discovering the same fact about your codebase twice, a star helps the next person find it before they build a fifth MCP code-search server from scratch.
