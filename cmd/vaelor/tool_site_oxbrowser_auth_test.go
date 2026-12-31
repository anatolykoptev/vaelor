package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/anatolykoptev/vaelor/internal/netguard"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/webanalyze"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// oxBrowserStandIn is an httptest ox-browser that records X-Internal-Secret
// per request path and answers the three endpoints the client calls.
type oxBrowserStandIn struct {
	mu      sync.Mutex
	secrets map[string]string // path -> X-Internal-Secret ("" = absent)
}

func newOxBrowserStandIn(t *testing.T) (*httptest.Server, *oxBrowserStandIn) {
	t.Helper()
	rec := &oxBrowserStandIn{secrets: make(map[string]string)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.secrets[r.URL.Path] = r.Header.Get("X-Internal-Secret")
		rec.mu.Unlock()
		switch r.URL.Path {
		case "/analyze":
			json.NewEncoder(w).Encode(webanalyze.AnalyzeResponse{URL: "https://example.com", Status: 200})
		case "/crawl":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: done\ndata: {\"pages_crawled\":0,\"errors\":0,\"elapsed_ms\":1}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func (s *oxBrowserStandIn) secretFor(path string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.secrets[path]
}

// callSiteTool connects an in-memory MCP client to server and invokes one
// tool, returning its result. Named for the site_* tools; mcp_scrub_test's
// callTool is the error-result helper.
func callSiteTool(t *testing.T, server *mcp.Server, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	go func() {
		_, _ = server.Connect(ctx, serverTransport, nil)
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return res
}

// T1+T2 (ox-browser#173): the production wiring —
// registerSiteAnalyze → Config{OxBrowserURL, InternalServiceSecret} →
// webanalyze.NewClient → svcauth transport — must deliver
// X-Internal-Secret to ox-browser on the real request.
// Mutation gate: drop the secret at the NewClient call site, or build the
// client without the svcauth wrap → this goes RED.
func TestSiteAnalyze_OxBrowserAuth_EndToEnd(t *testing.T) {
	standin, rec := newOxBrowserStandIn(t)

	server := newTestServer(t)
	registerSiteAnalyze(server, Config{
		OxBrowserURL:          standin.URL,
		InternalServiceSecret: "s3cret",
		WorkspaceDir:          t.TempDir(),
	})

	res := callSiteTool(t, server, "site_analyze", map[string]any{"url": "https://8.8.8.8"})
	if res.IsError {
		t.Fatalf("site_analyze returned error: %s", textContentOf(t, res))
	}
	if got := rec.secretFor("/analyze"); got != "s3cret" {
		t.Errorf("ox-browser saw X-Internal-Secret %q, want %q — cfg.InternalServiceSecret is not reaching the request", got, "s3cret")
	}
}

// Same gate for the SSE transport: site_crawl uses the timeout-less client.
func TestSiteCrawl_OxBrowserAuth_EndToEnd(t *testing.T) {
	standin, rec := newOxBrowserStandIn(t)

	server := newTestServer(t)
	registerSiteCrawl(server, Config{
		OxBrowserURL:          standin.URL,
		InternalServiceSecret: "s3cret",
		OutputDir:             t.TempDir(),
	})

	res := callSiteTool(t, server, "site_crawl", map[string]any{"url": "https://8.8.8.8"})
	if res.IsError {
		t.Fatalf("site_crawl returned error: %s", textContentOf(t, res))
	}
	if got := rec.secretFor("/crawl"); got != "s3cret" {
		t.Errorf("ox-browser saw X-Internal-Secret %q, want %q — cfg.InternalServiceSecret is not reaching the request", got, "s3cret")
	}
}

// Degradation: no secret configured → tools still work, no header sent (the
// startup WARN is what surfaces this state; covered in config_warnings_test).
func TestSiteAnalyze_NoSecret_NoHeader_EndToEnd(t *testing.T) {
	standin, rec := newOxBrowserStandIn(t)

	server := newTestServer(t)
	registerSiteAnalyze(server, Config{
		OxBrowserURL: standin.URL,
		WorkspaceDir: t.TempDir(),
	})

	res := callSiteTool(t, server, "site_analyze", map[string]any{"url": "https://8.8.8.8"})
	if res.IsError {
		t.Fatalf("site_analyze returned error: %s", textContentOf(t, res))
	}
	if got := rec.secretFor("/analyze"); got != "" {
		t.Errorf("X-Internal-Secret %q sent with empty secret — should be absent", got)
	}
}

// pathRecorder is an httptest ox-browser that records each request path and
// the url the caller asked it to fetch, and serves a scripted /analyze body.
type pathRecorder struct {
	mu      sync.Mutex
	paths   []string
	fetched []string
}

func newPathRecorder(t *testing.T, analyze webanalyze.AnalyzeResponse) (*httptest.Server, *pathRecorder) {
	t.Helper()
	rec := &pathRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			URL string `json:"url"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec.mu.Lock()
		rec.paths = append(rec.paths, r.URL.Path)
		if r.URL.Path == "/fetch" {
			rec.fetched = append(rec.fetched, body.URL)
		}
		rec.mu.Unlock()
		switch r.URL.Path {
		case "/analyze":
			if err := json.NewEncoder(w).Encode(analyze); err != nil {
				t.Errorf("encode analyze response: %v", err)
			}
		case "/fetch":
			if err := json.NewEncoder(w).Encode(webanalyze.FetchResponse{Status: 200, Body: "console.log(1)"}); err != nil {
				t.Errorf("encode fetch response: %v", err)
			}
		case "/crawl":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: done\ndata: {\"pages_crawled\":0,\"errors\":0,\"elapsed_ms\":1}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func (r *pathRecorder) snapshot() (paths, fetched []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.paths...), append([]string(nil), r.fetched...)
}

// #853: a blocked seed URL is refused by site_analyze and site_crawl before
// the request reaches ox-browser.
// Mutation gate: drop the target check at the webanalyze client → red.
func TestSiteTools_RefuseBlockedSeed_EndToEnd(t *testing.T) {
	const metadata = "http://169.254.169.254/latest/meta-data/"
	standin, rec := newPathRecorder(t, webanalyze.AnalyzeResponse{URL: "https://8.8.8.8/", Status: 200})
	cfg := Config{OxBrowserURL: standin.URL, WorkspaceDir: t.TempDir(), OutputDir: t.TempDir()}

	server := newTestServer(t)
	registerSiteAnalyze(server, cfg)
	registerSiteCrawl(server, cfg)

	for _, tool := range []string{"site_analyze", "site_crawl"} {
		res := callSiteTool(t, server, tool, map[string]any{"url": metadata})
		if !res.IsError || !strings.Contains(textContentOf(t, res), netguard.ErrBlocked.Error()) {
			t.Errorf("%s: expected blocked seed, got %s", tool, textContentOf(t, res))
		}
	}
	if paths, _ := rec.snapshot(); len(paths) != 0 {
		t.Errorf("ox-browser received %v for a blocked seed, want no request", paths)
	}
}

// #853: in full mode the script and source-map URLs come from the analyzed
// page, which the page author controls. A script pointing at cloud metadata
// must not be forwarded to ox-browser's /fetch; a public script still is.
// Mutation gate: drop the target check from Client.Fetch → red.
func TestSiteAnalyze_FullMode_SkipsInternalAssetURLs(t *testing.T) {
	standin, rec := newPathRecorder(t, webanalyze.AnalyzeResponse{
		URL:    "https://8.8.8.8/",
		Status: 200,
		Assets: webanalyze.Assets{Scripts: []string{"http://169.254.169.254/app.js", "/ok.js"}},
	})
	server := newTestServer(t)
	registerSiteAnalyze(server, Config{OxBrowserURL: standin.URL, WorkspaceDir: t.TempDir()})

	res := callSiteTool(t, server, "site_analyze", map[string]any{"url": "https://8.8.8.8/", "mode": "full"})
	if res.IsError {
		t.Fatalf("site_analyze full returned error: %s", textContentOf(t, res))
	}
	_, fetched := rec.snapshot()
	want := []string{"https://8.8.8.8/ok.js"}
	if len(fetched) != 1 || fetched[0] != want[0] {
		t.Errorf("ox-browser /fetch targets = %v, want exactly %v", fetched, want)
	}
}
