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

// Evidence grades of a hidden caller.
const (
	confReceiver   = 0.9 // receiver is shown to be the target's class or module
	confSubclass   = 0.8 // self inside a subclass, or a name close to the above
	confResembles  = 0.7 // receiver is named after the class
	confBare       = 0.6 // unqualified call
	confValue      = 0.5 // passed or stored without a call
	confName       = 0.4 // a string or table key that is exactly the name
	confUnknown    = 0.3 // receiver of unknown type
	confUnverified = 0.2 // file not parsed, or a declared type that may dispatch here
)

// Reasons a text match is left out.
const (
	dropComment    = "comment"
	dropString     = "string"
	dropSubstring  = "substring"
	dropDefinition = "definition"
	dropImport     = "import"
	dropReceiver   = "other_receiver"
	dropLanguage   = "other_language"
)

const maxClassifyFileBytes = 1 << 20

var (
	proseExts = map[string]bool{".md": true, ".mdx": true, ".rst": true, ".txt": true, ".adoc": true}
	// Template files are not valid input for the grammar their handler names.
	templateExts = map[string]bool{".astro": true, ".svelte": true, ".vue": true, ".html": true}
)

type sourceFile struct {
	src   []byte
	lines [][]byte
	tree  *sitter.Tree // nil when the file has no usable grammar
}

type classifier struct {
	ctx    context.Context
	root   string
	target *parser.Symbol
	class  string // class that declares target; empty for a free function

	// Names related to class: itself and subclasses, its bases, and classes
	// mixed together with it. known holds every class declared in the repo.
	own, bases, mixed, known map[string]bool

	files map[string]*sourceFile
}

func newClassifier(ctx context.Context, root string, target *parser.Symbol, symbols []*parser.Symbol) *classifier {
	c := &classifier{ctx: ctx, root: root, target: target, files: map[string]*sourceFile{}}
	c.class = c.declaringClass()
	c.buildHierarchy(symbols)
	return c
}

func (c *classifier) close() {
	for _, f := range c.files {
		if f != nil && f.tree != nil {
			f.tree.Close()
		}
	}
}

// load reads and parses a match's file once; nil when it cannot be read.
func (c *classifier) load(name string) *sourceFile {
	if f, ok := c.files[name]; ok {
		return f
	}
	c.files[name] = nil
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(c.root, path)
	}
	if !withinRoot(c.root, path) {
		return nil
	}
	rel, err := filepath.Rel(c.root, path)
	if err != nil {
		return nil
	}
	data, err := fsutil.ReadRepoFile(c.root, rel, maxClassifyFileBytes)
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return nil
	}
	f := &sourceFile{src: data, lines: bytes.Split(data, []byte("\n"))}
	ext := filepath.Ext(path)
	if h := parser.HandlerForExt(ext); h != nil && !templateExts[ext] {
		if lang := h.Capabilities().SitterLanguage; lang != nil {
			p := sitter.NewParser()
			defer p.Close()
			p.SetLanguage(lang)
			if tree, err := p.ParseCtx(c.ctx, nil, data); err == nil {
				f.tree = tree
			}
		}
	}
	c.files[name] = f
	return f
}

// classify returns the confidence of a match, or the reason to drop it.
func (c *classifier) classify(m oxcodes.SearchMatch) (float64, string) {
	name := c.target.Name
	ext := filepath.Ext(m.File)
	f := c.load(m.File)

	line := []byte(m.Text)
	if f != nil && m.Line > 0 && m.Line <= len(f.lines) {
		line = f.lines[m.Line-1]
	}
	columns := wordColumns(line, name)
	switch {
	case len(columns) == 0:
		return 0, dropSubstring
	case proseExts[ext]:
		return 0, dropString
	case f == nil:
		return confUnverified, ""
	case f.tree == nil:
		if quoted(string(line), name) {
			return confName, ""
		}
		return confUnverified, ""
	}

	// The strongest occurrence on the line speaks for the line.
	best, why := 0.0, ""
	for _, col := range columns {
		from := sitter.Point{Row: uint32(m.Line - 1), Column: uint32(col)}
		to := sitter.Point{Row: from.Row, Column: from.Column + uint32(len(name))}
		node := f.tree.RootNode().NamedDescendantForPointRange(from, to)
		if node == nil {
			return confUnverified, ""
		}
		confidence, reason := c.grade(f, node, ext)
		if confidence > best {
			best = confidence
		}
		if why == "" {
			why = reason
		}
	}
	if best > 0 {
		return best, ""
	}
	return 0, why
}

