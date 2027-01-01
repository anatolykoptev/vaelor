package parser

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestExtractCallsReferenceLocalBindingsScale guards the TypeScript/Go/Rust
// binding caches: lookup must not rescan a function body once per value
// reference. The limit is deliberately generous; the uncached quadratic shape
// is orders of magnitude past it at this size.
func TestExtractCallsReferenceLocalBindingsScale(t *testing.T) {
	const n = 4000
	cases := []struct {
		name   string
		file   string
		prefix string
		decl   func(int) string
	}{
		{
			name:   "typescript",
			file:   "/repo/main.ts",
			prefix: "function f(x: unknown) {}\nfunction main() {\n",
			decl:   func(i int) string { return fmt.Sprintf("  const v%d = 1\n  f(v%d)\n", i, i) },
		},
		{
			name:   "go",
			file:   "/repo/main.go",
			prefix: "package main\n\nfunc f(x any) {}\n\nfunc main() {\n",
			decl:   func(i int) string { return fmt.Sprintf("\tv%d := 1\n\tf(v%d)\n", i, i) },
		},
		{
			name:   "rust",
			file:   "/repo/main.rs",
			prefix: "fn f(x: i32) {}\n\nfn main() {\n",
			decl:   func(i int) string { return fmt.Sprintf("    let v%d = 1;\n    f(v%d);\n", i, i) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var src strings.Builder
			src.WriteString(tc.prefix)
			for i := 0; i < n; i++ {
				src.WriteString(tc.decl(i))
			}
			src.WriteString("}\n")

			start := time.Now()
			calls, err := ExtractCalls(tc.file, []byte(src.String()), ParseOpts{})
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("ExtractCalls: %v", err)
			}
			if elapsed > 5*time.Second {
				t.Fatalf("local binding extraction took %s for %d pairs", elapsed, n)
			}

			localRefs := 0
			for _, call := range calls {
				if call.IsArgRef && call.IsLocalRef {
					localRefs++
				}
			}
			if localRefs != n {
				t.Fatalf("localRefs = %d, want %d", localRefs, n)
			}
			t.Logf("%s local binding extraction took %s for %d pairs", tc.name, elapsed, n)
		})
	}
}
