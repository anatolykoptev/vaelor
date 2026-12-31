package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"strings"

	"github.com/anatolykoptev/vaelor/internal/mcpmeta"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	rungFull   = "full"
	rungCounts = "counts"
)

// renderLadder runs the progressive result-shortening ladder and returns the
// final body text. It is the single shared glue extracted from code_search's
// handleCodeSearchInner (#685 part 2) so every adopting tool gets the five
// hard-won invariants for free — no caller can forget one by copy-pasting a
// divergent copy of a subtle invariant.
//
// Invariants enforced here:
//
//  1. Every rung is a self-consistent, parseable document; never a partial
//     one (except the marked last-resort cut). The caller's rung closures
//     produce complete documents; PickFitting never returns a partial
//     document on the normal path.
//  2. The returned text satisfies len(text) <= budget AND
//     mcpmeta.Shape(text, budget, "") == text. The addTool wrapper re-shapes
//     anything it does not recognise as shaped at DefaultBudget; it does NOT
//     recognise the XML-comment markers, so the body MUST fit within budget
//     for the wrapper's Shape to be a provable no-op. The reserve mechanism
//     (invariant 3) guarantees body+pointer <= budget.
//  3. Reserve headroom for the file pointer BEFORE picking a rung, computed
//     from the format string (fileSavePointerUpperBound), charged only when
//     outputDir != "" (no file-save possible otherwise).
//  4. File-save fires when the ladder CONDENSED (rung > 1), not on a byte
//     threshold. The ladder condenses above the budget, so any separate
//     threshold leaves a band where the full result is reachable nowhere.
//  5. The fullest rung is rendered at most once. PickFitting returns the
//     rung-1 rendering as `full`; the file-save path persists it without
//     re-rendering.
func renderLadder(ladder mcpmeta.Ladder, toolName, outputDir string, budget int) string {
	// Invariant 3: reserve headroom for the file pointer before picking a
	// rung. The reserve is an upper bound on the pointer length; it is only
	// charged when outputDir is set (no file-save possible otherwise).
	effectiveBudget := ladderEffectiveBudget(toolName, outputDir, budget)
	// Invariant 5: PickFitting renders rung 1 at most once and returns it as
	// `full`; the file-save path uses `full` without re-rendering.
	body, full, rung := mcpmeta.PickFitting(ladder, effectiveBudget)
	// Invariant 4: file-save fires when the ladder CONDENSED (rung > 1),
	// not on a byte threshold. The gate is "the ladder condensed", NOT a
	// maxInlineCharsDefault threshold: the ladder condenses as soon as
	// `full` exceeds budget, so a separate threshold leaves a band where
	// the full result is reachable nowhere (not inline, not on disk).
	if outputDir != "" && rung > 1 {
		if path, ok := saveToFile(full, toolName, outputDir); ok {
			// Invariant 2: defensive ceiling guard. The reserve mechanism
			// guarantees body+pointer <= budget for any realistic outputDir.
			// For a pathologically long outputDir (pointer alone > budget),
			// drop the pointer rather than overflow — the file is still on
			// disk; the body stays under budget (the ceiling invariant wins
			// over the pointer).
			if ptr := fileSavePointer(len(full), path); len(body)+len(ptr) <= budget {
				body += ptr
			}
		} else {
			slog.Warn("ladder: failed to spill result to file",
				slog.String("tool", toolName),
				slog.String("output_dir", outputDir))
		}
	}
	return body
}

// ladderEffectiveBudget is the budget PickFitting enforces inside
// renderLadder: budget minus the file-pointer reserve (invariant 3), floored
// at mcpmeta.MinBudget. Extracted so a caller that needs to predict whether
// a rendering can fit (e.g. impact_analysis's lazy narrative probe, #731)
// measures against the SAME budget the ladder will enforce — a hand-copy
// would drift the first time the reserve logic changes.
func ladderEffectiveBudget(toolName, outputDir string, budget int) int {
	reserve := 0
	if outputDir != "" {
		reserve = fileSavePointerUpperBound(toolName, outputDir)
	}
	effectiveBudget := budget - reserve
	if effectiveBudget < mcpmeta.MinBudget {
		effectiveBudget = mcpmeta.MinBudget
	}
	return effectiveBudget
}

// fileSavePointerUpperBound returns a safe upper bound on the byte length of
// the pointer produced by fileSavePointer for any char count and any
// timestamped path under outputDir. It overestimates the char-count digits
// (int64 max = 19 digits) and the timestamp digits (int64 max = 19 digits)
// so the caller can reserve headroom BEFORE PickFitting and guarantee
// body+pointer <= budget (invariant 3). The bound is computed from the
// format string itself, not hand-counted, so it stays correct if the format
// changes.
func fileSavePointerUpperBound(toolName, outputDir string) int {
	const maxDigits = 20 // covers int64 max (19 digits) + 1 safety
	// Filename: "<toolName>_<nanos>.txt" — nanos is int64, bounded by maxDigits.
	maxFilename := toolName + "_" + strings.Repeat("9", maxDigits) + ".txt"
	// filepath.Join can only shorten (collapsing slashes/trailing separators),
	// so len(outputDir)+1+len(maxFilename) is a safe upper bound on the joined path.
	maxPathLen := len(outputDir) + 1 + len(maxFilename)
	// Measure the real pointer with max-length fields — the basename passed to
	// read_output is bounded by maxFilename, and the path by maxPathLen. Using
	// the same builder keeps the bound correct when the format changes.
	return len(fileSavePointer(math.MaxInt, strings.Repeat("x", maxPathLen)))
}

