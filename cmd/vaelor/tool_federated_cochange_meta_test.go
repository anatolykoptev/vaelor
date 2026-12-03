package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/anatolykoptev/vaelor/internal/coupling"
	"github.com/anatolykoptev/vaelor/internal/federate"
	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
)

// Mutation: tool_federated_cochange.go, store mcpmeta.Wrap(0, "") again in the background path -> the end-to-end case below fails; marshalFedResult, assign in place instead of on a copy -> the unmutated assertion fails.
func TestMarshalFedResult_MeasuresOnCopy(t *testing.T) {
	// Shared-pointer discipline: the result may be the cached entry. The first
	// reader's duration must never be frozen into the cache for everyone.
	out := &FederatedCoChangeResult{
		Pairs: []coupling.VerifiedPair{},
		Meta:  mcpmeta.Envelope{}, // zero-value envelope, as the background path stores it
	}

	res, err := marshalFedResult(out, time.Now().Add(-250*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	body := extractText(t, res)
	var decoded FederatedCoChangeResult
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatalf("parse: %v\nbody=%s", err, body)
	}
	if decoded.Meta.DurationMS < 250 {
		t.Fatalf("duration_ms = %d, want >= 250 (t0 250ms ago)\nbody=%s", decoded.Meta.DurationMS, body)
	}
	if out.Meta.DurationMS != 0 {
		t.Fatalf("shared result mutated by the first reader: Meta.DurationMS = %d, want 0 (cached value must stay zero)", out.Meta.DurationMS)
	}

	// Second read at a later t0 reports its own (larger) duration.
	res2, err := marshalFedResult(out, time.Now().Add(-500*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	var decoded2 FederatedCoChangeResult
	if err := json.Unmarshal([]byte(extractText(t, res2)), &decoded2); err != nil {
		t.Fatal(err)
	}
	if decoded2.Meta.DurationMS < 500 {
		t.Fatalf("duration_ms = %d, want >= 500 (t0 500ms ago)", decoded2.Meta.DurationMS)
	}
	if out.Meta.DurationMS != 0 {
		t.Fatalf("shared result mutated by the second reader: Meta.DurationMS = %d, want 0", out.Meta.DurationMS)
	}
}

// TestFederatedCoChangeBackground_StoresZeroEnvelope drives the real background
// worker (kickFedBackground) through the small seam and asserts the stored cache
// entry keeps a zero-value envelope — the poll path is what measures duration.
func TestFederatedCoChangeBackground_StoresZeroEnvelope(t *testing.T) {
	if testing.Short() {
		t.Skip("heavy integration test; runs in the nightly full suite (make test)")
	}
	t.Cleanup(federatedCoChangeCache.clear)
	federatedCoChangeCache.clear()

	parent := t.TempDir()
	repoA := filepath.Join(parent, "bg-a")
	repoB := filepath.Join(parent, "bg-b")
	for _, d := range []string{repoA, repoB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := exec.Command("git", "-C", d, "init").Run(); err != nil { //nolint:errcheck,noctx // test fixture
			t.Fatalf("git init %s: %v", d, err)
		}
		commitTestFile(t, d, "a.go", "package a\n")
	}
	repos := []federate.RepoRef{
		{Slug: "bg-a", Root: repoA},
		{Slug: "bg-b", Root: repoB},
	}
	key := federatedCoChangeCacheKey("bg-*", 24, 2, 0, []string{parent})

	kickFedBackground(key, repos, time.Now(), FederatedCoChangeArgs{Repos: "bg-*"}, 24, 2)

	deadline := time.Now().Add(30 * time.Second)
	var entry *federatedCoChangeCacheEntry
	for {
		e, ok := federatedCoChangeCache.load(key)
		if ok && e.done && e.result != nil {
			entry = e
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background job did not complete within 30s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if entry.result.Meta.DurationMS != 0 {
		t.Fatalf("stored background result Meta.DurationMS = %d, want 0 — the poll path must re-measure (the store must not clamp to 1ms via Wrap)", entry.result.Meta.DurationMS)
	}
	if entry.result.Meta.Hint != "" {
		t.Fatalf("stored background result Meta.Hint = %q, want empty", entry.result.Meta.Hint)
	}
}

// commitTestFile makes a single git commit with one source file in dir.
func commitTestFile(t *testing.T, dir, file, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir}, args...)...) //nolint:noctx // test fixture
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("add", file)
	run("-c", "user.email=t@t.t", "-c", "user.name=t", "commit", "-m", "x")
}
