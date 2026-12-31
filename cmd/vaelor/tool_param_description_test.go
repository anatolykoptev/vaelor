package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/anatolykoptev/go-kit/sparse"
	"github.com/anatolykoptev/vaelor/internal/analyze"
	"github.com/anatolykoptev/vaelor/internal/codegraph"
	"github.com/anatolykoptev/vaelor/internal/embeddings"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestBatchAParamDescriptions is the acceptance gate for issue #684 batch A:
// every exposed parameter of the 10 highest-arity tools must carry a non-empty
// description in the JSON schema generated from its input struct.
//
// The schema is generated via jsonschema.ForType — the SAME path the MCP SDK
// uses internally (modelcontextprotocol/go-sdk/mcp/server.go:setSchema) — so
// this test reflects what an agent sees in tools/list, not a hand-maintained
// copy. The param set is data-driven off the real schema Properties map; the
// only hardcoded part is the 10-tool scope (batch A).
func TestBatchAParamDescriptions(t *testing.T) {
	// Each entry is one of the 10 highest-arity tools (issue #684 batch A).
	// The reflect.Type is the tool's input struct — the schema source of truth.
	tools := []struct {
		name string
		in   reflect.Type
	}{
		{"code_search", reflect.TypeFor[CodeSearchInput]()},
		{"github_code_search", reflect.TypeFor[GithubCodeSearchInput]()},
		{"repo_analyze", reflect.TypeFor[RepoAnalyzeInput]()},
		{"code_research", reflect.TypeFor[CodeResearchInput]()},
		{"find_duplicates", reflect.TypeFor[FindDuplicatesInput]()},
		{"call_trace", reflect.TypeFor[CallTraceInput]()},
		{"dataflow_analyze", reflect.TypeFor[DataflowInput]()},
		{"debug_investigate", reflect.TypeFor[DebugInvestigateInput]()},
		{"dep_graph", reflect.TypeFor[DepGraphInput]()},
		{"rewrite", reflect.TypeFor[RewriteInput]()},
	}

	for _, tt := range tools {
		t.Run(tt.name, func(t *testing.T) {
			schema, err := jsonschema.ForType(tt.in, &jsonschema.ForOptions{})
			if err != nil {
				t.Fatalf("jsonschema.ForType(%s): %v", tt.name, err)
			}
			if schema.Properties == nil {
				t.Fatalf("%s: schema has no properties", tt.name)
			}
			if len(schema.Properties) == 0 {
				t.Fatalf("%s: schema has zero properties", tt.name)
			}
			for _, prop := range schema.PropertyOrder {
				ps := schema.Properties[prop]
				if ps == nil {
					t.Errorf("%s: property %q has nil schema", tt.name, prop)
					continue
				}
				if ps.Description == "" {
					t.Errorf("%s: property %q has empty description", tt.name, prop)
				}
			}
		})
	}
}

// TestCodeSearchRequiredMatchesHandler asserts that code_search's schema-level
// required[] matches what the handler actually enforces. The handler
// (handleCodeSearch → resolveOrInferRepo) tolerates a missing repo by inferring
// it from the path argument, so "repo" must NOT be schema-required. Similarly,
// "pattern" cannot be schema-required because "query" is an alias — the handler
// normalizes query→pattern (normalizeCodeSearchInput), so a call with only
// "query" (no "pattern") is valid and must not be rejected by schema validation.
func TestCodeSearchRequiredMatchesHandler(t *testing.T) {
	schema, err := jsonschema.ForType(reflect.TypeFor[CodeSearchInput](), &jsonschema.ForOptions{})
	if err != nil {
		t.Fatalf("jsonschema.ForType: %v", err)
	}
	for _, r := range schema.Required {
		if r == "repo" {
			t.Errorf("code_search: \"repo\" must not be schema-required — handler infers it from path (resolveOrInferRepo), schema-required would break inference")
		}
		if r == "pattern" {
			t.Errorf("code_search: \"pattern\" must not be schema-required — \"query\" is an alias (normalizeCodeSearchInput), schema-required would reject valid query-only calls")
		}
	}
}

// registrationSparseEmbedder is the smallest SparseEmbedder double needed to
// satisfy registration-time capability gates. Its methods are never called by
// registration; they exist only to satisfy the interface.
type registrationSparseEmbedder struct{}

func (registrationSparseEmbedder) EmbedSparse(_ context.Context, texts []string) ([]sparse.SparseVector, error) {
	return make([]sparse.SparseVector, len(texts)), nil
}

func (e registrationSparseEmbedder) EmbedSparseQuery(ctx context.Context, text string) (sparse.SparseVector, error) {
	return sparse.EmbedSparseQueryViaEmbed(ctx, e, text)
}

func (registrationSparseEmbedder) VocabSize() int { return 30522 }
func (registrationSparseEmbedder) Close() error   { return nil }

// stubStoreSemanticDeps returns SemanticDeps and a graph store backed by nil
// pools: enough to open every store-gated registration path without querying.
func stubStoreSemanticDeps(deps analyze.Deps) (SemanticDeps, *codegraph.Store) {
	embedStore := embeddings.NewStore(nil)
	graphStore := codegraph.NewStore(nil)
	return SemanticDeps{
		Store:        embedStore,
		Pipeline:     embeddings.NewPipeline(nil, embedStore, "registration-test"),
		AnalyzeDeps:  deps,
		GraphStore:   graphStore,
		SparseClient: registrationSparseEmbedder{},
	}, graphStore
}

