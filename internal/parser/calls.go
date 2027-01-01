package parser

import (
	"path/filepath"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
)

// CallSite represents a single function/method call extracted from source code.
type CallSite struct {
	// ReceiverModule is the module or imported object path evidenced for a
	// qualified receiver (a Python import alias/builtin literal, or a TS/JS
	// namespace import). Keep Receiver as written for displays and source lookups.
	ReceiverModule string
	Name           string // called function or method name
	Receiver       string // qualifier for method calls (e.g. "fmt" in "fmt.Println"), empty for plain calls
	Line           uint32 // 1-based line number
	File           string // absolute file path
	// IsArgRef is true when this site comes from a heuristic function-value
	// reference capture: an argument, keyword argument, container value,
	// default parameter, assignment, or return position. Most of these are
	// plain values, not function references, so the call graph drops unresolved
	// IsArgRef sites unless the caller opts in via the MCP field_access=true
	// flag (filtered in the callgraph layer).
	IsArgRef bool
	// IsLocalRef is true when a reference-position identifier is provably bound
	// as a local variable or parameter of an enclosing scope. Such a reference
	// must not resolve to a same-named function symbol outside that binding.
	IsLocalRef bool
	// ImportNames maps the Python or TS/JS names visible at this call site to
	// the module each came from (`np` -> `numpy`, `arrays` -> `sub`,
	// `dates` -> `./dates`); "*" records a wildcard import's module. The map
	// may be shared with other call sites and must be treated as read-only.
	ImportNames map[string]string
}

// scriptCallSource is implemented by preprocessor-language handlers (Astro,
// Svelte) whose CALLS must be extracted from the language's <script> /
// frontmatter VirtualSource, NOT from a raw CallsQuery over the whole file.
//
// A .svelte/.astro file is not valid TypeScript, so running the delegated
// grammar's CallsQuery over the RAW bytes makes tree-sitter error-recovery
// surface the TEMPLATE body's calls too — but GARBLED (e.g. `<p>{user.greet()}</p>`
// yields greet with Receiver "{user"). Those then DUPLICATE the clean template
// calls that MarkupCalls produces (see markupCallSource), and the call graph
// (callgraph.BuildCallGraphWithOpts) has no dedup, so the same edge lands twice.
//
// Handlers implementing this interface own their script-region call extraction;
// ExtractCalls runs ScriptCalls (clean, line-remapped from the extracted script
// VirtualSource) INSTEAD OF the raw CallsQuery for them, so the template region
// is served solely by MarkupCalls. Result: exactly ONE producer per region —
// script calls from ScriptCalls, template calls from MarkupCalls, no overlap, no
// garbled error-recovery edge. Handlers that do not implement it are unaffected
// (they keep the raw CallsQuery path).
type scriptCallSource interface {
	ScriptCalls(path string, src []byte, opts ParseOpts) ([]CallSite, error)
}

// markupCallSource is implemented by preprocessor-language handlers (Astro,
// Svelte) whose TEMPLATE body carries {expr} / block-header call sites. It is the
// SOLE producer of the template region's calls: for handlers that also implement
// scriptCallSource, ExtractCalls does not run a raw CallsQuery over the template,
// so there is no second (garbled) producer to duplicate these. Optional: handlers
// that do not implement it are unaffected. Invoked independently of CallsQuery, so
// a future markup-only handler with a nil CallsQuery still contributes markup calls.
type markupCallSource interface {
	MarkupCalls(path string, src []byte, opts ParseOpts) ([]CallSite, error)
}

// ExtractCalls parses a source file and returns all function/method call sites.
// Returns empty slice (not error) for unsupported languages.
//
// Preprocessor-language handlers (Astro, Svelte) split call extraction into two
// single-producer regions — script/frontmatter via ScriptCalls, template body via
// MarkupCalls — instead of a raw CallsQuery over the whole (non-TS) file, which
// would double-emit garbled template calls. Every other language uses the raw
// CallsQuery path.
func ExtractCalls(path string, source []byte, opts ParseOpts) ([]CallSite, error) {
	ext := filepath.Ext(path)
	handler := HandlerForExt(ext)
	if handler == nil {
		return nil, nil
	}

	var calls []CallSite

	if sc, ok := handler.(scriptCallSource); ok {
		// Preprocessor handler: script-region calls only (clean, remapped). The
		// raw CallsQuery is deliberately NOT run — it would surface garbled
		// template calls that duplicate MarkupCalls below.
		scCalls, err := sc.ScriptCalls(path, source, opts)
		if err != nil {
			return nil, err
		}
		calls = append(calls, scCalls...)
	} else if caps := handler.Capabilities(); caps.CallsQuery != nil {
		caps, root, closeTree, err := parseSource(opts.Ctx, caps, path, source, opts.Parser)
		if err != nil {
			return nil, err
		}
		defer closeTree()

		calls = runCallQuery(caps.CallsQuery, root, source, path)
	}

	// Template-body calls (Astro, Svelte). For scriptCallSource handlers this is
	// the SOLE producer of the template region — no duplicate, no garbled edge.
	if mc, ok := handler.(markupCallSource); ok {
		mcCalls, err := mc.MarkupCalls(path, source, opts)
		if err != nil {
			return nil, err
		}
		calls = append(calls, mcCalls...)
	}

	// A cancelled ctx during the script/markup helpers: they swallow parse errors
	// as nil (the historical contract for non-cancellation errors), so surface the
	// cancellation here instead of returning a partial result as complete.
	if opts.Ctx != nil && opts.Ctx.Err() != nil {
		return nil, opts.Ctx.Err()
	}

	return calls, nil
}

