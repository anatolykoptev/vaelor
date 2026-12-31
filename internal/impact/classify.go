package impact

import (
	"bytes"
	"context"
	"path/filepath"
	"regexp"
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
	kindString   = "string"   // a literal that is exactly the name
	kindUnparsed = "unparsed" // no syntax tree to judge it by
)

// Reasons a match is left out: the syntax proves it is not a reference.
const (
	dropComment    = "comment"
	dropProse      = "prose"
	dropString     = "string"
	dropSubstring  = "substring"
	dropDefinition = "definition"
	dropImport     = "import"
)

// Larger files and minified lines are not parsed.
const (
	maxParseFileBytes = 1 << 20
	maxParseLineBytes = 5000
)

var (
	proseExts = []string{".md", ".mdx", ".rst", ".txt", ".adoc"}
	// Template files are not valid input for the grammar their handler names.
	templateExts = []string{".astro", ".svelte", ".vue", ".html"}
)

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
	if tree, err := p.ParseCtx(c.ctx, nil, data); err == nil {
		f.tree = tree
	}
	return f
}

// classify returns the kind of a match, or the reason to drop it.
func (c *classifier) classify(path string, m oxcodes.SearchMatch) (kind, reason string) {
	f := c.load(path)
	line := []byte(m.Text)
	if m.Line > 0 && m.Line <= len(f.lines) {
		line = f.lines[m.Line-1]
	}
	columns := wordColumns(line, c.target.Name)
	switch {
	case len(columns) == 0:
		return "", dropSubstring
	case slices.Contains(proseExts, filepath.Ext(path)):
		return "", dropProse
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
		if k == kindCode {
			return k, ""
		}
		if k != "" {
			kind = k
		}
		reason = why
	}
	if kind != "" {
		return kind, ""
	}
	return "", reason
}

// grade weighs one occurrence by the syntax around it.
func (c *classifier) grade(f *sourceFile, path string, node *sitter.Node) (kind, reason string) {
	var str, child *sitter.Node
	code := false
	for n := node; n != nil; child, n = n, n.Parent() {
		t := n.Type()
		switch {
		case strings.Contains(t, "comment"):
			return "", dropComment
		// An alias or a re-export keeps the target reachable under this file.
		case t == "aliased_import", t == "export_specifier", t == "use_as_clause",
			t == "import_specifier" && n.ChildByFieldName("alias") != nil:
			return kindCode, ""
		case strings.Contains(t, "import") && t != "import", t == "use_declaration", t == "using_directive":
			if filepath.Base(path) == "__init__.py" || strings.HasPrefix(n.Content(f.src), "pub ") {
				return kindCode, ""
			}
			return "", dropImport
		case strings.Contains(t, "interpolat"), strings.Contains(t, "substitution"):
			code = code || str == nil
		case strings.Contains(t, "string") && t != "predefined_type", t == "jsx_text", t == "heredoc_body":
			// PHP puts an embedded expression straight under the string.
			if str == nil && child != nil && child.IsNamed() && !isStringText(child.Type()) {
				code = true
			}
			if !code {
				str = n
			}
		}
	}
	if str != nil {
		text := strings.TrimLeft(str.Content(f.src), "rRbBuUfF@$#:")
		if strings.Trim(text, "\"'`") == c.target.Name {
			return kindString, ""
		}
		return "", dropString
	}
	if path == c.target.File && c.declaresTarget(node) {
		return "", dropDefinition
	}
	return kindCode, ""
}

// declaresTarget reports whether node is the name in the target's declaration.
func (c *classifier) declaresTarget(node *sitter.Node) bool {
	row := node.StartPoint().Row + 1
	p := node.Parent()
	if p == nil || row < c.target.StartLine || row > max(c.target.EndLine, c.target.StartLine) {
		return false
	}
	for _, field := range []string{"name", "declarator"} {
		if n := p.ChildByFieldName(field); n != nil && n.StartByte() == node.StartByte() {
			return !strings.Contains(p.Type(), "call") && !strings.Contains(p.Type(), "invocation")
		}
	}
	// Kotlin names a function without a field.
	return p.Type() == "function_declaration" && row == c.target.StartLine
}

func isStringText(nodeType string) bool {
	return slices.ContainsFunc([]string{"content", "fragment", "text", "escape", "string"},
		func(part string) bool { return strings.Contains(nodeType, part) })
}

// importPattern matches a line that imports the target's file or package.
func importPattern(target string) *regexp.Regexp {
	base := filepath.Base(target)
	names := regexp.QuoteMeta(strings.TrimSuffix(base, filepath.Ext(base))) + "|" +
		regexp.QuoteMeta(filepath.Base(filepath.Dir(target)))
	return regexp.MustCompile(`(?m)^\s*(?:import|from|use|#include)\b.*\b(?:` + names + `)\b|["'][^"'\n]*/(?:` + names + `)(?:\.\w+)?["']`)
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
