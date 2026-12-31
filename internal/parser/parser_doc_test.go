package parser_test

import (
	"testing"

	"github.com/anatolykoptev/vaelor/internal/parser"
)

func TestRustDocCommentStopsAtBlankLine(t *testing.T) {
	t.Parallel()
	src := "//! Crate header.\n//! Second line.\n\npub fn first() {}\n\n/// Adds one.\n/// Never panics.\npub fn second() {}\n"
	res, err := parser.ParseFile("lib.rs", []byte(src), parser.ParseOpts{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range res.Symbols {
		got[s.Name] = s.DocComment
	}
	if got["first"] != "" {
		t.Errorf("crate header attached to the first item: %q", got["first"])
	}
	if got["second"] != "/ Adds one.\n/ Never panics." && got["second"] != "Adds one.\nNever panics." {
		t.Errorf("lost an adjacent doc comment: %q", got["second"])
	}
}
