package parser

import (
	"context"
	"strings"
	"testing"
	"time"
)

// The Flow grammar's lookahead follows template substitutions recursively, and
// file content chooses how deep they go. Without a bound this input overflows
// the C stack, which kills the process. The grammar is called directly: queries
// over the resulting ERROR tree take minutes at this size.
func TestFlowScanner_DeeplyNestedTemplates(t *testing.T) {
	src := []byte("f<" + strings.Repeat("`${", 400_000))
	_, closeTree, err := parseTree(context.Background(), flowCapabilities().SitterLanguage, src, nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	closeTree()
}

// The lookahead after `<` must not scan to the end of the file from every `<`.
// Without the nesting bounds these take 14 s and more; with them, under a
// second. TSX is left out: it is slow on the first input by itself.
func TestFlowScanner_LookaheadStaysLinear(t *testing.T) {
	cases := map[string]string{
		"open angles": ")" + strings.Repeat("x<y,", 32_000),
		"open calls":  ")" + strings.Repeat("f<a>(,", 32_000),
	}
	const limit = 5 * time.Second
	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			defer cancel()
			start := time.Now()
			_, closeTree, err := parseTree(ctx, flowCapabilities().SitterLanguage, []byte(src), nil)
			if err == nil {
				closeTree()
			}
			if took := time.Since(start); err != nil || took > limit {
				t.Fatalf("parse took %s (limit %s), err %v", took, limit, err)
			}
		})
	}
}
