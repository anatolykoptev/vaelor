package scip_test

import (
	"reflect"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/goanalysis"
	gocodescip "github.com/anatolykoptev/vaelor/internal/scip"
	sciplib "github.com/scip-code/scip/bindings/go/scip"
)

func issue970Round2SCIPIndex(text string, importRoles int32, importLine int32) *gocodescip.Index {
	const mainSym, helperSym = "rust testpkg main().", "rust testpkg helper()."
	def := int32(sciplib.SymbolRole_Definition)
	row := func(line int32) sciplib.Range {
		return sciplib.Range{Start: sciplib.Position{Line: line}, End: sciplib.Position{Line: line, Character: 5}}
	}
	doc := &sciplib.Document{
		RelativePath: "main.rs",
		Text:         text,
		Occurrences: []*sciplib.Occurrence{
			{Symbol: mainSym, SymbolRoles: def, TypedRange: row(2).AsTypedRange(), TypedEnclosingRange: sciplib.Range{Start: row(2).Start, End: row(4).End}.AsTypedEnclosingRange()},
			{Symbol: helperSym, SymbolRoles: def, TypedRange: row(5).AsTypedRange(), TypedEnclosingRange: sciplib.Range{Start: row(5).Start, End: row(6).End}.AsTypedEnclosingRange()},
			{Symbol: helperSym, SymbolRoles: importRoles, TypedRange: row(importLine).AsTypedRange()},
			{Symbol: helperSym, TypedRange: row(3).AsTypedRange()},
			{Symbol: helperSym, TypedRange: row(7).AsTypedRange()},
		},
		Symbols: []*sciplib.SymbolInformation{
			{Symbol: mainSym, Kind: sciplib.SymbolInformation_Function, DisplayName: "main"},
			{Symbol: helperSym, Kind: sciplib.SymbolInformation_Function, DisplayName: "helper"},
		},
	}
	return &gocodescip.Index{Documents: []*sciplib.Document{doc}}
}

func issue970Round2TypedIsRef(edge goanalysis.TypedEdge) bool {
	field := reflect.ValueOf(edge).FieldByName("IsArgRef")
	return field.IsValid() && field.Bool()
}

func TestConvertToEdgesIssue970Round2ImportOccurrencesSkipped(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		text       string
		roles      int32
		importLine int32
	}{
		{"import role", "", int32(sciplib.SymbolRole_Import), 0},
		{"rust use line", "use m::helper;\n\nfn main() {}\n", 0, 0},
		{"grouped import member", "import (\n  helper\n)\n\nfn main() {}\n", 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			edges := gocodescip.ConvertToEdges(issue970Round2SCIPIndex(tc.text, tc.roles, tc.importLine))
			if len(edges) != 2 {
				t.Fatalf("edges = %d, want only the real call and module reference: %+v", len(edges), edges)
			}
			for _, edge := range edges {
				if edge.Line == uint32(tc.importLine+1) {
					t.Errorf("import occurrence became an edge: %+v", edge)
				}
			}
		})
	}
}

func TestConvertToEdgesIssue970Round2ModuleReferenceMarked(t *testing.T) {
	t.Parallel()
	text := "use m::helper;\n\nfn main() {}\n"
	edges := gocodescip.ConvertToEdges(issue970Round2SCIPIndex(text, int32(sciplib.SymbolRole_Import), 0))
	var callEdge, moduleEdge *goanalysis.TypedEdge
	for i := range edges {
		switch edges[i].CallerName {
		case "main":
			callEdge = &edges[i]
		case "<module>":
			moduleEdge = &edges[i]
		}
	}
	if callEdge == nil {
		t.Fatalf("real call edge missing: %+v", edges)
	}
	if moduleEdge == nil {
		t.Fatalf("module-level reference edge missing: %+v", edges)
	}
	if issue970Round2TypedIsRef(*callEdge) {
		t.Errorf("real call inside main is marked as a reference: %+v", callEdge)
	}
	if !issue970Round2TypedIsRef(*moduleEdge) {
		t.Errorf("module-level reference is not marked as a reference: %+v", moduleEdge)
	}
}