// grade weighs one occurrence by the syntax around it.
func (c *classifier) grade(f *sourceFile, node *sitter.Node, ext string) (float64, string) {
	name := c.target.Name
	var str *sitter.Node
	for n := node; n != nil; n = n.Parent() {
		t := n.Type()
		if strings.Contains(t, "comment") {
			return 0, dropComment
		}
		if strings.Contains(t, "import") && t != "import" || t == "use_declaration" || t == "using_directive" {
			return 0, dropImport
		}
		// Code inside an f-string or template literal is still code.
		if str == nil && (strings.Contains(t, "interpolation") || strings.Contains(t, "substitution")) {
			break
		}
		if strings.Contains(t, "string") && t != "predefined_type" || t == "jsx_text" || t == "heredoc_body" {
			str = n
		}
	}
	if str != nil {
		text := strings.TrimLeft(str.Content(f.src), "rRbBuUfF@$#:")
		if strings.Trim(text, "\"'`") == name {
			return confName, ""
		}
		return 0, dropString
	}
	if otherLanguage(ext, filepath.Ext(c.target.File)) {
		return 0, dropLanguage
	}

	member, receiver := memberOf(node)
	expr := node
	if member != nil {
		expr = member
	}
	called := isCalled(expr, node)

	if member == nil {
		if p := node.Parent(); p != nil {
			// {name: handler} and {Name: handler} register the name.
			if (p.Type() == "pair" || p.Type() == "keyed_element") && sameNode(p.NamedChild(0), node) {
				return confName, ""
			}
			if !called && declares(p, node) {
				return 0, dropDefinition
			}
		}
		switch {
		case !called:
			return confValue, ""
		case c.class != "" && needsReceiver(ext) && enclosingClass(node, f.src) != c.class:
			return 0, dropReceiver
		}
		return confBare, ""
	}
	if p := member.Parent(); p != nil && !called && assigns(p, member) {
		return 0, dropDefinition
	}
	if receiver == nil {
		return confUnknown, ""
	}
	confidence := c.receiverEvidence(f, node, receiver.Content(f.src))
	if confidence == 0 {
		return 0, dropReceiver
	}
	return confidence, ""
}

// receiverEvidence grades receiver.name; 0 means the receiver is something else.
func (c *classifier) receiverEvidence(f *sourceFile, node *sitter.Node, receiver string) float64 {
	receiver = strings.ReplaceAll(strings.ReplaceAll(receiver, "->", "."), "::", ".")
	parts := strings.Split(strings.TrimPrefix(receiver, "$"), ".")
	last := parts[len(parts)-1]
	self := parts[0] == "self" || parts[0] == "this" || parts[0] == "cls"

	if len(parts) == 1 && (self || last == "Self") {
		enclosing := enclosingClass(node, f.src)
		switch {
		case c.class == "":
			return 0
		case enclosing == "":
			return confUnknown
		case enclosing == c.class:
			return confReceiver
		case c.own[enclosing]:
			return confSubclass
		case c.bases[enclosing] || c.mixed[enclosing]:
			return confValue
		}
		return 0
	}

	if c.class == "" {
		// A free function is reached through its module or package only.
		base := filepath.Base(c.target.File)
		if last == strings.TrimSuffix(base, filepath.Ext(base)) || last == filepath.Base(filepath.Dir(c.target.File)) {
			return confSubclass
		}
		if self {
			return 0
		}
	}

	if c.own[last] {
		return confReceiver
	}
	if c.class != "" && c.known[last] && !c.bases[last] {
		return 0
	}
	built, declared := bindings(f.src, last, filepath.Ext(c.target.File) == ".go")
	other := false
	for _, t := range built {
		if c.own[t] {
			return confReceiver
		}
		other = true
	}
	for _, t := range declared {
		if c.own[t] {
			return confReceiver
		}
		if c.bases[t] {
			return confValue
		}
	}
	switch {
	case other:
		return 0
	case c.class != "" && fold(last) == fold(c.class):
		return confResembles
	case len(declared) > 0:
		// Declared as another type, which may still be an interface.
		return confUnverified
	}
	return confUnknown
}

