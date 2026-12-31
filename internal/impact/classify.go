package impact

import (
	"bytes"
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/anatolykoptev/vaelor/internal/fsutil"
	"github.com/anatolykoptev/vaelor/internal/oxcodes"
	"github.com/anatolykoptev/vaelor/internal/parser"
)

// Kinds of a listed match, strongest first.
const (
	kindCode     = "code"     // a call or a value
	kindUnparsed = "unparsed" // no syntax tree to judge it by
	kindString   = "string"   // the name in a literal without spaces
	kindImport   = "import"   // an import, use or re-export line
)

const ( // larger files and minified lines are not parsed
	maxParseFileBytes = 1 << 20
	maxParseLineBytes = 5000
)

var proseExts, templateExts = []string{".md", ".rst", ".txt", ".adoc"}, []string{".astro", ".svelte", ".vue", ".html"}

type sourceFile struct {
	src   []byte
	lines [][]byte
	tree  *sitter.Tree // nil when the file is not parsed
}

type classifier struct {
	ctx    context.Context
	root   string
	target *parser.Symbol
	files  map[string]*sourceFile
}

func (c *classifier) close() {
	for _, f := range c.files {
		if f.tree != nil {
			f.tree.Close()
		}
	}
}

// load reads and parses a file once. An unreadable file comes back empty.
func (c *classifier) load(path string) *sourceFile {
	if f, ok := c.files[path]; ok {
		return f
	}
	f := &sourceFile{}
	c.files[path] = f
	rel, err := filepath.Rel(c.root, path)
	if err != nil || !withinRoot(c.root, path) {
		return f
	}
	data, err := fsutil.ReadRepoFile(c.root, rel, maxParseFileBytes)
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return f
	}
	f.src, f.lines = data, bytes.Split(data, []byte("\n"))
	ext := filepath.Ext(path)
	h := parser.HandlerForExt(ext)
	long := slices.ContainsFunc(f.lines, func(l []byte) bool { return len(l) > maxParseLineBytes })
	if h == nil || long || slices.Contains(templateExts, ext) || h.Capabilities().SitterLanguage == nil {
		return f
	}
	p := sitter.NewParser()
	defer p.Close()
	p.SetLanguage(h.Capabilities().SitterLanguage)
	// A tree with errors proves nothing about any line.
	if tree, err := p.ParseCtx(c.ctx, nil, data); err == nil && !tree.RootNode().HasError() {
		f.tree = tree
	} else if tree != nil {
		tree.Close()
	}
	return f
}

// classify returns the kind of a match, or why its syntax proves it is no
// reference.
func (c *classifier) classify(path string, m oxcodes.SearchMatch) (kind, reason string) {
	f := c.load(path)
	line := []byte(m.Text)
	if m.Line > 0 && m.Line <= len(f.lines) {
		line = f.lines[m.Line-1]
	}
	columns := wordColumns(line, c.target.Name)
	switch {
	case len(columns) == 0:
		return "", "substring"
	case slices.Contains(proseExts, filepath.Ext(path)) && filepath.Base(path) != "CMakeLists.txt":
		return "", "prose"
	case f.tree == nil:
		return kindUnparsed, ""
	}
	// The strongest occurrence speaks for the line.
	for _, col := range columns {
		at := sitter.Point{Row: uint32(m.Line - 1), Column: uint32(col)}
		end := sitter.Point{Row: at.Row, Column: at.Column + uint32(len(c.target.Name))}
		node := f.tree.RootNode().NamedDescendantForPointRange(at, end)
		if node == nil {
			return kindUnparsed, ""
		}
		k, why := c.grade(f, path, node)
		if kindConfidence[k] > kindConfidence[kind] {
			kind = k
		}
		reason = cmp.Or(why, reason)
	}
	if kind != "" {
		return kind, ""
	}
	return "", reason
}

// grade weighs one occurrence by the syntax around it.
func (c *classifier) grade(f *sourceFile, path string, node *sitter.Node) (kind, reason string) {
	var str, child *sitter.Node
	code, imported := false, false
	for n := node; n != nil; child, n = n, n.Parent() {
		t := n.Type()
		switch {
		case strings.Contains(t, "comment"):
			if strings.HasPrefix(n.Content(f.src), "//go:linkname") {
				return kindCode, ""
			}
			return "", "comment"
		case strings.Contains(t, "import") && t != "import", strings.Contains(t, "use_declaration"),
			t == "using_directive", t == "using_declaration", t == "export_specifier":
			imported = true
		case strings.Contains(t, "interpolat"), strings.Contains(t, "substitution"):
			code = code || str == nil
		// The innermost literal around the name decides.
		case str == nil && !code && isLiteral(t):
			// PHP puts an embedded expression straight under the string.
			if child != nil && child.IsNamed() && !isStringPart(child.Type()) {
				code = true
			} else {
				str = n
			}
		}
	}
	switch {
	case imported:
		return kindImport, ""
	case str != nil && strings.ContainsFunc(str.Content(f.src), unicode.IsSpace):
		return "", "string"
	case str != nil:
		return kindString, ""
	case path == c.target.File && c.declaresTarget(node):
		return "", "definition"
	}
	return kindCode, ""
}

func isStringPart(nodeType string) bool {
	return slices.ContainsFunc([]string{"content", "fragment", "value", "text", "escape"},
		func(part string) bool { return strings.Contains(nodeType, part) })
}

func isLiteral(nodeType string) bool {
	if nodeType == "jsx_text" || nodeType == "heredoc_body" {
		return true
	}
	return strings.Contains(nodeType, "string") && nodeType != "predefined_type" && !isStringPart(nodeType)
}

// declaresTarget tells the declaration's name from a recursive use of it.
func (c *classifier) declaresTarget(node *sitter.Node) bool {
	row, p := node.StartPoint().Row+1, node.Parent()
	if p == nil || row < c.target.StartLine || row > max(c.target.EndLine, c.target.StartLine) {
		return false
	}
	// Kotlin names a function without a field.
	if p.Type() == "function_declaration" && row == c.target.StartLine {
		return true
	}
	named := slices.ContainsFunc([]string{"name", "declarator"}, func(field string) bool {
		n := p.ChildByFieldName(field)
		return n != nil && n.StartByte() == node.StartByte()
	})
	return named && !strings.Contains(p.Type(), "invocation") && slices.ContainsFunc(
		[]string{"declaration", "definition", "declarator", "item", "spec", "method"},
		func(part string) bool { return strings.Contains(p.Type(), part) })
}

// wordColumns returns the byte offsets where name stands as a whole word.
func wordColumns(line []byte, name string) []int {
	var columns []int
	first, _ := utf8.DecodeRuneInString(name)
	last, _ := utf8.DecodeLastRuneInString(name)
	for from := 0; ; {
		i := bytes.Index(line[from:], []byte(name))
		if i < 0 {
			return columns
		}
		start, end := from+i, from+i+len(name)
		from = end
		before, _ := utf8.DecodeLastRune(line[:start])
		after, _ := utf8.DecodeRune(line[end:])
		if isWordRune(first) && isWordRune(before) || isWordRune(last) && isWordRune(after) {
			continue
		}
		columns = append(columns, start)
	}
}

func isWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
