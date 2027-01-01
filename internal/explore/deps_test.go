package explore

import (
	"path/filepath"
	"testing"
)

func TestBuildDepHighlightsDoesNotCountRelativeImportsExternal(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	imports := map[string][]string{
		filepath.Join(root, "pkg", "main.py"): {".", ".models", "./x", "../x", "github.com/acme/lib"},
	}

	got := buildDepHighlights(nil, imports, root)
	if got.ExternalDeps != 1 {
		t.Errorf("ExternalDeps = %d, want only github.com/acme/lib counted", got.ExternalDeps)
	}
}
