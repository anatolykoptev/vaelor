package compound

import (
	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/langutil"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// collectCallees walks the call graph for edges where sym is the caller and
// counts unique callees while retaining only the first max references.
func collectCallees(cg *callgraph.CallGraph, sym *parser.Symbol, max int) ([]CallRef, int) {
	var out []CallRef
	seen := make(map[string]struct{})
	for _, edge := range cg.Edges {
		if edge.Caller != sym {
			continue
		}
		file := ""
		if edge.Callee != nil {
			file = edge.Callee.File
		}
		key := edge.CalleeName + ":" + file
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if len(out) >= max {
			continue
		}
		out = append(out, CallRef{
			Name:     edge.CalleeName,
			File:     file,
			Line:     edge.Line,
			Receiver: edge.Receiver,
		})
	}
	return out, len(seen)
}

// collectCallers walks the call graph for edges where sym is the callee and
// counts unique callers and production callers independently of the preview.
func collectCallers(cg *callgraph.CallGraph, sym *parser.Symbol, max int) ([]CallRef, int, int) {
	production := 0
	var out []CallRef
	seen := make(map[string]struct{})
	for _, edge := range cg.Edges {
		if edge.Callee != sym || edge.Caller == nil {
			continue
		}
		key := edge.Caller.Name + ":" + edge.Caller.File
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		var kind string
		if edge.Caller.File == "" || edge.Caller.Kind == "external" {
			kind = langutil.CallerKindUnresolved
		} else {
			kind = langutil.CallerKind(edge.Caller.Name, edge.Caller.File)
		}
		if kind == langutil.CallerKindProduction {
			production++
		}
		if len(out) >= max {
			continue
		}
		out = append(out, CallRef{
			Name:       edge.Caller.Name,
			File:       edge.Caller.File,
			Line:       edge.Line,
			Receiver:   edge.Caller.Receiver,
			CallerKind: kind,
		})
	}
	return out, len(seen), production
}
