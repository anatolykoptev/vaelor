package ingest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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

// barrierCache blocks inside the first cache lookup until the test releases it.
// That lookup runs after ParseFilesParallel's per-file ctx gate but before the
// tree-sitter parse, giving the test a deterministic barrier inside the
// in-flight file parse without adding a production seam.
type barrierCache struct {
	entered chan struct{}
	release chan struct{}
}

func (c *barrierCache) Get(_ string, _, _ int64, _, _ bool) (*parser.ParseResult, []parser.CallSite) {
	close(c.entered)
	<-c.release
	return nil, nil
}

func (c *barrierCache) Put(_ string, _, _ int64, _, _ bool, _ *parser.ParseResult, _ []parser.CallSite) {
}

// largeParallelGoSource is big enough that tree-sitter's cancellation watcher
// is scheduled while ParseCtx is still running. A tiny source can finish before
// the watcher goroutine observes even an already-cancelled context.
func largeParallelGoSource() []byte {
	var b strings.Builder
	b.WriteString("package main\n")
	for i := range 2000 {
		b.WriteString("func fn")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("(a, b, c int) int {\n\tif a > b {\n\t\treturn a + b - c\n\t}\n\treturn (a * b) + (c << 2) | (a ^ b)\n}\n")
	}
	return []byte(b.String())
}

// TestParseFilesParallel_CancelledCtxReachesInflightParse proves the pipeline
// context is threaded into the per-file parse. The cache barrier guarantees
// the worker has passed ParseFilesParallel's between-files ctx gate and is
// inside parseOneFile before the test cancels ctx; therefore only opts.Ctx can
// make the in-flight parse return cancellation.
//
// Mutation: removing opts.Ctx = ctx from ParseFilesParallel leaves every
// iteration with a successful parse, so this test fails.
func TestParseFilesParallel_CancelledCtxReachesInflightParse(t *testing.T) {
	src := largeParallelGoSource()

	// Retry only to absorb scheduler jitter in tree-sitter's cancellation
	// watcher. Without ctx threading no iteration can return cancellation.
	for range 5 {
		dir := t.TempDir()
		path := filepath.Join(dir, "big.go")
		if err := os.WriteFile(path, src, 0o644); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		entered := make(chan struct{})
		release := make(chan struct{})
		cache := &barrierCache{entered: entered, release: release}
		done := make(chan []FileParseResult, 1)

		go func() {
			done <- ParseFilesParallel(ctx, []*File{{Path: path, RelPath: "big.go", Language: "go"}}, parser.ParseOpts{}, cache)
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			cancel()
			t.Fatal("timed out waiting for the in-flight parse barrier")
		}

		close(release)
		cancel()

		var results []FileParseResult
		select {
		case results = <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for ParseFilesParallel after cancellation")
		}

		if len(results) != 1 {
			t.Fatalf("ParseFilesParallel returned %d results; want 1", len(results))
		}
		err := results[0].Err
		if err == nil {
			continue
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight parse error = %v; want context.Canceled", err)
		}
		return
	}

	t.Fatal("in-flight parse never returned context.Canceled after pipeline cancellation")
}
