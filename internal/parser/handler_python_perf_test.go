package parser

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestExtractCallsPythonLocalBindingsScale guards the scope-binding cache:
// the regression rescanned the whole function body once for every argument
// identifier, so this input grew quadratically. The limit is deliberately
// generous for a shared CI machine; a quadratic implementation is orders of
// magnitude past it at N=8000, while the linear walk is a small fraction.
func TestExtractCallsPythonLocalBindingsScale(t *testing.T) {
	const n = 8000
	var src strings.Builder
	src.WriteString("def f(x):\n    pass\n\ndef main():\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&src, "    v%d = 1\n    f(v%d)\n", i, i)
	}

	type extractResult struct {
		calls []CallSite
		err   error
	}
	done := make(chan extractResult, 1)
	start := time.Now()
	go func() {
		calls, err := ExtractCalls("/repo/main.py", []byte(src.String()), ParseOpts{})
		done <- extractResult{calls: calls, err: err}
	}()

	var calls []CallSite
	var elapsed time.Duration
	select {
	case result := <-done:
		elapsed = time.Since(start)
		if result.err != nil {
			t.Fatalf("ExtractCalls: %v", result.err)
		}
		calls = result.calls
	case <-time.After(5 * time.Second):
		// Keep the timeout outside extraction so the uncached quadratic version
		// fails by assertion instead of tying up the test runner for minutes.
		t.Fatalf("python local binding extraction did not finish within 5s for %d pairs", n)
	}

	directLines := make(map[uint32]bool)
	var localRefs int
	for _, call := range calls {
		if call.Name == "f" && call.Receiver == "" && !call.IsArgRef {
			directLines[call.Line] = true
		}
		if call.IsArgRef && call.IsLocalRef {
			localRefs++
		}
	}
	if len(directLines) != n || localRefs != n {
		t.Fatalf("call extraction mismatch: direct lines=%d localRefs=%d, want %d each", len(directLines), localRefs, n)
	}
	t.Logf("python local binding extraction took %s for %d pairs", elapsed, n)
}
