package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/oxcodes"
)

// explore runs the same string-reference pass as dead_code, so a name that is
// only referenced as a string is dead in neither.
func TestExploreDeadCodeRunsStringRefPass(t *testing.T) {
	root := t.TempDir()
	src := "def _by_name():\n    pass\n\ndef run():\n    call(\"_by_name\")\n"
	if err := os.WriteFile(filepath.Join(root, "a.py"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"matches":[{"file":"a.py","line":5,"text":"call(\"_by_name\")"}],"total_matches":1}`))
	}))
	defer server.Close()

	without, err := buildExploreOutput(t.Context(), root, ExploreInput{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if without.DeadCode == nil || without.DeadCode.Count != 1 {
		t.Fatalf("control without ox-codes: dead = %+v, want 1", without.DeadCode)
	}
	deps := noLLMDeps()
	deps.OxCodes = oxcodes.NewClient(server.URL)
	result, err := handleExplore(t.Context(), ExploreInput{Repo: root}, deps)
	if err != nil {
		t.Fatal(err)
	}
	if text := textContentOf(t, result); strings.Contains(text, `"dead_code"`) {
		t.Errorf("explore still reports the string-referenced function as dead: %s", text)
	}
}