// bindings lists the types the file gives name: built holds constructed ones,
// declared holds annotated ones.
func bindings(src []byte, name string, isGo bool) (built, declared []string) {
	n := `(?:\b|\.)` + regexp.QuoteMeta(name)
	const typ = `((?:[A-Za-z_]\w*\.)*[A-Z]\w*)`
	construct := n + `\s*=\s*(?:await\s+)?(?:new\s+)?` + typ + `\s*\(`
	annotate := n + `\s*:\s*["']?(?:Optional\[)?` + typ
	if isGo {
		construct = n + `\s*:?=\s*&?(?:(?:[a-z_]\w*\.)?New([A-Z]\w*)\(|` + typ + `\{)`
		annotate = `\b` + regexp.QuoteMeta(name) + `\s+\*?` + typ + `\b`
	}
	collect := func(pattern string) (types []string) {
		for _, m := range regexp.MustCompile(pattern).FindAllSubmatch(src, -1) {
			for _, group := range m[1:] {
				t := string(group[bytes.LastIndexByte(group, '.')+1:])
				if t != "" && !slices.Contains([]string{"None", "True", "False", "Optional", "Any", "Union"}, t) {
					types = append(types, t)
				}
			}
		}
		return types
	}
	return collect(construct), collect(annotate)
}

// declaringClass names the class that declares the target method.
func (c *classifier) declaringClass() string {
	if fields := strings.Fields(c.target.Receiver); len(fields) > 0 {
		t := strings.TrimLeft(fields[len(fields)-1], "*&")
		if i := strings.IndexAny(t, "[<"); i > 0 {
			t = t[:i]
		}
		return t
	}
	f := c.load(c.target.File)
	row := int(c.target.StartLine) - 1
	if f == nil || f.tree == nil || row < 0 || row >= len(f.lines) {
		return ""
	}
	col := len(f.lines[row]) - len(bytes.TrimLeft(f.lines[row], " \t"))
	at := sitter.Point{Row: uint32(row), Column: uint32(col)}
	node := f.tree.RootNode().NamedDescendantForPointRange(at, at)
	if node == nil || node.Type() == "class_definition" || node.Type() == "class_declaration" {
		return ""
	}
	return enclosingClass(node, f.src)
}

var identifierRe = regexp.MustCompile(`[A-Za-z_]\w*`)

// buildHierarchy reads base classes out of the class declarations' headers.
func (c *classifier) buildHierarchy(symbols []*parser.Symbol) {
	c.own, c.bases, c.mixed, c.known = map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	if c.class == "" {
		return
	}
	parents := map[string][]string{}
	for _, s := range symbols {
		switch s.Kind {
		case parser.KindClass, parser.KindStruct, parser.KindInterface, parser.KindType:
		default:
			continue
		}
		c.known[s.Name] = true
		header, _, _ := strings.Cut(s.Signature, "{")
		if _, after, ok := strings.Cut(header, s.Name); ok {
			parents[s.Name] = append(parents[s.Name], identifierRe.FindAllString(after, -1)...)
		}
	}
	c.own[c.class] = true
	for grew := true; grew; {
		grew = false
		for name, ps := range parents {
			if !c.own[name] && slices.ContainsFunc(ps, func(p string) bool { return c.own[p] }) {
				c.own[name], grew = true, true
			}
		}
	}
	queue := []string{c.class}
	for len(queue) > 0 {
		for _, p := range parents[queue[0]] {
			if !c.bases[p] {
				c.bases[p] = true
				queue = append(queue, p)
			}
		}
		queue = queue[1:]
	}
	for name, ps := range parents {
		if c.own[name] {
			for _, p := range ps {
				c.mixed[p] = true
			}
		}
	}
}

func enclosingClass(node *sitter.Node, src []byte) string {
	for n := node.Parent(); n != nil; n = n.Parent() {
		field := "name"
		switch n.Type() {
		case "class_definition", "class_declaration", "class_specifier", "object_declaration", "class":
		case "impl_item":
			field = "type"
		default:
			continue
		}
		if name := n.ChildByFieldName(field); name != nil {
			return name.Content(src)
		}
	}
	return ""
}

