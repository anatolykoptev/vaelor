package analyze

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
)

func TestResearchDataFieldName(t *testing.T) {
	t.Parallel()
	d := ResearchData{}
	v := reflect.TypeOf(d)
	if _, ok := v.FieldByName("FusedScores"); !ok {
		t.Fatal("ResearchData must expose FusedScores (was BM25Scores — misnomer)")
	}
	if _, ok := v.FieldByName("BM25Scores"); ok {
		t.Fatal("ResearchData.BM25Scores must be removed/renamed")
	}
}

// Cancel at the first parse worker check, after walking the root and its one file.
type cancelOnParse struct {
	context.Context
	cancel context.CancelFunc
	checks atomic.Int32
}

func (c *cancelOnParse) Err() error {
	if c.checks.Add(1) == 3 {
		c.cancel()
	}
	return c.Context.Err()
}

func TestResearchCancellationDuringParse(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "input.go"), []byte("package input\nfunc Work() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Both research modes share this parse stage. Exercise the established
	// entry point so this regression can also run against an older checkout.
	data, err := AnalyzeForResearch(&cancelOnParse{Context: ctx, cancel: cancel}, root, "work", "go", "", false, true, Deps{})
	if data != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("partial analysis after cancellation: %v, %v", data, err)
	}
}

func TestResearchLongestImportSuffix(t *testing.T) {
	t.Parallel()
	packages := map[string][]string{"billing": {"outer.go"}, "internal/billing": {"inner.go"}}
	for range 50 {
		got := resolveToFiles("example.org/project/internal/billing", packages)
		if len(got) != 1 || got[0] != "inner.go" {
			t.Fatalf("wrong package: %v", got)
		}
	}
}
