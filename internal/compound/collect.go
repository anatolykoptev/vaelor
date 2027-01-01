package compound

import (
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// Methods of different receivers can share a name and a file.
type referenceKey struct{ name, file, receiver string }

func appendUniqueRef(refs *[]CallRef, seen map[referenceKey]struct{}, key referenceKey, ref CallRef, max int) (newlySeen bool) {
	if _, dup := seen[key]; dup {
		return false
	}
	seen[key] = struct{}{}
	if len(*refs) < max {
		*refs = append(*refs, ref)
	}
	return true
}

// collectCallees walks the call graph for edges where sym is the caller.
// Invocation targets and function-value references are counted and bounded
// independently so understand can list them apart.
func collectCallees(cg *callgraph.CallGraph, sym *parser.Symbol, max int) (calls []CallRef, callCount int, refs []CallRef, refCount int) {
	callSeen := make(map[referenceKey]struct{})
	refSeen := make(map[referenceKey]struct{})
	for _, edge := range cg.Edges {
		if edge.Caller != sym {
			continue
		}
		key := referenceKey{name: edge.CalleeName}
		if edge.Callee != nil {
			key.file = edge.Callee.File
			key.receiver = edge.Callee.Receiver
		}
		ref := CallRef{
			Name:     edge.CalleeName,
			File:     key.file,
			Line:     edge.Line,
			Receiver: edge.Receiver,
		}
		if edge.IsArgRef {
			if appendUniqueRef(&refs, refSeen, key, ref, max) {
				refCount++
			}
		} else if appendUniqueRef(&calls, callSeen, key, ref, max) {
			callCount++
		}
	}
	return calls, callCount, refs, refCount
}

// collectCallers walks the call graph for edges where sym is the callee.
// Invocation callers and function-value referrers are counted and bounded
// independently so understand can list them apart.
func collectCallers(cg *callgraph.CallGraph, sym *parser.Symbol, max int) (calls []CallRef, callCount int, production int, refs []CallRef, refCount int) {
	callSeen := make(map[referenceKey]struct{})
	refSeen := make(map[referenceKey]struct{})
	for _, edge := range cg.Edges {
		if edge.Callee != sym || edge.Caller == nil {
			continue
		}
		key := referenceKey{edge.Caller.Name, edge.Caller.File, edge.Caller.Receiver}
		var kind string
		if edge.Caller.File == "" || edge.Caller.Kind == "external" {
			kind = langutil.CallerKindUnresolved
		} else {
			kind = langutil.CallerKind(edge.Caller.Name, edge.Caller.File)
		}
		ref := CallRef{
			Name:       edge.Caller.Name,
			File:       edge.Caller.File,
			Line:       edge.Line,
			Receiver:   edge.Caller.Receiver,
			CallerKind: kind,
		}
		if edge.IsArgRef {
			if appendUniqueRef(&refs, refSeen, key, ref, max) {
				refCount++
			}
			continue
		}
		if !appendUniqueRef(&calls, callSeen, key, ref, max) {
			continue
		}
		callCount++
		if kind == langutil.CallerKindProduction {
			production++
		}
	}
	return calls, callCount, production, refs, refCount
}
