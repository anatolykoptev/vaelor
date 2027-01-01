package parser

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestExtractCallsReferenceLocalBindingsScale guards the binding caches:
// lookup must not rescan a function body once per value reference.
func TestExtractCallsReferenceLocalBindingsScale(t *testing.T) {
	const n = 4000
	cases := []struct {
		name, file, prefix, decl string
	}{
		{"typescript", "/repo/main.ts", "function f(x: unknown) {}\nfunction main() {\n", "  const v%[1]d = 1\n  f(v%[1]d)\n"},
		{"go", "/repo/main.go", "package main\n\nfunc f(x any) {}\n\nfunc main() {\n", "\tv%[1]d := 1\n\tf(v%[1]d)\n"},
		{"rust", "/repo/main.rs", "fn f(x: i32) {}\n\nfn main() {\n", "    let v%[1]d = 1;\n    f(v%[1]d);\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var src strings.Builder
			src.WriteString(tc.prefix)
			for i := 0; i < n; i++ {
				src.WriteString(fmt.Sprintf(tc.decl, i))
			}
			src.WriteString("}\n")

			start := time.Now()
			calls, err := ExtractCalls(tc.file, []byte(src.String()), ParseOpts{})
			if err != nil {
				t.Fatalf("ExtractCalls: %v", err)
			}
			if elapsed := time.Since(start); elapsed > 5*time.Second {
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
		})
	}
}
