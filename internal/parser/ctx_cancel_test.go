package parser

import (
	"context"
	"strings"
	"testing"
)

// largeGoSource builds a multi-hundred-KB valid Go source so a tree-sitter
// parse takes long enough (milliseconds) for the cancellation watcher
// goroutine of an already-cancelled context to land mid-parse. Without the
// size, a tiny file can finish parsing before the watcher is scheduled and
// the test would pass even when cancellation is correctly threaded.
func largeGoSource() []byte {
	var b strings.Builder
	b.WriteString("package main\n")
	for i := range 2000 {
		b.WriteString("func fn")
		b.WriteString(strings.Repeat("x", 1))
		b.WriteString(intToStr(i))
		b.WriteString("(a, b, c int) int {\n\tif a > b {\n\t\treturn a + b - c\n\t}\n\treturn (a * b) + (c << 2) | (a ^ b)\n}\n")
	}
	return []byte(b.String())
}

func intToStr(i int) string {
	if i == 0 {
		return "0"
	}
	var digits []byte
	for i > 0 {
		digits = append([]byte{byte('0' + i%10)}, digits...)
		i /= 10
	}
	return string(digits)
}

// TestParseFile_CancelledCtxAbortsParse proves ParseOpts.Ctx is threaded into
// the tree-sitter ParseCtx call (issue #403): an already-cancelled context
// aborts the in-flight parse of a large file with ctx.Err(). Reverting the
// production change (parseTree falling back to context.Background() only)
// makes the parse succeed and this test FAIL.
func TestParseFile_CancelledCtxAbortsParse(t *testing.T) {
	t.Parallel()
	src := largeGoSource()

	// Retry a few times to absorb scheduler jitter: with the ctx correctly
	// threaded the FIRST iteration already aborts (watcher fires within
	// microseconds, the parse runs for milliseconds); without threading the
	// parse can never error no matter how many iterations run.
	var err error
	for range 5 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ParseFile("big.go", src, ParseOpts{Ctx: ctx})
		if err != nil {
			break
		}
	}
	if err == nil {
		t.Fatal("ParseFile with cancelled Ctx succeeded: ctx not threaded into ParseCtx")
	}
	if !strings.Contains(err.Error(), context.Canceled.Error()) {
		t.Fatalf("error = %v, want context.Canceled wrapped", err)
	}
}

// TestParseFile_NilCtxParses proves the zero-value ParseOpts (nil Ctx) keeps
// the historical behavior: parse succeeds exactly as before #403.
func TestParseFile_NilCtxParses(t *testing.T) {
	t.Parallel()
	src := []byte("package main\n\nfunc main() {}\n")
	pr, err := ParseFile("main.go", src, ParseOpts{})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if len(pr.Symbols) == 0 {
		t.Fatal("no symbols parsed with nil Ctx")
	}
}

// TestParseFile_LiveCtxParses proves a non-cancelled Ctx does not disturb a
// normal parse.
func TestParseFile_LiveCtxParses(t *testing.T) {
	t.Parallel()
	src := []byte("package main\n\nfunc main() {}\n")
	pr, err := ParseFile("main.go", src, ParseOpts{Ctx: context.Background()})
	if err != nil {
		t.Fatalf("ParseFile: %v", err)
	}
	if len(pr.Symbols) == 0 {
		t.Fatal("no symbols parsed with live Ctx")
	}
}
