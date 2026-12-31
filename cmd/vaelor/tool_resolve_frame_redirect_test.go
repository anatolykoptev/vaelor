package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// #853: resolve_frame's allowlist is checked on the input URL only; the HTTP
// client used to follow a redirect from an allowlisted host to any address.
// The allowlisted host here redirects the .map fetch to a second server that
// is NOT allowlisted; the redirect target must never be contacted.
// Mutation gate: build the resolver client without the redirect policy → red.
func TestResolveFrame_RedirectToUnlistedHostRefused(t *testing.T) {
	var listedHits, outsideHits atomic.Int32
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outsideHits.Add(1)
		_, _ = w.Write([]byte(resolveTestMap))
	}))
	defer outside.Close()

	listed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listedHits.Add(1)
		http.Redirect(w, r, outside.URL+r.URL.Path, http.StatusFound)
	}))
	defer listed.Close()

	prev := resolveFrameResolver
	t.Cleanup(func() { resolveFrameResolver = prev })

	server := newTestServer(t)
	registerResolveFrame(server, Config{SourcemapAllowedHosts: []string{listed.Listener.Addr().String()}})

	res := callSiteTool(t, server, "resolve_frame", map[string]any{
		"url": listed.URL + "/app.js", "line": 1, "column": 9,
	})
	if listedHits.Load() != 1 || !res.IsError || !strings.Contains(textContentOf(t, res), "host not in allowlist") {
		t.Errorf("expected a refused redirect after one allowed request, got %s", textContentOf(t, res))
	}
	if outsideHits := outsideHits.Load(); outsideHits != 0 {
		t.Errorf("non-allowlisted redirect target was contacted %d time(s), want 0", outsideHits)
	}
}

// Control: a redirect that stays on an allowlisted host still resolves.
func TestResolveFrame_RedirectWithinAllowlistFollowed(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app.js.map" {
			http.Redirect(w, r, srv.URL+"/real/app.js.map", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte(resolveTestMap))
	}))
	defer srv.Close()

	prev := resolveFrameResolver
	t.Cleanup(func() { resolveFrameResolver = prev })

	server := newTestServer(t)
	registerResolveFrame(server, Config{SourcemapAllowedHosts: []string{srv.Listener.Addr().String()}})

	res := callSiteTool(t, server, "resolve_frame", map[string]any{
		"url": srv.URL + "/app.js", "line": 1, "column": 9,
	})
	if res.IsError {
		t.Fatalf("same-host redirect should resolve: %s", textContentOf(t, res))
	}
}
