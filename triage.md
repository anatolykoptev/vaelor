# Triage — vaelor issues #663–#877 (followup)

Judged against origin/main (`git fetch origin`); never the working tree.
Proposals only — nothing closed/commented/edited. #827 is already CLOSED (not an open item);
#505 is out of range.

| issue | item | verdict | evidence | proposed closing comment |
|---|---|---|---|---|
| 663 | rank_window_size cap on MergeRRF | fixed | internal/embeddings/rrf.go:105, rrf.go:244 (truncate before WeightedRRF); PR #669 (5cc9fa2c) | close #663 |
| 664 | macro/module/type-alias kinds + @doc LOI embed text | fixed | internal/parser/parser.go:56-99 (KindMacro/KindTypeAlias, IsEmbeddableKindExpanded); internal/embeddings/expandkinds_test.go:17-22; PR #671 (412bf9f4) — dark-launched behind EXPAND_SYMBOL_KINDS | - |
| 664 | const/field kinds | still-open | internal/parser/parser.go:78-86 — KindConst/KindVar deliberately excluded pending recall-lift measurement the issue defers | - |
| 693 | vacuous disabled-side capability-gauge assertions | still-open | cmd/vaelor/capability_test.go:98-108 (SparseRetrievalDisabled) — no sentinel pre-set, still passes with disable path removed | - |
| 698 | Guard A misses DB-gated tools (hardcoded list of 6) | still-open | cmd/vaelor/tool_param_description_test.go:138-146 (hardcoded dbGatedTools + "must be added to this list" comment) | - |
| 701 | codegraph.GraphAge has no test | still-open | internal/codegraph/meta.go:290 — no direct unit test; only seam-injected stale-path tests | - |
| 705 | outputDir never reaped (saveToFile no TTL) | still-open | cmd/vaelor/helpers.go:104-117 — saveToFile writes, no reaper/TTL/cap | - |
| 721 | github_code_search description steers vs wrong competitor | still-open | cmd/vaelor/tool_github_code_search.go:70-71 — still names only web_url_read, never research/raw_web_search | - |
| 727 | cost gate (last_reconciled_at) | still-open | internal/embeddings/pipeline.go:529-557 (runFastPathDryRunReconcile) — no last_reconciled_at column/gate | - |
| 727 | over-claiming test message | fixed | internal/embeddings/pipeline_incremental_reconcile_test.go:139-141 — message now names the IncrementalSync path it exercises | - |
| 727 | seam enforced by convention only | still-open | internal/embeddings/pipeline.go:504-527 — doc-comment seam, no type-level construct | - |
| 728 | dry-run reconcile invisible in logs | still-open | internal/embeddings/pipeline.go:529-557 — no counter/summary log; `fastpath_reconcile` absent | - |
| 731 | impact_analysis narrative generated eagerly, discarded on condensation | still-open | cmd/vaelor/tool_impact.go:205 — generateNarrative before ladder; rung 2 (no-narrative) drops it | - |
| 732 | code_search has no render-count seam | still-open | cmd/vaelor/tool_code_search.go:178-183 — ladder with no atomic counter | - |
| 740 | review_delta/review_pr, explore, code_compare cold-path consumers silent | still-open | internal/review/delta.go:93, internal/explore/explore.go:140, internal/compare/archgraph_fallback.go:33 — no WarmNote surfaced | - |
| 742 | list_flows/suggest_reviewers/federated_cochange/get_file_health unreachable (sibling descriptions) | still-open | tool_code_graph.go:76-86 (no list_flows), tool_review_pr.go:45 (no suggest_reviewers), tool_dep_graph.go:57 (no federated_cochange), tool_code_health.go:78 (no get_file_health) | - |
| 750 | no guard on ldflags → gocode_build_info wiring | still-open | cmd/vaelor/build_info_metric.go:32 — no make target/test asserting the injected SHA | - |
| 775 | federated_cochange emits no provenance | still-open | cmd/vaelor/tool_federated_cochange.go:213 — federate.ResolveRepos, no resolveRoot/source_path/checkout_lag | - |
| 780 | Wrap(0) sentinel clamped to 1, re-measure guard dead | still-open | internal/mcpmeta/meta.go:74-84 (ms<1→1); cmd/vaelor/tool_federated_cochange.go:388 Wrap(0,"") + :408 `== 0` dead branch | - |
| 787 | freshness recording still per-tool, silent on omission | still-open | cmd/vaelor/provenance_ctx.go:77 + ~10 recordEnvelope call sites; no registry-derived guard | - |
| 794 | Louvain communities degenerate (7039/8296 in community 0) | still-open | internal/codegraph/community.go:59 — no re-measure recorded; #793 closed via PR #878 but acceptance unverified | - |
| 797 | dedupe imports/depends pairs, hotspots vs complex_symbols | still-open | internal/codegraph/templates.go:110-172 — imports_of/depends_on + importers_of/dependents_of both live; hotspots:211 vs complex_symbols:204 overlap | - |
| 797 | add tests_of/untested | still-open | internal/codegraph/templates.go — no tests_of/untested template | - |
| 797 | filter Test*/init/main from dead_code | still-open | internal/codegraph/templates.go:149-155 — dead_code Cypher has no runtime-called filter | - |
| 797 | community_members param rename | still-open | internal/codegraph/templates_community.go: community_members Params []string{paramName, paramLimit} — name holds a community ID | - |
| 823 | review_pr learnings PRURL/repo-key use raw input.Repo | still-open | cmd/vaelor/tool_review_pr.go:199 (slug := input.Repo), :215 PRURL, cmd/vaelor/tool_review_pr_post_impl.go:66 persistChangedSymbols(input.Repo, …) | - |
| 853 | web tools fetch caller URLs without SSRF guard | still-open | cmd/vaelor/tool_resolve_frame.go:48 (plain http.Client); internal/webanalyze/client.go:19-45 (no guard); 0 CheckRawURL/GuardedDial/ssrf hits | - |
| 873 | promoted-method resolution has no test | fixed | internal/goanalysis/resolver_testvariants_test.go:225-285 (TestResolve_PromotedMethodDispatch: shared Base, shadowing type, diamond excluded) | - |
| 873 | CHA fan-out through universe error interface | still-open | internal/goanalysis/resolver.go:67 (implementers) — no skip of types.Universe error in on-demand path | - |
| 873 | redundant dedupe guards | fixed | internal/goanalysis/resolver_dispatch.go:150-168 — only dispatch-level decl dedupe remains; dedupeBySite gone | - |
| 873 | generic origin types count as implementers | still-open | internal/goanalysis/resolver.go:337-360 (gatherNamedNonInterface keeps uninstantiated G[T]) | - |
| 873 | memory: no repo-size gate on test-variant loading | still-open | internal/goanalysis/loader.go:133 — LoadPackages, no size gate; ~2.4 GB peak unmitigated | - |
| 877 | 4 repos stale vendor/ dirs (operator action) | still-open | operator-side repos (etsy-forge, go-imagine, go-stealth, go-stealth-pacing) — no code fix in this repo; cannot verify here | - |

## Proposed closings (every item fixed/obsolete)
- close #663

## Not an open item
- #827 (shapedPartialResult partial-footer truncation) — already CLOSED.

## Could not read / blocked
- Nothing blocked. #794 (Louvain re-measure) and #877 (stale vendor dirs in sibling repos) are verification-on-real-hardware items, not code changes — both left still-open by design.