// memberOf returns the x.name expression around node and its receiver x.
func memberOf(node *sitter.Node) (member, receiver *sitter.Node) {
	p := node.Parent()
	if p == nil {
		return nil, nil
	}
	t := p.Type()
	switch {
	case strings.Contains(t, "selector"), strings.Contains(t, "attribute"), strings.Contains(t, "member"),
		strings.Contains(t, "field_expression"), strings.Contains(t, "scoped"),
		t == "method_invocation", t == "call": // Java and Ruby put the receiver on the call
	default:
		return nil, nil
	}
	for _, field := range []string{"operand", "object", "value", "receiver", "argument", "path", "scope", "expression"} {
		if r := p.ChildByFieldName(field); r != nil {
			if sameNode(r, node) {
				return nil, nil // node is itself the receiver
			}
			return p, r
		}
	}
	return nil, nil
}

// isCalled reports whether expr (name, or x.name) is what a call invokes.
func isCalled(expr, name *sitter.Node) bool {
	// Java and Ruby: the call node holds the method name itself.
	if expr.Type() == "method_invocation" || expr.Type() == "call" && expr.ChildByFieldName("method") != nil {
		return true
	}
	p := expr.Parent()
	if p == nil {
		return false
	}
	if !strings.Contains(p.Type(), "call") && p.Type() != "new_expression" && p.Type() != "method_invocation" {
		return false
	}
	for _, field := range []string{"function", "constructor", "method", "name"} {
		if callee := p.ChildByFieldName(field); callee != nil {
			return sameNode(callee, expr) || sameNode(callee, name)
		}
	}
	return false
}

// declares reports whether node is the name being defined, not a use of it.
func declares(parent, node *sitter.Node) bool {
	t := parent.Type()
	if t == "parameters" || t == "formal_parameters" || t == "typed_parameter" {
		return true
	}
	if assigns(parent, node) {
		return true
	}
	if strings.Contains(t, "invocation") || strings.Contains(t, "call") || strings.Contains(t, "access") {
		return false
	}
	return sameNode(parent.ChildByFieldName("name"), node) || sameNode(parent.ChildByFieldName("pattern"), node)
}

// assigns reports whether node is on the left of an assignment.
func assigns(parent, node *sitter.Node) bool {
	if parent.Type() == "expression_list" && parent.Parent() != nil {
		parent, node = parent.Parent(), parent
	}
	t := parent.Type()
	if !strings.Contains(t, "assignment") && t != "short_var_declaration" {
		return false
	}
	return sameNode(parent.ChildByFieldName("left"), node)
}

func sameNode(a, b *sitter.Node) bool {
	return a != nil && b != nil && a.StartByte() == b.StartByte() && a.EndByte() == b.EndByte()
}

// needsReceiver lists languages where a method cannot be called unqualified.
func needsReceiver(ext string) bool {
	switch ext {
	case ".go", ".py", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".rs":
		return true
	}
	return false
}

func otherLanguage(a, b string) bool {
	family := func(ext string) string {
		switch ext {
		case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".mts", ".cts", ".svelte", ".vue", ".astro":
			return "js"
		case ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".hh":
			return "c"
		case ".java", ".kt", ".kts":
			return "jvm"
		}
		return ext
	}
	return b != "" && family(a) != family(b)
}

// wordColumns returns the byte offsets where name stands as a whole word.
func wordColumns(line []byte, name string) []int {
	var columns []int
	for from := 0; ; {
		i := bytes.Index(line[from:], []byte(name))
		if i < 0 {
			return columns
		}
		start := from + i
		end := start + len(name)
		from = end
		before, _ := utf8.DecodeLastRune(line[:start])
		after, _ := utf8.DecodeRune(line[end:])
		first, _ := utf8.DecodeRuneInString(name)
		last, _ := utf8.DecodeLastRuneInString(name)
		if isWordRune(first) && isWordRune(before) || isWordRune(last) && isWordRune(after) {
			continue
		}
		columns = append(columns, start)
	}
}

func isWordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

func quoted(line, name string) bool {
	return strings.Contains(line, `"`+name+`"`) || strings.Contains(line, "'"+name+"'")
}

func fold(s string) string { return strings.ToLower(strings.ReplaceAll(s, "_", "")) }
