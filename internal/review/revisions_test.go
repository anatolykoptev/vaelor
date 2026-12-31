package review

import (
	"slices"
	"testing"
)

func TestComparableFilesUsesTheIndexerPathPolicy(t *testing.T) {
	t.Parallel()
	var diffs []FileDiff
	for _, p := range []string{
		"src/main/java/org/x/build/Foo.java", "build/src/main/java/org/x/Gen.java",
		"node_modules/a/index.js", "cmd/main.go", "README.md",
	} {
		diffs = append(diffs, FileDiff{Path: p})
	}
	var got []string
	for _, d := range comparableFiles(diffs, "") {
		got = append(got, d.Path)
	}
	if want := []string{"src/main/java/org/x/build/Foo.java", "cmd/main.go"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
