package deadcode

import (
	"path/filepath"

	"github.com/anatolykoptev/vaelor/internal/callgraph"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// The call graph binds `self.x()` to a method of the calling class only. At
// runtime the lookup starts at the class of the instance, so the same call also
// reaches an override in a subclass, an inherited method and a method of a
// sibling mixin.

type pyClass struct{ file, name string }

type pyMethod struct {
	class pyClass
	name  string
}

// pyHierarchy holds the inheritance links between the repo's Python classes.
type pyHierarchy struct {
	parents, children map[pyClass][]pyClass
}

// applyPyDispatch drops the dead methods a self call reaches, and lowers the
// confidence of those it only may reach.
func applyPyDispatch(cg *callgraph.CallGraph, dead []DeadSymbol) []DeadSymbol {
	sure, maybe := pyDispatchTargets(cg, false), pyDispatchTargets(cg, true)
	kept := dead[:0]
	for _, d := range dead {
		m := pyMethod{pyClass{d.File, d.receiver}, d.Name}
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
// A base name is all the parser records, so a base that two classes in other
// files share is ambiguous: its links are followed only when guess is set.
func pyDispatchTargets(cg *callgraph.CallGraph, guess bool) map[pyMethod]bool {
	h := newPyHierarchy(cg, guess)
	targets := make(map[pyMethod]bool)
	seen := make(map[pyMethod]bool)
	for _, e := range cg.Edges {
		if !isSelfCall(e) {
			continue
		}
		call := pyMethod{pyClass{e.Caller.File, e.Caller.Receiver}, e.CalleeName}
		if seen[call] {
			continue
		}
		seen[call] = true
		// Every class the instance may be, then everything each one inherits.
		for _, instance := range closure(h.children, call.class) {
			for _, owner := range closure(h.parents, instance) {
				targets[pyMethod{owner, call.name}] = true
			}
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

func newPyHierarchy(cg *callgraph.CallGraph, guess bool) pyHierarchy {
	classes := make(map[string][]pyClass)
	for _, s := range cg.Symbols {
		if s.Kind == parser.KindClass && s.Language == "python" {
			classes[s.Name] = append(classes[s.Name], pyClass{s.File, s.Name})
		}
	}
	h := pyHierarchy{parents: map[pyClass][]pyClass{}, children: map[pyClass][]pyClass{}}
	for _, rel := range cg.TypeRels {
		if rel.Kind != parser.RelExtends || filepath.Ext(rel.File) != ".py" {
			continue
		}
		child := pyClass{rel.File, rel.Subject}
		bases := classes[rel.Target]
		for _, b := range bases {
			if b.file == rel.File {
				bases = []pyClass{b}
				break
			}
		}
		if len(bases) > 1 && !guess {
			continue
		}
		for _, parent := range bases {
			h.parents[child] = append(h.parents[child], parent)
			h.children[parent] = append(h.children[parent], child)
		}
	}
	return h
}

// closure returns from and every class reachable from it over links.
func closure(links map[pyClass][]pyClass, from pyClass) []pyClass {
	out := []pyClass{from}
	seen := map[pyClass]bool{from: true}
	for i := 0; i < len(out); i++ {
		for _, next := range links[out[i]] {
			if !seen[next] {
				seen[next] = true
				out = append(out, next)
			}
		}
	}
	return out
}
