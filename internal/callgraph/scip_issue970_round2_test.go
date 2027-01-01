package callgraph

import (
	"os"
	"path/filepath"
	"testing"

	gocodescip "github.com/anatolykoptev/vaelor/internal/scip"
	sciplib "github.com/scip-code/scip/bindings/go/scip"
)

func TestConvertSCIPIndexIssue970Round2UsesCurrentRootForImportLines(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source := "use m::helper;\n\nfn main() {}\n"
	if err := os.WriteFile(filepath.Join(root, "main.rs"), []byte(source), 0o644); err != nil {
		t.Fatalf("write main.rs: %v", err)
	}

	const mainSym, helperSym = "rust testpkg main().", "rust testpkg helper()."
	def := int32(sciplib.SymbolRole_Definition)
	row := func(line int32) sciplib.Range {
		return sciplib.Range{Start: sciplib.Position{Line: line}, End: sciplib.Position{Line: line, Character: 5}}
	}
	idx := &gocodescip.Index{
		Metadata: &sciplib.Metadata{ProjectRoot: "file:///missing-scip-copy"},
		Documents: []*sciplib.Document{{
			RelativePath: "main.rs",
			Occurrences: []*sciplib.Occurrence{
				{Symbol: mainSym, SymbolRoles: def, TypedRange: row(2).AsTypedRange(), TypedEnclosingRange: sciplib.Range{Start: row(2).Start, End: row(2).End}.AsTypedEnclosingRange()},
				{Symbol: helperSym, SymbolRoles: def, TypedRange: row(3).AsTypedRange(), TypedEnclosingRange: sciplib.Range{Start: row(3).Start, End: row(3).End}.AsTypedEnclosingRange()},
				{Symbol: helperSym, TypedRange: row(0).AsTypedRange()},
			},
			Symbols: []*sciplib.SymbolInformation{
				{Symbol: mainSym, Kind: sciplib.SymbolInformation_Function, DisplayName: "main"},
				{Symbol: helperSym, Kind: sciplib.SymbolInformation_Function, DisplayName: "helper"},
			},
		}},
	}

	edges := convertSCIPIndex(idx, root)
	for _, edge := range edges {
		if edge.Line == 1 {
			t.Fatalf("import occurrence survived conversion through a stale copied project root: %+v", edge)
		}
	}
}