// TestAllRegisteredToolsHaveParamDescriptions is Guard A for issue #684: every
// property of EVERY registered tool must carry a non-empty description in the
// JSON schema generated from its input struct.
//
// The tool set is data-driven off registeredToolInputs — the slice addTool
// populates as a side effect of registration — NOT a hardcoded tool list, so
// this guard cannot rot the moment someone adds a tool. DB-gated tools are
// registered through the same production registerToolSet surface against
// non-nil stores backed by nil pools; registration captures the stores in
// closures but never queries them.
//
// The schema is generated via jsonschema.ForType — the SAME path the MCP SDK
// uses internally (mcpserver.AddTool → jsonschema.ForType) — so this reflects
// what an agent sees in tools/list. A failure names the offending tool + param.
func TestAllRegisteredToolsHaveParamDescriptions(t *testing.T) {
	// Cheap URL/allowlist fields are set so the four config-gated tools
	// (debug_investigate, resolve_frame, site_analyze, site_crawl) register too.
	// SourcemapRateLimit is left 0 so resolve_frame does not start its
	// rate-limiter cleanup goroutine. read_output registers only when
	// OUTPUT_DIR is set — give it one so its input params land in
	// registeredToolInputs and get checked.
	cfg := Config{
		PrometheusURL:         "http://127.0.0.1:1",
		JaegerURL:             "http://127.0.0.1:1",
		OxBrowserURL:          "http://127.0.0.1:1",
		SourcemapAllowedHosts: []string{"example.com"},
		OutputDir:             t.TempDir(),
	}
	deps := analyze.Deps{}

	register := func(semDeps SemanticDeps, graphStore *codegraph.Store) map[string]struct{} {
		registeredToolInputs = nil // reset in case an earlier test registered tools
		server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
		registerToolSet(server, cfg, deps, &semDeps, graphStore, DesignDeps{})
		names := make(map[string]struct{}, len(registeredToolInputs))
		for _, rt := range registeredToolInputs {
			names[rt.Name] = struct{}{}
		}
		return names
	}

	// A nil-store pass and a stub-store pass both go through the production
	// registration surface. Their dynamic delta proves the doubles really open
	// the store-gated registration path without naming those tools in the test.
	withoutStores := register(SemanticDeps{}, nil)

	semDeps, graphStore := stubStoreSemanticDeps(deps)
	withStores := register(semDeps, graphStore)

	var storeGated []string
	for name := range withStores {
		if _, ok := withoutStores[name]; !ok {
			storeGated = append(storeGated, name)
		}
	}
	if len(storeGated) == 0 {
		t.Fatal("stub stores did not enable any additional tools — DB-gated registration is not being exercised")
	}
	sort.Strings(storeGated)
	t.Logf("store-gated registration delta: %s", strings.Join(storeGated, ", "))

	if len(registeredToolInputs) == 0 {
		t.Fatal("registerToolSet registered zero tools — registeredToolInputs is empty; the guard cannot run")
	}

	var (
		toolsSeen  int
		paramsSeen int
		missing    []string
	)
	for _, rt := range registeredToolInputs {
		toolsSeen++
		schema, err := jsonschema.ForType(rt.In, &jsonschema.ForOptions{})
		if err != nil {
			t.Errorf("%s: jsonschema.ForType: %v", rt.Name, err)
			continue
		}
		if schema.Properties == nil {
			continue // no properties (e.g. a tool that takes no input)
		}
		for _, prop := range schema.PropertyOrder {
			ps := schema.Properties[prop]
			if ps == nil {
				missing = append(missing, rt.Name+"."+prop+" (nil schema)")
				continue
			}
			paramsSeen++
			if ps.Description == "" {
				missing = append(missing, rt.Name+"."+prop)
			}
		}
	}
	t.Logf("Guard A coverage: %d tools, %d params", toolsSeen, paramsSeen)
	if len(missing) > 0 {
		t.Errorf("params with empty/nil descriptions (%d):\n  %s",
			len(missing), strings.Join(missing, "\n  "))
	}
}

// TestNoDeadJsonschemaDescriptionTag is Guard B for issue #684: the legacy
// description tag name (assembled below as needle) must not appear anywhere
// under cmd/ or internal/ (excluding vendor/). That tag name is the specific
// landmine: it looks correct but the vendored generator reads ONLY "jsonschema",
// so a contributor copying an old line gets a silent no-op. This test turns
// that into a red test instead.
//
// The needle is assembled at runtime ("jsonschema" + "_description") so the
// guard's own source file does not contain the contiguous literal and does
// not trip itself.
func TestNoDeadJsonschemaDescriptionTag(t *testing.T) {
	needle := "jsonschema" + "_description"

	// Resolve the repo root from this test file's location.
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed — cannot locate repo root")
	}
	repoRoot := filepath.Dir(filepath.Dir(filepath.Dir(thisFile))) // .../cmd/vaelor/<this> → repo root

	// Directories to scan, relative to repo root.
	scanDirs := []string{"cmd", "internal"}
	var hits []string
	for _, dir := range scanDirs {
		root := filepath.Join(repoRoot, dir)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if strings.Contains(string(b), needle) {
				rel, _ := filepath.Rel(repoRoot, path)
				hits = append(hits, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
	sort.Strings(hits)
	if len(hits) > 0 {
		t.Errorf("dead tag %q found in %d file(s) — rename to %q:\n  %s",
			needle, len(hits), "jsonschema", strings.Join(hits, "\n  "))
	}
}
