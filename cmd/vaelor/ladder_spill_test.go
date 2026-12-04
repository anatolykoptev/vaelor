package main

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
)

// TestRenderLadder_SpillFailure_LogsWarn verifies that a failed file spill
// (saveToFile returns ok=false) emits one WARN record naming the tool and
// output dir. The assertion must FAIL on the pre-fix code (no else branch).
func TestRenderLadder_SpillFailure_LogsWarn(t *testing.T) {
	// outputDir must be the path of an existing REGULAR FILE so MkdirAll fails.
	regularFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	th := &testHandler{}
	orig := slog.Default()
	slog.SetDefault(slog.New(th))
	t.Cleanup(func() { slog.SetDefault(orig) })

	ladder := mcpmeta.Ladder{
		{Name: "full", Render: func() string { return strings.Repeat("a", 6000) }},
		{Name: "cheap", Render: func() string { return "cheap" }},
	}
	budget := 5000
	_ = renderLadder(ladder, "test_tool", regularFile, budget)

	warns := 0
	for _, r := range th.records {
		if r.Level != slog.LevelWarn {
			continue
		}
		if !strings.Contains(r.Message, "spill") {
			continue
		}
		warns++
		var sawTool, sawDir bool
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "tool" && a.Value.String() == "test_tool" {
				sawTool = true
			}
			if a.Key == "output_dir" && a.Value.String() == regularFile {
				sawDir = true
			}
			return true
		})
		if !sawTool || !sawDir {
			t.Errorf("spill WARN missing tool/output_dir attrs: tool=%v dir=%v (attrs: %+v)", sawTool, sawDir, th.records)
		}
	}
	if warns != 1 {
		t.Fatalf("want exactly 1 WARN record mentioning spill, got %d (records: %+v)", warns, th.records)
	}
}
