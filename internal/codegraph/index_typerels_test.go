package codegraph

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestBuildAGECallGraphPythonTypeRelsStoreInheritanceEdges(t *testing.T) {
	t.Setenv("CODEGRAPH_TYPED_ENRICH", "0")

	root := t.TempDir()
	files := map[string]string{
		"base.py": `class Base:
    def setup(self):
        pass

    def helper(self):
        pass
`,
		"facade.py": "from base import Base\n",
		"c.py": `from facade import Base

class C(Base):
    def setup(self):
        super().setup()

    def run(self):
        self.helper()
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	allFiles, allSymbols, allCalls, fileImports, allRels, allTplRefs, _, err := ingestAndParse(context.Background(), root)
	if err != nil {
		t.Fatalf("ingestAndParse: %v", err)
	}
	cg := buildAGECallGraph(context.Background(), root, allSymbols, allCalls, allRels, allFiles)
	if len(cg.TypeRels) == 0 {
		t.Fatal("buildAGECallGraph did not carry parsed type relationships")
	}

	_, edges, _ := buildGraph(buildGraphInput{
		Root: root, Files: allFiles, Symbols: allSymbols,
		CallGraph: cg, FileImports: fileImports, Rels: allRels, TplRefs: allTplRefs,
	})

	want := map[string]bool{
		"setup" + compositeKeyDelim + "c.py->" + "setup" + compositeKeyDelim + "base.py": false,
		"run" + compositeKeyDelim + "c.py->" + "helper" + compositeKeyDelim + "base.py":  false,
	}
	for _, edge := range edges {
		if edge.EdgeLabel != "CALLS" {
			continue
		}
		key := edge.FromKey + "->" + edge.ToKey
		if _, ok := want[key]; ok {
			want[key] = true
		}
	}
	for key, found := range want {
		if !found {
			t.Errorf("stored graph missing inheritance-dependent CALLS edge %s", key)
		}
	}
}
