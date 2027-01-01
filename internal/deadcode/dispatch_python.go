package deadcode

import (
	"github.com/anatolykoptev/vaelor/internal/callgraph"
)

// The call graph binds `self.x()` to a method of the calling class only. At
// runtime the lookup starts at the class of the instance, so the same call also
// reaches an override in a subclass, an inherited method and a method of a
// sibling mixin.

type pyMethod struct {
	class callgraph.PythonClass
	name  string
}

// applyPyDispatch drops the dead methods a self call reaches, and lowers the
// confidence of those it only may reach.
func applyPyDispatch(cg *callgraph.CallGraph, dead []DeadSymbol) []DeadSymbol {
	sure, maybe := pyDispatchTargets(cg, false), pyDispatchTargets(cg, true)
	kept := dead[:0]
	for _, d := range dead {
		m := pyMethod{callgraph.PythonClass{File: d.File, Name: d.receiver}, d.Name}
		if d.receiver != "" {
			if sure[m] {
				continue
			}
			if maybe[m] {
				d.Confidence = ConfidenceLow
			}
		}
		kept = append(kept, d)
	}
	return kept
}

// pyDispatchTargets returns the methods a self/cls call can dispatch to.
// Ambiguous name-only base links are followed only when guess is set; links
// with same-file or import evidence are part of either hierarchy.
func pyDispatchTargets(cg *callgraph.CallGraph, guess bool) map[pyMethod]bool {
	h := callgraph.NewPythonHierarchy(cg.Symbols, cg.TypeRels, cg.Files, guess)
	targets := make(map[pyMethod]bool)
	seen := make(map[pyMethod]bool)
	for _, e := range cg.Edges {
		if !isSelfCall(e) {
			continue
		}
		call := pyMethod{callgraph.PythonClass{File: e.Caller.File, Name: e.Caller.Receiver}, e.CalleeName}
		if seen[call] {
			continue
		}
		seen[call] = true
		for _, owner := range h.DispatchClasses(call.class) {
			targets[pyMethod{owner, call.name}] = true
		}
	}
	return targets
}

// isSelfCall reports whether e is a Python method calling through its own
// instance or class. Typed edges carry no receiver; a callee in the caller's
// own class stands for it there.
func isSelfCall(e callgraph.CallEdge) bool {
	c := e.Caller
	if c == nil || c.Language != "python" || c.Receiver == "" {
		return false
	}
	switch e.Receiver {
	case "self", "cls":
		return true
	case "":
		return e.Callee != nil && e.Callee.Receiver == c.Receiver && e.Callee.File == c.File
	}
	return false
}
