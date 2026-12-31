# Triage — vaelor followup issues #344–#662 (READ-ONLY)

Judged against origin/main only. One row per item; verdict = fixed / obsolete / still-open / unclear.

| issue | item | verdict | evidence | proposed closing comment |
|---|---|---|---|---|
| 344 | ubiquityPct=85 hardcoded knob | still-open | internal/federate/scoring.go:13 `const ubiquityPct = 85`; no env-gate/metric | - |
| 345 | G² scale-invariance + multiple-comparison correction over maxCrossPairs=20 | still-open | internal/federate/significance.go:13 `g2Thresholds = []float64{3.84, 6.63, 10.83}` — plain χ² df=1, no FDR/Wilson pass over pairs | - |
| 346 | T2 AGE graph-confirm enrichment (graph_route) for federated co-change | still-open | no HandlesRoute/FetchedBy/CrossRefs use in internal/federate/ (grep); production graph_route evidence absent (only test fixture in internal/coupling/composite_test.go:65) | - |
| 347 | T3 embeddings soft cosine fallback + ticket-ID linkage | still-open | no embedding/ticket-ID linkage in internal/federate/ (grep) | - |
| 348 | Promote RouteKey into internal/routes (collapse duplicates) | still-open | routeKey duplicated: internal/compare/routediff.go:21 + internal/coupling/route_verify.go:103 | - |
| 349 | zero-IO shared-byte cache for route/symbol verification | still-open | T0/T1 still read files separately: internal/coupling/verify_io.go `readVerifyFile`; composite.go fans out per-verifier reads | - |
| 350 | structure-based discriminator for generic-infra suffixes | still-open | internal/coupling/symbols.go:60 still lists `_endpoint`/`_region`; no structure-based discriminator | - |
| 351 | per-symbol strength weighting + "+N more" affordance | still-open | internal/coupling/symbol_verify.go:27 `maxSymbolEvidence = 5` hard cap; Evidence struct (verify.go:12) has no specificity field | - |
| 352 | resolver lights up Go-client/C#/Java/Python/Ruby routes (decorator case) | still-open | internal/codegraph/index_layers.go:58 `resolveEnclosingSymbol` requires route line within [startLine,endLine] — decorator lines above the function still miss | - |
| 353 | Ops: reindex AGE graphs after route-edge fixes | still-open | no reindex mechanism/doc on origin/main (grep docs/ + codegraph); ops task, no recorded result | - |
| 354 | skip-list for non-buildable repos in eager warm | still-open | internal/callgraph/eager_warm.go has no skip-list (only WARN logging, #736); no skip_paths_extra anywhere | - |
| 373 | incremental tree-sitter parsing (oldTree) | still-open | no oldTree/incremental support in internal/parser/ (grep); no recorded evaluation | - |
| 374 | migrate to official tree-sitter/go-tree-sitter | still-open | no migration/evaluation recorded (grep + log); no doc | - |
| 375 | ox-codes Rust backend for symbol extraction | still-open | no symbol-extraction endpoint/batch client recorded (grep); research not done | - |
| 403 | thread ctx into ParseCtx | still-open | internal/parser/parser_base.go:129 `ps.ParseCtx(context.Background(), nil, code)` | - |
| 442 | rust-analyzer SCIP verification (confirmed working) | fixed | issue body records WORKING + evidence; scip cache wired #443 (0a71e0b5) | Verification recorded as working in this issue; follow-ups tracked separately (#440/#441/ox-codes#75). |
| 502 | understand: AGE-backed read path on cold-repo retry | still-open | cmd/vaelor/tool_understand.go:84 `understandBuildFromRepo` still re-runs BuildFromRepo on retry (only call_trace serves from TraceFromAGE) | - |
| 505 | cgCache get(): snapshot c.l2 under mutex + note L2 Del TOCTOU | still-open | internal/callgraph/repo_cache.go:105/109/122 `c.l2` read lock-free in getWithAt | - |
| 627 | maxCouplingPairs=20 crowded out by mechanical pairs | still-open | internal/compare/coupling.go:15 `const maxCouplingPairs = 20`; no mechanical-path exclusion (go.sum/CHANGELOG/vendor) | - |
| 628 | old-path-reuse mis-merge (window-global renameMap) | still-open | internal/compare/coupling.go collectRenames/resolveRename — renameMap is window-global, no commit-ordering; no recreate-at-old-path guard | - |
| 628 | federate parity gap (rename fix not ported to federate co-change) | still-open | internal/federate/cochange.go has no rename handling (grep -i rename → nothing) | - |
| 637 | bare `code_` metrics moved into the shared namespace | fixed | #1094 (606d1d7e): internal/codegraph/metrics.go:36-37, :60-61 `Namespace: metricsns.Namespace` + `graph_missing_total` / `dead_code_rerank_batch_total` → `vaelor_*`; the gocode→vaelor rename itself is #1099 | Both metrics now carry the shared metricsns namespace. |
| 637 | GITHUB_SEARCH_REPOS scopes issue/PR search too | fixed | #1083 (f55aa035): cmd/vaelor/tool_repo_analyze_issues.go:20 `resolveQuickRepos(input, nil)`; guard TestHandleIssuesMode_DoesNotUseSearchReposDefault | The env var is scoped to quick code search; issue/PR search requires an explicit repo. |
| 637 | federated_cochange cache-size gauge can read stale-high | fixed | #1083 (f55aa035): internal/federate/touches_cache.go GaugeFunc over `liveLen()` (counts non-expired entries at scrape time); guard TestTouchesCacheSizeGauge_CountsLiveEntries | The gauge counts live entries at scrape time, so a TTL-expired entry drops out without a later get. |
| 645 | per-query latency p50/p95 | fixed | cmd/eval/output.go:32 `LatencyMS`, :37-43 `LatencyStats{P50MS,P95MS,P99MS}` (computeLatencyStats :155) | Latency p50/p95/p99 now computed and emitted. |
| 645 | per-language breakdown | fixed | cmd/eval/golden.go `GoldenRecord.Language` + output.go `PerLanguageAggregate`/`per_language` | Golden set is multi-language (gson/hono/requests/serde/MemDB); per-language aggregates emitted. |
| 645 | placeholder repo paths (/path/to/repo) | fixed | cmd/eval/main.go:136 `--repo-map` flag (+ REPO_MAP env); eval/golden/README.md documents resolution | --repo-map resolves placeholders; no data editing required. |
| 645 | only semantic_search mode | fixed | cmd/eval/repo_analyze_mode.go `modeRepoAnalyze` (`--mode repo_analyze`); scores file list + real fusion gate | repo_analyze eval mode now exists. |
| 645 | no --keyword-arm / --fusion-mode gate flags | fixed | cmd/eval/main.go:130/132 `--keyword-arm` and `--fusion-mode` flags (abgate.go) | Both gate flags exist. |
| 660 | graph arm → query-seeded Personalized PageRank | still-open | internal/codegraph/pagerank.go: computeSymbolPageRank still uses unpersonalized `ranking.PageRank` (20 iters, 0.85) | - |
| 660 | per-repo mutex + generation flag (IndexFile vs reindex) | fixed | #641 closed; file watcher IndexFile single-flight wired (ced45d41) | Resolved by #641. |
| 660 | RRF rank_window_size cap | fixed | internal/embeddings/rrf.go:98/105 `RankWindow` cap + :244 truncate | RankWindow cap implemented (#663). |
| 660 | BM25F tokenized match + Path 3→5 + lowPriorityFilePenalty=5 | fixed | internal/ranking/bm25.go `WeightPath = 5.0`, `lowPriorityFilePenalty = 5.0`, tokenized field scoring with compact bridge | BM25F tuning applied. |
| 660 | symbol extraction kinds + @doc docstring | fixed | internal/parser/parser.go:38/85 macro/module/type-alias kinds + @doc, dark-launched EXPAND_SYMBOL_KINDS (#671) | Behind flag; not yet enabled. |
| 660 | A/B SPLADE-Code vs text-SPLADE | still-open | only the gate harness exists (cmd/eval/abgate.go SPLADE gate); no recorded A/B result | - |
| 660 | DBSF third FusionMode | still-open | no DBSF anywhere in internal/ (grep) | - |
| 662 | graph arm: unpersonalized PageRank → query-seeded Personalized PageRank | still-open | internal/codegraph/pagerank.go:18 `ranking.PageRank` (unpersonalized); `internal/ranking/weighted_ppr.go` WeightedPersonalizedPageRank exists but unused in the arm | - |

close #442
close #645
