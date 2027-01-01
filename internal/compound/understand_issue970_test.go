package compound

import (
	"context"
	"reflect"
	"testing"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

func issue970MarkReference(t *testing.T, edge *callgraph.CallEdge) {
	t.Helper()
	field := reflect.ValueOf(edge).Elem().FieldByName("IsArgRef")
	if !field.IsValid() {
		t.Fatal("CallEdge.IsArgRef missing")
	}
	field.SetBool(true)
}

func issue970CallRefs(t *testing.T, result *UnderstandResult, fieldName string) []CallRef {
	t.Helper()
	field := reflect.ValueOf(result).Elem().FieldByName(fieldName)
	if !field.IsValid() {
		t.Fatalf("UnderstandResult.%s missing", fieldName)
	}
	out := make([]CallRef, field.Len())
	for i := range out {
		out[i] = field.Index(i).Interface().(CallRef)
	}
	return out
}

func issue970IntField(t *testing.T, result *UnderstandResult, fieldName string) int {
	t.Helper()
	field := reflect.ValueOf(result).Elem().FieldByName(fieldName)
	if !field.IsValid() {
		t.Fatalf("UnderstandResult.%s missing", fieldName)
	}
	return int(field.Int())
}

func issue970HasRef(refs []CallRef, name string) bool {
	for _, ref := range refs {
		if ref.Name == name {
			return true
		}
	}
	return false
}

func TestUnderstandListsFunctionReferencesApartFromCalls(t *testing.T) {
	target := &parser.Symbol{Name: "target", Kind: parser.KindFunction, File: "/r/target.py", StartLine: 1, EndLine: 5}
	invoker := &parser.Symbol{Name: "invoker", Kind: parser.KindFunction, File: "/r/a.py", StartLine: 1, EndLine: 5}
	registrar := &parser.Symbol{Name: "registrar", Kind: parser.KindFunction, File: "/r/b.py", StartLine: 1, EndLine: 5}
	direct := &parser.Symbol{Name: "direct", Kind: parser.KindFunction, File: "/r/target.py", StartLine: 7, EndLine: 9}
	dep := &parser.Symbol{Name: "dep", Kind: parser.KindFunction, File: "/r/target.py", StartLine: 11, EndLine: 13}

	callIn := callgraph.CallEdge{Caller: invoker, Callee: target, CalleeName: "target", Line: 3}
	refIn := callgraph.CallEdge{Caller: registrar, Callee: target, CalleeName: "target", Line: 4}
	issue970MarkReference(t, &refIn)
	callOut := callgraph.CallEdge{Caller: target, Callee: direct, CalleeName: "direct", Line: 2}
	refOut := callgraph.CallEdge{Caller: target, Callee: dep, CalleeName: "dep", Line: 3}
	issue970MarkReference(t, &refOut)

	cg := &callgraph.CallGraph{
		Symbols: []*parser.Symbol{target, invoker, registrar, direct, dep},
		Edges:   []callgraph.CallEdge{callIn, refIn, callOut, refOut},
	}
	result := Understand(context.Background(), target, cg, UnderstandOpts{IncludeCallers: true})

	if !issue970HasRef(result.Callers, "invoker") {
		t.Errorf("true caller missing: %+v", result.Callers)
	}
	if issue970HasRef(result.Callers, "registrar") {
		t.Errorf("reference caller listed as a call: %+v", result.Callers)
	}
	referenceCallers := issue970CallRefs(t, result, "ReferenceCallers")
	if !issue970HasRef(referenceCallers, "registrar") {
		t.Errorf("reference caller missing: %+v", referenceCallers)
	}
	if !issue970HasRef(result.Callees, "direct") {
		t.Errorf("true callee missing: %+v", result.Callees)
	}
	if issue970HasRef(result.Callees, "dep") {
		t.Errorf("reference callee listed as a call: %+v", result.Callees)
	}
	referenceCallees := issue970CallRefs(t, result, "ReferenceCallees")
	if !issue970HasRef(referenceCallees, "dep") {
		t.Errorf("reference callee missing: %+v", referenceCallees)
	}
	if got := issue970IntField(t, result, "ReferenceCallersCount"); got != 1 {
		t.Errorf("ReferenceCallersCount = %d, want 1", got)
	}
	if got := issue970IntField(t, result, "ReferenceCalleesCount"); got != 1 {
		t.Errorf("ReferenceCalleesCount = %d, want 1", got)
	}
}
