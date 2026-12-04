package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func textContentOf(t *testing.T, r *mcp.CallToolResult) string {
	t.Helper()
	if len(r.Content) == 0 {
		return ""
	}
	tc, ok := r.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("Content[0] is %T, want *mcp.TextContent", r.Content[0])
	}
	return tc.Text
}

// TestAppendMetaFooter_EmptyEnvelopeNoOp verifies the helper returns the
// body unchanged when the envelope carries no signal.
func TestAppendMetaFooter_EmptyEnvelopeNoOp(t *testing.T) {
	got := appendMetaFooter("hello", mcpmeta.Envelope{})
	if got != "hello" {
		t.Fatalf("empty envelope must be no-op, got %q", got)
	}
}

// TestAppendMetaFooter_NonEmptyAppends verifies the helper appends the
// HTML-comment footer with a leading blank-line separator.
func TestAppendMetaFooter_NonEmptyAppends(t *testing.T) {
	env := mcpmeta.Wrap(50*time.Millisecond, "next call X")
	got := appendMetaFooter("body", env)
	want := "body\n\n<!-- meta: " + `{"duration_ms":50,"hint":"next call X"}` + " -->"
	if got != want {
		t.Fatalf("appendMetaFooter:\n got %q\nwant %q", got, want)
	}
}

// TestSaveToFile_ReapsStaleEntries verifies that writing a spill file reaps
// outputDir entries older than the TTL while preserving fresh entries and the
// file just written. RED-on-revert: removing the reaper leaves stale.txt behind.
func TestSaveToFile_ReapsStaleEntries(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "stale.txt")
	fresh := filepath.Join(dir, "fresh.txt")
	for path, content := range map[string]string{stale: "stale", fresh: "fresh"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write fixture %s: %v", path, err)
		}
	}

	now := time.Now()
	staleTime := now.Add(-time.Hour - time.Minute)
	if err := os.Chtimes(stale, staleTime, staleTime); err != nil {
		t.Fatalf("age stale fixture: %v", err)
	}
	freshTime := now.Add(-time.Hour + time.Minute)
	if err := os.Chtimes(fresh, freshTime, freshTime); err != nil {
		t.Fatalf("age fresh fixture: %v", err)
	}

	path, ok := saveToFile("new", "test_tool", dir)
	if !ok {
		t.Fatal("saveToFile failed")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale entry still exists or stat failed unexpectedly: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh entry missing: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("returned path is not readable: %v", err)
	}
	if string(got) != "new" {
		t.Fatalf("returned file content = %q, want %q", got, "new")
	}
}