func runCallQuery(q *sitter.Query, root *sitter.Node, source []byte, path string) []CallSite {
	qc := sitter.NewQueryCursor()
	defer qc.Close()
	qc.Exec(q, root)

	var importIndex *pythonImportIndex
	var bindingIndex *pythonBindingIndex
	var tsImports *tsImportIndex
	var tsBindings *tsBindingIndex
	var goBindings *goBindingIndex
	var rustBindings *rustBindingIndex
	python := filepath.Ext(path) == ".py"
	golang := filepath.Ext(path) == ".go"
	rust := filepath.Ext(path) == ".rs"
	ecma := isECMAScriptImportPath(path)
	if python {
		importIndex = newPythonImportIndex(root, source)
		bindingIndex = newPythonBindingIndex()
	}
	if golang {
		goBindings = newGoBindingIndex()
	}
	if rust {
		rustBindings = newRustBindingIndex()
	}
	if ecma {
		tsImports = newTSImportIndex(root, source)
		tsBindings = newTSBindingIndex()
	}
	var calls []CallSite
	for {
		match, ok := qc.NextMatch()
		if !ok {
			break
		}
		for _, capture := range match.Captures {
			capName := q.CaptureNameForId(capture.Index)
			node := capture.Node

			site := CallSite{
				Name: node.Content(source),
				Line: node.StartPoint().Row + 1,
				File: path,
			}
			var imports pythonImportInfo
			if python {
				imports = importIndex.importsAt(node, source)
				site.ImportNames = imports.modules
			} else if ecma {
				site.ImportNames = tsImports.modules
			}

			switch capName {
			case captureCallFunction:
				if rust {
					site.Receiver = rustScopedQualifier(node, source)
					site.ReceiverModule = site.Receiver
				}
				calls = append(calls, site)
			case captureCallMethod:
				site.Receiver = extractCallReceiver(node, source)
				if python {
					site.Receiver = pythonCallReceiver(node, source, site.Receiver)
					site.ReceiverModule = pythonReceiverModule(node, source, imports.bindings, bindingIndex)
				} else if ecma {
					site.ReceiverModule = tsReceiverModule(node, source, tsImports)
				}
				calls = append(calls, site)
			case captureCallArgRef:
				site.IsArgRef = true
				if rust {
					site.Receiver = rustScopedQualifier(node, source)
					site.ReceiverModule = site.Receiver
				}
				if python {
					site.IsLocalRef = bindingIndex.locallyBound(node, source)
				} else if golang {
					site.IsLocalRef = goBindings.locallyBound(node, source)
				} else if rust {
					site.IsLocalRef = rustBindings.locallyBound(node, source)
				} else if ecma {
					site.IsLocalRef = tsBindings.locallyBound(node, source)
				}
				calls = append(calls, site)
			case captureCallArgRefMethod:
				site.IsArgRef = true
				site.Receiver = extractCallReceiver(node, source)
				if python {
					site.Receiver = pythonCallReceiver(node, source, site.Receiver)
					site.ReceiverModule = pythonReceiverModule(node, source, imports.bindings, bindingIndex)
				} else if ecma {
					site.ReceiverModule = tsReceiverModule(node, source, tsImports)
				}
				calls = append(calls, site)
			}
		}
	}

	return calls
}

// rustScopedQualifier returns the path qualifying a scoped_identifier name
// (`Vec` in `Vec::<T>::default`, `crate::worker` in `crate::worker::compute`).
// It returns empty for plain identifiers and macro names.
func rustScopedQualifier(node *sitter.Node, source []byte) string {
	parent := node.Parent()
	if parent == nil || parent.Type() != "scoped_identifier" {
		return ""
	}
	name := parent.ChildByFieldName("name")
	if name == nil || name.StartByte() != node.StartByte() || name.EndByte() != node.EndByte() {
		return ""
	}
	return rustPathQualifier(parent.ChildByFieldName("path"), source)
}

func rustPathQualifier(node *sitter.Node, source []byte) string {
	if node == nil {
		return ""
	}
	switch node.Type() {
	case nodeIdentifier, "type_identifier", "crate", "self", "super":
		return node.Content(source)
	case "generic_type":
		return rustPathQualifier(node.ChildByFieldName("type"), source)
	case "scoped_identifier", "scoped_type_identifier":
		path := rustPathQualifier(node.ChildByFieldName("path"), source)
		name := rustPathQualifier(node.ChildByFieldName("name"), source)
		if path == "" {
			return name
		}
		if name == "" {
			return path
		}
		return path + "::" + name
	}
	return ""
}

func extractCallReceiver(methodNode *sitter.Node, source []byte) string {
	parent := methodNode.Parent()
	if parent == nil {
		return ""
	}

	for _, fieldName := range []string{"operand", "object"} {
		obj := parent.ChildByFieldName(fieldName)
		if obj != nil {
			text := obj.Content(source)
			if idx := strings.LastIndexByte(text, '.'); idx >= 0 {
				return text[idx+1:]
			}
			return text
		}
	}

	if parent.NamedChildCount() > 0 {
		first := parent.NamedChild(0)
		if first != nil && first != methodNode {
			text := first.Content(source)
			if idx := strings.LastIndexByte(text, '.'); idx >= 0 {
				return text[idx+1:]
			}
			return text
		}
	}

	return ""
}
