package parser

import (
	"bytes"
	"slices"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
)

// extractDocComment looks at previous sibling nodes for comment blocks that
// form a documentation comment. It handles both // and /* */ style comments.
// Returns the doc comment text with leading comment markers stripped.
func extractDocComment(node *sitter.Node, source []byte) string {
	// Walk up to the nearest declaration-level parent if needed.
	// In Go, comments precede the declaration (function_declaration, type_declaration, etc.)
	// The node from the query may be the declaration itself, or its child.
	declNode := node
	if declNode.Parent() != nil {
		parentType := declNode.Parent().Type()
		if parentType == "source_file" || parentType == "block" || parentType == "module" ||
			parentType == "program" || parentType == "translation_unit" {
			// Already at top-level
		} else {
			// Check if parent is a declaration-level node
			declNode = declNode.Parent()
		}
	}

	// Test each gap against the next comment, not the declaration.
	// Stop before a trailing comment belonging to a previous statement.
	var commentLines []string
	nextRow := declNode.StartPoint().Row
	for prev := declNode.PrevNamedSibling(); prev != nil && isCommentNode(prev); prev = prev.PrevNamedSibling() {
		end := prev.EndPoint()
		// Rust doc comments include their newline and end at column 0 of the next line.
		if end.Column == 0 && end.Row > prev.StartPoint().Row {
			end.Row--
		}
		if end.Row+1 < nextRow {
			break
		}
		start := prev.StartByte()
		point := prev.StartPoint()
		if len(bytes.TrimSpace(source[start-point.Column:start])) != 0 {
			break
		}
		commentLines = append(commentLines, stripCommentMarker(prev.Content(source)))
		nextRow = point.Row
	}
	slices.Reverse(commentLines)
	return strings.Join(commentLines, "\n")
}

// stripCommentMarker removes leading comment syntax (// /* # ) from a single line.
func stripCommentMarker(line string) string {
	line = strings.TrimSpace(line)
	switch {
	case strings.HasPrefix(line, "//"):
		line = strings.TrimPrefix(line, "//")
		return strings.TrimPrefix(line, " ")
	case strings.HasPrefix(line, "/*") && strings.HasSuffix(line, "*/"):
		return strings.TrimSpace(line[2 : len(line)-2])
	case strings.HasPrefix(line, "#"):
		line = strings.TrimPrefix(line, "#")
		return strings.TrimPrefix(line, " ")
	default:
		return line
	}
}

// isCommentNode returns true if the node is a comment in any supported language.
func isCommentNode(node *sitter.Node) bool {
	t := node.Type()
	return t == "comment" || t == "line_comment" || t == "block_comment"
}