// fileSaveNote is the retrieval sentence shared by every spill pointer: how
// many chars were saved, where, and how a remote client pages them back. The
// path is local to the MCP server host, so the note must name read_output —
// a remote client cannot Read it (#796).
func fileSaveNote(charCount int, path string) string {
	return fmt.Sprintf("%d chars saved to: %s — remote: read_output(name=%q, offset=0); same-host: Read",
		charCount, path, filepath.Base(path))
}

// fileSavePointer builds the XML-comment pointer appended to the inline body
// when the full rendering is persisted to a file. It is an XML comment so the
// envelope stays well-formed under a strict parser (same precedent as
// appendMetaFooter). The sentinel prefix is greppable.
func fileSavePointer(charCount int, path string) string {
	return "\n\n<!-- full-result: " + fileSaveNote(charCount, path) + " -->"
}

// jsonLadderFloor is the smallest pick budget renderLadderJSON accepts after
// reserving room for the inline spill field. Below it the reserve is dropped
// (the spill location still travels in _meta) so the cheapest rung keeps
// enough room to carry tier, counts and a short warning.
const jsonLadderFloor = 320

// renderLadderJSON is renderLadder for a tool whose body is ONE JSON object.
// A trailing XML comment (condensation note, spill pointer) makes such a body
// unparseable, so the notes travel out of band instead:
//
//   - _meta.condensed {rung, of, name} when a rung below the first was chosen,
//     mirrored as a "condensed" string field inside the object;
//   - _meta.full_result {name, path, chars, hint} when the full rendering was
//     spilled, mirrored as a "full_result" string field inside the object only
//     when it fits the budget — a client that never shows _meta to the model
//     still sees the pointer, and the ceiling wins over the mirror.
//
// Every rung must render a complete JSON object, and the LAST rung must be
// small enough to fit any budget >= mcpmeta.MinBudget: there is no cut path
// here, because a document cut mid-field is not JSON (a rung that still does
// not fit is returned whole and logged). The invariants of renderLadder hold:
// the full rendering is built once, the spill fires when the ladder condensed,
// and the returned body never exceeds budget on the normal path.
func renderLadderJSON(ladder mcpmeta.Ladder, toolName, outputDir string, budget int, compact bool) (string, mcp.Meta) {
	noteReserve := 0
	for i, r := range ladder {
		if n := len(condensedField(i+1, len(ladder), r.Name)); n > noteReserve {
			noteReserve = n
		}
	}
	pickBudget := budget - noteReserve
	if outputDir != "" {
		maxPath := filepath.Join(outputDir, toolName+"_"+strings.Repeat("9", 20)+".txt")
		spillReserve := len(fullResultField(math.MaxInt, maxPath, compact))
		if pickBudget-spillReserve >= jsonLadderFloor {
			pickBudget -= spillReserve
		}
	}
	body, full, rung, fits := mcpmeta.PickFittingRaw(ladder, pickBudget)
	if !fits {
		slog.Warn("ladder: cheapest JSON rung exceeds budget",
			slog.String("tool", toolName), slog.Int("budget", budget), slog.Int("len", len(body)))
	}
	if rung <= 1 {
		return body, nil
	}
	n := len(ladder)
	meta := mcp.Meta{"condensed": map[string]any{"rung": rung, "of": n, "name": ladder[rung-1].Name}}
	body = injectJSONField(body, condensedField(rung, n, ladder[rung-1].Name))
	if outputDir == "" {
		return body, meta
	}
	path, ok := saveToFile(full, toolName, outputDir)
	if !ok {
		slog.Warn("ladder: failed to spill result to file",
			slog.String("tool", toolName), slog.String("output_dir", outputDir))
		return body, meta
	}
	meta["full_result"] = map[string]any{
		"name": filepath.Base(path), "path": path, "chars": len(full), "hint": fileSaveNote(len(full), path),
	}
	if field := fullResultField(len(full), path, compact); len(body)+len(field) <= budget {
		body = injectJSONField(body, field)
	}
	return body, meta
}

// condensedField is the `,"condensed":"rung i/n — name"` JSON member.
func condensedField(i, n int, name string) string {
	return jsonStringField("condensed", fmt.Sprintf("rung %d/%d — %s", i, n, name))
}

// fullResultField is the `,"full_result":"<spill note>"` JSON member.
func fullResultField(charCount int, path string, compact bool) string {
	if compact {
		return jsonStringField("full_result", fmt.Sprintf("read_output(name=%q)", filepath.Base(path)))
	}
	return jsonStringField("full_result", fileSaveNote(charCount, path))
}

// jsonStringField renders `,"key":"value"` with encoding/json escaping.
func jsonStringField(key, value string) string {
	v, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return `,"` + key + `":` + string(v)
}

// injectJSONField appends a `,"k":v` member (as built by jsonStringField) to a
// JSON object body, just before its closing brace. A body that is not a
// non-empty object is returned unchanged: the rungs marshal structs, so this
// is a guard, not a code path.
func injectJSONField(body, field string) string {
	trimmed := strings.TrimRight(body, " \n\t")
	if field == "" || len(trimmed) < 3 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return body
	}
	return trimmed[:len(trimmed)-1] + field + "}"
}

const (
	rungMinimal  = "minimal"
	rungDepthOne = "depth-1"
)
