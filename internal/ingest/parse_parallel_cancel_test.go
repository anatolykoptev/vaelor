package ingest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

// countingCache records Put calls to prove a cancelled parse is never cached.
type countingCache struct{ puts int }

func (c *countingCache) Get(_ string, _, _ int64, _, _ bool) (*parser.ParseResult, []parser.CallSite) {
	return nil, nil
}

func (c *countingCache) Put(_ string, _, _ int64, _, _ bool, _ *parser.ParseResult, _ []parser.CallSite) {
	c.puts++
}

// TestParseOneFile_CancelledCtx_NeverCached proves a cancelled parse never
// reaches parseCache.Put: with the ctx cancelled, the fallback parse (the
// no-grammar html handler) succeeds without a tree-sitter parse and then the
// cancellation check in parseFileThenExtractCalls returns the error, so the
// file is dropped with Err set instead of cached as complete.
//
// Mutation: parseFileThenExtractCalls's parseCtxErr check
// (internal/parser/parse_with_calls.go) — removing it makes the parse succeed
// and the file gets cached, so this test fails.
func TestParseOneFile_CancelledCtx_NeverCached(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "page.html")
	src := `<html><body><p>hello</p>{{define "greet"}}hi{{end}}</body></html>`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before the fallback parse

	cache := &countingCache{}
	file := &File{Path: path, Language: "html"}

	res := parseOneFile(file, parser.ParseOpts{Ctx: ctx}, cache)

	if res.Err == nil {
		t.Fatal("expected a cancellation error from the fallback parse")
	}
	if cache.puts != 0 {
		t.Fatalf("parseCache.Put was called %d time(s) for a cancelled parse; want 0", cache.puts)
	}
	if res.Result != nil {
		t.Fatal("expected no cached result for a cancelled parse")
	}
}

// TestParseOneFile_LiveCtx_Cached guards the non-cancellation behaviour: a live
// ctx parses and caches as before.
func TestParseOneFile_LiveCtx_Cached(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "page.html")
	if err := os.WriteFile(path, []byte(`<html><body><p>hi</p></body></html>`), 0o644); err != nil {
		t.Fatal(err)
	}

	cache := &countingCache{}
	file := &File{Path: path, Language: "html"}

	res := parseOneFile(file, parser.ParseOpts{Ctx: context.Background()}, cache)

	if res.Err != nil {
		t.Fatalf("live-ctx parse failed: %v", res.Err)
	}
	if cache.puts != 1 {
		t.Fatalf("parseCache.Put called %d time(s); want 1", cache.puts)
	}
}
